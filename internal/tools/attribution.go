package tools

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/blamely/blamely/internal/authorship"
	"github.com/blamely/blamely/internal/gitutil"
)

// CaptureBaselineFromStdin handles a PreToolUse hook (`blamely record <tool> --pre`):
// it snapshots the target file's CURRENT content as the pre-edit baseline, so the
// matching PostToolUse `record` diffs the agent's write against the true pre-edit
// state even for a file the editor never had open (Decision B fallback). Flag-gated
// and best-effort; tool-agnostic (reads the file path from the common hook shapes).
// Tools that name their files elsewhere — apply_patch in the patch body, VS Code's
// multi_replace_string_in_file in replacements[] — get a baseline per named file.
func CaptureBaselineFromStdin(r io.Reader) error {
	if !authorship.Enabled() {
		return nil
	}
	raw, err := readHookPayload(r)
	if err != nil {
		return nil // best-effort: a pre-hook must never block the tool
	}
	env, err := parseHookEnvelope(raw)
	if err != nil {
		return nil
	}
	for _, capture := range markBaselineTargets(env) {
		capture()
	}
	return nil
}

// markBaselineTargets marks everything the hook's tool calls are about to
// write, and returns for each target the func that takes its baseline and
// clears its mark, in order.
//
// Every target is marked before the first baseline is taken. This process can
// be stopped at any point (see RunPreHook), and a target it never reached must
// look unfinished to its post-hook, not untouched: with no mark, that post-hook
// diffs the file against HEAD (see baselineMissed).
//
// A batched pre-hook (the Copilot agent runtime's toolCalls) covers several
// calls; the repo-wide snapshot is taken at most once for all of them.
func markBaselineTargets(env hookEnvelope) (captures []func()) {
	repoWideMarked := false
	for _, c := range env.toolCalls() {
		files, repoWide := baselineTargets(env.Cwd, c.Name, c.Input)
		for _, fp := range files {
			done := beginFileBaseline(fp)
			captures = append(captures, func() {
				captureBaselineIfUntracked(fp)
				done()
			})
		}
		if repoWide && !repoWideMarked {
			repoWideMarked = true
			done := beginRepoSnapshot(env.Cwd)
			captures = append(captures, func() {
				captureShellBaselines(env.Cwd)
				done()
			})
		}
	}
	return captures
}

// baselineTargets is what one tool call is about to write: the files it names,
// or repoWide when it names none we can read.
func baselineTargets(cwd, toolName string, input json.RawMessage) (files []string, repoWide bool) {
	var in struct {
		FilePathSnake string `json:"file_path"`
		FilePathCamel string `json:"filePath"`
		Path          string `json:"path"`
		Command       string `json:"command"`
	}
	_ = json.Unmarshal(input, &in)
	if isReadOnlyToolCall(toolName, in.Command) {
		// Nothing will be written. A baseline taken now is stale by the time
		// the agent does write — the write's own pre-hook takes a fresh one —
		// and resolving it costs git processes on every read the agent makes.
		return nil, false
	}
	abs := func(fp string) string {
		if !filepath.IsAbs(fp) && cwd != "" {
			return filepath.Join(cwd, fp)
		}
		return fp
	}
	if paths := multiFileTargets(toolName, input); len(paths) > 0 {
		for _, fp := range paths {
			files = append(files, abs(fp))
		}
		return files, false
	}
	fp := firstNonEmpty(in.FilePathSnake, in.FilePathCamel, in.Path)
	if fp == "" {
		// The call names no target file we can read — a shell command, which may
		// write anything, or a tool (or argument spelling) this version has never
		// seen. Its post-hook attributes it by observing the disk, so snapshot
		// every dirty file the working log does not yet describe; otherwise that
		// first observation diffs against HEAD and claims the human's uncommitted
		// lines too. apply_patch still falls back to HEAD at record time (paths
		// live in the patch body): documented gap.
		return nil, true
	}
	return []string{abs(fp)}, false
}

// baselineMissed reports whether the pre-hook that was to take absPath's
// baseline started and did not finish. It then does that pre-hook's work after
// the fact: the file as it stands, the agent's edit included, becomes what the
// working log knows, all of it Human. Recording the edit instead would diff an
// untracked file against HEAD, or a tracked one against its last recorded
// state, and credit the agent with every line the human wrote in between.
func baselineMissed(absPath string) bool {
	if !fileBaselineIncomplete(absPath) {
		return false
	}
	captureBaselineIfUntracked(absPath)
	return true
}

