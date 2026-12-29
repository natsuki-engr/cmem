package main

import (
	"bytes"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"
)

func useZone(t *testing.T, hours int) {
	t.Helper()
	old := time.Local
	time.Local = time.FixedZone("test", hours*3600)
	t.Cleanup(func() { time.Local = old })
}

func searchDB(t *testing.T) *sql.DB {
	t.Helper()
	db := testDB(t)
	for _, q := range []string{
		`INSERT INTO sessions (session_id, project, cwd, file_path) VALUES
			('aaa-1', 'p1', '/work/app', ''), ('bbb-2', 'p2', '/work/other', '')`,
		`INSERT INTO attrs (session_id, key, value, created_at) VALUES ('aaa-1', 'topic', 'login', 'now')`,
		// Timestamps are UTC; in the +9 zone m2 is on January 2 and m3 on January 3.
		`INSERT INTO messages (session_id, uuid, line_no, block_index, role, block_type, content, timestamp, abandoned_root) VALUES
			('aaa-1', 'm1', 1, 0, 'user', 'text', 'needle one 100% ab', '2026-01-01T14:59:59.000Z', NULL),
			('aaa-1', 'm2', 2, 0, 'assistant', 'text', 'needle two 100x a_b', '2026-01-01T15:00:00.000Z', 'm2'),
			('bbb-2', 'm3', 1, 0, 'user', 'text', 'needle say "quoted" 検索', '2026-01-02T15:00:00.000Z', NULL),
			('bbb-2', 'm4', 2, 0, 'user', 'tool_result', 'needle output', '2026-01-03T15:00:00.000Z', NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestSearch(t *testing.T) {
	useZone(t, 9)
	db := searchDB(t)
	text := []string{"text"}
	for _, tc := range []struct {
		name   string
		opts   searchOpts
		want   []string // ids, newest first
		method string
	}{
		{"fts", searchOpts{Query: "needle", Types: text}, []string{"3", "2", "1"}, "fts"},
		{"terms are ANDed", searchOpts{Query: "needle two", Types: text}, []string{"2"}, "fts"},
		{"quotes", searchOpts{Query: `"quoted"`, Types: text}, []string{"3"}, "fts"},
		{"short term", searchOpts{Query: "検索", Types: text}, []string{"3"}, "like"},
		{"unindexed type", searchOpts{Query: "needle", Types: []string{"text", "tool_result"}}, []string{"4", "3", "2", "1"}, "like"},
		{"literal percent", searchOpts{Query: "0% ne", Types: text}, []string{"1"}, "like"},
		{"literal underscore", searchOpts{Query: "a_b ne", Types: text}, []string{"2"}, "like"},
		{"role", searchOpts{Query: "needle", Types: text, Role: "assistant"}, []string{"2"}, "fts"},
		{"project", searchOpts{Query: "needle", Types: text, Project: "other"}, []string{"3"}, "fts"},
		{"session prefix", searchOpts{Query: "needle", Types: text, Session: "aaa"}, []string{"2", "1"}, "fts"},
		{"attribute value", searchOpts{Query: "needle", Types: text, Attrs: []string{"topic=login"}}, []string{"2", "1"}, "fts"},
		{"other attribute value", searchOpts{Query: "needle", Types: text, Attrs: []string{"topic=x"}}, nil, "fts"},
		{"attribute key", searchOpts{Query: "needle", Types: text, Attrs: []string{"topic"}}, []string{"2", "1"}, "fts"},
		{"live only", searchOpts{Query: "needle", Types: text, LiveOnly: true}, []string{"3", "1"}, "fts"},
		{"local day", searchOpts{Query: "needle", Types: text, Since: "2026-01-02", Until: "2026-01-02"}, []string{"2"}, "fts"},
		{"combined", searchOpts{Query: "needle", Types: text, Role: "user", Project: "app", Session: "aaa",
			Attrs: []string{"topic=login"}, Until: "2026-01-01", LiveOnly: true}, []string{"1"}, "fts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.Limit, tc.opts.Width = 10, 100
			var out bytes.Buffer
			if err := search(db, &out, tc.opts); err != nil {
				t.Fatal(err)
			}
			var got []string
			for l := range strings.Lines(out.String()) {
				if rest, ok := strings.CutPrefix(l, "["); ok {
					id, _, _ := strings.Cut(rest, "]")
					got = append(got, id)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("hits %v, want %v", got, tc.want)
			}
			if !strings.Contains(out.String(), "(newest first, "+tc.method+")") {
				t.Errorf("want method %s:\n%s", tc.method, out.String())
			}
		})
	}
}

func TestSearchLimitKeepsTotal(t *testing.T) {
	var out bytes.Buffer
	if err := search(searchDB(t), &out, searchOpts{Query: "needle", Types: []string{"text"}, Limit: 1, Width: 100}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "-- 1 of 3 hits") {
		t.Errorf("unexpected totals:\n%s", out.String())
	}
}

func TestSearchErrors(t *testing.T) {
	db := testDB(t)
	for name, o := range map[string]searchOpts{
		"empty query":   {Query: "  "},
		"bad date":      {Query: "needle", Since: "yesterday"},
		"bad attribute": {Query: "needle", Attrs: []string{"Bad Key=x"}},
	} {
		o.Types = []string{"text"}
		if err := search(db, &bytes.Buffer{}, o); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSnippet(t *testing.T) {
	s := strings.Repeat("あ", 50) + "Needle" + strings.Repeat("い", 50)
	got := snippet(s, []string{"needle"}, 30)
	if !strings.Contains(got, "Needle") || !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") {
		t.Errorf("got %q", got)
	}
	if n := len([]rune(got)); n != 32 {
		t.Errorf("got %d runes, want 30 and two ellipses", n)
	}
}
