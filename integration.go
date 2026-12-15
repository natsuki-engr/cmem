package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// integrationVersion is the version of what `cmem integration install claude`
// writes. Raise it when the hook entries change; status reports an older one
// as outdated and install replaces it.
const integrationVersion = 1

// hookEvents are the Claude Code hook events cmem imports on.
var hookEvents = []string{"Stop", "SessionEnd"}

const permissionRule = "Bash(cmem:*)"

// cmemHookCommand matches a hook command that runs `cmem hook`, with or
// without a path or quotes in front of the binary.
var cmemHookCommand = regexp.MustCompile(`(^|[/\s'"])cmem['"]?\s+hook(\s|$)`)
var integrationArg = regexp.MustCompile(`--integration=(\d+)`)

func settingsPath() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, "settings.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "settings.json")
}

func runIntegration(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cmem integration install|uninstall|status [claude]")
	}
	sub := args[0]
	if len(args) > 1 && args[1] != "claude" {
		return fmt.Errorf("unknown integration target %q (only claude is supported)", args[1])
	}
	switch sub {
	case "install":
		return integrationInstall()
	case "uninstall":
		return integrationUninstall()
	case "status":
		return integrationStatus()
	}
	return fmt.Errorf("unknown integration command %q", sub)
}

// ---- an order-preserving JSON object, so settings.json keeps its layout ----

type object struct {
	keys []string
	vals map[string]json.RawMessage
}

func newObject() *object { return &object{vals: map[string]json.RawMessage{}} }

func (o *object) UnmarshalJSON(b []byte) error {
	o.keys, o.vals = nil, map[string]json.RawMessage{}
	dec := json.NewDecoder(bytes.NewReader(b))
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return errors.New("not a JSON object")
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		k := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return err
		}
		if _, dup := o.vals[k]; !dup {
			o.keys = append(o.keys, k)
		}
		o.vals[k] = v
	}
	return nil
}

func (o *object) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(o.vals[k])
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// marshal is json.Marshal without HTML escaping, so that "&&" or "<" in
// existing settings are written back as they were.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

func (o *object) set(k string, v any) error {
	b, err := marshal(v)
	if err != nil {
		return err
	}
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = b
	return nil
}

func (o *object) del(k string) {
	if _, ok := o.vals[k]; !ok {
		return
	}
	delete(o.vals, k)
	for i, kk := range o.keys {
		if kk == k {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

// child returns the object at k, or a new empty one.
func (o *object) child(k string) (*object, error) {
	c := newObject()
	if raw, ok := o.vals[k]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
	}
	return c, nil
}

// ---- settings.json ----

type settings struct {
	path string
	root *object
	mode os.FileMode
	raw  []byte
}

func loadSettings() (*settings, error) {
	s := &settings{path: settingsPath(), root: newObject(), mode: 0o600}
	b, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, err
	}
	if fi, err := os.Stat(s.path); err == nil {
		s.mode = fi.Mode().Perm()
	}
	s.raw = b
	if len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, s.root); err != nil {
			return nil, fmt.Errorf("%s: %w", s.path, err)
		}
	}
	return s, nil
}

// save writes the settings atomically, after copying the previous file to
// settings.json.cmem-backup.
func (s *settings) save() error {
	compact, err := marshal(s.root)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	if bytes.Equal(out.Bytes(), s.raw) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if s.raw != nil {
		if err := os.WriteFile(s.path+".cmem-backup", s.raw, s.mode); err != nil {
			return err
		}
	}
	tmp := s.path + ".cmem-tmp"
	if err := os.WriteFile(tmp, out.Bytes(), s.mode); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

type hookCmd struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}

// hookEntry is one {matcher, hooks} group; other fields are kept as they are.
type hookEntry = *object

type found struct {
	event, command string
	version        int
}

