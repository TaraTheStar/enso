// SPDX-License-Identifier: AGPL-3.0-or-later

// Package egress is the host-side allowlist proxy for egress
// control. A network-sealed worker has no route out; when a task is
// granted a scoped egress capability (tier-3 broker), the granted
// host:port is added to this proxy's allowlist and the container is
// pointed at it via HTTPS_PROXY. Everything not explicitly allowed is
// refused — a curl-bash mishap or a wrong-remote push cannot leave the
// box. The allowlist is per-Proxy (one per task), starts empty
// (default-deny), and only ever grows by explicit Allow — except under
// --yolo, where AllowAll bypasses the gate entirely (traffic still flows
// through, and is observable at, this host proxy; the box stays sealed).
//
// An optional Decider turns the default-deny into an interactive prompt:
// on a not-allowed target the proxy asks (blocking) and, if granted,
// promotes the target to the allowlist. Without a Decider the deny is
// hard, exactly as before.
package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/TaraTheStar/azoth/netsec"
)

// tunnelIdleTimeout caps how long a CONNECT tunnel (or a forwarded
// absolute-form request) may sit with NO bytes
// flowing in either direction before the proxy tears it down. Active
// transfers refresh the deadline on every read, so healthy downloads and
// streams are unaffected; the bound exists so a tunnel whose endpoints
// both go idle WITHOUT a clean close (idle keep-alive the client never
// reaps) can't block its two relay goroutines on Read forever and leak
// their two fds for the proxy's whole lifetime. Enough leaked tunnels
// exhaust the process fd limit, after which every later safeDial fails
// with "too many open files" — i.e. the proxy starts 502ing everything
// and never recovers. Generous enough that real tool egress never trips it.
const tunnelIdleTimeout = 5 * time.Minute

// Proxy is an HTTP/HTTPS forward proxy that only connects to allowed
// host:port targets. HTTPS flows through CONNECT (the proxy never sees
// plaintext or terminates TLS — it is a policy gate, not a MITM); plain
// HTTP is forwarded with the same allowlist check.
// Decider is consulted when a target is NOT on the static allowlist
// (and allow-all is off). It blocks until the user (via the host-side
// InteractiveBroker) answers, returning true to allow the connection
// or false to refuse it. A nil Decider preserves the hard default-deny
// posture — an unconfigured sealed box still refuses everything.
//
// AuthorizeEgress runs on the request goroutine; ctx is the request
// context so a client that gives up unblocks the wait. An allowed
// target is also added to the RUNTIME allowlist (one decision per
// target, not per connection) before the proxy proceeds — runtime, so
// the approval opens the gate but never waives the SSRF denylist (the
// operator approved a name, not a private address).
type Decider interface {
	AuthorizeEgress(ctx context.Context, hostport string) bool
}

type Proxy struct {
	mu sync.RWMutex
	// allowed holds RUNTIME grants ("host:port", lowercased): broker
	// grants and interactive approvals. They open the gate but do NOT
	// exempt the SSRF denylist — the names are worker-chosen, so a
	// grant for foo.example:443 must not become a relay to loopback or
	// cloud metadata via attacker-controlled DNS.
	allowed map[string]bool
	// configAllowed holds OPERATOR-CONFIGURED entries ([backend.egress]
	// allow in the config file). Only these carry the SSRF-denylist
	// opt-out (the "reach my host-loopback model server" case): the
	// operator typed the name, the worker can't mint one.
	configAllowed map[string]bool
	allowAll      bool    // --yolo: every target permitted (no allowlist gate)
	decider       Decider // optional interactive fallback on a denied target

	ln  net.Listener
	srv *http.Server
	tr  *http.Transport // plain-HTTP forward, dialing through safeDial
	// dialer is azoth/netsec's resolve-and-pin DialContext: refuse if any
	// resolved IP is denied (unless the target is operator-configured exempt),
	// then dial the vetted literals in order. Both safeDial and the plain-HTTP
	// transport dial through it. Built in New so it is never nil.
	dialer *netsec.Dialer
}

