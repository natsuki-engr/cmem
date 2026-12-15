package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// schema is applied on every open; every statement is idempotent.
//
// nodes holds every transcript line that carries a uuid (user, assistant,
// system, attachment, ...), so the conversation tree can be walked through
// lines that are not stored as messages. messages holds the content blocks
// of user/assistant lines. abandoned_root marks a message left behind by a
// rewind: the uuid of the abandoned prompt its branch starts at.
const schema = `
CREATE TABLE IF NOT EXISTS sessions (
    session_id     TEXT PRIMARY KEY,
    project        TEXT NOT NULL,
    cwd            TEXT,
    custom_title   TEXT,
    ai_title       TEXT,
    first_prompt   TEXT,
    started_at     TEXT,
    ended_at       TEXT,
    claude_version TEXT,
    file_path      TEXT NOT NULL,
    file_offset    INTEGER NOT NULL DEFAULT 0,
    head_hash      TEXT,
    next_line      INTEGER NOT NULL DEFAULT 0,
    message_count  INTEGER NOT NULL DEFAULT 0,
    imported_at    TEXT
);
CREATE INDEX IF NOT EXISTS idx_sessions_ended ON sessions(ended_at);

CREATE TABLE IF NOT EXISTS nodes (
    session_id  TEXT NOT NULL,
    uuid        TEXT NOT NULL,
    parent_uuid TEXT,
    line_no     INTEGER NOT NULL,
    is_prompt   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (session_id, uuid)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS messages (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id     TEXT NOT NULL,
    uuid           TEXT NOT NULL,
    parent_uuid    TEXT,
    line_no        INTEGER NOT NULL,
    block_index    INTEGER NOT NULL,
    role           TEXT NOT NULL,
    block_type     TEXT NOT NULL,
    content        TEXT NOT NULL,
    tool_name      TEXT,
    tool_use_id    TEXT,
    is_error       INTEGER NOT NULL DEFAULT 0,
    timestamp      TEXT,
    abandoned_root TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_ident ON messages(session_id, uuid, block_index);
CREATE INDEX IF NOT EXISTS idx_messages_order ON messages(session_id, line_no, block_index);
CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(timestamp);

CREATE TABLE IF NOT EXISTS images (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id   TEXT NOT NULL,
    message_uuid TEXT NOT NULL,
    image_index  INTEGER NOT NULL,
    media_type   TEXT NOT NULL,
    data         BLOB NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_images_ident ON images(session_id, message_uuid, image_index);

-- Attributes a user or a skill attached to a session (cmem attr). They exist
-- only here, so imports never delete them, and a session can get them before
-- its transcript is imported.
CREATE TABLE IF NOT EXISTS attrs (
    session_id TEXT NOT NULL,
    key        TEXT NOT NULL,
    value      TEXT NOT NULL,
    source     TEXT NOT NULL DEFAULT 'manual',
    created_at TEXT NOT NULL,
    PRIMARY KEY (session_id, key, value)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_attrs_kv ON attrs(key, value);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    content,
    content='messages',
    content_rowid='id',
    tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages
WHEN new.block_type IN ('text', 'thinking', 'tool_use', 'compact_summary') BEGIN
    INSERT INTO messages_fts(rowid, content) VALUES (new.id, new.content);
END;

CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages
WHEN old.block_type IN ('text', 'thinking', 'tool_use', 'compact_summary') BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content) VALUES ('delete', old.id, old.content);
END;
`

// ftsTypes are the block types indexed by messages_fts.
var ftsTypes = map[string]bool{"text": true, "thinking": true, "tool_use": true, "compact_summary": true}

func dataDir() string {
	if p := os.Getenv("CMEM_HOME"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "cmem")
}

func dbPath() string {
	if p := os.Getenv("CMEM_DB"); p != "" {
		return p
	}
	return filepath.Join(dataDir(), "cmem.db")
}

func openDB() (*sql.DB, error) {
	p := dbPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	// _txlock=immediate: every transaction takes the write lock up front, so
	// concurrent imports of one session (Stop and SessionEnd hooks) serialize
	// and each re-reads the stored offset under the lock.
	dsn := "file:" + p + "?_pragma=busy_timeout(60000)&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(67108864)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Switching to WAL and creating the schema can fail with SQLITE_BUSY at
	// once, without waiting for busy_timeout, while another process does the
	// same on a new database: retry.
	for i := 0; ; i++ {
		_, err = db.Exec(schema)
		if err == nil {
			break
		}
		if i >= 100 || !strings.Contains(err.Error(), "SQLITE_BUSY") {
			db.Close()
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = os.Chmod(p, 0o600)
	return db, nil
}
