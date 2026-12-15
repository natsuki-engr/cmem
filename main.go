// cmem keeps Claude Code transcripts in SQLite for full-text recall by agents.
//
// Transcripts are imported by Claude Code hooks (Stop, SessionEnd) through
// `cmem hook`; there is no resident process. Agents search with the CLI.
// The command line is declared in cli.go.
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/alecthomas/kong"
)

func main() {
	var c cli
	ctx := kong.Parse(&c,
		kong.Name("cmem"),
		kong.Description(description),
		kong.ConfigureHelp(kong.HelpOptions{Compact: true}),
	)
	ctx.FatalIfErrorf(ctx.Run())
}

func withDB(f func(*sql.DB) error) error {
	db, err := openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	return f(db)
}

func runImport(files []string, quiet bool) error {
	return withDB(func(db *sql.DB) error {
		counts := map[string]int{}
		added, bad := 0, 0
		start := time.Now()
		for _, f := range files {
			r, err := importFile(db, f)
			if err != nil {
				logf("import %s: %v", f, err)
				counts["error"]++
				continue
			}
			counts[r.Status]++
			added += r.Added
			bad += r.BadLines
			if r.BadLines > 0 {
				logf("import %s: %d unreadable lines", f, r.BadLines)
			}
		}
		if !quiet {
			fmt.Printf("files: %d %v, messages added: %d, unreadable lines: %d (%s)\n",
				len(files), counts, added, bad, time.Since(start).Round(time.Millisecond))
		}
		if counts["error"] > 0 {
			return fmt.Errorf("%d files failed; see %s", counts["error"], logPath())
		}
		return nil
	})
}

// runHook is the Claude Code hook entry point. It never fails the hook and
// returns at once: the import runs in a detached child process.
func runHook() {
	var in struct {
		TranscriptPath string `json:"transcript_path"`
	}
	data, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if json.Unmarshal(data, &in) != nil || in.TranscriptPath == "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "import", "--quiet", in.TranscriptPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		logf("hook: start import: %v", err)
		return
	}
	_ = cmd.Process.Release()
}

func logPath() string { return filepath.Join(dataDir(), "cmem.log") }

// logf appends to the log file. It never records conversation content.
func logf(format string, a ...any) {
	_ = os.MkdirAll(dataDir(), 0o700)
	f, err := os.OpenFile(logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, a...))
}
