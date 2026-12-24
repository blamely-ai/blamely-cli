package tools

import "testing"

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
