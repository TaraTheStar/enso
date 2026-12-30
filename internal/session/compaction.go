// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/TaraTheStar/azoth/llm"
)

// historyMessage carries the flags llm.Message keeps out of its own JSON,
// which is the provider wire shape. Without Synthetic a decoded summary
// looks like something the model said.
type historyMessage struct {
	Msg       llm.Message `json:"msg"`
	Synthetic bool        `json:"synthetic,omitempty"`
	Ignored   bool        `json:"ignored,omitempty"`
}

// MarshalHistory serializes a history so UnmarshalHistory restores its flags.
func MarshalHistory(history []llm.Message) ([]byte, error) {
	out := make([]historyMessage, len(history))
	for i, m := range history {
		out[i] = historyMessage{Msg: m, Synthetic: m.Synthetic, Ignored: m.Ignored}
	}
	return json.Marshal(out)
}

func UnmarshalHistory(raw []byte) ([]llm.Message, error) {
	var in []historyMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	out := make([]llm.Message, len(in))
	for i, h := range in {
		out[i] = h.Msg
		out[i].Synthetic = h.Synthetic
		out[i].Ignored = h.Ignored
	}
	return out, nil
}

// AppendCompaction records that prefix now stands in for every top-level
// message except the newest `kept`. The caller counts from the end because
// an isolated worker doesn't know the database's seqs.
func (w *Writer) AppendCompaction(prefix []llm.Message, kept int) error {
	stored := make([]llm.Message, len(prefix))
	copy(stored, prefix)
	for i := range stored {
		stored[i].Parts = nil // attachments aren't persisted for any message
	}
	raw, err := MarshalHistory(stored)
	if err != nil {
		return fmt.Errorf("append compaction: %w", err)
	}
	tx, err := w.db.Begin()
	if err != nil {
		return fmt.Errorf("append compaction: begin tx: %w", err)
	}
	defer tx.Rollback()

	var through, at int
	if err := tx.QueryRow(
		`SELECT seq, (SELECT MAX(seq) FROM messages WHERE session_id = ?1 AND agent_id = '')
		 FROM messages WHERE session_id = ?1 AND agent_id = ''
		 ORDER BY seq DESC LIMIT 1 OFFSET ?2`, w.sessionID, kept,
	).Scan(&through, &at); err != nil {
		return fmt.Errorf("append compaction: locate boundary: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO compactions(session_id, through_seq, at_seq, prefix, created_at) VALUES(?,?,?,?,?)
		 ON CONFLICT(session_id, through_seq) DO UPDATE SET
		    at_seq=excluded.at_seq, prefix=excluded.prefix, created_at=excluded.created_at`,
		w.sessionID, through, at, string(raw), time.Now().Unix(),
	); err != nil {
		return fmt.Errorf("append compaction: insert: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("append compaction: commit: %w", err)
	}
	return nil
}

type compaction struct {
	throughSeq, atSeq int
	prefix            []llm.Message
}

// latestCompaction returns the one covering the most history, or nil.
func latestCompaction(s *Store, sessionID string) (*compaction, error) {
	var c compaction
	var raw string
	err := s.DB.QueryRow(
		`SELECT through_seq, at_seq, prefix FROM compactions
		 WHERE session_id = ? ORDER BY through_seq DESC LIMIT 1`, sessionID,
	).Scan(&c.throughSeq, &c.atSeq, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load compaction: %w", err)
	}
	if c.prefix, err = UnmarshalHistory([]byte(raw)); err != nil {
		return nil, fmt.Errorf("decode compaction: %w", err)
	}
	return &c, nil
}