// denyIP is the SSRF address-class check, package-level so tests can swap
// it (e.g. permit loopback to point a denied target at an httptest
// server while keeping the other classes denied). Production uses the
// shared denylist in azoth/netsec.
var denyIP = netsec.IsDeniedIP

// New creates an unstarted proxy with an empty (deny-all) allowlist.
func New() *Proxy {
	p := &Proxy{allowed: map[string]bool{}, configAllowed: map[string]bool{}}
	// Only OPERATOR-configured entries (AllowConfigured) opt out of the
	// denylist; runtime Allow grants and --yolo AllowAll never do, which is
	// exactly what denylistExempt encodes. Deny reads the package var at dial
	// time so a test can swap the class check (SetDenyIP).
	p.dialer = &netsec.Dialer{
		Exempt: p.denylistExempt,
		Deny:   func(ip net.IP) bool { return denyIP(ip) },
	}
	return p
}

// addEntry normalizes hostport into m. A bare host (no ":port") allows
// that host on the conventional TLS/HTTP ports. Caller holds p.mu.
func addEntry(m map[string]bool, hostport string) {
	hostport = strings.ToLower(strings.TrimSpace(hostport))
	if hostport == "" {
		return
	}
	if !strings.Contains(hostport, ":") {
		m[hostport+":443"] = true
		m[hostport+":80"] = true
		return
	}
	m[hostport] = true
}

// Allow adds a host:port to the RUNTIME allowlist (broker grants,
// interactive approvals). Idempotent. The target passes the gate but
// still runs the SSRF denylist on dial — runtime names are
// worker-chosen, so they never confer the denylist opt-out.
func (p *Proxy) Allow(hostport string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	addEntry(p.allowed, hostport)
}

// AllowConfigured adds an OPERATOR-CONFIGURED host:port (a config-file
// [backend.egress] allow entry). Idempotent. Unlike Allow, these
// entries are also exempt from the SSRF denylist on dial — the
// documented opt-out for a deliberately-named loopback/LAN service
// (e.g. a local model server), mirroring web_fetch's allow_hosts.
func (p *Proxy) AllowConfigured(hostport string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	addEntry(p.configAllowed, hostport)
}

// AllowAll switches the proxy to allow-all: every CONNECT/HTTP target is
// permitted and the per-target allowlist is bypassed. This is the --yolo
// posture — the box stays structurally sealed and all traffic still flows
// through (and is observable at) this host proxy, but the default-deny
// gate is off. Once set it is not unset for the proxy's lifetime.
func (p *Proxy) AllowAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.allowAll = true
}

// SetDecider installs the interactive fallback consulted on a target
// that is not (yet) on the allowlist. Idempotent; set once at wiring.
func (p *Proxy) SetDecider(d Decider) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.decider = d
}

func (p *Proxy) isAllowed(hostport string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	hp := strings.ToLower(hostport)
	return p.allowAll || p.allowed[hp] || p.configAllowed[hp]
}

// denylistExempt reports whether hostport is an operator-CONFIGURED
// entry — the only class that opts out of the SSRF denylist on dial. A
// config entry may deliberately resolve to an otherwise-denied address
// (the local-model-on-loopback case), exactly as web_fetch's
// allow_hosts exempts the same denylist. Runtime grants (broker /
// interactive Allow) do NOT exempt — those names are worker-chosen, so
// a granted host that resolves to loopback/metadata stays refused. And
// AllowAll (--yolo) does NOT exempt either, so yolo traffic stays
// filtered and can't be relayed to loopback/metadata.
func (p *Proxy) denylistExempt(hostport string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.configAllowed[strings.ToLower(hostport)]
}

// gate decides whether target may be reached: the allowlists (or
// allow-all) first, then — only if a Decider is installed — an
// interactive prompt. A granted interactive decision is promoted to
// the RUNTIME allowlist so the rest of this connection and any retries
// to the same target don't re-prompt (the SSRF denylist still runs on
// every dial to it). No decider ⇒ pure default-deny.
func (p *Proxy) gate(ctx context.Context, target string) bool {
	if p.isAllowed(target) {
		return true
	}
	p.mu.RLock()
	d := p.decider
	p.mu.RUnlock()
	if d == nil {
		return false
	}
	if d.AuthorizeEgress(ctx, target) {
		p.Allow(target)
		return true
	}
	return false
}

