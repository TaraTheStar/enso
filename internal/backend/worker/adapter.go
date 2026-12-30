// SPDX-License-Identifier: AGPL-3.0-or-later

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/TaraTheStar/azoth/llm"
	"github.com/TaraTheStar/enso/v2/internal/agent"
	"github.com/TaraTheStar/enso/v2/internal/agents"
	"github.com/TaraTheStar/enso/v2/internal/backend"
	"github.com/TaraTheStar/enso/v2/internal/backend/wire"
	"github.com/TaraTheStar/enso/v2/internal/bus"
	"github.com/TaraTheStar/enso/v2/internal/config"
	"github.com/TaraTheStar/enso/v2/internal/hooks"
	"github.com/TaraTheStar/enso/v2/internal/lsp"
	"github.com/TaraTheStar/enso/v2/internal/mcp"
	"github.com/TaraTheStar/enso/v2/internal/permissions"
	"github.com/TaraTheStar/enso/v2/internal/provider"
	"github.com/TaraTheStar/enso/v2/internal/session"
	"github.com/TaraTheStar/enso/v2/internal/tools"
)

// RunAgent is the real worker-side AgentFunc: it reconstructs the agent
// core from the TaskSpec and maps the Channel onto the agent's concrete
// types — chan-string input, *bus.Bus output, a Channel-backed
// llm.ChatClient (host-proxied inference), and permission round-trips.
// It is the seam that makes the core hoistable; LocalBackend
// merely launches the process this runs in.
//
// Credential-scrub invariant: providers are built from
// spec.Providers (names/models only) with a Channel-backed client. The
// worker never holds an endpoint or API key and never dials a model;
// pool/rate gating stays host-side where the real providers live.
func RunAgent(ctx context.Context, spec backend.TaskSpec, ch backend.Channel) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	cfg, err := decodeConfig(spec.ResolvedConfig)
	if err != nil {
		return fmt.Errorf("worker: decode resolved config: %w", err)
	}

	s := &seam{
		ch:        ch,
		inflight:  map[string]*inflightStream{},
		pending:   map[string]chan permissions.Decision{},
		capWait:   map[string]chan wire.CapabilityGrant{},
		wfCancels: map[uint64]context.CancelFunc{},
		cancelAll: cancel,
	}
	// All seam sends funnel through one writer goroutine from here. The
	// handshake (MsgWorkerReady) was already written on the raw Channel by
	// Serve before this runs, so the writer is the sole Channel writer for
	// the whole agent run; it is closed (and drained) below before Serve
	// regains the Channel to send the terminal MsgWorkerDone/Error.
	s.writer = backend.NewQueueWriter(ch)

	providers, err := buildProviders(spec, s)
	if err != nil {
		return fmt.Errorf("worker: build providers: %w", err)
	}

	// The full agent recipe runs worker-side now (the agent core lives
	// here). This mirrors cmd/enso/run.go's construction so behavior is
	// identical; the host keeps only the real providers + rendering.
	denies := append([]string{}, cfg.Permissions.Deny...)
	ignorePath := filepath.Join(spec.Cwd, ".ensoignore")
	ignore, ierr := permissions.LoadIgnoreFile(ignorePath)
	if ierr != nil {
		// Fail loud, not open: LoadIgnoreFile returns (nil, nil) for a
		// missing file, so any error here means the file exists but
		// couldn't be read or scanned — its deny rules would otherwise
		// be silently dropped. Keep whatever partial patterns we got.
		slog.Warn("worker: .ensoignore unreadable — ignore-derived deny rules may be missing",
			"path", ignorePath, "err", ierr)
	}
	denies = append(denies, permissions.IgnoreToDenyPatterns(ignore, spec.Cwd)...)
	checker := permissions.NewChecker(
		cfg.Permissions.Allow, cfg.Permissions.Ask, denies, cfg.Permissions.Mode,
	)
	// The gate must canonicalize path args against the SESSION cwd (the
	// same base the file tools resolve against), not the process cwd.
	checker.SetCwd(spec.Cwd)
	if spec.Yolo {
		checker.SetYolo(true)
	}
	s.checker = checker // CtrlSetYolo toggles the real enforcing checker

	registry := tools.BuildDefault()
	agent.RegisterSpawn(registry)
	tools.RegisterSearch(registry, cfg.Search)

	mcpMgr := mcp.NewManager()
	if len(cfg.MCP) > 0 {
		mcpMgr.Start(context.Background(), cfg.MCP)
		mcpMgr.RegisterAll(registry)
	}
	defer mcpMgr.Close()

	lspMgr := lsp.NewManager(spec.Cwd, cfg.LSP, cfg.LSPBuiltinsDisabled)
	tools.RegisterLSP(registry, lspMgr)
	defer lspMgr.Close()

	var restrictedRoots []string
	if !cfg.Permissions.DisableFileConfinement {
		restrictedRoots = append([]string{spec.Cwd}, cfg.Permissions.AdditionalDirectories...)
	}

	provider := pickProvider(providers, spec.DefaultProvider)
	aspec, err := agents.Find(spec.Cwd, spec.AgentProfile)
	if err != nil {
		return fmt.Errorf("worker: agent profile: %w", err)
	}
	applied := agents.Apply(aspec, provider, registry)
	provider = applied.Provider
	registry = applied.Registry

	busInst := bus.New()

	var (
		store   *session.Store
		writer  *session.Writer
		resumed *session.State
	)
	// sw is the writer the agent loop uses (tools.SessionWriter): nil
	// (ephemeral), the concrete *session.Writer (LOCAL — host child,
	// shared FS, unchanged), or the seam-backed remoteWriter (ISOLATED
	// — podman/lima can't reach the host DB, so persistence is shipped
	// to the host). Keep it an explicit interface var so a nil
	// *session.Writer never becomes a non-nil typed-nil interface.
	var sw tools.SessionWriter
	var history []llm.Message
	// onUserTurn drives per-turn workspace checkpoints for /rewind. Set
	// only on the LOCAL backend (shared FS + a real session.Writer);
	// isolated backends snapshot the overlay host-side in a later stage.
	var onUserTurn func(seq int)

	switch {
	case spec.Ephemeral:
		// No persistence.

	case spec.Isolation.Kind != "":
		// ISOLATED (Kind "container"/"vm"): the worker's filesystem is
		// not the host's, so session.Open() here would write to a
		// throwaway guest DB the host picker/--continue never see.
		// Persist over the seam instead; the host applies to the host
		// DB (it minted the session row pre-launch). Resume history is
		// seeded from the host via spec.ResumeHistory — the guest DB is
		// empty and irrelevant; never session.Open() on this path.
		sid := spec.SessionID
		if sid == "" {
			sid = spec.ResumeSessionID
		}
		sw = &remoteWriter{s: s, sessionID: sid}
		// Per-turn /rewind checkpointing for an ISOLATED backend: the
		// agent FS is the overlay's `merged` dir on the HOST, unreachable
		// from inside this guest, so the worker can't snapshot it. Instead
		// signal the host (which owns that dir) to snapshot at each genuine
		// user turn — fired from OnUserTurn, synchronously after the user
		// message's MsgPersistMessage, before any inference. Bodyless: the
		// host uses its own last-applied seq (our remoteWriter seq is
		// relative and diverges on resume). Disabled via [checkpoints].
		if !cfg.Checkpoints.Disabled {
			onUserTurn = func(int) {
				_ = s.send(backend.Envelope{Kind: backend.MsgCheckpoint})
			}
		}
		if len(spec.ResumeHistory) > 0 {
			if history, err = session.UnmarshalHistory(spec.ResumeHistory); err != nil {
				return fmt.Errorf("worker: decode resume history: %w", err)
			}
		}
		if len(spec.ResumeMessageUsage) > 0 {
			isoUsage := map[int]llm.MessageUsage{}
			if err := json.Unmarshal(spec.ResumeMessageUsage, &isoUsage); err != nil {
				return fmt.Errorf("worker: decode resume message_usage: %w", err)
			}
			// Stage in `resumed` so the unified plumbing below picks it
			// up — keeps the isolated and local paths converging.
			if resumed == nil {
				resumed = &session.State{}
			}
			resumed.MessageUsage = isoUsage
		}
		if len(spec.ResumeLastUsage) > 0 {
			var lu llm.MessageUsage
			if err := json.Unmarshal(spec.ResumeLastUsage, &lu); err != nil {
				return fmt.Errorf("worker: decode resume last_usage: %w", err)
			}
			if resumed == nil {
				resumed = &session.State{}
			}
			resumed.LastUsage = &lu
		}

	default:
		// LOCAL backend: the worker is a host child sharing the
		// filesystem — write directly to the host DB exactly as before
		// (no behavior change, no double-write since the host applies
		// remote-persist envelopes only, which this path never sends).
		store, err = session.Open()
		if err != nil {
			return fmt.Errorf("worker: open session store: %w", err)
		}
		defer store.Close()
		if spec.ResumeSessionID != "" {
			resumed, err = session.Load(store, spec.ResumeSessionID)
			if err != nil {
				return fmt.Errorf("worker: resume %s: %w", spec.ResumeSessionID, err)
			}
			writer, err = session.AttachWriter(store, spec.ResumeSessionID)
			if err != nil {
				return fmt.Errorf("worker: attach writer: %w", err)
			}
		} else if spec.SessionID != "" {
			// Host minted the id + created the row pre-launch (keeps it
			// visible for host audit/label/fork without racing the
			// worker); the worker only attaches a message-append writer.
			writer, err = session.AttachWriter(store, spec.SessionID)
			if err != nil {
				return fmt.Errorf("worker: attach session %s: %w", spec.SessionID, err)
			}
		} else {
			// No host-minted id (a caller that doesn't pre-create):
			// fall back to creating the row worker-side.
			writer, err = session.NewSessionWithID(store, "", provider.Model, provider.Name, spec.Cwd)
			if err != nil {
				return fmt.Errorf("worker: create session: %w", err)
			}
		}
		if writer != nil {
			sw = writer
			// Per-turn checkpointing: snapshot the real project tree on each
			// genuine user turn so /rewind can restore files. Disabled via
			// [checkpoints] disabled = true.
			if !cfg.Checkpoints.Disabled {
				onUserTurn = newCheckpointFn(store, writer, spec.Cwd, writer.SessionID(), cfg.Checkpoints.RetainOrDefault())
			}
		}
		if resumed != nil {
			history = resumed.History
		}
	}
	var resumedUsage map[int]llm.MessageUsage
	var resumedLastUsage *llm.MessageUsage
	if resumed != nil {
		resumedUsage = resumed.MessageUsage
		resumedLastUsage = resumed.LastUsage
	}

	maxTurns := spec.MaxTurns
	if applied.MaxTurns > 0 {
		maxTurns = applied.MaxTurns
	}

	acfg := agent.Config{
		Providers:             providers,
		DefaultProvider:       spec.DefaultProvider,
		Bus:                   busInst,
		Registry:              registry,
		Perms:                 checker,
		Writer:                sw,
		Cwd:                   spec.Cwd,
		MaxTurns:              maxTurns,
		GitAttribution:        cfg.Git.Attribution,
		GitAttributionName:    cfg.Git.AttributionName,
		ExtraSystemPrompt:     applied.PromptAppend,
		AdditionalDirectories: cfg.Permissions.AdditionalDirectories,
		RestrictedRoots:       restrictedRoots,
		Hooks: hooks.New(hooks.Config{
			OnFileEdit:   cfg.Hooks.OnFileEdit,
			OnSessionEnd: cfg.Hooks.OnSessionEnd,
			OnEvent:      cfg.Hooks.OnEvent,
			OnEvents:     cfg.Hooks.OnEvents,
			Env:          cfg.Hooks.Env,
		}),
		WebFetchAllowHosts: cfg.WebFetch.AllowHosts,
		ToolTimeouts: tools.ToolTimeouts{
			BashDefault: cfg.Bash.ResolveTimeout(),
			BashMax:     cfg.Bash.ResolveTimeoutMax(),
		},
		PruneCfg:           cfg.Context.Resolve(),
		CompactionProvider: cfg.Compaction.Provider,
		LSPNotifier:        lsp.NewNotifier(lspMgr, spec.Cwd, lsp.NotifierOptions{}),
		IsolationNote:      isolationNote(spec.Isolation),
		OnUserTurn:         onUserTurn,
	}
	if spec.Isolation.NetworkSealed {
		// Only a sealed worker brokers capabilities; on the unsealed
		// LocalBackend path it stays nil so tools behave exactly as
		// today (read host env / dial directly) per the interface
		// contract — no accidental default-deny of normal operation.
		acfg.Capabilities = s
	}
	if sw != nil {
		acfg.SessionID = sw.SessionID()
	}
	if len(history) > 0 {
		acfg.History = history
	}
	if len(resumedUsage) > 0 {
		acfg.MessageUsage = resumedUsage
	}
	if resumedLastUsage != nil {
		acfg.LastUsage = resumedLastUsage
	}

	agt, err := agent.New(acfg)
	if err != nil {
		return fmt.Errorf("worker: construct agent: %w", err)
	}
	s.agt = agt

	// Workflow engine environment (CtrlRunWorkflow): the same live
	// stack the interactive agent runs on, so workflow roles execute
	// their tools in this box, prompt permissions over the seam, and
	// persist through the same writer. Set before the demux starts —
	// read-only afterwards.
	s.wfEnv = &workflowEnv{
		providers:          providers,
		defaultProvider:    spec.DefaultProvider,
		bus:                busInst,
		registry:           registry,
		perms:              checker,
		cwd:                spec.Cwd,
		maxTurns:           spec.MaxTurns,
		writer:             sw,
		gitAttribution:     cfg.Git.Attribution,
		gitAttributionName: cfg.Git.AttributionName,
		webFetchAllowHosts: cfg.WebFetch.AllowHosts,
		toolTimeouts:       acfg.ToolTimeouts,
		restrictedRoots:    restrictedRoots,
		capabilities:       acfg.Capabilities,
		isolationNote:      acfg.IsolationNote,
	}

	// Seed the host with provider/model (and zeroed token counts)
	// before the first turn, so the status line is populated the
	// instant the worker is ready rather than only after activity.
	s.emitTelemetry()

	// Output + permission proxy: drain the bus, forward serializable
	// events as MsgEvent, intercept permission requests for round-trip.
	busSub := busInst.Subscribe(8192)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); s.forwardBus(busSub) }()

	// Input: a buffered chan feeding agent.Run. Non-interactive runs get
	// the single prompt then a closed channel so the agent exits when
	// quiescent; interactive runs stay open for MsgInput.
	inputCh := make(chan agent.UserInput, 16)
	if spec.Prompt != "" {
		inputCh <- agent.UserInput{Text: spec.Prompt}
	}
	if !spec.Interactive {
		close(inputCh)
	} else {
		s.inputCh = inputCh
	}

	// Demux: the single reader of the Channel. Routes input, cancel,
	// shutdown, and correlated inference/permission responses. It is a
	// process-scoped daemon goroutine — it parks on a blocking Recv and
	// is reaped when the worker process exits (or unblocked by the host
	// closing the Channel). It must NOT gate teardown: joining it after
	// agt.Run returns would deadlock, since the host has no reason to
	// send anything more.
	go s.demux(ctx, inputCh, spec.Interactive)

	runErr := agt.Run(ctx, inputCh)

	cancel()
	busInst.Close() // ends forwardBus's range, bounded
	wg.Wait()       // forwardBus has enqueued its last events
	// Drain + stop the writer before returning: Serve sends the terminal
	// MsgWorkerDone/Error on the raw Channel next, and it must be the sole
	// writer when it does. A lingering demux goroutine that sends after
	// this gets ErrWriterClosed (no raw-Channel write), so it can't race
	// Serve's terminal envelope.
	_ = s.writer.Close()
	return runErr
}

