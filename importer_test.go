package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	t.Setenv("CMEM_DB", filepath.Join(t.TempDir(), "cmem.db"))
	db, err := openDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// line builds a transcript line whose message content is a string. An empty
// parent is written as null.
func line(typ, uuid, parent, text string) string {
	p := "null"
	if parent != "" {
		p = fmt.Sprintf("%q", parent)
	}
	return fmt.Sprintf(`{"type":%q,"uuid":%q,"parentUuid":%s,"cwd":"/work/app","timestamp":"2026-01-02T03:04:05.000Z","message":{"role":%q,"content":%q}}`+"\n",
		typ, uuid, p, typ, text)
}

func transcript(t *testing.T, id, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), id+".jsonl")
	writeFile(t, path, content)
	return path
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

func mustImport(t *testing.T, db *sql.DB, path, status string, added int) importResult {
	t.Helper()
	res, err := importFile(db, path)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != status || res.Added != added {
		t.Fatalf("got %s with %d added, want %s with %d", res.Status, res.Added, status, added)
	}
	return res
}

func TestImportAppend(t *testing.T) {
	db := testDB(t)
	path := transcript(t, "s1", line("user", "u1", "", "first question"))
	mustImport(t, db, path, "new", 1)
	mustImport(t, db, path, "unchanged", 0)

	appendFile(t, path, line("assistant", "a1", "u1", "the answer")+
		`{"type":"custom-title","customTitle":"My title"}`+"\n")
	mustImport(t, db, path, "appended", 1)
	mustImport(t, db, path, "unchanged", 0)

	assertCount(t, db, `SELECT line_no FROM messages WHERE uuid = 'a1'`, 2)
	assertCount(t, db, `SELECT COUNT(*) FROM sessions WHERE session_id = 's1' AND message_count = 2
		AND first_prompt = 'first question' AND custom_title = 'My title' AND cwd = '/work/app'`, 1)
}

func TestImportWaitsForWholeLine(t *testing.T) {
	db := testDB(t)
	second := line("assistant", "a1", "u1", "日本語の回答")
	cut := len(second) / 2
	path := transcript(t, "s1", line("user", "u1", "", "question")+second[:cut])
	if res := mustImport(t, db, path, "new", 1); res.BadLines != 0 {
		t.Errorf("the unfinished line was counted as bad")
	}
	mustImport(t, db, path, "unchanged", 0)
	appendFile(t, path, second[cut:])
	mustImport(t, db, path, "appended", 1)
	assertCount(t, db, `SELECT COUNT(*) FROM messages WHERE content = '日本語の回答'`, 1)
}

func TestImportSkipsBadLines(t *testing.T) {
	db := testDB(t)
	path := transcript(t, "s1", line("user", "u1", "", "question")+"{broken\n\n"+line("assistant", "a1", "u1", "answer"))
	if res := mustImport(t, db, path, "new", 2); res.BadLines != 1 {
		t.Errorf("got %d bad lines, want 1", res.BadLines)
	}
}

func TestImportReplacedFile(t *testing.T) {
	original := line("user", "u1", "", "obsolete question") + line("assistant", "a1", "u1", "obsolete answer")
	for name, replacement := range map[string]string{
		"shorter": line("user", "n1", "", "fresh"),
		"longer":  line("user", "n1", "", "fresh "+strings.Repeat("x", 2*len(original))),
	} {
		t.Run(name, func(t *testing.T) {
			db := testDB(t)
			path := transcript(t, "s1", original)
			mustImport(t, db, path, "new", 2)
			if _, err := db.Exec(`INSERT INTO attrs (session_id, key, value, created_at) VALUES ('s1', 'topic', 'x', 'now')`); err != nil {
				t.Fatal(err)
			}
			writeFile(t, path, replacement)
			mustImport(t, db, path, "reset", 1)

			assertCount(t, db, `SELECT COUNT(*) FROM messages`, 1)
			assertCount(t, db, `SELECT COUNT(*) FROM nodes`, 1)
			assertCount(t, db, `SELECT message_count FROM sessions`, 1)
			assertCount(t, db, `SELECT COUNT(*) FROM sessions WHERE first_prompt LIKE 'fresh%'`, 1)
			assertCount(t, db, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'obsolete'`, 0)
			assertCount(t, db, `SELECT COUNT(*) FROM attrs`, 1)
		})
	}
}

// A file cut after its first headLen bytes has an unchanged head hash; only
// its size tells that it was replaced.
func TestImportShrunkFileWithSameHead(t *testing.T) {
	db := testDB(t)
	first := line("user", "u1", "", strings.Repeat("x", headLen))
	path := transcript(t, "s1", first+line("assistant", "a1", "u1", "answer"))
	mustImport(t, db, path, "new", 2)
	writeFile(t, path, first)
	mustImport(t, db, path, "reset", 1)
	assertCount(t, db, `SELECT COUNT(*) FROM messages`, 1)
}

func assertRoots(t *testing.T, db *sql.DB, want map[string]string) {
	t.Helper()
	for uuid, root := range want {
		var got string
		if err := db.QueryRow(`SELECT COALESCE(abandoned_root, '') FROM messages WHERE uuid = ?`, uuid).Scan(&got); err != nil {
			t.Fatalf("%s: %v", uuid, err)
		}
		if got != root {
			t.Errorf("%s: abandoned root %q, want %q", uuid, got, root)
		}
	}
}

func TestMarkAbandoned(t *testing.T) {
	db := testDB(t)
	path := transcript(t, "s1", line("user", "u1", "", "one")+line("assistant", "a1", "u1", "r1")+
		line("user", "u2", "a1", "two")+line("assistant", "a2", "u2", "r2"))
	mustImport(t, db, path, "new", 4)
	assertRoots(t, db, map[string]string{"u1": "", "a1": "", "u2": "", "a2": ""})

	// Rewind to a1: only the u2 branch is left behind.
	appendFile(t, path, line("user", "u3", "a1", "two again")+line("assistant", "a3", "u3", "r3"))
	mustImport(t, db, path, "appended", 2)
	assertRoots(t, db, map[string]string{"u1": "", "a1": "", "u2": "u2", "a2": "u2", "u3": "", "a3": ""})

	// Rewind to the start: the rest is relabelled, u2 keeps its nearer root.
	appendFile(t, path, line("user", "u4", "", "restart"))
	mustImport(t, db, path, "appended", 1)
	assertRoots(t, db, map[string]string{"u1": "u1", "a1": "u1", "u2": "u2", "a2": "u2", "u3": "u1", "a3": "u1", "u4": ""})
}