// readOnlyToolNames are agent tools that name a file or directory but never
// write it: VS Code Copilot's read_file/list_dir, the Copilot CLI's view, Gemini's
// read_file/read_many_files/list_directory, and the generic read/ls shapes. Only
// names known to read are listed — an unknown tool keeps taking its baseline.
var readOnlyToolNames = map[string]bool{
	"read_file": true, "list_dir": true, "view": true, "read": true, "ls": true,
	"read_many_files": true, "list_directory": true,
	// Search, fetch and bookkeeping tools (Copilot agent runtime, Claude, Gemini).
	// Listing them matters more now that an unknown tool is attributed by
	// observing the disk: a read misfiled as a possible write costs a `git
	// status` and could credit a file the human saved in that same instant.
	"grep": true, "glob": true, "search": true, "find": true,
	"web_fetch": true, "webfetch": true, "fetch": true, "web_search": true, "websearch": true,
	"ask_user": true, "report_intent": true, "think": true,
	"update_todo": true, "todo_write": true, "todowrite": true,
	// VS Code's agent host calls this at the start of every chat to set its
	// title. Unlisted, it went down the disk path and showed in `blamely doctor`
	// as an unrecognised payload on every machine running Copilot Chat.
	"rename_chat": true,
	// The rest of VS Code Copilot's tools that cannot write a file, by the names
	// the model calls them (the ToolName table in the Copilot Chat extension).
	// None of them names a file in file_path/filePath/path, so each one took the
	// repo-wide snapshot before it ran and a `git status` after: a search cost
	// more git processes than an edit. grep_search alone is most of what an
	// agent does while it reads a codebase.
	"grep_search": true, "file_search": true, "semantic_search": true,
	"search_workspace_symbols": true, "test_search": true, "tool_search": true,
	"read_project_structure": true, "view_image": true,
	"get_errors": true, "get_changed_files": true, "get_vscode_api": true,
	"read_notebook_cell_output": true,
	"fetch_webpage":             true, "github_repo": true, "github_text_search": true,
	"get_terminal_output": true, "terminal_selection": true, "terminal_last_command": true,
	"kill_terminal": true, "get_task_output": true,
	"manage_todo_list": true, "switch_agent": true, "skill": true,
	"resolve_memory_file_uri": true,
	"vscode_get_confirmation": true, "vscode_get_confirmation_with_options": true,
	"vscode_get_terminal_confirmation": true,
	// Subagents that only search and read.
	"search_subagent": true, "explore_subagent": true,
	// Browser tools act on a page, not on the work tree. (run_playwright_code
	// runs arbitrary code and stays unlisted.)
	"open_browser_page": true, "navigate_page": true, "read_page": true,
	"screenshot_page": true, "click_element": true, "hover_element": true,
	"drag_element": true, "type_in_page": true, "handle_dialog": true,
}

// isReadOnlyToolCall reports whether a tool call only reads. str_replace_editor is
// both an editor and a viewer; its command says which. A shell tool only reads
// when its command provably does (isReadOnlyShellCommand).
func isReadOnlyToolCall(toolName, command string) bool {
	n := strings.ToLower(toolName)
	if n == "str_replace_editor" {
		return strings.EqualFold(command, "view")
	}
	if shellToolNames[n] {
		return isReadOnlyShellCommand(command)
	}
	return readOnlyToolNames[n]
}