// session holds the per-task wiring shared by the demux, the bus
// forwarder, and the Channel-backed inference client.
type seam struct {
	ch backend.Channel
	// writer is the single owner of Channel.Send: forwardBus, the persist
	// shipper, the inference client and the demux's control responses all
	// enqueue onto it instead of blocking on a shared mutex across the pipe
	// write. Its priority lane keeps a permission request / inference
	// cancel from queuing behind a flood of streamed events (findings #2 &
	// #3). Created in RunAgent before the first send; closed (drained)
	// before RunAgent returns so Serve's terminal MsgWorkerDone/Error on
	// the raw Channel is the sole writer again.
	writer    *backend.QueueWriter
	agt       *agent.Agent
	checker   *permissions.Checker // the REAL enforcing checker (CtrlSetYolo)
	cancelAll context.CancelFunc

	inputCh   chan agent.UserInput // non-nil only for interactive specs
	inputOnce sync.Once

	mu       sync.Mutex
	inflight map[string]*inflightStream           // inference corr -> stream + done
	pending  map[string]chan permissions.Decision // permission corr -> respond
	capWait  map[string]chan wire.CapabilityGrant // capability corr -> grant
	corrSeq  uint64

	// In-flight workflow runs (CtrlRunWorkflow), cancellable via
	// MsgCancel alongside the interactive turn. wfEnv is written once in
	// RunAgent before the demux starts, read-only afterwards.
	wfEnv     *workflowEnv
	wfCancels map[uint64]context.CancelFunc
	wfSeq     uint64

	// telemetry coalescing. emitTelemetry is called from the single
	// forwardBus goroutine (plus once from RunAgent before that
	// goroutine starts), so a small dedicated mutex protecting only the
	// last-sent snapshot is enough; we never want a no-op re-send to
	// take the hot s.mu.
	telemMu   sync.Mutex
	lastTelem wire.Telemetry
	telemSet  bool
}

