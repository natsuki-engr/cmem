package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// ---- shared formatting ----

func localTime(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return t.Local().Format("2006-01-02 15:04")
}

// utcBound turns a local date or datetime into the transcripts' UTC format.
func utcBound(s string, endOfDay bool) (string, error) {
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02"} {
		t, err := time.ParseInLocation(layout, s, time.Local)
		if err != nil {
			continue
		}
		if layout == "2006-01-02" && endOfDay {
			t = t.AddDate(0, 0, 1)
		}
		return t.UTC().Format("2006-01-02T15:04:05.000Z"), nil
	}
	return "", fmt.Errorf("invalid date %q (use YYYY-MM-DD or 'YYYY-MM-DD HH:MM')", s)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func clip(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + fmt.Sprintf(" …(+%d chars)", len(r)-n)
}

// snippet returns about width runes of s around the first term found.
func snippet(s string, terms []string, width int) string {
	s = oneLine(s)
	r := []rune(s)
	lower := []rune(strings.ToLower(s))
	pos := -1
	for _, t := range terms {
		if i := indexRunes(lower, []rune(strings.ToLower(t))); i >= 0 {
			pos = i
			break
		}
	}
	if pos < 0 || len(r) <= width {
		return clip(s, width)
	}
	start := pos - width/3
	if start < 0 {
		start = 0
	}
	end := start + width
	if end > len(r) {
		end = len(r)
		start = max(0, end-width)
	}
	out := string(r[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

func indexRunes(hay, needle []rune) int {
	if len(needle) == 0 {
		return -1
	}
outer:
	for i := 0; i+len(needle) <= len(hay); i++ {
		for j := range needle {
			if hay[i+j] != needle[j] {
				continue outer
			}
		}
		return i
	}
	return -1
}

// toolSummary renders a tool_use input as one short line.
func toolSummary(name, input string, width int) string {
	var m map[string]any
	if json.Unmarshal([]byte(input), &m) == nil {
		for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query", "prompt", "skill", "description"} {
			if v, ok := m[k].(string); ok && v != "" {
				return name + ": " + clip(oneLine(v), width)
			}
		}
	}
	return name + ": " + clip(oneLine(input), width)
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func sessionLabel(project, cwd, customTitle, aiTitle sql.NullString) string {
	where := project.String
	if cwd.Valid && cwd.String != "" {
		where = filepath.Base(cwd.String)
	}
	title := customTitle.String
	if title == "" {
		title = aiTitle.String
	}
	if title != "" {
		where += " \"" + title + "\""
	}
	return where
}

// resolveSession expands a session id prefix.
func resolveSession(db *sql.DB, prefix string) (string, error) {
	rows, err := db.Query(`SELECT session_id FROM sessions WHERE session_id LIKE ? || '%' LIMIT 2`, prefix)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("no session matches %q", prefix)
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("session prefix %q is ambiguous", prefix)
}

// ---- search ----

type searchOpts struct {
	Query, Project, Since, Until, Session, Role string
	Types                                       []string
	Attrs                                       []string
	Limit, Width                                int
	LiveOnly                                    bool
}

func search(db *sql.DB, w io.Writer, o searchOpts) error {
	terms := strings.Fields(o.Query)
	if len(terms) == 0 {
		return fmt.Errorf("empty query")
	}
	useFTS := true
	for _, t := range terms {
		if utf8.RuneCountInString(t) < 3 {
			useFTS = false // trigram cannot match terms shorter than 3 chars
		}
	}
	for _, t := range o.Types {
		if !ftsTypes[t] {
			useFTS = false // tool_result and meta are not indexed
		}
	}

	var (
		from  string
		conds []string
		args  []any
	)
	if useFTS {
		quoted := make([]string, len(terms))
		for i, t := range terms {
			quoted[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
		}
		from = `messages_fts f JOIN messages m ON m.id = f.rowid`
		conds = append(conds, `messages_fts MATCH ?`)
		args = append(args, strings.Join(quoted, " "))
	} else {
		from = `messages m`
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		for _, t := range terms {
			conds = append(conds, `m.content LIKE ? ESCAPE '\'`)
			args = append(args, "%"+esc.Replace(t)+"%")
		}
	}
	ph := make([]string, len(o.Types))
	for i, t := range o.Types {
		ph[i] = "?"
		args = append(args, t)
	}
	conds = append(conds, "m.block_type IN ("+strings.Join(ph, ",")+")")
	if o.Role != "" {
		conds = append(conds, "m.role = ?")
		args = append(args, o.Role)
	}
	if o.Project != "" {
		conds = append(conds, "(s.cwd LIKE ? OR s.project LIKE ?)")
		args = append(args, "%"+o.Project+"%", "%"+o.Project+"%")
	}
	if o.Session != "" {
		conds = append(conds, "m.session_id LIKE ? || '%'")
		args = append(args, o.Session)
	}
	ac, aa, err := attrConds("m.session_id", o.Attrs)
	if err != nil {
		return err
	}
	conds, args = append(conds, ac...), append(args, aa...)
	if o.Since != "" {
		b, err := utcBound(o.Since, false)
		if err != nil {
			return err
		}
		conds = append(conds, "m.timestamp >= ?")
		args = append(args, b)
	}
	if o.Until != "" {
		b, err := utcBound(o.Until, true)
		if err != nil {
			return err
		}
		conds = append(conds, "m.timestamp < ?")
		args = append(args, b)
	}
	if o.LiveOnly {
		conds = append(conds, "m.abandoned_root IS NULL")
	}
	where := strings.Join(conds, " AND ")

	var total int
	if err := db.QueryRow(`SELECT COUNT(*) FROM `+from+` JOIN sessions s ON s.session_id = m.session_id WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	rows, err := db.Query(`SELECT m.id, m.session_id, m.timestamp, m.role, m.block_type, m.content, COALESCE(m.tool_name, ''),
		m.abandoned_root IS NOT NULL, s.project, s.cwd, s.custom_title, s.ai_title
		FROM `+from+` JOIN sessions s ON s.session_id = m.session_id WHERE `+where+`
		ORDER BY m.timestamp DESC, m.id DESC LIMIT ?`, append(args, o.Limit)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var (
			id                              int64
			sid, role, btype, content, tool string
			ts                              sql.NullString
			abandoned                       bool
			project, cwd, ctitle, atitle    sql.NullString
		)
		if err := rows.Scan(&id, &sid, &ts, &role, &btype, &content, &tool, &abandoned, &project, &cwd, &ctitle, &atitle); err != nil {
			return err
		}
		mark := ""
		if abandoned {
			mark = " [abandoned-by-rewind]"
		}
		kind := role + "/" + btype
		if btype == "tool_use" {
			kind += ":" + tool
		}
		fmt.Fprintf(w, "[%d] %s %s %s%s | %s\n", id, localTime(ts.String), shortID(sid), kind, mark,
			sessionLabel(project, cwd, ctitle, atitle))
		fmt.Fprintf(w, "    %s\n", snippet(content, terms, o.Width))
		n++
	}
	method := "fts"
	if !useFTS {
		method = "like"
	}
	fmt.Fprintf(w, "-- %d of %d hits (newest first, %s). Read around a hit: cmem show <id>\n", n, total, method)
	return rows.Err()
}

// ---- conversation tree ----

type msgRow struct {
	ID         int64
	UUID       string
	Line       int64
	BlockIndex int
	Role       string
	BlockType  string
	ToolName   string
	Root       string
	Timestamp  string
	Content    string
}

type sessionTree struct {
	parent   map[string]string
	children map[string][]string
	byUUID   map[string][]*msgRow // blocks of each line, in block order
	all      []*msgRow            // file order
}

func loadTree(db *sql.DB, sessionID string) (*sessionTree, error) {
	t := &sessionTree{parent: map[string]string{}, children: map[string][]string{}, byUUID: map[string][]*msgRow{}}
	rows, err := db.Query(`SELECT uuid, COALESCE(parent_uuid, '') FROM nodes WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var u, p string
		rows.Scan(&u, &p)
		t.parent[u] = p
		if p != "" {
			t.children[p] = append(t.children[p], u)
		}
	}
	rows.Close()
	rows, err = db.Query(`SELECT id, uuid, line_no, block_index, role, block_type, COALESCE(tool_name, ''),
		COALESCE(abandoned_root, ''), COALESCE(timestamp, '') FROM messages WHERE session_id = ? ORDER BY line_no, block_index`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m := &msgRow{}
		if err := rows.Scan(&m.ID, &m.UUID, &m.Line, &m.BlockIndex, &m.Role, &m.BlockType, &m.ToolName, &m.Root, &m.Timestamp); err != nil {
			return nil, err
		}
		t.byUUID[m.UUID] = append(t.byUUID[m.UUID], m)
		t.all = append(t.all, m)
	}
	return t, rows.Err()
}

func loadContents(db *sql.DB, ms []*msgRow) error {
	for _, m := range ms {
		if err := db.QueryRow(`SELECT content FROM messages WHERE id = ?`, m.ID).Scan(&m.Content); err != nil {
			return err
		}
	}
	return nil
}

func typeFilter(types []string) func(*msgRow) bool {
	set := map[string]bool{}
	for _, t := range types {
		set[t] = true
	}
	return func(m *msgRow) bool { return set["all"] || set[m.BlockType] }
}

func printMsg(w io.Writer, m *msgRow, width int, hit bool) {
	mark := "---"
	if hit {
		mark = ">>>"
	}
	ab := ""
	if m.Root != "" {
		ab = " [abandoned-by-rewind]"
	}
	if m.BlockType == "tool_use" {
		fmt.Fprintf(w, "%s [%d] %s %s/tool_use%s  %s\n", mark, m.ID, localTime(m.Timestamp), m.Role, ab, toolSummary(m.ToolName, m.Content, 200))
		return
	}
	fmt.Fprintf(w, "%s [%d] %s %s/%s%s\n%s\n", mark, m.ID, localTime(m.Timestamp), m.Role, m.BlockType, ab, clip(m.Content, width))
}

func printSessionHeader(db *sql.DB, w io.Writer, sessionID string) {
	var project, cwd, ctitle, atitle, started, ended sql.NullString
	db.QueryRow(`SELECT project, cwd, custom_title, ai_title, started_at, ended_at FROM sessions WHERE session_id = ?`,
		sessionID).Scan(&project, &cwd, &ctitle, &atitle, &started, &ended)
	fmt.Fprintf(w, "session %s | %s | %s - %s\n", sessionID, sessionLabel(project, cwd, ctitle, atitle),
		localTime(started.String), localTime(ended.String))
	if cwd.Valid {
		fmt.Fprintf(w, "cwd %s\n", cwd.String)
	}
	if attrs, err := loadAttrs(db, []string{sessionID}); err == nil {
		printAttrs(w, "", attrs[sessionID])
	}
}

type showOpts struct {
	ID            int64
	Before, After int
	Width         int
	Types         []string
}

// show prints a message with the conversation before and after it, following
// the parent links so that only the branch the message is on is shown.
func show(db *sql.DB, w io.Writer, o showOpts) error {
	var sessionID string
	if err := db.QueryRow(`SELECT session_id FROM messages WHERE id = ?`, o.ID).Scan(&sessionID); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("no message with id %d", o.ID)
		}
		return err
	}
	t, err := loadTree(db, sessionID)
	if err != nil {
		return err
	}
	var hit *msgRow
	for _, m := range t.all {
		if m.ID == o.ID {
			hit = m
		}
	}
	keep := typeFilter(o.Types)

	// Before: blocks earlier in the hit's own line, then ancestor lines.
	var before []*msgRow
	line := t.byUUID[hit.UUID]
	for i := len(line) - 1; i >= 0 && len(before) < o.Before; i-- {
		if line[i].BlockIndex < hit.BlockIndex && keep(line[i]) {
			before = append(before, line[i])
		}
	}
	seen := map[string]bool{hit.UUID: true}
	for u := t.parent[hit.UUID]; u != "" && !seen[u] && len(before) < o.Before; u = t.parent[u] {
		seen[u] = true
		blocks := t.byUUID[u]
		for i := len(blocks) - 1; i >= 0 && len(before) < o.Before; i-- {
			if keep(blocks[i]) {
				before = append(before, blocks[i])
			}
		}
	}
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}

	// After: later blocks of the hit's line, then descendants on the same
	// branch (same abandoned root), in file order.
	var after []*msgRow
	for _, b := range line {
		if b.BlockIndex > hit.BlockIndex && keep(b) {
			after = append(after, b)
		}
	}
	desc := map[string]bool{}
	queue := []string{hit.UUID}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		for _, c := range t.children[u] {
			if !desc[c] {
				desc[c] = true
				queue = append(queue, c)
			}
		}
	}
	var later []*msgRow
	for _, m := range t.all {
		if desc[m.UUID] && m.Root == hit.Root && keep(m) {
			later = append(later, m)
		}
	}
	sort.SliceStable(later, func(i, j int) bool {
		if later[i].Line != later[j].Line {
			return later[i].Line < later[j].Line
		}
		return later[i].BlockIndex < later[j].BlockIndex
	})
	after = append(after, later...)
	more := len(after) > o.After
	if more {
		after = after[:o.After]
	}

	if err := loadContents(db, append(append(append([]*msgRow{}, before...), hit), after...)); err != nil {
		return err
	}
	printSessionHeader(db, w, sessionID)
	for _, m := range before {
		printMsg(w, m, o.Width, false)
	}
	printMsg(w, hit, max(o.Width, 4000), true)
	for _, m := range after {
		printMsg(w, m, o.Width, false)
	}
	if more {
		from := hit.ID
		if len(after) > 0 {
			from = after[len(after)-1].ID
		}
		fmt.Fprintf(w, "-- more follows; continue with: cmem show %d -B 0 -A %d\n", from, max(o.After, 10))
	}
	return nil
}

