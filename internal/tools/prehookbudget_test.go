package tools

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/blamely/blamely/internal/authorship"
	"github.com/blamely/blamely/internal/gitutil"
)

// A pre-hook that cannot finish must hand the tool back, not hold it.
func TestRunPreHook_StopsAtBudget(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	finished := RunPreHook(50*time.Millisecond, func() { <-release })
	if finished {
		t.Fatalf("a capture that never returns was reported as finished")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("gave up after %s, want about the 50ms budget", took)
	}
}

func TestRunPreHook_FinishesWithinBudget(t *testing.T) {
	ran := false
	if !RunPreHook(5*time.Second, func() { ran = true }) || !ran {
		t.Errorf("a capture that returns at once must be reported as finished")
	}
}

// A panic would exit the hook with code 2, which an agent host reads as "deny
// this tool call". It must end the capture, nothing more.
func TestRunPreHook_SurvivesPanic(t *testing.T) {
	if !RunPreHook(5*time.Second, func() { panic("boom") }) {
		t.Errorf("a capture that panicked is over, not still running")
	}
}

func TestPreHookBudget_Env(t *testing.T) {
	t.Setenv(preHookBudgetEnv, "")
	if got := PreHookBudget(); got != DefaultPreHookBudget {
		t.Errorf("default budget = %s, want %s", got, DefaultPreHookBudget)
	}
	t.Setenv(preHookBudgetEnv, "8s")
	if got := PreHookBudget(); got != 8*time.Second {
		t.Errorf("budget = %s, want 8s", got)
	}
	for _, bad := range []string{"soon", "-3s", "0"} {
		t.Setenv(preHookBudgetEnv, bad)
		if got := PreHookBudget(); got != DefaultPreHookBudget {
			t.Errorf("budget for %q = %s, want the default", bad, got)
		}
	}
}

func TestRepoSnapshotMark_Lifecycle(t *testing.T) {
	isolateHome(t)
	cwd := t.TempDir()
	if repoSnapshotIncomplete(cwd) {
		t.Fatalf("no snapshot was started, so none is incomplete")
	}

	// Finished: the mark is cleared.
	beginRepoSnapshot(cwd)()
	if repoSnapshotIncomplete(cwd) {
		t.Errorf("a snapshot that finished left its mark behind")
	}

	// Started and never finished (the process was stopped): the mark stays, and
	// it is this cwd's alone.
	beginRepoSnapshot(cwd)
	if repoSnapshotIncomplete(t.TempDir()) {
		t.Errorf("a mark for one cwd was read as another's")
	}
	if !repoSnapshotIncomplete(cwd) {
		t.Fatalf("an unfinished snapshot must be reported")
	}
	// Younger than the budget, it may belong to a pre-hook still running for a
	// parallel call, so it is left for that hook to clear.
	if !repoSnapshotIncomplete(cwd) {
		t.Errorf("a young mark was consumed by the first post-hook that saw it")
	}
}

func TestRepoSnapshotMark_Ageing(t *testing.T) {
	isolateHome(t)
	cwd := t.TempDir()
	age := func(d time.Duration) {
		t.Helper()
		dir, err := snapshotMarkDir()
		if err != nil {
			t.Fatal(err)
		}
		marks, _ := filepath.Glob(filepath.Join(dir, snapshotMarkPrefix(cwd)+"*"))
		if len(marks) != 1 {
			t.Fatalf("want one mark, got %v", marks)
		}
		old := time.Now().Add(-d)
		if err := os.Chtimes(marks[0], old, old); err != nil {
			t.Fatal(err)
		}
	}

	// Older than the budget: its pre-hook is gone. Believed once, then consumed.
	beginRepoSnapshot(cwd)
	age(DefaultPreHookBudget + time.Minute)
	if !repoSnapshotIncomplete(cwd) {
		t.Errorf("an abandoned snapshot must be reported")
	}
	if repoSnapshotIncomplete(cwd) {
		t.Errorf("an abandoned mark must be consumed by the post-hook that acts on it")
	}

	// Older than any tool call: its call never ran. Not believed.
	beginRepoSnapshot(cwd)
	age(snapshotMarkMaxAge + time.Minute)
	if repoSnapshotIncomplete(cwd) {
		t.Errorf("a mark from hours ago must not make today's command Human")
	}
}