// emitTelemetry snapshots the agent's token accounting + active
// provider and sends a MsgTelemetry, but only if the snapshot changed
// since the last send (coalesced — bus events fire far more often than
// any of these values move). The host fills context window + conn-state
// from its real provider; the worker, credential-scrubbed, reports
// neither.
func (s *seam) emitTelemetry() {
	if s.agt == nil {
		return
	}
	t := wire.Telemetry{
		Provider:  s.agt.ProviderName(),
		EstTokens: s.agt.EstimateTokens(),
		CumIn:     s.agt.CumulativeInputTokens(),
		CumOut:    s.agt.CumulativeOutputTokens(),
	}
	if p := s.agt.Provider(); p != nil {
		t.Model = p.Model
	}

	s.telemMu.Lock()
	if s.telemSet && t == s.lastTelem {
		s.telemMu.Unlock()
		return
	}
	s.lastTelem = t
	s.telemSet = true
	s.telemMu.Unlock()

	body, err := backend.NewBody(t)
	if err != nil {
		return
	}
	_ = s.send(backend.Envelope{Kind: backend.MsgTelemetry, Body: body})
}

func (s *seam) send(env backend.Envelope) error {
	return s.writer.Send(env)
}

// sendSync ships env and waits for the real write result. Used by the
// fail-closed paths — permission/capability requests (a lost send must
// not hang the tool or default open) and session persistence (a lost
// append must surface, not silently drop a row) — where the synchronous
// error semantics predate the writer queue and must be preserved.
func (s *seam) sendSync(env backend.Envelope) error {
	return s.writer.SendSync(env)
}

