package tools

import "strings"

// A shell command that only reads needs neither hook. The pre-hook's repo-wide
// snapshot and the post-hook's disk observation each cost a `git status` plus
// the lookups around it, and agents run `git status`, `git diff` and `ls`
// constantly — on a machine where a git process takes seconds, those hooks were
// the bulk of every such call.
//
// The test is deliberately narrow, because arbitrary shell cannot be parsed: a
// command counts as read-only only when every part of it is a command known to
// read, and nothing in it can redirect, substitute or group. Anything else is
// treated as a possible write, exactly as before. Erring that way is the safe
// direction twice over: a read mistaken for a write costs time, and a write
// mistaken for a read leaves its lines unobserved, which commits them as Human
// rather than crediting anyone falsely.

// readOnlyShellCommands are commands that print and never write a file, by the
// names agents use in bash, cmd and PowerShell. Lower-case, without ".exe".
var readOnlyShellCommands = map[string]bool{
	// navigation: changes the shell's directory, not a file
	"cd": true, "chdir": true, "pushd": true, "popd": true, "set-location": true, "sl": true,
	"pwd": true, "get-location": true, "gl": true,
	// listing and reading
	"ls": true, "dir": true, "get-childitem": true, "gci": true, "tree": true,
	"cat": true, "type": true, "get-content": true, "gc": true,
	"head": true, "tail": true, "wc": true, "stat": true, "file": true,
	"test-path": true, "get-item": true, "gi": true, "resolve-path": true,
	// searching
	"grep": true, "egrep": true, "fgrep": true, "rg": true, "findstr": true,
	"select-string": true, "sls": true,
	"which": true, "where": true, "where.exe": true, "get-command": true, "gcm": true,
	// shaping a pipeline's output
	"select-object": true, "select": true, "measure-object": true, "measure": true,
	"sort-object": true, "format-table": true, "ft": true, "format-list": true, "fl": true,
	"out-string": true, "out-host": true, "out-null": true, "write-output": true, "write-host": true,
	"echo": true,
	// facts about the machine
	"whoami": true, "hostname": true, "date": true, "get-date": true, "uname": true,
}

// readOnlyGitSubcommands are git subcommands that leave the work tree alone.
var readOnlyGitSubcommands = map[string]bool{
	"status": true, "diff": true, "log": true, "show": true, "blame": true,
	"rev-parse": true, "rev-list": true, "ls-files": true, "ls-tree": true,
	"describe": true, "shortlog": true, "cat-file": true, "grep": true,
	"merge-base": true, "name-rev": true, "show-ref": true, "for-each-ref": true,
	"diff-tree": true, "diff-index": true, "diff-files": true, "whatchanged": true,
	"version": true, "help": true,
}

// gitGlobalFlagsWithValue are git's global options that take the next word as
// their value, so that word is not mistaken for the subcommand.
var gitGlobalFlagsWithValue = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true,
	"--exec-path": true, "--config-env": true,
}

// harmlessRedirects are the only redirections a read-only command may carry:
// they discard output or fold stderr into stdout, and name no file.
var harmlessRedirects = []string{
	"2>&1", "2>/dev/null", "2> /dev/null", "2>$null", "2> $null",
	">/dev/null", "> /dev/null", ">$null", "> $null", "1>/dev/null", "1>$null",
}

// isReadOnlyShellCommand reports whether command can be shown to write nothing.
func isReadOnlyShellCommand(command string) bool {
	command = strings.TrimSpace(command)
	if command == "" {
		return false
	}
	for _, r := range harmlessRedirects {
		command = strings.ReplaceAll(command, r, " ")
	}
	// Whatever could redirect into a file, run a nested command, start a script
	// block or background a job ends the analysis: > < ` ( ) { } and a lone &.
	if strings.ContainsAny(command, "><`(){}") {
		return false
	}
	// Separators become one token; a single & left afterwards backgrounds a job.
	for _, sep := range []string{"&&", "||", "|", ";", "\r\n", "\n"} {
		command = strings.ReplaceAll(command, sep, "\x00")
	}
	if strings.Contains(command, "&") {
		return false
	}
	parts := 0
	for _, part := range strings.Split(command, "\x00") {
		words := strings.Fields(part)
		if len(words) == 0 {
			continue // trailing separator
		}
		if !isReadOnlyShellPart(words) {
			return false
		}
		parts++
	}
	return parts > 0
}

// isReadOnlyShellPart judges one command of a pipeline or sequence.
func isReadOnlyShellPart(words []string) bool {
	name := strings.ToLower(strings.Trim(words[0], `"'`))
	// A path to the binary (C:\Program Files\Git\cmd\git.exe would have been
	// split at the space, and so is refused, which is fine).
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if name != "where.exe" {
		name = strings.TrimSuffix(name, ".exe")
	}
	if name == "git" {
		return isReadOnlyGitCommand(words[1:])
	}
	if name == "find" {
		// find reads unless told to act on what it finds.
		for _, w := range words[1:] {
			switch strings.ToLower(w) {
			case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprint0", "-fprintf", "-fls":
				return false
			}
		}
		return true
	}
	return readOnlyShellCommands[name]
}

// isReadOnlyGitCommand judges the words after `git`.
func isReadOnlyGitCommand(args []string) bool {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		flag := args[i]
		if gitGlobalFlagsWithValue[flag] {
			i++ // its value
		}
		i++
	}
	if i >= len(args) || !readOnlyGitSubcommands[strings.ToLower(args[i])] {
		return false
	}
	for _, a := range args[i+1:] {
		// `git diff --output=patch.txt` writes a file.
		if a == "--output" || strings.HasPrefix(a, "--output=") {
			return false
		}
	}
	return true
}
