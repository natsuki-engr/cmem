package main

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// cli is the command line, declared for kong: the flags, their help and
// the usage text all come from these structs.
type cli struct {
	Search      searchCmd      `cmd:"" help:"Full-text search across past conversations, newest first."`
	Show        showCmd        `cmd:"" help:"Show the conversation around a message, along its own branch."`
	Log         logCmd         `cmd:"" help:"Show a session's conversation in order."`
	Sessions    sessionsCmd    `cmd:"" help:"List sessions, most recently active first."`
	Attr        attrCmd        `cmd:"" help:"Manage key=value attributes attached to sessions."`
	Stats       statsCmd       `cmd:"" help:"Show database counts."`
	Import      importCmd      `cmd:"" help:"Import transcripts into the database."`
	Integration integrationCmd `cmd:"" help:"Register or remove agent integrations."`
	Hook        hookCmd        `cmd:"" hidden:"" help:"Claude Code hook entry point: reads the hook input on stdin."`
}

const description = `Recall past Claude Code and OpenCode conversations.

Sessions are imported into SQLite by agent integrations; agents search them with this CLI.`

var allTypes = []string{"text", "thinking", "tool_use", "tool_result", "meta", "compact_summary"}

func expandTypes(types []string) []string {
	for _, t := range types {
		if t == "all" {
			return allTypes
		}
	}
	return types
}

// ---- search ----

type searchCmd struct {
	Query   []string `arg:"" help:"Terms to search for, ANDed."`
	Project string   `short:"p" placeholder:"S" help:"Only sessions whose cwd or project contains S."`
	Since   string   `placeholder:"DATE" help:"From this local date or time (YYYY-MM-DD or 'YYYY-MM-DD HH:MM')."`
	Until   string   `placeholder:"DATE" help:"Up to this local date (inclusive) or time."`
	Session string   `short:"s" placeholder:"ID" help:"Only the session with this id prefix."`
	Role    string   `placeholder:"ROLE" help:"Only messages of this role: user or assistant."`
	Type    []string `short:"t" sep:"," default:"text" placeholder:"LIST" help:"Block types: text, thinking, tool_use, tool_result, meta, compact_summary or all."`
	Attr    []string `short:"a" sep:"none" placeholder:"K=V" help:"Only sessions with attribute K=V (or K with any value). Repeatable, ANDed."`
	Live    bool     `help:"Exclude branches abandoned by rewind."`
	Limit   int      `short:"n" default:"20" help:"Number of hits to show."`
	Width   int      `short:"w" default:"160" help:"Snippet width in characters."`
}

func (c *searchCmd) Run() error {
	if c.Role != "" && c.Role != "user" && c.Role != "assistant" {
		return fmt.Errorf("--role must be user or assistant, not %q", c.Role)
	}
	o := searchOpts{
		Query: strings.Join(c.Query, " "), Project: c.Project, Since: c.Since, Until: c.Until,
		Session: c.Session, Role: c.Role, Types: expandTypes(c.Type), Attrs: c.Attr,
		Limit: c.Limit, Width: c.Width, LiveOnly: c.Live,
	}
	return withDB(func(db *sql.DB) error { return search(db, os.Stdout, o) })
}

// ---- show / log ----

type showCmd struct {
	ID     string   `arg:"" name:"message-id" help:"Message id, as in the [id] of search results."`
	Before int      `short:"B" default:"6" help:"Messages to show before."`
	After  int      `short:"A" default:"10" help:"Messages to show after."`
	Type   []string `short:"t" sep:"," default:"text,tool_use,compact_summary" placeholder:"LIST" help:"Block types to show, or all."`
	Width  int      `short:"w" default:"1500" help:"Characters shown per message."`
}

func (c *showCmd) Run() error {
	id, err := strconv.ParseInt(strings.Trim(c.ID, "[]#"), 10, 64)
	if err != nil {
		return fmt.Errorf("invalid message id %q", c.ID)
	}
	o := showOpts{ID: id, Before: c.Before, After: c.After, Width: c.Width, Types: expandTypes(c.Type)}
	return withDB(func(db *sql.DB) error { return show(db, os.Stdout, o) })
}

type logCmd struct {
	Session string   `arg:"" name:"session" help:"Session id prefix."`
	Head    int      `help:"Show only the first N messages." placeholder:"N"`
	Tail    int      `help:"Show only the last N messages." placeholder:"N"`
	Type    []string `short:"t" sep:"," default:"text,compact_summary" placeholder:"LIST" help:"Block types to show, or all."`
	Width   int      `short:"w" default:"1500" help:"Characters shown per message."`
	All     bool     `help:"Include branches abandoned by rewind."`
}

func (c *logCmd) Run() error {
	o := logOpts{Session: c.Session, Head: c.Head, Tail: c.Tail, Width: c.Width, Types: expandTypes(c.Type), All: c.All}
	return withDB(func(db *sql.DB) error { return logSession(db, os.Stdout, o) })
}

// ---- sessions / stats ----