// remoteWriter is the session.Writer substitute for an ISOLATED worker
// (podman/lima): its filesystem is not the host's, so it cannot write
// session rows the host picker/--continue read. Instead each append is
// shipped over the seam (fire-and-forget, ordered — send is serialized,
// the host loop applies in receipt order) and the HOST applies it to
// the host DB via its own *session.Writer. It satisfies
// tools.SessionWriter exactly (AppendMessage / AppendToolCall /
// SessionID) — the only writer surface the agent loop uses. The local
// backend never constructs this (it shares the host FS and keeps the
// direct *session.Writer, unchanged).
type remoteWriter struct {
	s         *seam
	sessionID string

	// seqMu guards seq, the worker-side message counter. Appends are
	// shipped fire-and-forget and applied by the host in receipt order,
	// so this counter mirrors the host's allocation; it exists to hand
	// the agent loop a stable per-message seq to pass to
	// AppendMessageUsage (the host re-derives the real DB seq from its
	// own in-order application — see host.go's lastSeqByAgent).
	seqMu sync.Mutex
	seq   int
}

func (rw *remoteWriter) SessionID() string { return rw.sessionID }

func (rw *remoteWriter) AppendMessage(msg llm.Message, agentID string) (int, error) {
	rw.seqMu.Lock()
	rw.seq++
	seq := rw.seq
	rw.seqMu.Unlock()
	body, err := backend.NewBody(wire.PersistMessage{Msg: msg, AgentID: agentID, Reasoning: msg.Reasoning})
	if err != nil {
		return 0, err
	}
	if err := rw.s.sendSync(backend.Envelope{Kind: backend.MsgPersistMessage, Body: body}); err != nil {
		return 0, err
	}
	return seq, nil
}

