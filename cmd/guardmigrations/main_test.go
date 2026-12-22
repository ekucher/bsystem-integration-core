package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)
	if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func write(t *testing.T, file, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// repository has 001 on origin/main and 002 committed on the branch only.
func repository(t *testing.T, withRemote bool) string {
	t.Helper()
	root := t.TempDir()
	git(t, root, "init", "-q")
	write(t, filepath.Join(root, migrationsDir, "001_init.sql"), "SELECT 1;")
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "one")
	if withRemote {
		git(t, root, "update-ref", "refs/remotes/origin/main", "HEAD")
	}
	write(t, filepath.Join(root, migrationsDir, "002_branch.sql"), "SELECT 2;")
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "two")
	return root
}

func decide(t *testing.T, cwd, file string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"cwd":        cwd,
		"tool_name":  "Edit",
		"tool_input": map[string]string{"file_path": file},
	})
	if err != nil {
		t.Fatal(err)
	}
	return decision(t, payload)
}

func decision(t *testing.T, payload []byte) string {
	t.Helper()
	var out bytes.Buffer
	if err := run(bytes.NewReader(payload), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() == 0 {
		return ""
	}
	var answer struct {
		Output hookDecision `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		t.Fatalf("output is not the JSON Claude Code reads: %v\n%s", err, out.String())
	}
	if answer.Output.HookEventName != "PreToolUse" || answer.Output.PermissionDecisionReason == "" {
		t.Fatalf("incomplete decision: %s", out.String())
	}
	return answer.Output.PermissionDecision
}

func TestOnlyShippedMigrationsAreRefused(t *testing.T) {
	root := repository(t, true)
	dir := filepath.Join(root, migrationsDir)

	for _, tc := range []struct {
		name, cwd, file, want string
	}{
		{"shipped", root, filepath.Join(dir, "001_init.sql"), "deny"},
		{"shipped, relative path", root, migrationsDir + "/001_init.sql", "deny"},
		{"shipped, relative to a subdirectory", filepath.Join(root, "internal"), "platformdb/migrations/001_init.sql", "deny"},
		{"shipped, through dot segments", root, dir + "/../migrations/001_init.sql", "deny"},
		{"shipped, different case", root, filepath.Join(dir, "001_INIT.SQL"), "deny"},
		{"on this branch only", root, filepath.Join(dir, "002_branch.sql"), ""},
		{"new file", root, filepath.Join(dir, "003_new.sql"), ""},
		{"not SQL", root, filepath.Join(dir, "README.md"), ""},
		{"same name elsewhere", root, filepath.Join(root, "testdata", "001_init.sql"), ""},
		{"no path", root, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := decide(t, tc.cwd, tc.file); got != tc.want {
				t.Errorf("decision %q, want %q", got, tc.want)
			}
		})
	}
}

func TestADeletedShippedMigrationCannotBeRecreated(t *testing.T) {
	root := repository(t, true)
	file := filepath.Join(root, migrationsDir, "001_init.sql")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if got := decide(t, root, file); got != "deny" {
		t.Errorf("decision %q, want deny", got)
	}
}

func TestASymlinkedDirectoryIsNotAWayAround(t *testing.T) {
	root := repository(t, true)
	link := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Symlink(filepath.Join(root, migrationsDir), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got := decide(t, root, filepath.Join(link, "001_init.sql")); got != "deny" {
		t.Errorf("decision %q, want deny", got)
	}
}

func TestWithoutARemoteTheCurrentCommitIsTheBaseline(t *testing.T) {
	root := repository(t, false)
	if got := decide(t, root, filepath.Join(root, migrationsDir, "002_branch.sql")); got != "deny" {
		t.Errorf("decision %q, want deny", got)
	}
}

func TestWhatCannotBeCheckedIsRefused(t *testing.T) {
	outside := t.TempDir()
	file := filepath.Join(outside, migrationsDir, "001_init.sql")
	write(t, file, "SELECT 1;")
	if got := decide(t, outside, file); got != "deny" {
		t.Errorf("outside a repository: decision %q, want deny", got)
	}
	if got := decision(t, []byte("not json")); got != "deny" {
		t.Errorf("unreadable payload: decision %q, want deny", got)
	}
}

// The constant names a directory in this repository. If the migrations move,
// the guard would stop matching anything and nobody would be told.
func TestTheGuardedDirectoryHoldsThisRepositorysMigrations(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", migrationsDir, "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations under %s (%v); update migrationsDir", migrationsDir, err)
	}
}

func TestTheHookIsRegistered(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatalf("settings.json: %v", err)
	}
	for _, group := range settings.Hooks["PreToolUse"] {
		for _, hook := range group.Hooks {
			if group.Matcher == "Edit|Write" && hook.Command == "go" && strings.Contains(strings.Join(hook.Args, " "), "./cmd/guardmigrations") {
				return
			}
		}
	}
	t.Error("settings.json does not run guardmigrations before Edit and Write")
}