type sessionsCmd struct {
	Project string   `short:"p" placeholder:"S" help:"Only sessions whose cwd or project contains S."`
	Attr    []string `short:"a" sep:"none" placeholder:"K=V" help:"Only sessions with attribute K=V (or K with any value). Repeatable, ANDed."`
	Title   string   `placeholder:"S" help:"Title or first prompt contains S."`
	Since   string   `placeholder:"DATE" help:"Active on or after this local date or time."`
	Until   string   `placeholder:"DATE" help:"Started up to this local date (inclusive) or time."`
	Limit   int      `short:"n" default:"20" help:"Number of sessions to show."`
}

func (c *sessionsCmd) Run() error {
	o := sessionsOpts{Project: c.Project, Attrs: c.Attr, Title: c.Title, Since: c.Since, Until: c.Until, Limit: c.Limit}
	return withDB(func(db *sql.DB) error { return listSessions(db, os.Stdout, o) })
}

type statsCmd struct{}

func (statsCmd) Run() error {
	return withDB(func(db *sql.DB) error { return stats(db, os.Stdout) })
}

// ---- attr ----

type attrCmd struct {
	Set  attrSetCmd  `cmd:"" help:"Attach attributes to a session (default: the current one, $CLAUDE_CODE_SESSION_ID)."`
	Rm   attrRmCmd   `cmd:"" help:"Remove attributes from a session. KEY alone removes all its values."`
	List attrListCmd `cmd:"" help:"List a session's attributes, or with --key the values of a key."`
}

type attrSetCmd struct {
	Pairs   []string `arg:"" sep:"none" name:"key=value" help:"Attributes to attach."`
	Session string   `short:"s" placeholder:"ID" help:"Session id prefix (default: $CLAUDE_CODE_SESSION_ID)."`
}

func (c *attrSetCmd) Run() error {
	return withDB(func(db *sql.DB) error { return attrSet(db, os.Stdout, c.Session, c.Pairs) })
}

type attrRmCmd struct {
	Items   []string `arg:"" sep:"none" name:"key[=value]" help:"Attributes to remove."`
	Session string   `short:"s" placeholder:"ID" help:"Session id prefix (default: $CLAUDE_CODE_SESSION_ID)."`
}

func (c *attrRmCmd) Run() error {
	return withDB(func(db *sql.DB) error { return attrRm(db, os.Stdout, c.Session, c.Items) })
}

type attrListCmd struct {
	Session string `short:"s" placeholder:"ID" help:"Session id prefix (default: $CLAUDE_CODE_SESSION_ID)." xor:"target"`
	Key     string `short:"k" placeholder:"KEY" help:"List the values of KEY with their session counts." xor:"target"`
}

func (c *attrListCmd) Run() error {
	return withDB(func(db *sql.DB) error {
		if c.Key != "" {
			return attrListKey(db, os.Stdout, c.Key)
		}
		return attrList(db, os.Stdout, c.Session)
	})
}

// ---- import / hook / integration ----

type importCmd struct {
	Files    []string `arg:"" optional:"" name:"transcript.jsonl" help:"Transcripts to import."`
	All      bool     `help:"Import every transcript under the Claude Code projects directory."`
	OpenCode bool     `name:"opencode" help:"Import OpenCode sessions via the OpenCode API."`
	Session  string   `help:"With --opencode, import only this session ID."`
	Quiet    bool     `help:"Print nothing on success."`
}

func (c *importCmd) Run() error {
	if c.OpenCode {
		if c.All || len(c.Files) != 0 {
			return fmt.Errorf("--opencode cannot be combined with --all or transcript files")
		}
		return importOpenCode(c.Session, c.Quiet)
	}
	if c.Session != "" {
		return fmt.Errorf("--session requires --opencode")
	}
	files := c.Files
	if c.All {
		var err error
		if files, err = allTranscripts(); err != nil {
			return err
		}
	}
	if len(files) == 0 {
		return fmt.Errorf("give --all or transcript files")
	}
	return runImport(files, c.Quiet)
}

type hookCmd struct {
	// Integration is the version `cmem integration install` wrote into the
	// hook command; it identifies the entry and is not used here.
	Integration int `hidden:""`
}

func (hookCmd) Run() error {
	runHook()
	return nil
}

type integrationCmd struct {
	Install   integrationInstallCmd   `cmd:"" help:"Register the Stop and SessionEnd hooks and the Bash(cmem:*) permission in settings.json."`
	Uninstall integrationUninstallCmd `cmd:"" help:"Remove the cmem hooks and the permission from settings.json."`
	Status    integrationStatusCmd    `cmd:"" help:"Show whether the hooks, the permission and the skill are installed and current."`
}

type integrationInstallCmd struct {
	Target string `arg:"" optional:"" default:"claude" enum:"claude,opencode" help:"Agent to integrate with."`
}
type integrationUninstallCmd struct {
	Target string `arg:"" optional:"" default:"claude" enum:"claude,opencode" help:"Agent to integrate with."`
}
type integrationStatusCmd struct {
	Target string `arg:"" optional:"" default:"claude" enum:"claude,opencode" help:"Agent to integrate with."`
}

func (c integrationInstallCmd) Run() error {
	if c.Target == "opencode" {
		return installOpenCode()
	}
	return integrationInstall()
}
func (c integrationUninstallCmd) Run() error {
	if c.Target == "opencode" {
		return uninstallOpenCode()
	}
	return integrationUninstall()
}
func (c integrationStatusCmd) Run() error {
	if c.Target == "opencode" {
		return statusOpenCode()
	}
	return integrationStatus()
}