func (rw *remoteWriter) AppendMessageUsage(seq int, usage llm.MessageUsage, agentID string) error {
	// seq is intentionally not shipped: the host attributes usage to the
	// message it last applied for this agent (in-order), which matches
	// the seq we handed back from AppendMessage.
	_ = seq
	body, err := backend.NewBody(wire.PersistMessageUsage{Usage: usage, AgentID: agentID})
	if err != nil {
		return err
	}
	return rw.s.sendSync(backend.Envelope{Kind: backend.MsgPersistMessageUsage, Body: body})
}

func (rw *remoteWriter) AppendToolCall(callID, name string, args map[string]any, llmOutput, fullOutput, status string) error {
	body, err := backend.NewBody(wire.PersistToolCall{
		CallID: callID, Name: name, Args: args,
		LLMOutput: llmOutput, FullOutput: fullOutput, Status: status,
	})
	if err != nil {
		return err
	}
	return rw.s.sendSync(backend.Envelope{Kind: backend.MsgPersistToolCall, Body: body})
}

func (rw *remoteWriter) AppendCompaction(prefix []llm.Message, kept int) error {
	raw, err := session.MarshalHistory(prefix)
	if err != nil {
		return err
	}
	body, err := backend.NewBody(wire.PersistCompaction{Prefix: raw, Kept: kept})
	if err != nil {
		return err
	}
	return rw.s.sendSync(backend.Envelope{Kind: backend.MsgPersistCompaction, Body: body})
}

func (s *seam) nextCorr(prefix string) string {
	s.mu.Lock()
	s.corrSeq++
	n := s.corrSeq
	s.mu.Unlock()
	return fmt.Sprintf("%s-%d", prefix, n)
}

// demux is the sole consumer of ch.Recv(). It must never block on agent
// work; response delivery uses buffered channels.
func (s *seam) demux(ctx context.Context, inputCh chan agent.UserInput, interactive bool) {
	for {
		env, err := s.ch.Recv()
		if err != nil {
			// Host closed the Channel: stop the agent.
			s.cancelAll()
			return
		}
		switch env.Kind {
		case backend.MsgInput:
			if !interactive {
				continue // non-interactive input stream is closed
			}
			var in backend.InputBody
			if json.Unmarshal(env.Body, &in) == nil {
				ui := agent.UserInput{Text: in.Text}
				for _, img := range in.Images {
					ui.Parts = append(ui.Parts, llm.NewImagePart(img.MIME, img.Data))
				}
				select {
				case inputCh <- ui:
				case <-ctx.Done():
					return
				}
			}
		case backend.MsgCancel:
			if s.agt != nil {
				s.agt.Cancel()
			}
			s.cancelWorkflows()
		case backend.MsgShutdown:
			if interactive {
				s.inputOnce.Do(func() { close(inputCh) })
			}
		case backend.MsgInferenceEvent, backend.MsgInferenceDone, backend.MsgInferenceError:
			s.routeInference(env)
		case backend.MsgPermissionDecision:
			s.routePermission(env)
		case backend.MsgCapabilityGrant:
			s.routeCapability(env)
		case backend.MsgControlRequest:
			// Own goroutine: force_compact does an LLM summary call
			// that round-trips through this very demux (host-proxied
			// inference) — running it inline would deadlock the reader.
			go s.serveControl(ctx, env)
		}
	}
}

