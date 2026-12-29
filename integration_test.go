package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testHookCmd = "/opt/bin/cmem hook --integration=1"

// existingSettings is formatted the way save writes, so that install followed
// by uninstall must give it back byte for byte.
const existingSettings = `{
  "zeta": "a && b <c>",
  "permissions": {
    "deny": [
      "Read(.env)"
    ],
    "allow": [
      "Bash(ls:*)"
    ]
  },
  "hooks": {
    "Stop": [
      {
        "matcher": "x",
        "hooks": [
          {
            "type": "command",
            "command": "notify && echo done",
            "custom": 1
          }
        ]
      }
    ],
    "PreToolUse": []
  },
  "alpha": 1.50
}
`

// useSettings points cmem at a temporary settings.json; "" creates no file.
func useSettings(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path := filepath.Join(dir, "settings.json")
	if content != "" {
		writeFile(t, path, content)
	}
	return path
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assertInstalled(t *testing.T, command string) {
	t.Helper()
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	hooks, err := s.cmemHooks()
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, h := range hooks {
		count[h.event]++
		if h.command != command {
			t.Errorf("%s runs %q, want %q", h.event, h.command, command)
		}
	}
	if len(hooks) != 2 || count["Stop"] != 1 || count["SessionEnd"] != 1 {
		t.Errorf("hooks = %v, want one Stop and one SessionEnd", hooks)
	}
	if n := strings.Count(string(s.raw), permissionRule); n != 1 {
		t.Errorf("permission rule appears %d times, want 1", n)
	}
}

func TestInstallUninstallRoundTrip(t *testing.T) {
	path := useSettings(t, existingSettings)
	if err := installClaude(testHookCmd); err != nil {
		t.Fatal(err)
	}
	assertInstalled(t, testHookCmd)
	if got := readFile(t, path+".cmem-backup"); got != existingSettings {
		t.Errorf("backup differs from the previous settings:\n%s", got)
	}
	if err := integrationUninstall(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != existingSettings {
		t.Errorf("settings changed by install + uninstall:\n%s", got)
	}
}

func TestInstallWithoutSettings(t *testing.T) {
	path := useSettings(t, "")
	if err := installClaude(testHookCmd); err != nil {
		t.Fatal(err)
	}
	assertInstalled(t, testHookCmd)
	if err := integrationUninstall(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "{}\n" {
		t.Errorf("got %q, want an empty object", got)
	}
}

func TestInstallReplacesOldHooks(t *testing.T) {
	path := useSettings(t, `{"hooks":{"Stop":[{"hooks":[
		{"type":"command","command":"'/old path/cmem' hook"},
		{"type":"command","command":"other"}]}]}}`)
	for range 2 {
		if err := installClaude(testHookCmd); err != nil {
			t.Fatal(err)
		}
	}
	assertInstalled(t, testHookCmd)
	if got := readFile(t, path); !strings.Contains(got, `"other"`) {
		t.Errorf("an unrelated hook in the same group was removed:\n%s", got)
	}
}

func TestInstallLeavesUnusableSettingsAlone(t *testing.T) {
	for name, content := range map[string]string{
		"broken JSON":         `{"hooks": `,
		"not an object":       `[]`,
		"hooks not an object": `{"hooks":[]}`,
		"event not an array":  `{"hooks":{"Stop":{}}}`,
		"allow not strings":   `{"permissions":{"allow":[1]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := useSettings(t, content)
			if err := installClaude(testHookCmd); err == nil {
				t.Error("install succeeded, want an error")
			}
			if got := readFile(t, path); got != content {
				t.Errorf("settings were changed to %q", got)
			}
		})
	}
}

func TestInstallKeepsSymlink(t *testing.T) {
	link := useSettings(t, "")
	target := filepath.Join(t.TempDir(), "dotfiles.json")
	writeFile(t, target, existingSettings)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := installClaude(testHookCmd); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("settings.json is no longer a symlink")
	}
	if !strings.Contains(readFile(t, target), testHookCmd) {
		t.Error("the symlink target was not updated")
	}
}

func TestInstallRefusesDanglingSymlink(t *testing.T) {
	link := useSettings(t, "")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing.json"), link); err != nil {
		t.Fatal(err)
	}
	if err := installClaude(testHookCmd); err == nil {
		t.Error("install succeeded, want an error")
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced")
	}
}

func TestCmemHookCommand(t *testing.T) {
	for cmd, want := range map[string]bool{
		"cmem hook":               true,
		"/usr/bin/cmem hook":      true,
		"'/my dir/cmem' hook --x": true,
		`"/my dir/cmem" hook`:     true,
		"notcmem hook":            false,
		"cmem hooks":              false,
		"cmem import":             false,
		"echo hook":               false,
	} {
		if got := cmemHookCommand.MatchString(cmd); got != want {
			t.Errorf("%q: got %v, want %v", cmd, got, want)
		}
	}
}