// cmemHooks lists the cmem hook commands in the settings.
func (s *settings) cmemHooks() ([]found, error) {
	hooks, err := s.root.child("hooks")
	if err != nil {
		return nil, err
	}
	var out []found
	for _, ev := range hooks.keys {
		var groups []hookEntry
		if err := json.Unmarshal(hooks.vals[ev], &groups); err != nil {
			continue
		}
		for _, g := range groups {
			var cmds []map[string]any
			if raw, ok := g.vals["hooks"]; !ok || json.Unmarshal(raw, &cmds) != nil {
				continue
			}
			for _, c := range cmds {
				cmd, _ := c["command"].(string)
				if !cmemHookCommand.MatchString(cmd) {
					continue
				}
				v := 0
				if m := integrationArg.FindStringSubmatch(cmd); m != nil {
					v, _ = strconv.Atoi(m[1])
				}
				out = append(out, found{ev, cmd, v})
			}
		}
	}
	return out, nil
}

// removeCmemHooks drops every cmem hook command, and any group or event
// left empty by that. It returns how many commands it removed.
func (s *settings) removeCmemHooks() (int, error) {
	hooks, err := s.root.child("hooks")
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, ev := range append([]string{}, hooks.keys...) {
		var groups []hookEntry
		if err := json.Unmarshal(hooks.vals[ev], &groups); err != nil {
			continue // not the shape we know: leave it alone
		}
		var keep []hookEntry
		changed := false
		for _, g := range groups {
			var cmds []json.RawMessage
			if raw, ok := g.vals["hooks"]; !ok || json.Unmarshal(raw, &cmds) != nil {
				keep = append(keep, g)
				continue
			}
			var rest []json.RawMessage
			for _, c := range cmds {
				var hc struct {
					Command string `json:"command"`
				}
				if json.Unmarshal(c, &hc) == nil && cmemHookCommand.MatchString(hc.Command) {
					removed++
					changed = true
					continue
				}
				rest = append(rest, c)
			}
			if len(rest) == len(cmds) {
				keep = append(keep, g)
				continue
			}
			if len(rest) == 0 {
				continue
			}
			if err := g.set("hooks", rest); err != nil {
				return 0, err
			}
			keep = append(keep, g)
		}
		if !changed {
			continue
		}
		if len(keep) == 0 {
			hooks.del(ev)
		} else if err := hooks.set(ev, keep); err != nil {
			return 0, err
		}
	}
	if len(hooks.keys) == 0 {
		s.root.del("hooks")
	} else if err := s.root.set("hooks", hooks); err != nil {
		return 0, err
	}
	return removed, nil
}

func (s *settings) addCmemHooks(command string) error {
	hooks, err := s.root.child("hooks")
	if err != nil {
		return err
	}
	for _, ev := range hookEvents {
		var groups []json.RawMessage
		if raw, ok := hooks.vals[ev]; ok {
			if err := json.Unmarshal(raw, &groups); err != nil {
				return fmt.Errorf("hooks.%s is not an array", ev)
			}
		}
		g := newObject()
		if err := g.set("hooks", []hookCmd{{Type: "command", Command: command, Timeout: 10}}); err != nil {
			return err
		}
		gb, err := marshal(g)
		if err != nil {
			return err
		}
		groups = append(groups, gb)
		if err := hooks.set(ev, groups); err != nil {
			return err
		}
	}
	return s.root.set("hooks", hooks)
}

// setPermission adds or removes the allow rule for the cmem CLI.
func (s *settings) setPermission(present bool) (changed bool, err error) {
	perms, err := s.root.child("permissions")
	if err != nil {
		return false, err
	}
	var allow []string
	if raw, ok := perms.vals["allow"]; ok {
		if err := json.Unmarshal(raw, &allow); err != nil {
			return false, fmt.Errorf("permissions.allow is not a list of strings")
		}
	}
	idx := -1
	for i, r := range allow {
		if r == permissionRule {
			idx = i
		}
	}
	switch {
	case present && idx < 0:
		allow = append(allow, permissionRule)
	case !present && idx >= 0:
		allow = append(allow[:idx], allow[idx+1:]...)
	default:
		return false, nil
	}
	if len(allow) == 0 {
		perms.del("allow")
	} else if err := perms.set("allow", allow); err != nil {
		return false, err
	}
	if len(perms.keys) == 0 {
		s.root.del("permissions")
		return true, nil
	}
	return true, s.root.set("permissions", perms)
}