// serveControl dispatches one host control RPC against the live agent
// and replies on the same Corr. The agent methods mirror exactly what
// the in-process TUI used to call directly, so behavior is identical;
// the only change is the call now crosses the seam.
func (s *seam) serveControl(ctx context.Context, env backend.Envelope) {
	var req wire.ControlRequest
	var resp wire.ControlResponse
	if err := json.Unmarshal(env.Body, &req); err != nil {
		resp.Error = fmt.Sprintf("decode control request: %v", err)
		s.sendControlResponse(env.Corr, resp)
		return
	}
	if s.agt == nil {
		resp.Error = "agent not ready"
		s.sendControlResponse(env.Corr, resp)
		return
	}

	switch req.Method {
	case wire.CtrlSetProvider:
		var a wire.ControlName
		_ = json.Unmarshal(req.Args, &a)
		if err := s.agt.SetProvider(a.Name); err != nil {
			resp.Error = err.Error()
		}
		s.emitTelemetry() // provider/model moved

	case wire.CtrlCompactPreview:
		p := s.agt.CompactPreview()
		resp.Result, _ = backend.NewBody(wire.CompactPreview{
			BeforeTokens:        p.BeforeTokens,
			EstAfterTokens:      p.EstAfterTokens,
			MessagesToSummarise: p.MessagesToSummarise,
			NothingToDo:         p.NothingToDo,
		})

	case wire.CtrlForceCompact:
		did, err := s.agt.ForceCompact(ctx)
		if err != nil {
			resp.Error = err.Error()
		} else {
			resp.Result, _ = backend.NewBody(wire.ForceCompactResult{Did: did})
		}
		s.emitTelemetry() // history shrank

	case wire.CtrlForcePrune:
		stubbed, before, after := s.agt.ForcePrune()
		resp.Result, _ = backend.NewBody(wire.ForcePruneResult{
			Stubbed: stubbed, Before: before, After: after,
		})
		s.emitTelemetry() // history shrank

	case wire.CtrlPrefixBreakdown:
		bd := s.agt.PrefixBreakdown()
		resp.Result, _ = backend.NewBody(wire.PrefixBreakdown{
			Total:        bd.Total,
			System:       bd.System,
			Pinned:       bd.Pinned,
			ToolActive:   bd.ToolActive,
			ToolStubbed:  bd.ToolStubbed,
			Conversation: bd.Conversation,
		})

	case wire.CtrlSetNextTurnTools:
		var a wire.ControlNames
		_ = json.Unmarshal(req.Args, &a)
		s.agt.SetNextTurnTools(a.Names)

	case wire.CtrlSetYolo:
		var a wire.ControlBool
		_ = json.Unmarshal(req.Args, &a)
		if s.checker != nil {
			s.checker.SetYolo(a.Value)
		}

	case wire.CtrlAddAllow:
		var a wire.ControlName
		_ = json.Unmarshal(req.Args, &a)
		if s.checker != nil {
			if err := s.checker.AddAllow(a.Name); err != nil {
				resp.Error = err.Error()
			}
		}

	case wire.CtrlAddTurnAllow:
		var a wire.ControlName
		_ = json.Unmarshal(req.Args, &a)
		if s.checker != nil {
			if err := s.checker.AddTurnAllow(a.Name); err != nil {
				resp.Error = err.Error()
			}
		}

	case wire.CtrlRunWorkflow:
		// Long-running by design (minutes); fine here because every
		// control request already runs on its own goroutine and its
		// inference round-trips through the demux like any turn.
		resp = s.serveRunWorkflow(ctx, req.Args)

	default:
		resp.Error = "unknown control method: " + req.Method
	}
	s.sendControlResponse(env.Corr, resp)
}

func (s *seam) sendControlResponse(corr string, resp wire.ControlResponse) {
	body, err := backend.NewBody(resp)
	if err != nil {
		return
	}
	_ = s.send(backend.Envelope{Kind: backend.MsgControlResponse, Corr: corr, Body: body})
}

// ---- host-proxied inference ----------------------------------------

type chanChatClient struct {
	s        *seam
	provider string // which configured provider this client speaks for
}

func (c chanChatClient) Chat(ctx context.Context, req llm.ChatRequest) (<-chan llm.Event, error) {
	corr := c.s.nextCorr("inf")
	stream := make(chan llm.Event, 32)

	entry := &inflightStream{ch: stream, done: make(chan struct{})}
	c.s.mu.Lock()
	c.s.inflight[corr] = entry
	c.s.mu.Unlock()

	body, err := backend.NewBody(wire.InferenceRequest{
		Provider: c.provider,
		Request:  req,
	})
	if err != nil {
		c.s.dropInflight(corr)
		return nil, err
	}
	if err := c.s.send(backend.Envelope{
		Kind: backend.MsgInferenceRequest, Corr: corr, Body: body,
	}); err != nil {
		c.s.dropInflight(corr)
		return nil, fmt.Errorf("worker: send inference request: %w", err)
	}

	// Propagate caller-side cancellation upstream. agent.Cancel() cancels
	// the turn ctx; without this, the host's HTTP call keeps streaming and
	// the agent's `for evt := range events` never returns. We don't close
	// the stream here — the host responds to MsgInferenceCancel by
	// aborting its provider call, which closes its event channel, sends
	// MsgInferenceDone, and routeInference drops the inflight entry
	// (closing stream). That single-writer discipline avoids a
	// send-on-closed-channel race with concurrent MsgInferenceEvent
	// deliveries.
	go func() {
		// Prefer entry.done when both channels are ready: a clean
		// stream completion racing with a caller-side ctx cancel
		// would otherwise pick randomly and emit a spurious
		// MsgInferenceCancel for a corr the host has already
		// deleted from infCancel. Polling done first keeps the
		// invariant "a Cancel always corresponds to an in-flight
		// corr" so future audit/log can rely on it.
		select {
		case <-entry.done:
			return
		default:
		}
		select {
		case <-ctx.Done():
			// Re-check done in case the stream finished while we
			// were entering the second select — same race, tighter
			// window.
			select {
			case <-entry.done:
				return
			default:
			}
			_ = c.s.send(backend.Envelope{Kind: backend.MsgInferenceCancel, Corr: corr})
		case <-entry.done:
			// stream completed normally; nothing to do.
		}
	}()
	return stream, nil
}

