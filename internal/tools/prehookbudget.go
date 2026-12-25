package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/blamely/blamely/internal/config"
)

// A PreToolUse hook stands between the agent and its tool: the tool does not run
// until the hook returns. Nothing the hook does is worth holding the agent up
// for, so its work is given a budget, and when the budget runs out the hook
// stops and lets the tool go ahead.
//
// The budget sits below the 30 seconds an agent host allows a hook by default.
// Past that the host kills the process itself, mid-write and with an error in
// its log; stopping first is the same outcome minus the damage. What is lost is
// the pre-edit baseline, and the post-hook is told so (see beginRepoSnapshot).

// DefaultPreHookBudget is how long a pre-hook may work before the tool is let
// through without it.
const DefaultPreHookBudget = 20 * time.Second

// preHookBudgetEnv overrides DefaultPreHookBudget (a Go duration, e.g. "8s").
// For a host configured with a shorter hook timeout, and for tests.
const preHookBudgetEnv = "BLAMELY_PREHOOK_BUDGET"

// PreHookBudget is the budget in effect.
func PreHookBudget() time.Duration {
	if v := os.Getenv(preHookBudgetEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return DefaultPreHookBudget
}

// RunPreHook runs capture, the body of a pre-hook, for at most budget. It
// returns false if the budget ran out first; capture is then still running and
// the caller is expected to exit, which ends it. Working logs and baselines are
// written to a temporary file and renamed, so stopping there leaves each one
// either as it was or complete. A panic in capture is reported on stderr and
// counts as finished: a pre-hook that crashed would exit non-zero, which an
// agent host reads as "deny this tool call".
func RunPreHook(budget time.Duration, capture func()) (finished bool) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "blamely record --pre: %v\n", r)
			}
		}()
		capture()
	}()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// ---------------------------------------------------------------------------
// The mark a repo-wide snapshot leaves while it runs.
//
// A shell command, or a tool this version cannot read, is attributed after the
// fact by diffing the disk. That diff is only the agent's work if the pre-hook
// finished snapshotting the work tree first. When it did not — the budget ran
// out, or the host killed it — the first observation of a file diffs against
// HEAD instead, and every uncommitted line the human wrote in it is credited to
// the agent. So the snapshot marks its start, clears the mark when it is done,
// and a post-hook that still finds the mark credits nobody (see
// recordShellWritesIn): an unobserved line is Human.
// ---------------------------------------------------------------------------

// snapshotMarkMaxAge is how long a leftover mark is believed. It only has to
// outlive the tool call it belongs to; past this the pre-hook that left it was
// most likely killed and its tool call never ran.
const snapshotMarkMaxAge = time.Hour

// snapshotMarkDir is where the marks live.
func snapshotMarkDir() (string, error) {
	dir, err := config.BlamelyDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "prehook"), nil
}

// snapshotMarkPrefix names the marks of one cwd: pre- and post-hook of a tool
// call are handed the same cwd, and that is all they share.
func snapshotMarkPrefix(cwd string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(cwd)))
	return hex.EncodeToString(sum[:8]) + "."
}

// beginRepoSnapshot marks a repo-wide snapshot of cwd as under way and returns
// the func that clears the mark. Best-effort: without a mark the post-hook
// behaves as it always has.
func beginRepoSnapshot(cwd string) (done func()) {
	dir, err := snapshotMarkDir()
	if err != nil || cwd == "" {
		return func() {}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return func() {}
	}
	// One mark per process, so a pre-hook that finishes does not clear the mark
	// of another that is still running for a parallel tool call.
	mark := filepath.Join(dir, snapshotMarkPrefix(cwd)+strconv.Itoa(os.Getpid()))
	if err := os.WriteFile(mark, nil, 0o644); err != nil {
		return func() {}
	}
	return func() { _ = os.Remove(mark) }
}

// repoSnapshotIncomplete reports whether a repo-wide snapshot of cwd was started
// and not finished. A mark older than the budget belongs to a pre-hook that is
// gone, and is consumed here; a younger one may belong to a pre-hook still
// running for another tool call, which will clear it itself, so it is left in
// place — and still believed, because the two cannot be told apart and backing
// off is the honest mistake.
func repoSnapshotIncomplete(cwd string) bool {
	dir, err := snapshotMarkDir()
	if err != nil || cwd == "" {
		return false
	}
	marks, _ := filepath.Glob(filepath.Join(dir, snapshotMarkPrefix(cwd)+"*"))
	incomplete := false
	budget := PreHookBudget()
	for _, mark := range marks {
		info, err := os.Stat(mark)
		if err != nil {
			continue
		}
		age := time.Since(info.ModTime())
		if age > snapshotMarkMaxAge {
			_ = os.Remove(mark)
			continue
		}
		incomplete = true
		if age >= budget {
			_ = os.Remove(mark)
		}
	}
	return incomplete
}

// ---------------------------------------------------------------------------
// The same mark for a tool that names its file.
//
// An edit tool's pre-hook takes the baseline of one file. Stopped before that,
// it leaves the post-hook in the position described above: the edit would be
// diffed against HEAD. The mark is keyed by the file instead of the cwd, so one
// unfinished pre-hook does not cost a parallel edit of another file its credit.
// ---------------------------------------------------------------------------

// fileMarkKey spells absPath the same way for the pre-hook, which may see it
// before the file exists, and the post-hook, which is handed a resolved path.
func fileMarkKey(absPath string) string {
	if r, err := filepath.EvalSymlinks(absPath); err == nil {
		return r
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(absPath)); err == nil {
		return filepath.Join(dir, filepath.Base(absPath))
	}
	return filepath.Clean(absPath)
}

// beginFileBaseline marks the baseline of absPath as being taken and returns
// the func that clears the mark.
func beginFileBaseline(absPath string) (done func()) {
	if absPath == "" {
		return func() {}
	}
	return beginRepoSnapshot(fileMarkKey(absPath))
}

// fileBaselineIncomplete reports whether a pre-hook started taking absPath's
// baseline and did not finish. Marks age and are consumed as in
// repoSnapshotIncomplete.
func fileBaselineIncomplete(absPath string) bool {
	if absPath == "" {
		return false
	}
	return repoSnapshotIncomplete(fileMarkKey(absPath))
}
