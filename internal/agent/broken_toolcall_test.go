// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/TaraTheStar/azoth/llm"
	"github.com/TaraTheStar/azoth/llm/llmtest"
	"github.com/TaraTheStar/enso/v2/internal/bus"
	"github.com/TaraTheStar/enso/v2/internal/config"
	"github.com/TaraTheStar/enso/v2/internal/permissions"
	"github.com/TaraTheStar/enso/v2/internal/provider"
	"github.com/TaraTheStar/enso/v2/internal/tools"
)

const cutOffArgs = `{"cmd": "python3 - <<'EOF'\n# let me check`

// cutOffClient always answers with a tool call truncated at the output cap.
type cutOffClient struct{ requests int }

func (c *cutOffClient) Chat(_ context.Context, req llm.ChatRequest) (<-chan llm.Event, error) {
	c.requests++
	for _, m := range req.Messages {
		for _, tc := range m.ToolCalls {
			if !json.Valid([]byte(tc.Function.Arguments)) {
				return nil, &llm.APIError{StatusCode: 500, Body: "Failed to parse tool call arguments as JSON"}
			}
		}
	}
	ch := make(chan llm.Event, 2)
	ch <- llm.Event{Type: llm.EventToolCallComplete, ToolCalls: []llm.ToolCall{makeToolCall("c", "bash", cutOffArgs)}}
	ch <- llm.Event{Type: llm.EventDone, FinishReason: llm.FinishLength}
	close(ch)
	return ch, nil
}

func TestTurn_CutOffToolCall(t *testing.T) {
	ag := newCompactableAgent(config.ContextPruneConfig{}, llmtest.NewT(t))
	client := &cutOffClient{}
	ag.currentProvider.Client = client
	ag.currentProvider.AutoRecover = true
	ag.currentProvider.MaxRecoverAttempts = 2
	ag.AgentCtx = &tools.AgentContext{Logger: slog.New(slog.DiscardHandler)}
	ag.History = append(ag.History, llm.Message{Role: "user", Content: "go"})

	turns := 0
	for cont := true; cont; {
		var err error
		if cont, err = ag.turn(context.Background(), tools.NewRegistry()); err != nil {
			t.Fatalf("turn %d: %v", turns, err)
		}
		if turns++; turns > 5 {
			t.Fatal("never stopped retrying")
		}
	}
	if turns != 3 {
		t.Errorf("%d turns, want the first plus 2 recoveries", turns)
	}
	if last := ag.History[len(ag.History)-1]; last.Role != "tool" || !strings.Contains(last.Content, "cut off") {
		t.Errorf("model not told the call was cut off: %+v", last)
	}
}

func TestNew_RepairsStoredBrokenToolCall(t *testing.T) {
	stored := []llm.Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{makeToolCall("a", "bash", `{"cmd":"ls"}`), makeToolCall("b", "bash", cutOffArgs)}},
	}
	a, err := New(Config{
		Providers:       map[string]*provider.Provider{"test": fakeProvider(llmtest.NewT(t))},
		DefaultProvider: "test",
		Bus:             bus.New(),
		Registry:        tools.NewRegistry(),
		Perms:           permissions.NewChecker(nil, nil, nil, "allow"),
		Cwd:             t.TempDir(),
		History:         stored,
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := a.History[2].ToolCalls
	if calls[0].Function.Arguments != `{"cmd":"ls"}` || calls[1].Function.Arguments != "{}" {
		t.Errorf("calls = %+v", calls)
	}
	if stored[1].ToolCalls[1].Function.Arguments != cutOffArgs {
		t.Error("caller's history was modified")
	}
}
