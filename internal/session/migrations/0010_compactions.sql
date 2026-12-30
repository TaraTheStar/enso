-- Context compactions, stored alongside the full history rather than
-- replacing it: transcripts, search, forks and /rewind still see every
-- message, while a resume sends the model what it was last working from.
--
-- `prefix` is the JSON history that stands in for every top-level message
-- up to and including `through_seq` (pinned reads, the summary, and the
-- request of a turn that was cut). `at_seq` is the newest message when the
-- compaction ran: usage reported up to there measured the larger prompt.
CREATE TABLE IF NOT EXISTS compactions (
    session_id  TEXT    NOT NULL,
    through_seq INTEGER NOT NULL,
    at_seq      INTEGER NOT NULL,
    prefix      TEXT    NOT NULL,
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (session_id, through_seq),
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
