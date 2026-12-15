package main

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Attributes are key=value pairs attached to a session by the user or by a
// skill (`cmem attr set topic=login`). They live only in the database: they
// cannot be rebuilt from transcripts, and re-imports never touch them.

var attrKey = regexp.MustCompile(`^[a-z0-9_.-]+$`)

// multiFlag is a flag that can be given more than once.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// parseAttr splits "key=value" or "key". hasValue is false for a bare key.
func parseAttr(s string) (key, value string, hasValue bool, err error) {
	key, value, hasValue = strings.Cut(s, "=")
	key = strings.TrimSpace(key)
	if !attrKey.MatchString(key) {
		return "", "", false, fmt.Errorf("invalid attribute key %q (use a-z, 0-9, _ . -)", key)
	}
	if hasValue && value == "" {
		return "", "", false, fmt.Errorf("empty value in %q", s)
	}
	return key, value, hasValue, nil
}

// attrConds turns --attr filters into SQL conditions on the session id
// column col. Several filters are ANDed; a bare key matches any value.
func attrConds(col string, filters []string) ([]string, []any, error) {
	var conds []string
	var args []any
	for _, f := range filters {
		k, v, hasValue, err := parseAttr(f)
		if err != nil {
			return nil, nil, err
		}
		if hasValue {
			conds = append(conds, "EXISTS (SELECT 1 FROM attrs a WHERE a.session_id = "+col+" AND a.key = ? AND a.value = ?)")
			args = append(args, k, v)
		} else {
			conds = append(conds, "EXISTS (SELECT 1 FROM attrs a WHERE a.session_id = "+col+" AND a.key = ?)")
			args = append(args, k)
		}
	}
	return conds, args, nil
}

// loadAttrs returns "key=value" lists by session id.
func loadAttrs(db *sql.DB, sessionIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(sessionIDs) == 0 {
		return out, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(sessionIDs)), ",")
	args := make([]any, len(sessionIDs))
	for i, s := range sessionIDs {
		args[i] = s
	}
	rows, err := db.Query(`SELECT session_id, key, value FROM attrs WHERE session_id IN (`+ph+`)
		ORDER BY session_id, key, created_at, value`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid, k, v string
		if err := rows.Scan(&sid, &k, &v); err != nil {
			return nil, err
		}
		out[sid] = append(out[sid], k+"="+v)
	}
	return out, rows.Err()
}

func printAttrs(w io.Writer, indent string, attrs []string) {
	if len(attrs) > 0 {
		fmt.Fprintf(w, "%sattrs: %s\n", indent, strings.Join(attrs, " "))
	}
}

// attrSession picks the session an attr command acts on: --session (an id
// prefix of an imported session), or else $CLAUDE_CODE_SESSION_ID, which may
// not be imported yet during the session's first turn.
func attrSession(db *sql.DB, flagValue string) (string, error) {
	if flagValue != "" {
		return resolveSession(db, flagValue)
	}
	if id := os.Getenv("CLAUDE_CODE_SESSION_ID"); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("no session: pass --session <id> (CLAUDE_CODE_SESSION_ID is not set)")
}

func runAttr(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cmem attr set|rm|list ...")
	}
	sub, args := args[0], args[1:]
	fs := newFlags("attr " + sub)
	var session, key string
	strFlag(fs, &session, "s", "session")
	if sub == "list" {
		strFlag(fs, &key, "k", "key")
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	return withDB(func(db *sql.DB) error {
		switch sub {
		case "set":
			return attrSet(db, os.Stdout, session, pos)
		case "rm":
			return attrRm(db, os.Stdout, session, pos)
		case "list":
			if key != "" {
				return attrListKey(db, os.Stdout, key)
			}
			return attrList(db, os.Stdout, session)
		}
		return fmt.Errorf("unknown attr command %q", sub)
	})
}

func attrSet(db *sql.DB, w io.Writer, session string, pairs []string) error {
	if len(pairs) == 0 {
		return fmt.Errorf("usage: cmem attr set [--session ID] key=value...")
	}
	sid, err := attrSession(db, session)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	added := 0
	for _, p := range pairs {
		k, v, hasValue, err := parseAttr(p)
		if err != nil {
			return err
		}
		if !hasValue {
			return fmt.Errorf("%q has no value (use key=value)", p)
		}
		r, err := tx.Exec(`INSERT OR IGNORE INTO attrs (session_id, key, value, source, created_at) VALUES (?, ?, ?, 'manual', ?)`, sid, k, v, now)
		if err != nil {
			return err
		}
		n, _ := r.RowsAffected()
		added += int(n)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Fprintf(w, "session %s: %d added, %d already set\n", sid, added, len(pairs)-added)
	return nil
}

func attrRm(db *sql.DB, w io.Writer, session string, items []string) error {
	if len(items) == 0 {
		return fmt.Errorf("usage: cmem attr rm [--session ID] key[=value]...")
	}
	sid, err := attrSession(db, session)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	removed := int64(0)
	for _, it := range items {
		k, v, hasValue, err := parseAttr(it)
		if err != nil {
			return err
		}
		var r sql.Result
		if hasValue {
			r, err = tx.Exec(`DELETE FROM attrs WHERE session_id = ? AND key = ? AND value = ?`, sid, k, v)
		} else {
			r, err = tx.Exec(`DELETE FROM attrs WHERE session_id = ? AND key = ?`, sid, k)
		}
		if err != nil {
			return err
		}
		n, _ := r.RowsAffected()
		removed += n
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Fprintf(w, "session %s: %d removed\n", sid, removed)
	return nil
}

func attrList(db *sql.DB, w io.Writer, session string) error {
	sid, err := attrSession(db, session)
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT key, value, source, created_at FROM attrs WHERE session_id = ? ORDER BY key, created_at, value`, sid)
	if err != nil {
		return err
	}
	defer rows.Close()
	fmt.Fprintf(w, "session %s\n", sid)
	n := 0
	for rows.Next() {
		var k, v, src, at string
		if err := rows.Scan(&k, &v, &src, &at); err != nil {
			return err
		}
		fmt.Fprintf(w, "  %s=%s  (%s, %s)\n", k, v, src, localTime(at))
		n++
	}
	if n == 0 {
		fmt.Fprintln(w, "  (no attributes)")
	}
	return rows.Err()
}

// attrListKey shows the values of a key with how many sessions carry each.
func attrListKey(db *sql.DB, w io.Writer, key string) error {
	if !attrKey.MatchString(key) {
		return fmt.Errorf("invalid attribute key %q", key)
	}
	rows, err := db.Query(`SELECT value, COUNT(*), MAX(created_at) FROM attrs WHERE key = ? GROUP BY value`, key)
	if err != nil {
		return err
	}
	defer rows.Close()
	type val struct {
		v    string
		n    int
		last string
	}
	var vals []val
	for rows.Next() {
		var x val
		if err := rows.Scan(&x.v, &x.n, &x.last); err != nil {
			return err
		}
		vals = append(vals, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i].last > vals[j].last })
	for _, x := range vals {
		fmt.Fprintf(w, "%s=%s  %d sessions (last set %s)\n", key, x.v, x.n, localTime(x.last))
	}
	if len(vals) == 0 {
		fmt.Fprintf(w, "no session has %s\n", key)
	}
	return nil
}