// Allowed reports whether hostport is currently on the allowlist.
// Exported for diagnostics / status UI and broker-wiring assertions.
func (p *Proxy) Allowed(hostport string) bool {
	return p.isAllowed(hostport)
}

// Start binds a loopback listener and serves until Close. Addr is valid
// after a nil return.
func (p *Proxy) Start() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("egress: listen: %w", err)
	}
	p.ln = ln
	p.tr = http.DefaultTransport.(*http.Transport).Clone()
	p.tr.DialContext = p.safeDial // pin resolved IPs; refuse denied classes
	p.srv = &http.Server{
		Handler: http.HandlerFunc(p.handle),
		// Bound a client that opens a connection and dawdles before
		// sending a full request/CONNECT line, so a stuck or slow-loris
		// client can't pin a handler goroutine + fd indefinitely. Only
		// the header read is bounded; CONNECT tunnels manage their own
		// deadline (tunnelIdleTimeout) after hijack.
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() { _ = p.srv.Serve(ln) }()
	return nil
}

// safeDial is the proxy's resolve-and-pin dialer — azoth/netsec.Dialer with the
// config-only exemption. It refuses the connection if ANY resolved IP is a
// denied class (loopback / RFC1918 / link-local / metadata / CGNAT / …) unless
// the OPERATOR put the target on the configured allowlist (AllowConfigured),
// then dials a surviving IP literal directly rather than letting the stack
// re-resolve. That pinning is the DNS-rebind defence and, equally, what stops a
// sealed worker from using the proxy as an open relay into host-loopback or
// cloud-metadata services under --yolo (AllowAll), where the allowlist gate is
// off. Runtime grants (broker/interactive Allow) and AllowAll do NOT exempt —
// only AllowConfigured, mirroring web_fetch's allow_hosts. The "refuse if ANY IP
// is denied" stance (rather than "dial the first allowed IP") stops a name that
// resolves to a mix of public and loopback addresses from being used at all.
//
// It stays a method (rather than assigning p.dialer.DialContext directly) so
// handleConnect can call it by name and the plain-HTTP transport can wire it.
func (p *Proxy) safeDial(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.dialer.DialContext(ctx, network, addr)
}

// Addr is the host:port the proxy listens on (loopback).
func (p *Proxy) Addr() string {
	if p.ln == nil {
		return ""
	}
	return p.ln.Addr().String()
}

// ProxyURL is the value to hand the container as HTTPS_PROXY.
func (p *Proxy) ProxyURL() string {
	if p.Addr() == "" {
		return ""
	}
	return "http://" + p.Addr()
}

// Close stops serving.
func (p *Proxy) Close() error {
	if p.srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return p.srv.Shutdown(ctx)
}

func (p *Proxy) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	// Absolute-form request: Host carries the target. Some clients (BusyBox
	// wget) send https URLs this way instead of using CONNECT, so the default
	// port follows the scheme — the gate must judge the port really dialed.
	target := r.Host
	if !strings.Contains(target, ":") {
		if r.URL.Scheme == "https" {
			target += ":443"
		} else {
			target += ":80"
		}
	}
	// net/http cancels r.Context() on EOF from the client, but EOF may only
	// be a half-close: request sent, still reading the response. The two look
	// the same from here, so forward on a detached context and let the idle
	// bound reclaim requests whose client is really gone.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
	defer cancel(nil)
	idle := time.AfterFunc(tunnelIdleTimeout, func() { cancel(errIdle) })
	defer idle.Stop()
	if !p.gate(ctx, target) {
		http.Error(w, "egress denied: "+target+" not on the task allowlist", http.StatusForbidden)
		return
	}
	// Strip hop-by-hop headers before forwarding: passing the client's
	// Connection/Keep-Alive/Transfer-Encoding through to the upstream (and
	// the upstream's back to the client) desyncs keep-alive framing on a
	// REUSED client connection — the first request succeeds, then the next
	// response misaligns, the client waits and cancels, and RoundTrip
	// surfaces it as "context canceled". Let net/http frame each hop.
	stripHopByHop(r.Header)
	r = r.WithContext(ctx)
	r.RequestURI = ""
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &activeBody{ReadCloser: r.Body, idle: idle}
	}
	idle.Reset(tunnelIdleTimeout)
	resp, err := p.tr.RoundTrip(r)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		slog.Warn("egress proxy 502", "method", "HTTP", "target", target, "err", err)
		http.Error(w, "egress: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	stripHopByHop(resp.Header)
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, &activeBody{ReadCloser: resp.Body, idle: idle})
}

