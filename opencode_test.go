package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

func TestImportOpenCodeSnapshot(t *testing.T) {
	t.Setenv("CMEM_DB", filepath.Join(t.TempDir(), "cmem.db"))
	db, err := openDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := ocSession{ID: "ses_test", Title: "Investigation"}
	s.Location.Directory = "/work/example"
	s.Time.Created, s.Time.Updated = 1000, 2000
	response := `[{"id":"msg_user","type":"user","text":"hello world","time":{"created":1000}},
	{"id":"msg_assistant","type":"assistant","time":{"created":1500},"content":[
	  {"type":"tool","name":"shell","id":"tool_1","state":{"status":"completed","input":{"command":"pwd"},"content":[{"type":"text","text":"/work"}]}},
	  {"type":"text","text":"the answer"}
	]}]`
	client := func(path string, out any) error {
		if path != "/api/session/ses_test/context" {
			return fmt.Errorf("unexpected path: %s", path)
		}
		return json.Unmarshal([]byte(response), out)
	}
	for i := 0; i < 2; i++ {
		if err := importOCSession(db, client, s, true); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = ?`, "opencode:ses_test").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Fatalf("got %d blocks, want 4", count)
	}
	if _, err := db.Exec(`INSERT INTO attrs(session_id,key,value,created_at) VALUES(?,?,?,?)`,
		"opencode:ses_test", "topic", "test", "now"); err != nil {
		t.Fatal(err)
	}
	s.Time.Updated++
	if err := importOCSession(db, client, s, true); err != nil {
		t.Fatal(err)
	}
	assertCount(t, db, `SELECT COUNT(*) FROM attrs WHERE session_id = 'opencode:ses_test'`, 1)
	assertCount(t, db, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'answer'`, 1)
}

func assertCount(t *testing.T, db *sql.DB, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s: got %d, want %d", query, got, want)
	}
}
