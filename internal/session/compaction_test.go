// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"path/filepath"
	"testing"

	"github.com/TaraTheStar/azoth/llm"
)

func contents(h []llm.Message) []string {
	out := make([]string, len(h))
	for i, m := range h {
		out[i] = m.Content
	}
	return out
}

func wantContents(t *testing.T, what string, got []llm.Message, want ...string) {
	t.Helper()
	g := contents(got)
	if len(g) != len(want) {
		t.Fatalf("%s = %q, want %q", what, g, want)
	}
	for i := range g {
		if g[i] != want[i] {
			t.Fatalf("%s = %q, want %q", what, g, want)
		}
	}
}

// seedCompacted writes u1 a1 (sub) u2 a2, compacts to keep u2 a2, then
// appends u3 a3. Seqs are 1 2 3 4 5 6 7; the sub-agent row is seq 3.
func seedCompacted(t *testing.T) (*Store, *Writer) {
	t.Helper()
	s, err := OpenAt(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	w, err := NewSession(s, "m", "p", "/work")
	if err != nil {
		t.Fatal(err)
	}
	add := func(role, content, agent string, tokens int) {
		t.Helper()
		seq, err := w.AppendMessage(llm.Message{Role: role, Content: content}, agent)
		if err != nil {
			t.Fatal(err)
		}
		if tokens > 0 {
			if err := w.AppendMessageUsage(seq, llm.MessageUsage{InputTokens: tokens}, agent); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("user", "u1", "", 0)
	add("assistant", "a1", "", 100)
	add("assistant", "sub", "agent1", 5)
	add("user", "u2", "", 0)
	add("assistant", "a2", "", 200)
	if err := w.AppendCompaction([]llm.Message{{Role: "assistant", Content: "summary", Synthetic: true}}, 2); err != nil {
		t.Fatal(err)
	}
	add("user", "u3", "", 0)
	add("assistant", "a3", "", 50)
	return s, w
}

func load(t *testing.T, s *Store, id string) *State {
	t.Helper()
	st, err := Load(s, id)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestLoad_ResumesFromCompaction(t *testing.T) {
	s, w := seedCompacted(t)
	st := load(t, s, w.SessionID())
	wantContents(t, "history", st.History, "summary", "u2", "a2", "u3", "a3")
	wantContents(t, "transcript", st.Transcript, "u1", "a1", "u2", "a2", "u3", "a3")
	if !st.History[0].Synthetic {
		t.Error("summary lost its Synthetic flag")
	}
	// a2's usage measured the prompt before it was compacted.
	if len(st.MessageUsage) != 1 || st.MessageUsage[4].InputTokens != 50 || st.LastUsage.InputTokens != 50 {
		t.Errorf("usage = %+v, last = %+v", st.MessageUsage, st.LastUsage)
	}
}

func TestLoad_UnreadableCompactionFallsBack(t *testing.T) {
	s, w := seedCompacted(t)
	if _, err := s.DB.Exec(`UPDATE compactions SET prefix = 'junk'`); err != nil {
		t.Fatal(err)
	}
	wantContents(t, "history", load(t, s, w.SessionID()).History, "u1", "a1", "u2", "a2", "u3", "a3")
}

func TestTruncateAfter_Compactions(t *testing.T) {
	s, w := seedCompacted(t)
	if err := TruncateAfter(s, w.SessionID(), 4); err != nil {
		t.Fatal(err)
	}
	wantContents(t, "rewound past the boundary", load(t, s, w.SessionID()).History, "summary", "u2")

	w, err := AttachWriter(s, w.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	seq, err := w.AppendMessage(llm.Message{Role: "assistant", Content: "again"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendMessageUsage(seq, llm.MessageUsage{InputTokens: 7}, ""); err != nil {
		t.Fatal(err)
	}
	if st := load(t, s, w.SessionID()); st.LastUsage == nil || st.LastUsage.InputTokens != 7 {
		t.Errorf("usage after a rewind ignored: %+v", st.LastUsage)
	}

	if err := TruncateAfter(s, w.SessionID(), 1); err != nil {
		t.Fatal(err)
	}
	wantContents(t, "rewound inside the summary", load(t, s, w.SessionID()).History, "u1")
}

func TestFork_CopiesCompaction(t *testing.T) {
	s, w := seedCompacted(t)
	for _, tc := range []struct {
		maxSeq int
		want   []string
	}{
		{-1, []string{"summary", "u2", "a2", "u3", "a3"}},
		{4, []string{"summary", "u2"}},
		{1, []string{"u1"}},
	} {
		id, err := ForkAt(s, w.SessionID(), tc.maxSeq)
		if err != nil {
			t.Fatal(err)
		}
		wantContents(t, "fork", load(t, s, id).History, tc.want...)
	}
}