// inflightStream tracks one in-flight host-proxied inference. ch carries
// streamed events to the consumer; done is closed by dropInflight so the
// per-call cancel goroutine in Chat can exit on natural completion
// instead of leaking until ctx fires.
type inflightStream struct {
	ch   chan llm.Event
	done chan struct{}
}

func (s *seam) dropInflight(corr string) {
	s.mu.Lock()
	if entry, ok := s.inflight[corr]; ok {
		delete(s.inflight, corr)
		close(entry.ch)
		close(entry.done)
	}
	s.mu.Unlock()
}

func (s *seam) routeInference(env backend.Envelope) {
	s.mu.Lock()
	entry, ok := s.inflight[env.Corr]
	s.mu.Unlock()
	if !ok {
		return
	}
	stream := entry.ch
	switch env.Kind {
	case backend.MsgInferenceEvent:
		var w wire.LLMEvent
		if json.Unmarshal(env.Body, &w) != nil {
			return
		}
		stream <- w.ToLLM()
	case backend.MsgInferenceDone:
		s.dropInflight(env.Corr)
	case backend.MsgInferenceError:
		var eb backend.ErrorBody
		_ = json.Unmarshal(env.Body, &eb)
		var err error = fmt.Errorf("%s", eb.Message)
		if eb.HTTPStatus != 0 {
			err = &llm.APIError{StatusCode: eb.HTTPStatus, Body: eb.HTTPBody, RetryAfter: eb.RetryAfter}
		}
		stream <- llm.Event{Type: llm.EventError, Error: err}
		s.dropInflight(env.Corr)
	}
}

// ---- tier-3 capability broker --------------------------------------

// RequestCapability satisfies tools.CapabilityRequester. It sends a
// MsgCapabilityRequest and blocks for the correlated grant (or ctx
// cancel / worker shutdown). The host policy default is deny, so an
// uncooperative or unconfigured host yields ok=false — exactly the
// fail-closed behavior a sealed worker wants.
func (s *seam) RequestCapability(ctx context.Context, capType, name, reason string) (string, int, bool) {
	corr := s.nextCorr("cap")
	reply := make(chan wire.CapabilityGrant, 1)
	s.mu.Lock()
	s.capWait[corr] = reply
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.capWait, corr)
		s.mu.Unlock()
	}()

	body, err := backend.NewBody(wire.CapabilityRequest{Type: capType, Name: name, Reason: reason})
	if err != nil {
		return "", 0, false
	}
	if err := s.sendSync(backend.Envelope{Kind: backend.MsgCapabilityRequest, Corr: corr, Body: body}); err != nil {
		return "", 0, false
	}
	select {
	case g := <-reply:
		return g.Secret, g.TTLSeconds, g.Granted
	case <-ctx.Done():
		return "", 0, false
	}
}

func (s *seam) routeCapability(env backend.Envelope) {
	var g wire.CapabilityGrant
	_ = json.Unmarshal(env.Body, &g)
	s.mu.Lock()
	reply, ok := s.capWait[env.Corr]
	s.mu.Unlock()
	if ok {
		reply <- g // buffered (cap 1)
	}
}

// ---- bus output + permission proxy ---------------------------------

func (s *seam) forwardBus(sub <-chan bus.Event) {
	for evt := range sub {
		// Every bus event is a potential state change (a turn
		// completing moves token counts, a /model swap moves the
		// provider). Coalesced inside emitTelemetry, so this is cheap
		// even on the per-delta path.
		s.emitTelemetry()

		if evt.Type == bus.EventPermissionRequest {
			if pr, ok := evt.Payload.(*permissions.PromptRequest); ok {
				s.proxyPermission(pr)
			}
			continue
		}
		typ, payload, ok := evt.WireForm()
		if !ok {
			continue
		}
		body, err := backend.NewBody(backend.EventBody{Type: typ, Payload: payload})
		if err != nil {
			continue
		}
		_ = s.send(backend.Envelope{Kind: backend.MsgEvent, Body: body})
	}
}

