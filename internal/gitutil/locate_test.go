package gitutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Locate must return exactly what RepoID, Toplevel and HeadSHA return one by
// one — they key the working log (<branch>/<base_sha>/…) and the edits table, so
// any drift would file the same edit somewhere else.
func TestLocate_MatchesSeparateCalls(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "a\n")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unborn := initRepo(t) // no commit yet: the combined call fails on HEAD
	if err := os.WriteFile(filepath.Join(unborn, "c.txt"), []byte("c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "linked")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v\n%s", err, out)
	}

	cases := map[string]string{
		"committed file":         filepath.Join(repo, "a.txt"),
		"untracked file in sub":  filepath.Join(repo, "sub", "b.txt"),
		"not yet written":        filepath.Join(repo, "sub", "new.txt"),
		"repo root dir":          repo,
		"unborn repo":            filepath.Join(unborn, "c.txt"),
		"linked worktree":        filepath.Join(wt, "a.txt"),
		"outside any repository": filepath.Join(t.TempDir(), "x.txt"),
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			var want Location
			want.RepoID, _ = RepoID(p)
			if top, ok := Toplevel(p); ok {
				want.Toplevel = top
				want.HeadSHA = HeadSHA(top)
				_, want.PrefixDir = locateDir(p)
				want.Prefix, want.PrefixKnown = showPrefix(want.PrefixDir)
			}
			got := Locate(p)
			// GitDir rides along on the combined call only; when it is there it
			// must be what GitDir answers on its own (a linked worktree's differs
			// from the common dir).
			if got.GitDir != "" && got.GitDir != GitDir(want.Toplevel) {
				t.Errorf("Locate(%s).GitDir = %q, GitDir() = %q", p, got.GitDir, GitDir(want.Toplevel))
			}
			if name != "unborn repo" && name != "outside any repository" && got.GitDir == "" {
				t.Errorf("Locate(%s) left GitDir empty", p)
			}
			got.GitDir = ""
			if got != want {
				t.Errorf("Locate(%s)\n got  %+v\n want %+v", p, got, want)
			}
		})
	}
}

// A hook that called Memoize asks git for the git dir and the branch once, not
// once per file: Locate supplies the first, and the first BranchName the second.
func TestMemoize_AnswersWithoutGit(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "a\n")
	wantDir, wantBranch := GitDir(repo), BranchName(repo)

	Memoize()
	t.Cleanup(StopMemoizing)
	loc := Locate(repo)
	if got := BranchName(loc.Toplevel); got != wantBranch {
		t.Fatalf("BranchName = %q, want %q", got, wantBranch)
	}
	// With git gone from PATH, only remembered answers can come back.
	t.Setenv("PATH", t.TempDir())
	if got := GitDir(loc.Toplevel); got != wantDir {
		t.Errorf("GitDir after Locate = %q, want %q (remembered)", got, wantDir)
	}
	if got := BranchName(loc.Toplevel); got != wantBranch {
		t.Errorf("BranchName = %q, want %q (remembered)", got, wantBranch)
	}
}

// Without Memoize every call asks git again, so a long-lived process sees a
// checkout.
func TestBranchName_NotRememberedByDefault(t *testing.T) {
	repo := initRepo(t)
	commitFile(t, repo, "a.txt", "a\n")
	before := BranchName(repo)
	if out, err := exec.Command("git", "-C", repo, "checkout", "-q", "-b", "other").CombinedOutput(); err != nil {
		t.Fatalf("checkout: %v\n%s", err, out)
	}
	if got := BranchName(repo); got != "other" || got == before {
		t.Errorf("BranchName after checkout = %q, want other", got)
	}
}