// multiFileTargets returns the files a tool call will write when they are not in
// a top-level path field: every `*** Update/Delete File:` of an apply_patch body,
// and every replacements[].filePath of multi_replace_string_in_file. Without a
// baseline for each, their first record diffs against HEAD and claims every
// uncommitted line in the file — the human's included — for the agent.
// (*** Add File targets are new, so there is nothing to snapshot.)
func multiFileTargets(toolName string, input json.RawMessage) []string {
	n := strings.ToLower(toolName)
	switch {
	case n == "multi_replace_string_in_file":
		var in struct {
			Replacements []struct {
				FilePath string `json:"filePath"`
			} `json:"replacements"`
		}
		if json.Unmarshal(input, &in) != nil {
			return nil
		}
		seen := map[string]bool{}
		var out []string
		for _, r := range in.Replacements {
			if r.FilePath != "" && !seen[r.FilePath] {
				seen[r.FilePath] = true
				out = append(out, r.FilePath)
			}
		}
		return out
	case isPatchCall(n, input):
		body, _ := patchEnvelope(input)
		var out []string
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimRight(line, "\r")
			for _, prefix := range []string{"*** Update File: ", "*** Delete File: "} {
				if strings.HasPrefix(line, prefix) {
					if p := strings.TrimSpace(strings.TrimPrefix(line, prefix)); p != "" {
						out = append(out, p)
					}
				}
			}
		}
		return out
	}
	return nil
}

// captureBaselineIfUntracked snapshots absPath's current content as its pre-edit
// baseline, but only while Attribution isn't tracking the file yet — which is
// exactly the "a file the editor never had open" case the pre-hook exists for.
//
// The guard matters: for a file that DOES have a working log, the stored baseline
// is what its current line attributions describe. Overwriting it with today's
// content strands those line numbers, and a subsequent commit can then read the
// user's own lines off a shifted mapping and mark them AI. That failure once got
// PreToolUse switched off for Claude; the guard removes the hazard rather than
// the hook.
//
// A tracked file whose content has moved on since its log was last written
// (wl.BlobSHA) changed without anyone recording it — typing the editor plugin
// missed, or wrote under a path the CLI does not read. Those lines are recorded
// as Human here, before the agent writes; otherwise the agent's RecordEdit diffs
// from the stale state and claims them, the inversion of "an unobserved line is
// Human". RecordEditIn diffs from the stored baseline, so the line mapping stays
// intact.
func captureBaselineIfUntracked(absPath string) {
	ctx, ok := authorship.ResolveContext(absPath)
	if !ok {
		return
	}
	captureBaselineIfUntrackedIn(ctx, absPath)
}

// captureBaselineIfUntrackedIn is captureBaselineIfUntracked for a caller that
// already resolved the file's Context.
func captureBaselineIfUntrackedIn(ctx authorship.Context, absPath string) {
	if wl, err := authorship.LoadWorkingLog(ctx.RepoRoot, ctx.Branch, ctx.BaseSHA, ctx.RelPath); err == nil && wl != nil {
		if data, err := os.ReadFile(absPath); err == nil && wl.BlobSHA != "" && sha256Hex(data) != wl.BlobSHA {
			_, _ = authorship.RecordEditIn(ctx, absPath, authorship.HumanAuthor())
		}
		return
	}
	_ = authorship.CaptureBaselineIn(ctx, absPath)
}

// maxShellBaselineFiles caps how many pre-command baselines one shell command
// snapshots. Past that the working tree is mid-rebase / mid-checkout rather than
// mid-authoring, and the reads would cost more than the attribution is worth.
const maxShellBaselineFiles = 60

// captureShellBaselines snapshots the pre-command content of every changed source
// file that Attribution is NOT yet tracking, for each repo under cwd.
//
// Without it, the FIRST observation of a file diffs against HEAD — so a shell
// write claims every uncommitted change the file had accumulated, including lines
// the user typed by hand, and the user's own work commits as AI. That is the exact
// inversion of the product's rule (an unobserved line is Human), so the pre-edit
// snapshot is what keeps a shell write's claim honest.
//
// A file that already HAS a working log is skipped: its stored baseline is what
// its current attributions describe, and overwriting that would strand their line
// numbers. Committed files are covered by the post-commit seed, which writes both
// a log and a baseline — so in practice this fills the gap for files no commit has
// noted yet (new files, and files whose uncommitted edits nobody observed).
func captureShellBaselines(cwd string) {
	if !authorship.Enabled() || cwd == "" {
		return
	}
	for _, loc := range locateRepos(cwd) {
		files := changedSourceFiles(loc.Toplevel)
		if len(files) == 0 || len(files) > maxShellBaselineFiles {
			continue
		}
		// Every file here belongs to this repo (git status named it), so the one
		// Location serves all of them. Resolving each file on its own asked git
		// four questions per file, all with the same answers.
		for _, rel := range files {
			abs := filepath.Join(loc.Toplevel, rel)
			if ctx, ok := authorship.ContextAt(loc, abs); ok {
				captureBaselineIfUntrackedIn(ctx, abs)
			}
		}
	}
}

