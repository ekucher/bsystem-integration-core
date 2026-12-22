// Command guardmigrations is a Claude Code PreToolUse hook that refuses an
// edit to a migration already on the default branch.
//
// Why this exists: migrations run in filename order at every startup and are
// additive. Editing one that has shipped leaves databases that report the same
// schema level and hold different schemas. The platform notices that only at
// startup, as a logged error and a metric, because by then refusing to start
// would be worse. This moves the notice to the moment of the edit.
//
// A migration that exists only on the current branch has shipped nowhere, so
// it stays editable. "Shipped" means present on origin/main, or on HEAD when
// there is no origin/main to ask.
//
// It sees the Edit and Write tools only. A shell command that rewrites a file
// is not inspected; review and the drift report still cover that.
//
// The hook is registered in .claude/settings.json. It answers with a JSON
// decision and exit status 0 rather than exit status 2, because `go run`
// reports every failing program as status 1, which Claude Code does not treat
// as a refusal.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

const migrationsDir = "internal/platformdb/migrations"

type hookInput struct {
	CWD       string `json:"cwd"`
	ToolInput struct {
		FilePath string `json:"file_path"`
	} `json:"tool_input"`
}

type hookDecision struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason"`
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "guardmigrations:", err)
		os.Exit(1)
	}
}

func run(in io.Reader, out io.Writer) error {
	reason := ""
	var input hookInput
	if err := json.NewDecoder(in).Decode(&input); err != nil {
		// Not knowing the target is not permission to write to it.
		reason = fmt.Sprintf("The migration guard could not read the hook payload (%v), so it cannot tell whether this edit touches a shipped migration.", err)
	} else {
		reason = refusal(input.CWD, input.ToolInput.FilePath)
	}
	if reason == "" {
		// Silence is "no opinion": the normal permission flow continues.
		return nil
	}
	return json.NewEncoder(out).Encode(map[string]hookDecision{
		"hookSpecificOutput": {
			HookEventName:            "PreToolUse",
			PermissionDecision:       "deny",
			PermissionDecisionReason: reason,
		},
	})
}

// refusal returns why the edit is refused, or "" when it is not.
func refusal(cwd, file string) string {
	if file == "" {
		return ""
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(cwd, file)
	}
	file = filepath.Clean(file)
	dir := filepath.Dir(file)
	// A symlinked directory must not be a way around the path comparison.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	name := filepath.Base(file)

	// Case-insensitive throughout: on Windows and macOS a differently cased
	// path is the same file.
	slashed := strings.ToLower(filepath.ToSlash(dir))
	if !strings.HasSuffix(slashed, "/"+migrationsDir) || !strings.EqualFold(path.Ext(name), ".sql") {
		return ""
	}

	base, shipped, err := shippedMigrations(dir)
	if err != nil {
		return fmt.Sprintf("The migration guard could not list shipped migrations (%v), so it cannot tell whether %s is one of them. Fix that, or ask the owner to make this edit.", err, name)
	}
	for _, existing := range shipped {
		if strings.EqualFold(existing, name) {
			return fmt.Sprintf("%s is already on %s and may have been applied to a database. Editing it would leave databases that report the same schema level with different schemas. Add a new migration with the next number instead; see \"Adding a migration\" in docs/DEVELOPMENT.md.", existing, base)
		}
	}
	return ""
}

// shippedMigrations asks the repository that holds dir, not the session's
// project directory, so that a worktree is judged by its own repository.
func shippedMigrations(dir string) (base string, names []string, err error) {
	base = "origin/main"
	if exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", base+"^{commit}").Run() != nil {
		base = "HEAD"
	}
	out, err := exec.Command("git", "-C", dir, "ls-tree", "--full-tree", "--name-only", "-z", base, migrationsDir+"/").Output()
	if err != nil {
		return base, nil, fmt.Errorf("git ls-tree %s: %w", base, err)
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		if entry != "" {
			names = append(names, path.Base(entry))
		}
	}
	if len(names) == 0 {
		// The directory has moved or the listing is broken. Either way an
		// empty list would allow every edit.
		return base, nil, fmt.Errorf("%s has no files under %s", base, migrationsDir)
	}
	return base, names, nil
}