// errIdle is the cancellation cause when a forwarded request sees no
// traffic for tunnelIdleTimeout.
var errIdle = errors.New("no traffic before the idle timeout")

// activeBody pushes the idle deadline back on every read, so only a stalled
// transfer is cut off, never a long one.
type activeBody struct {
	io.ReadCloser
	idle *time.Timer
}

func (b *activeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.idle.Reset(tunnelIdleTimeout)
	}
	return n, err
}

// hopByHopHeaders are connection-scoped headers a forwarding proxy must
// not pass through (RFC 7230 §6.1 plus the conventional proxy set).
var hopByHopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// stripHopByHop deletes hop-by-hop headers, including any names the
// Connection header itself lists (RFC 7230 §6.1), so neither direction's
// framing/keep-alive directives leak across the proxy hop.
func stripHopByHop(h http.Header) {
	for _, c := range h["Connection"] {
		for _, f := range strings.Split(c, ",") {
			if f = strings.TrimSpace(f); f != "" {
				h.Del(f)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

// logUpstreamErr records a CONNECT dial failure, distinguishing a real
// gateway failure (upstream unreachable → a genuine 502 worth a WARN) from
// the client having closed the request before the upstream answered
// (context canceled → not our fault, logged at debug so it stops masquerading
// as a 502 in the logs).
func (p *Proxy) logUpstreamErr(target string, ctx context.Context, err error) {
	if errors.Is(err, context.Canceled) || ctx.Err() != nil {
		slog.Debug("egress: client closed request before upstream responded",
			"method", "CONNECT", "target", target)
		return
	}
	slog.Warn("egress proxy 502", "method", "CONNECT", "target", target, "err", err)
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	target := r.Host // CONNECT host:port
	if !p.gate(r.Context(), target) {
		http.Error(w, "egress denied: "+target+" not on the task allowlist", http.StatusForbidden)
		return
	}
	dst, err := p.safeDial(r.Context(), "tcp", target)
	if err != nil {
		p.logUpstreamErr(target, r.Context(), err)
		http.Error(w, "egress: "+err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "egress: no hijack", http.StatusInternalServerError)
		_ = dst.Close()
		return
	}
	src, _, err := hj.Hijack()
	if err != nil {
		_ = dst.Close()
		return
	}
	if _, err := src.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		// Client vanished before the tunnel opened — don't start the two
		// relay goroutines (they'd otherwise sit blocked on Read until the
		// idle timeout, holding both fds for nothing).
		_ = dst.Close()
		_ = src.Close()
		return
	}
	// Relay both directions. Closing BOTH conns the instant EITHER
	// direction ends unblocks the other goroutine's Read immediately, so
	// the tunnel always releases its two fds — relying on the cascade to
	// propagate on its own leaves a truly-idle tunnel (neither side ever
	// sending EOF) blocked on Read forever, leaking fds until the proxy
	// 502s everything. tunnelPipe also bounds idle time as a backstop.
	var once sync.Once
	closeBoth := func() { once.Do(func() { _ = dst.Close(); _ = src.Close() }) }
	go func() { tunnelPipe(dst, src); closeBoth() }()
	go func() { tunnelPipe(src, dst); closeBoth() }()
}

// tunnelPipe copies src→dst, refreshing src's read deadline before every
// read so an ACTIVE tunnel is never bounded while an IDLE one is torn down
// after tunnelIdleTimeout. Returns on EOF, any read/write error, or the
// idle deadline — the caller then closes both conns so the peer goroutine
// returns too.
func tunnelPipe(dst, src net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		_ = src.SetReadDeadline(time.Now().Add(tunnelIdleTimeout))
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if rerr != nil {
			return
		}
	}
}
