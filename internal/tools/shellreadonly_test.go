package tools

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/blamely/blamely/internal/authorship"
)

func TestIsReadOnlyShellCommand(t *testing.T) {
	reads := []string{
		"git status",
		"git diff",
		"git --no-pager diff HEAD~1 -- src/a.go",
		"git -C C:/repos/app log --oneline -5",
		"git -c core.pager=cat show HEAD:README.md",
		"git status; git diff",
		"cd backend && git status",
		"git log --oneline | head -20",
		"git diff 2>&1",
		"git status 2>$null",
		"ls -la src",
		"cat package.json | grep version",
		"Get-Content src/app.ts | Select-Object -First 40",
		"Get-ChildItem -Recurse -Filter *.cs | Select-String TODO",
		"GIT.EXE status",
		"find . -name '*.go' -newer go.mod",
		"pwd\ngit rev-parse HEAD\n",
	}
	for _, c := range reads {
		if !isReadOnlyShellCommand(c) {
			t.Errorf("read-only, but treated as a possible write: %q", c)
		}
	}
	writes := []string{
		"",
		"git checkout -- src/a.go",
		"git stash pop",
		"git apply fix.patch",
		"git diff > changes.patch",
		"git diff --output=changes.patch",
		"git log --output changes.txt",
		"git status && npm run format",
		"cat a.txt | tee b.txt",
		"echo hi > a.txt",
		"echo $(rm a.txt)",
		"echo `rm a.txt`",
		"git status (Remove-Item a.txt)",
		"Get-ChildItem | ForEach-Object { Remove-Item $_ }",
		"Get-Content a.txt | Set-Content b.txt",
		"git status & del a.txt",
		"find . -name '*.tmp' -delete",
		"find . -name '*.go' -exec gofmt -w {} +",
		"sed -i s/a/b/ file.go",
		"npm test",
		"python gen.py",
		"gofmt -l .",
		"git",
		"git -C",
	}
	for _, c := range writes {
		if isReadOnlyShellCommand(c) {
			t.Errorf("may write, but treated as read-only: %q", c)
		}
	}
}

func TestIsReadOnlyToolCall_ShellCommands(t *testing.T) {
	if !isReadOnlyToolCall("run_in_terminal", "git status") {
		t.Errorf("run_in_terminal `git status` only reads")
	}
	if isReadOnlyToolCall("run_in_terminal", "npm run build") {
		t.Errorf("run_in_terminal `npm run build` may write")
	}
	// The command is only a shell command for a shell tool: some other tool's
	// `command` argument proves nothing about what it writes.
	if isReadOnlyToolCall("MysteryTool", "git status") {
		t.Errorf("an unknown tool keeps its baseline whatever its command says")
	}
}

// A command that provably only reads takes no baseline before it runs
// (baselineTargets), so its post-hook has nothing to tell the command's writes
// from the human's: it must not observe the disk either. Otherwise the lines
// the human saved a moment before `git status` are diffed against HEAD and
// handed to the agent. Every agent whose pre-hook fires for its shell tool is
// covered here.
func TestReadOnlyShellCommand_CreditsNobody(t *testing.T) {
	cases := []struct {
		name, tool, tag, arg string
		record               func(io.Reader) error
	}{
		{"codex", "shell_command", "codex", "command", RecordCodexFromStdin},
		{"codex cmd", "exec_command", "codex", "cmd", RecordCodexFromStdin},
		{"gemini", "run_shell_command", "gemini", "command", RecordGeminiFromStdin},
		{"copilot", "run_in_terminal", "copilot", "command", RecordCopilotFromStdin},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateHome(t)
			repo, abs := gitRepoWithFile(t, "a.go", "l1\nl2\nl3\n")
			payload := func(command string) []byte {
				b, _ := json.Marshal(map[string]any{
					"cwd":        repo,
					"tool_name":  tc.tool,
					"tool_input": map[string]any{tc.arg: command},
				})
				return b
			}
			hook := func(command string, write func()) {
				t.Helper()
				if err := CaptureBaselineFromStdin(bytes.NewReader(payload(command))); err != nil {
					t.Fatal(err)
				}
				if write != nil {
					write()
				}
				if err := tc.record(bytes.NewReader(payload(command))); err != nil {
					t.Fatalf("record: %v", err)
				}
			}

			// The human saves two lines, and the agent looks at the work tree.
			if err := os.WriteFile(abs, []byte("l1\nl2\nl3\nhuman4\nhuman5\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			hook("git status", nil)
			for ln, a := range authorsByLine(t, abs) {
				if a.Type == authorship.AI {
					t.Errorf("line %d = %+v: a read-only command was credited with the human's lines", ln, a)
				}
			}

			// A command that can write is still credited with what it writes,
			// and only that.
			hook("python3 gen.py", func() {
				if err := os.WriteFile(abs, []byte("l1\nl2\nl3\nhuman4\nhuman5\nai6\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			})
			got := authorsByLine(t, abs)
			if a := got[6]; a.Type != authorship.AI || a.Tool != tc.tag {
				t.Errorf("line 6 = %+v, want AI/%s", a, tc.tag)
			}
			for _, ln := range []int{4, 5} {
				if a := got[ln]; a.Type == authorship.AI {
					t.Errorf("line %d = %+v, want Human", ln, a)
				}
			}
		})
	}
}
