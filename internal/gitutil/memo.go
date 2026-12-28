package gitutil

import (
	"sync"
	"sync/atomic"
)

// A tool hook resolves the same repo for every file it looks at: the git dir
// that holds the working logs, and the branch they are keyed by. Each lookup is
// a git process, so a hook over N changed files used to start about 4×N of them
// — 26 for six files. On a machine whose security software inspects every
// process start, where one git call takes 5–10 seconds, that is minutes per
// agent tool call.
//
// Memoize lets a process remember those answers. It is opt-in because the
// answers do change over time: a checkout moves the branch, and a re-cloned
// directory can come back as a linked worktree with a different git dir. A hook
// runs for one tool call and exits, so nothing it remembers can go stale. The
// daemon lives for weeks and must keep asking.

var (
	memoOn     atomic.Bool
	memoGitDir sync.Map // work tree root → GitDir's result
	memoBranch sync.Map // directory → BranchName's result
)

// Memoize makes GitDir and BranchName answer each directory once for the rest
// of this process. Call it only from a short-lived command.
func Memoize() { memoOn.Store(true) }

func memoLoad(m *sync.Map, key string) (string, bool) {
	if !memoOn.Load() {
		return "", false
	}
	v, ok := m.Load(key)
	if !ok {
		return "", false
	}
	return v.(string), true
}

func memoStore(m *sync.Map, key, value string) {
	if memoOn.Load() {
		m.Store(key, value)
	}
}

// StopMemoizing turns memoizing off and forgets everything. A test that turned
// it on must not leave it on for the tests that follow in the same process.
func StopMemoizing() {
	memoOn.Store(false)
	memoGitDir.Range(func(k, _ any) bool { memoGitDir.Delete(k); return true })
	memoBranch.Range(func(k, _ any) bool { memoBranch.Delete(k); return true })
}
