// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/TaraTheStar/azoth/llm"
	"github.com/TaraTheStar/azoth/llm/llmtest"
	"github.com/TaraTheStar/enso/v2/internal/config"
	"github.com/TaraTheStar/enso/v2/internal/tools"
)

func appendExchanges(ag *Agent, from, n int) {
	for i := from; i < from+n; i++ {
		id := fmt.Sprintf("c%d", i)
		call := llm.ToolCall{ID: id}
		call.Function.Name = "bash"
		ag.History = append(ag.History,
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}},
			llm.Message{Role: "tool", ToolCallID: id, Name: "bash", Content: strings.Repeat("data ", 800)},
		)
	}
}

func TestCompact_SingleLongTurn(t *testing.T) {
	mock := llmtest.NewT(t)
	mock.Push(llmtest.Script{Text: "## Goal\nsummary one"})
	ag := newCompactableAgent(config.ContextPruneConfig{StaleAfter: 100}, mock)
	ag.currentProvider.ContextWindow = 40000
	ag.currentProvider.CompactionBudget = 20000
	ag.History = append(ag.History, llm.Message{Role: "user", Content: "the request"})
	appendExchanges(ag, 0, 30)

	if ag.CompactPreview().NothingToDo {
		t.Fatal("preview found nothing to compact in an over-budget turn")
	}
	check := func() {
		t.Helper()
		if got := llm.Estimate(ag.History); got >= 10000 {
			t.Errorf("history still %d tokens", got)
		}
		users, calls := 0, map[string]bool{}
		for _, m := range ag.History {
			if m.Role == "user" {
				users++
				if m.Content != "the request" {
					t.Errorf("user message = %q", m.Content)
				}
			}
			for _, tc := range m.ToolCalls {
				calls[tc.ID] = true
			}
			if m.Role == "tool" && !calls[m.ToolCallID] {
				t.Errorf("tool reply %s lost its call", m.ToolCallID)
			}
		}
		if users != 1 {
			t.Errorf("%d user messages, want 1", users)
		}
	}
	if ok, err := ag.MaybeCompact(context.Background()); err != nil || !ok {
		t.Fatalf("MaybeCompact = %v, %v", ok, err)
	}
	check()

	if ok, err := ag.forceCompact(context.Background(), "test"); err != nil || ok {
		t.Fatalf("compacting again with nothing new = %v, %v; want a no-op", ok, err)
	}

	mock.Push(llmtest.Script{Text: "## Goal\nsummary two"})
	appendExchanges(ag, 30, 30)
	if ok, err := ag.MaybeCompact(context.Background()); err != nil || !ok {
		t.Fatalf("second MaybeCompact = %v, %v", ok, err)
	}
	check()
}

type scriptedClient struct{ replies []llm.Event }

func (c *scriptedClient) Chat(context.Context, llm.ChatRequest) (<-chan llm.Event, error) {
	ch := make(chan llm.Event, 2)
	ch <- c.replies[0]
	if c.replies[0].Type != llm.EventError {
		ch <- llm.Event{Type: llm.EventDone}
	}
	c.replies = c.replies[1:]
	close(ch)
	return ch, nil
}

func TestTurn_RecoversFromStreamedOverflow(t *testing.T) {
	ag := newCompactableAgent(config.ContextPruneConfig{StaleAfter: 100}, llmtest.NewT(t))
	client := &scriptedClient{replies: []llm.Event{
		{Type: llm.EventError, Error: &llm.APIError{StatusCode: 400,
			Body: "request (30000 tokens) exceeds the available context size (20000 tokens)"}},
		{Type: llm.EventTextDelta, Text: "## Goal\nsummary"},
		{Type: llm.EventTextDelta, Text: "recovered"},
	}}
	ag.AgentCtx = &tools.AgentContext{Logger: slog.New(slog.DiscardHandler)}
	ag.currentProvider.Client = client
	ag.currentProvider.ContextWindow = 0
	ag.History = append(ag.History, llm.Message{Role: "user", Content: "the request"})
	appendExchanges(ag, 0, 30)

	if _, err := ag.turn(context.Background(), tools.NewRegistry()); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if last := ag.History[len(ag.History)-1]; last.Content != "recovered" {
		t.Errorf("last message = %q", last.Content)
	}
	if len(client.replies) != 0 {
		t.Errorf("%d replies unused", len(client.replies))
	}
}