type logOpts struct {
	Session    string
	Head, Tail int
	Width      int
	Types      []string
	All        bool // include abandoned branches
}

// logSession prints a session's conversation in file order.
func logSession(db *sql.DB, w io.Writer, o logOpts) error {
	sessionID, err := resolveSession(db, o.Session)
	if err != nil {
		return err
	}
	t, err := loadTree(db, sessionID)
	if err != nil {
		return err
	}
	keep := typeFilter(o.Types)
	var ms []*msgRow
	for _, m := range t.all {
		if keep(m) && (o.All || m.Root == "") {
			ms = append(ms, m)
		}
	}
	total := len(ms)
	if o.Tail > 0 && len(ms) > o.Tail {
		ms = ms[len(ms)-o.Tail:]
	} else if o.Head > 0 && len(ms) > o.Head {
		ms = ms[:o.Head]
	}
	if err := loadContents(db, ms); err != nil {
		return err
	}
	printSessionHeader(db, w, sessionID)
	for _, m := range ms {
		printMsg(w, m, o.Width, false)
	}
	fmt.Fprintf(w, "-- %d of %d messages\n", len(ms), total)
	return nil
}

// ---- sessions ----

type sessionsOpts struct {
	Project, Title, Since, Until string
	Attrs                        []string
	Limit                        int
}

