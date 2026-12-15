package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// OpenCode's V2 API is the source of truth. Never read its internal database.
type ocSession struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
	Time struct {
		Created int64 `json:"created"`
		Updated int64 `json:"updated"`
	} `json:"time"`
}

type ocMessage struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Text string `json:"text"`
	Time struct {
		Created int64 `json:"created"`
	} `json:"time"`
	Content []struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Name  string `json:"name"`
		ID    string `json:"id"`
		State struct {
			Status  string          `json:"status"`
			Input   json.RawMessage `json:"input"`
			Content json.RawMessage `json:"content"`
		} `json:"state"`
	} `json:"content"`
}

type ocClient func(string, any) error

func opencodeAPI(path string, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "opencode", "api", "get", path)
	b, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("opencode api get %s: %w", path, err)
	}
	var response struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &response); err != nil {
		return err
	}
	if len(response.Data) == 0 {
		return fmt.Errorf("opencode api get %s: missing data", path)
	}
	return json.Unmarshal(response.Data, out)
}

func ocDate(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

func importOpenCode(sessionID string, quiet bool) error {
	return withDB(func(db *sql.DB) error {
		if sessionID != "" {
			var session ocSession
			if err := opencodeAPI("/api/session/"+sessionID, &session); err != nil {
				return err
			}
			return importOCSession(db, opencodeAPI, session, quiet)
		}
		cursor := ""
		count := 0
		for {
			path := "/api/session?limit=50"
			if cursor != "" {
				path = "/api/session?cursor=" + url.QueryEscape(cursor)
			}
			var page struct {
				Data   []ocSession `json:"data"`
				Cursor struct {
					Next string `json:"next"`
				} `json:"cursor"`
			}
			// List wraps data and cursor at the top level, unlike get/context.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			b, err := exec.CommandContext(ctx, "opencode", "api", "get", path).Output()
			cancel()
			if err != nil {
				return fmt.Errorf("list OpenCode sessions: %w", err)
			}
			if err := json.Unmarshal(b, &page); err != nil {
				return err
			}
			for _, session := range page.Data {
				if err := importOCSession(db, opencodeAPI, session, quiet); err != nil {
					return err
				}
				count++
			}
			if page.Cursor.Next == "" {
				break
			}
			cursor = page.Cursor.Next
		}
		if !quiet {
			fmt.Printf("OpenCode sessions checked: %d\n", count)
		}
		return nil
	})
}

func importOCSession(db *sql.DB, client ocClient, session ocSession, quiet bool) (err error) {
	if !strings.HasPrefix(session.ID, "ses_") {
		return fmt.Errorf("invalid OpenCode session ID %q", session.ID)
	}
	id := "opencode:" + session.ID
	var updated string
	e := db.QueryRow(`SELECT imported_at FROM sessions WHERE session_id = ?`, id).Scan(&updated)
	if e != nil && e != sql.ErrNoRows {
		return e
	}
	if e == nil && updated == ocDate(session.Time.Updated) {
		return nil
	}
	var messages []ocMessage
	if err := client("/api/session/"+session.ID+"/context", &messages); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	project := filepath.Base(session.Location.Directory)
	if project == "." || project == "" {
		project = "opencode"
	}
	firstPrompt := ""
	for _, m := range messages {
		if m.Type == "user" && strings.TrimSpace(m.Text) != "" {
			firstPrompt = truncateRunes(m.Text, 500)
			break
		}
	}
	// Replace the snapshot atomically. Keep session attributes, which are user data.
	if _, err = tx.Exec(`INSERT INTO sessions (session_id, project, file_path) VALUES (?, ?, ?)
		ON CONFLICT(session_id) DO NOTHING`, id, project, "opencode://"+session.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM messages WHERE session_id = ?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM nodes WHERE session_id = ?`, id); err != nil {
		return err
	}
	ins, err := tx.Prepare(`INSERT INTO messages
		(session_id, uuid, parent_uuid, line_no, block_index, role, block_type, content, tool_name, tool_use_id, timestamp)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	added := 0
	parent := ""
	for i, m := range messages {
		if m.ID == "" {
			continue
		}
		if _, err = tx.Exec(`INSERT INTO nodes (session_id, uuid, parent_uuid, line_no, is_prompt)
			VALUES (?, ?, ?, ?, ?)`, id, m.ID, nullable(parent), i+1, m.Type == "user"); err != nil {
			return err
		}
		add := func(index int, kind, text, tool, callID string) error {
			if text == "" {
				return nil
			}
			_, e := ins.Exec(id, m.ID, nullable(parent), i+1, index, m.Type, kind, text,
				nullable(tool), nullable(callID), nullable(ocDate(m.Time.Created)))
			added++
			return e
		}
		if m.Type == "user" {
			if err = add(0, "text", m.Text, "", ""); err != nil {
				return err
			}
		}
		if m.Type != "assistant" {
			parent = m.ID
			continue
		}
		for j, part := range m.Content {
			switch part.Type {
			case "text":
				err = add(j*3, "text", part.Text, "", "")
			case "reasoning":
				err = add(j*3, "thinking", part.Text, "", "")
			case "tool":
				err = add(j*3, "tool_use", string(part.State.Input), part.Name, part.ID)
				if err == nil && part.State.Status == "completed" {
					err = add(j*3+1, "tool_result", truncateRunes(string(part.State.Content), 10_000), part.Name, part.ID)
				}
			}
			if err != nil {
				return err
			}
		}
		parent = m.ID
	}
	if _, err = tx.Exec(`UPDATE sessions SET project = ?, cwd = ?, ai_title = ?, first_prompt = ?,
		started_at = ?, ended_at = ?, message_count = ?, imported_at = ? WHERE session_id = ?`,
		project, nullable(session.Location.Directory), nullable(session.Title), nullable(firstPrompt),
		nullable(ocDate(session.Time.Created)), nullable(ocDate(session.Time.Updated)), added,
		ocDate(session.Time.Updated), id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if !quiet {
		fmt.Printf("OpenCode %s: %d blocks\n", session.ID, added)
	}
	return nil
}

// The event listener is installed as a global OpenCode plugin. Keep this
// implementation in the binary so it can be updated independently of plugins.
func openCodePlugin(binary string) string {
	return fmt.Sprintf(`import { Plugin } from "@opencode/plugin"
import { spawn } from "node:child_process"

export default Plugin.define({
  id: "cmem",
  setup(ctx) {
    const controller = new AbortController()
    void (async () => {
      try {
        for await (const event of ctx.event.subscribe({
          types: ["session.execution.succeeded", "session.execution.failed", "session.execution.interrupted"],
          signal: controller.signal,
        })) {
          const id = event.data.sessionID
          if (!id) continue
          const child = spawn(%q, ["import", "--opencode", "--session", id, "--quiet"], {
            detached: true, stdio: "ignore",
          })
          child.on("error", () => {})
          child.unref()
        }
      } catch (error) {
        if (!controller.signal.aborted) console.error("cmem event listener:", error)
      }
    })()
    return () => controller.abort()
  },
})
`, binary)
}

func ocPluginPath() string {
	home, _ := os.UserHomeDir()
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "opencode", "plugins", "cmem.ts")
}

func installOpenCode() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	path := ocPluginPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	content := []byte(openCodePlugin(exe))
	if existing, err := os.ReadFile(path); err == nil && string(existing) != string(content) {
		if !strings.Contains(string(existing), `id: "cmem"`) {
			return fmt.Errorf("%s already exists and is not cmem; refusing to overwrite", path)
		}
		if err := os.WriteFile(path+".cmem-backup", existing, 0o600); err != nil {
			return err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return err
	}
	fmt.Printf("opencode: installed plugin in %s\nrun: cmem import --opencode\n", path)
	return nil
}

func uninstallOpenCode() error {
	path := ocPluginPath()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		fmt.Println("opencode: not installed")
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.Contains(string(b), `id: "cmem"`) {
		return fmt.Errorf("%s is not a cmem plugin; refusing to remove", path)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	fmt.Printf("opencode: uninstalled plugin from %s\n", path)
	return nil
}

func statusOpenCode() error {
	path := ocPluginPath()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		fmt.Printf("opencode: not installed (%s)\n", path)
		return nil
	}
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	state := "outdated"
	if string(b) == openCodePlugin(exe) {
		state = "current"
	}
	fmt.Printf("opencode: %s (%s)\n", state, path)
	return nil
}
