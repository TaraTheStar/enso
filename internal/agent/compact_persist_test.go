// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TaraTheStar/azoth/llm"
	"github.com/TaraTheStar/azoth/llm/llmtest"
	"github.com/TaraTheStar/enso/v2/internal/config"
	"github.com/TaraTheStar/enso/v2/internal/session"
	"github.com/TaraTheStar/enso/v2/internal/tools"
)

// TestCompact_ResumeMatchesLiveHistory: whatever a compaction leaves in
// memory is what a resume loads.
func TestCompact_ResumeMatchesLiveHistory(t *testing.T) {
	store, err := session.OpenAt(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	w, err := session.NewSession(store, "m", "p", "/work")
	if err != nil {
		t.Fatal(err)
	}
	mock := llmtest.NewT(t)
	ag := newCompactableAgent(config.ContextPruneConfig{StaleAfter: 100, PinnedPaths: []string{"PLAN.md"}}, mock)
	ag.currentProvider.ContextWindow = 40000
	ag.currentProvider.CompactionBudget = 20000
	ag.Writer = w
	ag.AgentCtx = &tools.AgentContext{Logger: slog.New(slog.DiscardHandler)}

	calls := 0
	exchange := func(content string, meta tools.ResultMeta) {
		calls++
		call := llm.ToolCall{ID: fmt.Sprintf("c%d", calls)}
		call.Function.Name = "read"
		ag.appendMessageIdx(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}})
		ag.appendToolMessage(llm.Message{Role: "tool", ToolCallID: call.ID, Name: "read", Content: content}, meta)
	}
	bulk := func(n int) {
		for range n {
			exchange(strings.Repeat("data ", 800), tools.ResultMeta{})
		}
	}
	compactAndCompare := func(stage string) {
		t.Helper()
		mock.Push(llmtest.Script{Text: "## Goal\nsummary " + stage})
		if ok, err := ag.forceCompact(context.Background(), "test"); err != nil || !ok {
			t.Fatalf("%s: forceCompact = %v, %v", stage, ok, err)
		}
		st, err := session.Load(store, w.SessionID())
		if err != nil {
			t.Fatal(err)
		}
		live := ag.History[1:]
		if len(st.History) != len(live) {
			t.Fatalf("%s: resumed %d messages, live has %d", stage, len(st.History), len(live))
		}
		for i := range live {
			g, l := st.History[i], live[i]
			if g.Role != l.Role || g.Content != l.Content || g.Synthetic != l.Synthetic || g.ToolCallID != l.ToolCallID || len(g.ToolCalls) != len(l.ToolCalls) {
				t.Fatalf("%s: message %d differs:\nresumed %.120v\nlive    %.120v", stage, i, g, l)
			}
		}
	}

	ag.appendUserMessage("first request", nil)
	exchange("THE PLAN", tools.ResultMeta{PathsRead: []string{"/work/PLAN.md"}})
	bulk(30)
	compactAndCompare("cut inside a turn")
	bulk(30)
	compactAndCompare("same turn again")
	ag.appendUserMessage("second request", nil)
	exchange("small", tools.ResultMeta{})
	compactAndCompare("carried request leads the kept block")
	addTurns := func(n int) {
		for i := range n {
			ag.appendUserMessage(fmt.Sprintf("turn %d %s", i, strings.Repeat("x", 4000)), nil)
			ag.appendMessageIdx(llm.Message{Role: "assistant", Content: strings.Repeat("y", 4000)})
		}
	}
	addTurns(12)
	compactAndCompare("whole turns")
}