func listSessions(db *sql.DB, w io.Writer, o sessionsOpts) error {
	conds := []string{"1=1"}
	var args []any
	if o.Project != "" {
		conds = append(conds, "(cwd LIKE ? OR project LIKE ?)")
		args = append(args, "%"+o.Project+"%", "%"+o.Project+"%")
	}
	if o.Title != "" {
		conds = append(conds, "(custom_title LIKE ? OR ai_title LIKE ? OR first_prompt LIKE ?)")
		args = append(args, "%"+o.Title+"%", "%"+o.Title+"%", "%"+o.Title+"%")
	}
	if o.Since != "" {
		b, err := utcBound(o.Since, false)
		if err != nil {
			return err
		}
		conds = append(conds, "ended_at >= ?")
		args = append(args, b)
	}
	if o.Until != "" {
		b, err := utcBound(o.Until, true)
		if err != nil {
			return err
		}
		conds = append(conds, "started_at < ?")
		args = append(args, b)
	}
	ac, aa, err := attrConds("sessions.session_id", o.Attrs)
	if err != nil {
		return err
	}
	conds, args = append(conds, ac...), append(args, aa...)
	rows, err := db.Query(`SELECT session_id, project, cwd, custom_title, ai_title, first_prompt, started_at, ended_at, message_count
		FROM sessions WHERE `+strings.Join(conds, " AND ")+` ORDER BY ended_at DESC LIMIT ?`, append(args, o.Limit)...)
	if err != nil {
		return err
	}
	type row struct {
		sid                                         string
		project, cwd, ctitle, atitle, first, st, en sql.NullString
		count                                       int
	}
	var list []row
	var ids []string
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.sid, &r.project, &r.cwd, &r.ctitle, &r.atitle, &r.first, &r.st, &r.en, &r.count); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
		ids = append(ids, r.sid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	attrs, err := loadAttrs(db, ids)
	if err != nil {
		return err
	}
	for _, r := range list {
		fmt.Fprintf(w, "%s %s - %s %4d msgs | %s\n", r.sid, localTime(r.st.String), localTime(r.en.String), r.count,
			sessionLabel(r.project, r.cwd, r.ctitle, r.atitle))
		if !r.ctitle.Valid && !r.atitle.Valid && r.first.Valid {
			fmt.Fprintf(w, "    first prompt: %s\n", clip(oneLine(r.first.String), 120))
		}
		printAttrs(w, "    ", attrs[r.sid])
	}
	return nil
}

func stats(db *sql.DB, w io.Writer) error {
	var sessions, messages, images, abandoned int
	db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&messages)
	db.QueryRow(`SELECT COUNT(*) FROM images`).Scan(&images)
	db.QueryRow(`SELECT COUNT(*) FROM messages WHERE abandoned_root IS NOT NULL`).Scan(&abandoned)
	fmt.Fprintf(w, "db: %s\nsessions: %d\nmessages: %d (abandoned by rewind: %d)\nimages: %d\n", dbPath(), sessions, messages, abandoned, images)
	rows, err := db.Query(`SELECT block_type, COUNT(*) FROM messages GROUP BY block_type ORDER BY 2 DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		var n int
		rows.Scan(&t, &n)
		fmt.Fprintf(w, "  %-16s %d\n", t, n)
	}
	return rows.Err()
}