// locateRepos is gitutil.DiscoverRepos that also resolves each repo's Location.
// A cwd that is a work tree's root — where an agent normally runs — is located
// directly, sparing the process DiscoverRepos would spend finding the root that
// Locate reports anyway.
func locateRepos(cwd string) []gitutil.Location {
	if _, err := os.Lstat(filepath.Join(cwd, ".git")); err == nil {
		if loc := gitutil.Locate(cwd); loc.Toplevel != "" {
			return []gitutil.Location{loc}
		}
	}
	var out []gitutil.Location
	for _, root := range gitutil.DiscoverRepos(cwd) {
		if loc := gitutil.Locate(root); loc.Toplevel != "" {
			out = append(out, loc)
		}
	}
	return out
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// captureAuthorship mirrors a recorded edit into the Attribution working log (the
// pre-edit-baseline + diff engine in internal/authorship). It is:
//   - gated behind authorship.Enabled() (a no-op when disabled);
//   - best-effort and silent — a working-log failure must never affect the host
//     tool (this runs inside a PostToolUse hook);
//   - daemon-independent — it writes the working-log file directly, so call it
//     BEFORE any daemon POST so capture survives a down/unreachable daemon.
//
// author is derived from (tool, genType): an empty tool or a human gen_type
// (typing, copypaste) is Human; anything else is the AI tool.
func captureAuthorship(repoPath, rel, tool, genType, model string) {
	if !authorship.Enabled() || repoPath == "" || rel == "" {
		return
	}
	abs := filepath.Join(repoPath, rel)
	if baselineMissed(abs) {
		return
	}
	_, _ = authorship.RecordEdit(abs, captureAuthor(tool, genType, model))
}

// captureShellWrite is captureAuthorship for a shell command's write, and also
// returns the 1-based numbers of the lines the write changed. ok is false when
// nothing was captured (Attribution disabled, or the working log could not be
// written); the caller then keeps reporting the whole file, as before.
func captureShellWrite(repoPath, rel, tool, genType, model string) (added []int, ok bool) {
	if !authorship.Enabled() || repoPath == "" || rel == "" {
		return nil, false
	}
	_, added, err := authorship.RecordEditAdded(filepath.Join(repoPath, rel), captureAuthor(tool, genType, model))
	if err != nil {
		return nil, false
	}
	return added, true
}

// captureAuthorshipAt is captureAuthorship for a hook that already located the
// file (gitutil.Locate), sparing the git calls RecordEdit would repeat. It takes
// the shortcut only when the repo IS the work tree (RepoID == Toplevel, i.e. not a
// linked worktree); otherwise it calls captureAuthorship unchanged, so the file
// the working log describes is the same either way.
func captureAuthorshipAt(loc gitutil.Location, absPath, repoPath, rel, tool, genType, model string) {
	if !authorship.Enabled() || repoPath == "" || rel == "" {
		return
	}
	// Asked once, here: the answer consumes the mark, so the fallback below must
	// not go through captureAuthorship and ask again.
	if baselineMissed(absPath) {
		return
	}
	if loc.Toplevel == "" || loc.RepoID != repoPath || filepath.Clean(loc.Toplevel) != filepath.Clean(repoPath) {
		_, _ = authorship.RecordEdit(filepath.Join(repoPath, rel), captureAuthor(tool, genType, model))
		return
	}
	ctx, ok := authorship.ContextAt(loc, absPath)
	if !ok {
		return
	}
	_, _ = authorship.RecordEditIn(ctx, absPath, captureAuthor(tool, genType, model))
}

// captureAuthor is the working-log author for (tool, genType): an empty tool or
// a human gen_type (typing, copypaste) is Human; anything else is the AI tool.
func captureAuthor(tool, genType, model string) authorship.Author {
	if tool == "" || genType == "human" {
		return authorship.HumanAuthor()
	}
	return authorship.Author{Type: authorship.AI, Tool: tool, GenType: genType, Model: model}
}