func hookCommandLine() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	q := exe
	if strings.ContainsAny(exe, " '\"") {
		q = "'" + strings.ReplaceAll(exe, "'", `'\''`) + "'"
	}
	return fmt.Sprintf("%s hook --integration=%d", q, integrationVersion), nil
}

func integrationInstall() error {
	cmd, err := hookCommandLine()
	if err != nil {
		return err
	}
	s, err := loadSettings()
	if err != nil {
		return err
	}
	if _, err := s.removeCmemHooks(); err != nil {
		return err
	}
	if err := s.addCmemHooks(cmd); err != nil {
		return err
	}
	if _, err := s.setPermission(true); err != nil {
		return err
	}
	if err := s.save(); err != nil {
		return err
	}
	fmt.Printf("claude: installed (v%d) in %s\n  hooks %s: %s\n  permission: %s\n",
		integrationVersion, s.path, strings.Join(hookEvents, ", "), cmd, permissionRule)
	if s.raw != nil {
		fmt.Printf("  previous settings: %s.cmem-backup\n", s.path)
	}
	return nil
}

func integrationUninstall() error {
	s, err := loadSettings()
	if err != nil {
		return err
	}
	n, err := s.removeCmemHooks()
	if err != nil {
		return err
	}
	permChanged, err := s.setPermission(false)
	if err != nil {
		return err
	}
	if n == 0 && !permChanged {
		fmt.Printf("claude: not installed (%s)\n", s.path)
		return nil
	}
	if err := s.save(); err != nil {
		return err
	}
	fmt.Printf("claude: uninstalled from %s (%d hook commands, permission %s)\n  previous settings: %s.cmem-backup\n",
		s.path, n, map[bool]string{true: "removed", false: "was not set"}[permChanged], s.path)
	return nil
}

func integrationStatus() error {
	s, err := loadSettings()
	if err != nil {
		return err
	}
	hooks, err := s.cmemHooks()
	if err != nil {
		return err
	}
	want, err := hookCommandLine()
	if err != nil {
		return err
	}
	byEvent := map[string][]found{}
	for _, h := range hooks {
		byEvent[h.event] = append(byEvent[h.event], h)
	}
	state := "current"
	var notes []string
	for _, ev := range hookEvents {
		hs := byEvent[ev]
		switch {
		case len(hs) == 0:
			notes = append(notes, ev+" hook missing")
		case len(hs) > 1:
			notes = append(notes, fmt.Sprintf("%s hook registered %d times", ev, len(hs)))
		case hs[0].version < integrationVersion:
			notes = append(notes, fmt.Sprintf("%s hook is v%d", ev, hs[0].version))
		case hs[0].command != want:
			notes = append(notes, fmt.Sprintf("%s hook runs another binary: %s", ev, hs[0].command))
		}
	}
	perm, _ := s.root.child("permissions")
	var allow []string
	if perm != nil {
		json.Unmarshal(perm.vals["allow"], &allow)
	}
	hasPerm := false
	for _, r := range allow {
		hasPerm = hasPerm || r == permissionRule
	}
	if !hasPerm {
		notes = append(notes, "permission "+permissionRule+" missing")
	}
	switch {
	case len(hooks) == 0 && !hasPerm:
		state = "not installed"
	case len(notes) > 0:
		state = "outdated"
	}
	fmt.Printf("claude: %s (v%d) (%s)\n", state, integrationVersion, s.path)
	for _, n := range notes {
		fmt.Printf("  - %s\n", n)
	}
	if state != "current" {
		fmt.Println("  run: cmem integration install claude")
	}
	home, _ := os.UserHomeDir()
	skill := filepath.Join(home, ".claude", "skills", "cmem", "SKILL.md")
	if _, err := os.Stat(skill); err == nil {
		fmt.Printf("skill: installed (%s)\n", skill)
	} else {
		fmt.Printf("skill: not installed; run: gh skill install <owner>/cmem cmem --agent claude-code --scope user\n")
	}
	return nil
}
