package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// headLen is how much of a transcript's start is hashed to notice that the
// file was replaced rather than appended to.
const headLen = 4096

type importResult struct {
	SessionID string
	Status    string // new, appended, reset, unchanged, skipped
	Added     int
	BadLines  int
}

func projectsDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, "projects")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "projects")
}

// allTranscripts lists <projects>/<project>/<session>.jsonl; subagent
// transcripts live deeper and are not listed.
func allTranscripts() ([]string, error) {
	return filepath.Glob(filepath.Join(projectsDir(), "*", "*.jsonl"))
}

func hashHead(f *os.File, n int64) (string, error) {
	if n > headLen {
		n = headLen
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]), nil
}

// importFile imports what was appended to a transcript since the last import.
// A file that shrank or whose start changed is imported again from scratch.
// The whole import runs in one transaction that holds the write lock, so the
// stored offset it starts from is the one the previous import left.
func importFile(db *sql.DB, path string) (res importResult, err error) {
	sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	project := filepath.Base(filepath.Dir(path))
	res.SessionID = sessionID

	f, err := os.Open(path)
	if err != nil {
		res.Status = "skipped"
		return res, nil
	}
	defer f.Close()

	tx, err := db.Begin()
	if err != nil {
		return res, err
	}
	defer func() {
		if err != nil {
			tx.Rollback()
		}
	}()

	fi, err := f.Stat()
	if err != nil {
		return res, err
	}
	size := fi.Size()

	var (
		exists         bool
		offset, nextLn int64
		storedHash     sql.NullString
		msgCount       int
	)
	row := tx.QueryRow(`SELECT file_offset, next_line, head_hash, message_count FROM sessions WHERE session_id = ?`, sessionID)
	switch e := row.Scan(&offset, &nextLn, &storedHash, &msgCount); {
	case e == nil:
		exists = true
	case errors.Is(e, sql.ErrNoRows):
	default:
		return res, e
	}

	reset := false
	if exists {
		h, e := hashHead(f, offset)
		if e != nil {
			return res, e
		}
		if size < offset || (storedHash.Valid && storedHash.String != h) {
			reset = true
			for _, q := range []string{
				`DELETE FROM messages WHERE session_id = ?`,
				`DELETE FROM images WHERE session_id = ?`,
				`DELETE FROM nodes WHERE session_id = ?`,
			} {
				if _, err = tx.Exec(q, sessionID); err != nil {
					return res, err
				}
			}
			if _, err = tx.Exec(`UPDATE sessions SET custom_title = NULL, ai_title = NULL, first_prompt = NULL,
				started_at = NULL, ended_at = NULL, cwd = NULL, claude_version = NULL WHERE session_id = ?`, sessionID); err != nil {
				return res, err
			}
			offset, nextLn, msgCount = 0, 0, 0
		} else if size == offset {
			res.Status = "unchanged"
			return res, tx.Commit()
		}
	}

	buf := make([]byte, size-offset)
	if _, err = f.ReadAt(buf, offset); err != nil && !errors.Is(err, io.EOF) {
		return res, err
	}
	err = nil
	// Only whole lines: a line still being written is read next time.
	last := bytes.LastIndexByte(buf, '\n')
	if last < 0 {
		res.Status = "unchanged"
		return res, tx.Commit()
	}
	buf = buf[:last+1]
	newOffset := offset + int64(last+1)

	if !exists {
		if _, err = tx.Exec(`INSERT INTO sessions (session_id, project, file_path) VALUES (?, ?, ?)`, sessionID, project, path); err != nil {
			return res, err
		}
	}

	insNode, err := tx.Prepare(`INSERT OR IGNORE INTO nodes (session_id, uuid, parent_uuid, line_no, is_prompt) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return res, err
	}
	defer insNode.Close()
	insMsg, err := tx.Prepare(`INSERT OR IGNORE INTO messages (session_id, uuid, parent_uuid, line_no, block_index, role, block_type,
		content, tool_name, tool_use_id, is_error, timestamp) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return res, err
	}
	defer insMsg.Close()
	insImg, err := tx.Prepare(`INSERT OR IGNORE INTO images (session_id, message_uuid, image_index, media_type, data) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return res, err
	}
	defer insImg.Close()

	var (
		cwd, version, startedAt, endedAt, firstPrompt, customTitle, aiTitle string
		newPrompt                                                           bool
	)
	lineNo := nextLn
	for _, ln := range bytes.Split(buf[:len(buf)-1], []byte{'\n'}) {
		lineNo++
		if len(bytes.TrimSpace(ln)) == 0 {
			continue
		}
		p, ok := parseLine(ln)
		if !ok {
			res.BadLines++
			continue
		}
		if p.CustomTitle != "" {
			customTitle = p.CustomTitle
		}
		if p.AITitle != "" {
			aiTitle = p.AITitle
		}
		if p.Node != nil {
			r, e := insNode.Exec(sessionID, p.Node.UUID, nullable(p.Node.Parent), lineNo, p.Node.IsPrompt)
			if e != nil {
				return res, e
			}
			if n, _ := r.RowsAffected(); n > 0 && p.Node.IsPrompt {
				newPrompt = true
			}
		}
		if p.Timestamp != "" {
			if startedAt == "" {
				startedAt = p.Timestamp
			}
			endedAt = p.Timestamp
		}
		if cwd == "" {
			cwd = p.Cwd
		}
		if version == "" {
			version = p.Version
		}
		if firstPrompt == "" && p.FirstText != "" {
			firstPrompt = p.FirstText
		}
		for _, m := range p.Messages {
			r, e := insMsg.Exec(sessionID, m.UUID, nullable(m.Parent), lineNo, m.BlockIndex, m.Role, m.BlockType,
				m.Content, nullable(m.ToolName), nullable(m.ToolUseID), m.IsError, nullable(m.Timestamp))
			if e != nil {
				return res, e
			}
			if n, _ := r.RowsAffected(); n > 0 {
				res.Added++
			}
		}
		for _, im := range p.Images {
			if _, e := insImg.Exec(sessionID, im.MessageUUID, im.Index, im.MediaType, im.Data); e != nil {
				return res, e
			}
		}
	}

	h, err := hashHead(f, newOffset)
	if err != nil {
		return res, err
	}
	if _, err = tx.Exec(`UPDATE sessions SET
		cwd = COALESCE(cwd, ?), claude_version = COALESCE(claude_version, ?),
		started_at = COALESCE(started_at, ?), ended_at = COALESCE(?, ended_at),
		first_prompt = COALESCE(first_prompt, ?),
		custom_title = COALESCE(?, custom_title), ai_title = COALESCE(?, ai_title),
		file_path = ?, file_offset = ?, next_line = ?, head_hash = ?, message_count = ?, imported_at = ?
		WHERE session_id = ?`,
		nullable(cwd), nullable(version), nullable(startedAt), nullable(endedAt),
		nullable(truncateRunes(firstPrompt, 500)), nullable(customTitle), nullable(aiTitle),
		path, newOffset, lineNo, h, msgCount+res.Added, time.Now().UTC().Format(time.RFC3339), sessionID); err != nil {
		return res, err
	}
	if newPrompt || reset {
		if err = markAbandoned(tx, sessionID); err != nil {
			return res, err
		}
	}
	switch {
	case reset:
		res.Status = "reset"
	case exists:
		res.Status = "appended"
	default:
		res.Status = "new"
	}
	return res, tx.Commit()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

type treeNode struct {
	uuid, parent string
	line         int64
	prompt       bool
}

// markAbandoned labels the messages a rewind left behind. A rewind re-sends
// a prompt from the same parent as the one it replaces, so when one parent
// has several prompt children, every one but the last starts an abandoned
// branch. Each node gets the uuid of the nearest abandoned prompt above it,
// or none when it is on the live conversation.
func markAbandoned(tx *sql.Tx, sessionID string) error {
	rows, err := tx.Query(`SELECT uuid, COALESCE(parent_uuid, ''), line_no, is_prompt FROM nodes WHERE session_id = ?`, sessionID)
	if err != nil {
		return err
	}
	nodes := map[string]*treeNode{}
	promptKids := map[string][]*treeNode{}
	for rows.Next() {
		n := &treeNode{}
		if err := rows.Scan(&n.uuid, &n.parent, &n.line, &n.prompt); err != nil {
			rows.Close()
			return err
		}
		nodes[n.uuid] = n
		if n.prompt {
			promptKids[n.parent] = append(promptKids[n.parent], n)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	abandonedPrompt := map[string]bool{}
	for _, kids := range promptKids {
		if len(kids) < 2 {
			continue
		}
		sort.Slice(kids, func(i, j int) bool { return kids[i].line < kids[j].line })
		for _, k := range kids[:len(kids)-1] {
			abandonedPrompt[k.uuid] = true
		}
	}

	label := make(map[string]string, len(nodes))
	var resolve func(u string, depth int) string
	resolve = func(u string, depth int) string {
		if l, ok := label[u]; ok {
			return l
		}
		n := nodes[u]
		l := ""
		switch {
		case n == nil:
		case abandonedPrompt[u]:
			l = u
		case n.parent != "" && depth < 100_000:
			l = resolve(n.parent, depth+1)
		}
		label[u] = l
		return l
	}

	cur, err := tx.Query(`SELECT DISTINCT uuid, COALESCE(abandoned_root, '') FROM messages WHERE session_id = ?`, sessionID)
	if err != nil {
		return err
	}
	type change struct{ uuid, root string }
	var changes []change
	for cur.Next() {
		var u, root string
		if err := cur.Scan(&u, &root); err != nil {
			cur.Close()
			return err
		}
		if want := resolve(u, 0); want != root {
			changes = append(changes, change{u, want})
		}
	}
	cur.Close()
	if err := cur.Err(); err != nil {
		return err
	}
	if len(changes) == 0 {
		return nil
	}
	upd, err := tx.Prepare(`UPDATE messages SET abandoned_root = ? WHERE session_id = ? AND uuid = ?`)
	if err != nil {
		return err
	}
	defer upd.Close()
	for _, c := range changes {
		if _, err := upd.Exec(nullable(c.root), sessionID, c.uuid); err != nil {
			return fmt.Errorf("mark abandoned: %w", err)
		}
	}
	return nil
}