func (s *seam) proxyPermission(pr *permissions.PromptRequest) {
	corr := s.nextCorr("perm")
	s.mu.Lock()
	s.pending[corr] = pr.Respond
	s.mu.Unlock()

	body, err := backend.NewBody(wire.PermissionRequest{
		Tool:      pr.ToolName,
		ArgString: pr.ArgString,
		Args:      pr.Args,
		Diff:      pr.Diff,
		AgentID:   pr.AgentID,
		AgentRole: pr.AgentRole,
	})
	if err != nil {
		s.deliverPermission(corr, permissions.Deny)
		return
	}
	if err := s.sendSync(backend.Envelope{
		Kind: backend.MsgPermissionRequest, Corr: corr, Body: body,
	}); err != nil {
		// A dead Channel must fail closed, never hang the tool waiting on
		// a decision the host can't ask for.
		s.deliverPermission(corr, permissions.Deny)
	}
}

func (s *seam) routePermission(env backend.Envelope) {
	var d wire.PermissionDecision
	_ = json.Unmarshal(env.Body, &d)
	decision := permissions.Deny
	if d.Decision == wire.PermAllow {
		decision = permissions.Allow
	}
	s.deliverPermission(env.Corr, decision)
}

func (s *seam) deliverPermission(corr string, d permissions.Decision) {
	s.mu.Lock()
	respond, ok := s.pending[corr]
	if ok {
		delete(s.pending, corr)
	}
	s.mu.Unlock()
	if ok {
		// Respond is buffered (cap 1) by the agent; non-blocking.
		select {
		case respond <- d:
		default:
		}
	}
}

// ---- construction helpers ------------------------------------------

// isolationNote turns the TaskSpec's IsolationSpec into the single
// honest sentence the # Environment prompt section shows. There is one
// filesystem namespace in every case now (the whole agent runs in the
// box), so the note describes the box's safety posture, not any
// path-translation rule — that rule no longer exists.
func isolationNote(is backend.IsolationSpec) string {
	if !is.NetworkSealed && is.Image == "" {
		// LocalBackend: the degenerate no-isolation Backend.
		return "none — this agent runs directly on the host; changes apply in place with no sandbox and no automatic rollback."
	}
	net := "network sealed (egress only via brokered, default-denied capabilities)"
	switch {
	case !is.NetworkSealed:
		net = "network NOT sealed — the agent has full, direct outbound internet access"
	case is.EgressUnrestricted:
		net = "network host-mediated but UNRESTRICTED (--yolo) — all outbound traffic still flows through the host proxy, but every destination is allowed (no default-deny egress gate)"
	}
	if is.Kind == "vm" {
		// Lima: a real guest kernel/VM, not a shared-kernel container.
		return fmt.Sprintf("real VM (Lima), %s. The entire agent runs inside the VM on one filesystem; the VM is persistent per project (its userland carries forward across this project's tasks). Workspace changes are not yet automatically rolled back.", net)
	}
	hardening := ""
	if is.Runtime == "runsc" {
		hardening = " Syscalls are intercepted by gVisor (userspace kernel)."
	}
	return fmt.Sprintf("container (image %s), %s. The entire agent runs inside the box on one filesystem.%s Workspace changes are not yet automatically rolled back.", is.Image, net, hardening)
}

func decodeConfig(raw json.RawMessage) (*config.Config, error) {
	cfg := &config.Config{}
	if len(raw) == 0 {
		return cfg, nil
	}
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// pickProvider returns the named provider, or the alphabetically-first
// one when name is empty or unknown — mirroring agent.New's default
// selection so worker-side construction matches the host's.
func pickProvider(providers map[string]*provider.Provider, name string) *provider.Provider {
	if p, ok := providers[name]; ok {
		return p
	}
	first := ""
	for k := range providers {
		if first == "" || k < first {
			first = k
		}
	}
	return providers[first]
}

func buildProviders(spec backend.TaskSpec, s *seam) (map[string]*provider.Provider, error) {
	if len(spec.Providers) == 0 {
		return nil, fmt.Errorf("no providers in task spec")
	}
	out := make(map[string]*provider.Provider, len(spec.Providers))
	for _, p := range spec.Providers {
		out[p.Name] = &provider.Provider{
			Name:  p.Name,
			Model: p.Model,
			// Inference is host-proxied; the real pool/rate gating lives
			// host-side. A large local pool keeps Acquire a no-op. The
			// client is per-provider so the host knows which configured
			// endpoint to dial.
			Pool:             llm.NewPool(1 << 20),
			PoolName:         p.Pool,
			ContextWindow:    p.ContextWindow,
			MaxTokens:        p.MaxTokens,
			CompactionBudget: p.CompactionBudget,
			Client:           chanChatClient{s: s, provider: p.Name},

			Sampler:            config.SamplerConfig(p.Sampler),
			AutoRecover:        p.AutoRecover,
			MaxRecoverAttempts: p.MaxRecoverAttempts,
			Description:        p.Description,
			PoolSwapCost:       p.PoolSwapCost,
			IncludeProviders:   p.IncludeProviders,
		}
	}
	return out, nil
}
