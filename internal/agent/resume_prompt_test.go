// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TaraTheStar/azoth/llm"
	"github.com/TaraTheStar/azoth/llm/llmtest"
	"github.com/TaraTheStar/enso/v2/internal/bus"
	"github.com/TaraTheStar/enso/v2/internal/permissions"
	"github.com/TaraTheStar/enso/v2/internal/provider"
	"github.com/TaraTheStar/enso/v2/internal/tools"
)

func TestNew_SystemPromptOnSuppliedHistory(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "ENSO.md"), []byte("project rule marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	build := func(history []llm.Message, usage map[int]llm.MessageUsage) *Agent {
		t.Helper()
		a, err := New(Config{
			Providers:       map[string]*provider.Provider{"test": fakeProvider(llmtest.NewT(t))},
			DefaultProvider: "test",
			Bus:             bus.New(),
			Registry:        tools.NewRegistry(),
			Perms:           permissions.NewChecker(nil, nil, nil, "allow"),
			Cwd:             cwd,
			History:         history,
			MessageUsage:    usage,
		})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	resumed := []llm.Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}}
	a := build(resumed, map[int]llm.MessageUsage{1: {InputTokens: 42}})
	if len(a.History) != 3 || a.History[0].Role != "system" || !strings.Contains(a.History[0].Content, "project rule marker") {
		t.Fatalf("resumed history has no system prompt: %+v", a.History)
	}
	if a.History[1].Content != "hi" || a.History[2].Content != "hello" {
		t.Errorf("resumed messages changed: %+v", a.History[1:])
	}
	if a.messageUsage[2].InputTokens != 42 || len(a.messageUsage) != 1 {
		t.Errorf("usage not on the assistant message: %+v", a.messageUsage)
	}

	custom := []llm.Message{{Role: "system", Content: "custom"}}
	if a := build(custom, nil); len(a.History) != 1 || a.History[0].Content != "custom" {
		t.Errorf("supplied system prompt not kept verbatim: %+v", a.History)
	}
}