// The reason the mark exists. With no finished snapshot, the disk diff of the
// first observed command is a diff against HEAD: it would hand the agent the
// line the human had typed and not committed (TestShellWrite_WithoutBaseline_
// ClaimsPreExistingWork). Told the snapshot is incomplete, the post-hook
// credits nobody instead.
func TestShellWrite_IncompleteSnapshot_CreditsNobody(t *testing.T) {
	isolateHome(t)
	repo, abs := gitRepoWithFile(t, "app.py", "committed1\ncommitted2\n")
	if err := os.WriteFile(abs, []byte("committed1\ncommitted2\nhuman3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The pre-hook started its repo-wide snapshot and was stopped before it
	// took one.
	beginRepoSnapshot(repo)

	// The command ran anyway and appended a line.
	if err := os.WriteFile(abs, []byte("committed1\ncommitted2\nhuman3\nai4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"run_in_terminal","tool_input":{"command":"python3 gen.py"}}`, repo)
	if err := RecordCopilotFromStdin(bytes.NewReader([]byte(payload))); err != nil {
		t.Fatalf("RecordCopilotFromStdin: %v", err)
	}
	for ln, a := range authorsByLine(t, abs) {
		if a.Type == authorship.AI {
			t.Errorf("line %d = %+v: credited to the agent without a pre-command baseline", ln, a)
		}
	}

	// The work tree as it stood became the baseline, so the NEXT command, whose
	// pre-hook does finish, is credited with exactly what it writes.
	pre := fmt.Sprintf(`{"cwd":%q,"tool_name":"run_in_terminal","tool_input":{"command":"python3 gen.py"}}`, repo)
	if err := CaptureBaselineFromStdin(bytes.NewReader([]byte(pre))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("committed1\ncommitted2\nhuman3\nai4\nai5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RecordCopilotFromStdin(bytes.NewReader([]byte(payload))); err != nil {
		t.Fatalf("RecordCopilotFromStdin: %v", err)
	}
	got := authorsByLine(t, abs)
	if a := got[5]; a.Type != authorship.AI || a.Tool != "copilot" {
		t.Errorf("line 5 = %+v, want AI/copilot once the snapshot is complete again", a)
	}
	for _, ln := range []int{3, 4} {
		if a := got[ln]; a.Type == authorship.AI {
			t.Errorf("line %d = %+v, want Human: it predates the complete snapshot", ln, a)
		}
	}
}

// countingGit puts a `git` on PATH that logs each invocation and returns the
// function that reads the count. Skips where a shell script cannot stand in for
// git.
func countingGit(t *testing.T) (calls func() []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell-script git on PATH")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\necho \"$*\" >> " + logPath + "\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []string {
		data, _ := os.ReadFile(logPath)
		return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(data)), " ", "_"))
	}
}

// The pre-hook's cost must not grow with the number of changed files. It used to
// resolve each file's repo separately — four git processes a file — which is
// what turned a slow git into a pre-hook that outlasted the host's timeout.
func TestCaptureShellBaselines_GitCallsDoNotGrowWithFiles(t *testing.T) {
	isolateHome(t)
	repo, _ := gitRepoWithFile(t, "f0.go", "package a\n")
	for i := 0; i < 12; i++ {
		name := filepath.Join(repo, fmt.Sprintf("new%d.go", i))
		if err := os.WriteFile(name, []byte("package a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// As `blamely record` runs it: one process, one tool call.
	gitutil.Memoize()
	t.Cleanup(gitutil.StopMemoizing)
	calls := countingGit(t)
	payload := fmt.Sprintf(`{"cwd":%q,"tool_name":"run_in_terminal","tool_input":{"command":"npm run build"}}`, repo)
	if err := CaptureBaselineFromStdin(bytes.NewReader([]byte(payload))); err != nil {
		t.Fatal(err)
	}
	// Locate the repo, list what changed, read the branch: three, whatever the
	// file count.
	if got := calls(); len(got) > 3 {
		t.Errorf("%d git calls for 12 changed files, want 3:\n%s", len(got), strings.Join(got, "\n"))
	}
	// And the snapshot is still taken for every one of them.
	for i := 0; i < 12; i++ {
		if _, ok := storedBaseline(t, filepath.Join(repo, fmt.Sprintf("new%d.go", i))); !ok {
			t.Errorf("new%d.go has no baseline", i)
		}
	}
}

// A read must cost no git process at all, before or after.
func TestCopilotReads_RunNoGit(t *testing.T) {
	isolateHome(t)
	repo, abs := gitRepoWithFile(t, "app.py", "committed\n")
	if err := os.WriteFile(abs, []byte("committed\nhuman\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	calls := countingGit(t)
	for _, in := range []string{
		`"tool_name":"grep_search","tool_input":{"query":"TODO","isRegexp":false}`,
		`"tool_name":"file_search","tool_input":{"query":"**/*.py"}`,
		`"tool_name":"semantic_search","tool_input":{"query":"where is auth"}`,
		`"tool_name":"tool_search","tool_input":{"query":"terminal"}`,
		`"tool_name":"get_errors","tool_input":{"filePaths":[]}`,
		`"tool_name":"run_in_terminal","tool_input":{"command":"git status"}`,
		`"tool_name":"run_in_terminal","tool_input":{"command":"git --no-pager diff"}`,
	} {
		payload := fmt.Sprintf(`{"cwd":%q,%s}`, repo, in)
		if err := CaptureBaselineFromStdin(bytes.NewReader([]byte(payload))); err != nil {
			t.Fatal(err)
		}
		if err := RecordCopilotFromStdin(bytes.NewReader([]byte(payload))); err != nil {
			t.Fatal(err)
		}
	}
	if got := calls(); len(got) != 0 {
		t.Errorf("reads ran git %d times:\n%s", len(got), strings.Join(got, "\n"))
	}
}
