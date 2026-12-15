// cmem keeps Claude Code transcripts in SQLite for full-text recall by agents.
//
// Transcripts are imported by Claude Code hooks (Stop, SessionEnd) through
// `cmem hook`; there is no resident process. Agents search with the CLI.
package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `cmem - recall past Claude Code conversations

usage:
  cmem search <query...> [flags]   full-text search (newest first)
      -p, --project S   cwd/project contains S
      --since DATE      --until DATE (YYYY-MM-DD or 'YYYY-MM-DD HH:MM', local time)
      -s, --session ID  session id prefix           --role user|assistant
      -t, --type LIST   text,thinking,tool_use,tool_result,meta,compact_summary,all (default text)
      -a, --attr K=V    session has attribute K=V (or K with any value); repeatable, ANDed
      --live            exclude branches abandoned by rewind
      -n, --limit N     default 20                  -w, --width N  snippet width (default 160)
  cmem show <message-id> [-B N] [-A N] [-t LIST] [-w N]
      the conversation around a message, along its own branch (default -B 6 -A 10, -t text,tool_use)
  cmem log <session-id-prefix> [--head N | --tail N] [-t LIST] [-w N] [--all]
      a session's conversation in order (default -t text, live branch only)
  cmem sessions [-p S] [-a K=V]... [--title S] [--since DATE] [--until DATE] [-n N]
  cmem attr set [-s SESSION] KEY=VALUE...   attach attributes (default session: $CLAUDE_CODE_SESSION_ID)
  cmem attr rm [-s SESSION] KEY[=VALUE]...
  cmem attr list [-s SESSION] | --key KEY
  cmem stats
  cmem import [--all | <transcript.jsonl>...]
  cmem integration install|uninstall|status [claude]
      register the import hooks and the Bash(cmem:*) permission in ~/.claude/settings.json
  cmem hook                          (Claude Code hook: reads the hook JSON on stdin)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "hook":
		runHook()
		return
	case "import":
		err = runImport(args)
	case "search":
		err = runSearch(args)
	case "show":
		err = runShow(args)
	case "log":
		err = runLog(args)
	case "sessions":
		err = runSessions(args)
	case "attr":
		err = runAttr(args)
	case "integration":
		err = runIntegration(args)
	case "stats":
		err = withDB(func(db *sql.DB) error { return stats(db, os.Stdout) })
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cmem:", err)
		os.Exit(1)
	}
}

func withDB(f func(*sql.DB) error) error {
	db, err := openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	return f(db)
}

// parseInterleaved lets flags follow positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	return fs
}

func strFlag(fs *flag.FlagSet, p *string, names ...string) {
	for _, n := range names {
		fs.StringVar(p, n, "", "")
	}
}

func intFlag(fs *flag.FlagSet, p *int, def int, names ...string) {
	for _, n := range names {
		fs.IntVar(p, n, def, "")
	}
}

func splitTypes(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func expandAll(types []string) []string {
	for _, t := range types {
		if t == "all" {
			return []string{"text", "thinking", "tool_use", "tool_result", "meta", "compact_summary"}
		}
	}
	return types
}

func runSearch(args []string) error {
	fs := newFlags("search")
	var o searchOpts
	var types string
	strFlag(fs, &o.Project, "p", "project")
	strFlag(fs, &o.Since, "since")
	strFlag(fs, &o.Until, "until")
	strFlag(fs, &o.Session, "s", "session")
	strFlag(fs, &o.Role, "role")
	strFlag(fs, &types, "t", "type")
	intFlag(fs, &o.Limit, 20, "n", "limit")
	intFlag(fs, &o.Width, 160, "w", "width")
	fs.BoolVar(&o.LiveOnly, "live", false, "")
	fs.Var((*multiFlag)(&o.Attrs), "a", "")
	fs.Var((*multiFlag)(&o.Attrs), "attr", "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	o.Query = strings.Join(pos, " ")
	if types == "" {
		types = "text"
	}
	o.Types = expandAll(splitTypes(types))
	return withDB(func(db *sql.DB) error { return search(db, os.Stdout, o) })
}

func runShow(args []string) error {
	fs := newFlags("show")
	o := showOpts{}
	var types string
	intFlag(fs, &o.Before, 6, "B")
	intFlag(fs, &o.After, 10, "A")
	intFlag(fs, &o.Width, 1500, "w", "width")
	strFlag(fs, &types, "t", "type")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: cmem show <message-id>")
	}
	if o.ID, err = strconv.ParseInt(strings.Trim(pos[0], "[]#"), 10, 64); err != nil {
		return fmt.Errorf("invalid message id %q", pos[0])
	}
	if types == "" {
		types = "text,tool_use,compact_summary"
	}
	o.Types = splitTypes(types)
	return withDB(func(db *sql.DB) error { return show(db, os.Stdout, o) })
}

func runLog(args []string) error {
	fs := newFlags("log")
	o := logOpts{}
	var types string
	intFlag(fs, &o.Head, 0, "head")
	intFlag(fs, &o.Tail, 0, "tail")
	intFlag(fs, &o.Width, 1500, "w", "width")
	strFlag(fs, &types, "t", "type")
	fs.BoolVar(&o.All, "all", false, "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: cmem log <session-id-prefix>")
	}
	o.Session = pos[0]
	if types == "" {
		types = "text,compact_summary"
	}
	o.Types = splitTypes(types)
	return withDB(func(db *sql.DB) error { return logSession(db, os.Stdout, o) })
}

func runSessions(args []string) error {
	fs := newFlags("sessions")
	o := sessionsOpts{}
	strFlag(fs, &o.Project, "p", "project")
	strFlag(fs, &o.Title, "title")
	fs.Var((*multiFlag)(&o.Attrs), "a", "")
	fs.Var((*multiFlag)(&o.Attrs), "attr", "")
	strFlag(fs, &o.Since, "since")
	strFlag(fs, &o.Until, "until")
	intFlag(fs, &o.Limit, 20, "n", "limit")
	if _, err := parseInterleaved(fs, args); err != nil {
		return err
	}
	return withDB(func(db *sql.DB) error { return listSessions(db, os.Stdout, o) })
}

func runImport(args []string) error {
	fs := newFlags("import")
	all := fs.Bool("all", false, "")
	quiet := fs.Bool("quiet", false, "")
	files, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if *all {
		if files, err = allTranscripts(); err != nil {
			return err
		}
	}
	if len(files) == 0 {
		return fmt.Errorf("usage: cmem import --all | <transcript.jsonl>...")
	}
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
		if !*quiet {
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
