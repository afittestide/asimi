package worktree

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/afittestide/asimi/internal/runners"
)

// recordingRunner records every command it is asked to run and returns canned
// output for commands matching a key substring. inputs holds the full
// runners.Input issued, so tests can assert on fields (ChannelID) that are
// not part of the command text.
type recordingRunner struct {
	commands []string
	inputs   []runners.Input
	outputs  map[string]runners.Output
	// failOn, when set, makes any command containing it fail with exit 1.
	failOn string
}

func (m *recordingRunner) Run(_ context.Context, input runners.Input) (runners.Output, error) {
	m.commands = append(m.commands, input.Command)
	m.inputs = append(m.inputs, input)
	if m.failOn != "" && strings.Contains(input.Command, m.failOn) {
		return runners.Output{Output: "boom", ExitCode: "1"}, nil
	}
	for sub, out := range m.outputs {
		if strings.Contains(input.Command, sub) {
			return out, nil
		}
	}
	return runners.Output{ExitCode: "0"}, nil
}

// channels returns the ChannelID of every input issued, in order.
func (m *recordingRunner) channels() []string {
	out := make([]string, 0, len(m.inputs))
	for _, in := range m.inputs {
		out = append(out, in.ChannelID)
	}
	return out
}

func (m *recordingRunner) Restart(context.Context) error        { return nil }
func (m *recordingRunner) Close(context.Context) error          { return nil }
func (m *recordingRunner) AllowFallback(bool)                   {}
func (m *recordingRunner) RunnerType() string                   { return "mock" }
func (m *recordingRunner) GetOS() string                        { return runtime.GOOS }
func (m *recordingRunner) SetMessageChannel(chan<- runners.Msg) {}
func (m *recordingRunner) HealthCheck(context.Context) error    { return nil }

func (m *recordingRunner) contains(sub string) bool {
	for _, c := range m.commands {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func TestEnsure_CreatesWorktreeUnderProjectRoot(t *testing.T) {
	root := t.TempDir()
	mock := &recordingRunner{}

	abs, rel, branch, created, err := Ensure(context.Background(), mock, "", root, 42, []string{".env"})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !created {
		t.Error("expected created=true on first Ensure")
	}
	wantAbs := filepath.Join(root, ".agents", "worktrees", "e42")
	if abs != wantAbs {
		t.Errorf("abs = %q, want %q", abs, wantAbs)
	}
	if rel != filepath.Join(".agents", "worktrees", "e42") {
		t.Errorf("rel = %q", rel)
	}
	if branch != "asimi/e42" {
		t.Errorf("branch = %q, want asimi/e42", branch)
	}
	if !mock.contains("git worktree add -B") {
		t.Errorf("expected git worktree add, got %v", mock.commands)
	}
	if !mock.contains("just install") {
		t.Errorf("expected just install, got %v", mock.commands)
	}
	if !mock.contains("git ls-files -z") {
		t.Errorf("expected CopyIgnored pipeline, got %v", mock.commands)
	}
	// The worktree must live inside the project root (the sandbox bind mount).
	if !strings.HasPrefix(abs, root) {
		t.Errorf("worktree %q must be under project root %q", abs, root)
	}
}

func TestEnsure_IdempotentReuse(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e7")
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}

	mock := &recordingRunner{}
	gotAbs, _, _, created, err := Ensure(context.Background(), mock, "", root, 7, nil)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if created {
		t.Error("expected created=false when worktree already exists")
	}
	if gotAbs != abs {
		t.Errorf("abs = %q, want %q", gotAbs, abs)
	}
	if len(mock.commands) != 0 {
		t.Errorf("existing worktree must be reused without commands, got %v", mock.commands)
	}
}

func TestEnsure_EmptyRoot(t *testing.T) {
	if _, _, _, _, err := Ensure(context.Background(), &recordingRunner{}, "", "", 1, nil); err == nil {
		t.Error("expected error for empty project root")
	}
}

func TestCopyIgnored(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e1")
	mock := &recordingRunner{}

	globs := []string{".env", ".envrc", "*.local"}
	if err := CopyIgnored(context.Background(), mock, "", root, abs, globs); err != nil {
		t.Fatalf("CopyIgnored: %v", err)
	}
	joined := strings.Join(mock.commands, "\n")
	for _, needle := range []string{"set -o pipefail", "--others", "--ignored", "--exclude-standard", ".agents/worktrees/*", "cp -P -p"} {
		if !strings.Contains(joined, needle) {
			t.Errorf("CopyIgnored command missing %q: %s", needle, joined)
		}
	}
	// The globs must bound the copy as git pathspecs after a `--` separator;
	// without them git lists every ignored file (caches, binaries, jobs/).
	if !strings.Contains(joined, "--exclude-standard -- ") {
		t.Errorf("CopyIgnored must pass pathspecs after `--`: %s", joined)
	}
	for _, pathspec := range []string{"'*.local'", ".env", ".envrc"} {
		if !strings.Contains(joined, pathspec) {
			t.Errorf("CopyIgnored allowlist missing pathspec %q: %s", pathspec, joined)
		}
	}
	// The unbounded form (no pathspecs) must be gone: git would otherwise list
	// every ignored file.
	if strings.Contains(joined, "--exclude-standard |") {
		t.Errorf("CopyIgnored still uses the unbounded ignored copy: %s", joined)
	}
	// Must not rely on GNU-only tar flags rejected by macOS bsdtar.
	if strings.Contains(joined, "--ignore-failed-read") {
		t.Errorf("CopyIgnored must not use GNU-only --ignore-failed-read: %s", joined)
	}
}

// TestCopyIgnored_EmptyGlobsIsNoop: an empty allowlist means "copy nothing" —
// no shell command, no risk of dragging ignored artifacts into the worktree.
func TestCopyIgnored_EmptyGlobsIsNoop(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e1")
	mock := &recordingRunner{}

	for _, globs := range [][]string{nil, {}} {
		if err := CopyIgnored(context.Background(), mock, "", root, abs, globs); err != nil {
			t.Fatalf("CopyIgnored(%v): %v", globs, err)
		}
	}
	if len(mock.commands) != 0 {
		t.Errorf("empty globs must be a no-op, got %v", mock.commands)
	}
}

// TestCopyIgnored_WarnsOnSkippedEntry pins the best-effort contract: an
// unreadable/vanished ignored entry skipped by the copy loop must not fail the
// copy, and the skipped path must be surfaced so the operator can see what did
// not travel.
func TestCopyIgnored_WarnsOnSkippedEntry(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e1")
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"git ls-files -z": {Output: "asimi-worktree-skipped: .venv/bin/python\n", ExitCode: "0"},
	}}

	if err := CopyIgnored(context.Background(), mock, "", root, abs, []string{".env"}); err != nil {
		t.Fatalf("a skipped entry must not fail the copy: %v", err)
	}
}

// TestCopyIgnored_WarnNamesSkippedPath is the observable contract of the
// best-effort copy: the skipped path must appear in a Warn record, not be
// silently dropped (silently dropping an anomaly is itself a defect).
func TestCopyIgnored_WarnNamesSkippedPath(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e1")
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"git ls-files -z": {Output: "asimi-worktree-skipped: node_modules/pkg/index.js\n", ExitCode: "0"},
	}}

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	if err := CopyIgnored(context.Background(), mock, "", root, abs, []string{".env"}); err != nil {
		t.Fatalf("CopyIgnored: %v", err)
	}
	if !strings.Contains(buf.String(), "node_modules/pkg/index.js") {
		t.Errorf("skipped path must be surfaced in a Warn record, got %q", buf.String())
	}
}

// TestCopyIgnored_RealGit_NestedSymlinkSpacesAndSkipped exercises CopyIgnored's
// portable shell loop end-to-end against real git and bash: nested directories,
// filenames with spaces, symlinks preserved without dereferencing, exclusion of
// .agents/worktrees/*, and best-effort skip logging when a single entry fails
// to copy (tested via a blocked destination path so it runs even as root).
func TestCopyIgnored_RealGit_NestedSymlinkSpacesAndSkipped(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	gitignore := "*.env\nlink.local\nblocked/\n.agents/worktrees/\n"
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(gitignore), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")

	// Nested ignored file.
	if err := os.MkdirAll(filepath.Join(root, "sub", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "dir", "nested.env"), []byte("NESTED=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ignored file with spaces in name.
	if err := os.WriteFile(filepath.Join(root, "my local.env"), []byte("SPACED=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ignored symlink (must be preserved as a symlink via cp -P -p).
	if err := os.Symlink("README.md", filepath.Join(root, "link.local")); err != nil {
		t.Fatal(err)
	}
	// Ignored file under .agents/worktrees/ matching *.env must still be excluded.
	nestedWT := filepath.Join(root, ".agents", "worktrees", "e999")
	if err := os.MkdirAll(nestedWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedWT, "wt.env"), []byte("NOPE=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ignored file whose copy will fail even as root because the destination
	// has a regular file where its parent directory must be created.
	if err := os.MkdirAll(filepath.Join(root, "blocked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "blocked", "child.env"), []byte("BLOCKED=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	abs := filepath.Join(root, ".agents", "worktrees", "e42")
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "blocked"), []byte("not-a-dir\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	runner := &realLightRunner{root: root}
	globs := []string{"*.env", "link.local"}
	if err := CopyIgnored(context.Background(), runner, "", root, abs, globs); err != nil {
		t.Fatalf("CopyIgnored must skip individual copy failures without failing: %v", err)
	}

	if got, err := os.ReadFile(filepath.Join(abs, "sub", "dir", "nested.env")); err != nil || string(got) != "NESTED=1\n" {
		t.Errorf("nested ignored file = (%q, %v), want NESTED=1", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(abs, "my local.env")); err != nil || string(got) != "SPACED=1\n" {
		t.Errorf("spaced ignored file = (%q, %v), want SPACED=1", string(got), err)
	}
	target, err := os.Readlink(filepath.Join(abs, "link.local"))
	if err != nil {
		t.Errorf("symlink ignored file was not preserved as symlink: %v", err)
	} else if target != "README.md" {
		t.Errorf("symlink target = %q, want README.md", target)
	}
	if _, err := os.Stat(filepath.Join(abs, ".agents", "worktrees")); !os.IsNotExist(err) {
		t.Errorf(".agents/worktrees must never be copied even when matched by globs, stat err = %v", err)
	}
	if !strings.Contains(logBuf.String(), "blocked/child.env") {
		t.Errorf("expected Warn log naming skipped path blocked/child.env, got %q", logBuf.String())
	}
}

// TestCopyIgnored_RealGit_PipefailPropagatesGitError proves that a failing
// `git ls-files` producer is never silently swallowed as EOF by the consumer
// loop (which was the silent-zero-copy failure mode on macOS).
func TestCopyIgnored_RealGit_PipefailPropagatesGitError(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	nonGitRoot := t.TempDir()
	abs := t.TempDir()
	runner := &realLightRunner{root: nonGitRoot}

	if err := CopyIgnored(context.Background(), runner, "", nonGitRoot, abs, []string{".env"}); err == nil {
		t.Fatal("CopyIgnored must return an error when git ls-files fails")
	}
}

func TestSquashMergeToDefault_CommandSequence(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e3")
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
		"diff --cached --name-only": {Output: "widget.go\n", ExitCode: "0"},
	}}

	if err := SquashMergeToDefault(context.Background(), mock, "", root, abs, "asimi/e3", "feat: widget e3"); err != nil {
		t.Fatalf("SquashMergeToDefault: %v", err)
	}
	joined := strings.Join(mock.commands, "\n")
	if !strings.Contains(joined, "rebase main") {
		t.Errorf("expected rebase onto main, got:\n%s", joined)
	}
	if !strings.Contains(joined, "merge --squash asimi/e3") {
		t.Errorf("expected squash merge, got:\n%s", joined)
	}
	if !strings.Contains(joined, "feat: widget e3") {
		t.Errorf("expected commit message, got:\n%s", joined)
	}
}

// TestSquashMergeToDefault_EmptySquashIsNoOp: a fully-subsumed branch (its
// patch already on main under another commit) rebases to an ancestor of HEAD,
// so merge --squash stages nothing. The seal must not commit (git would exit 1
// with "no changes added to commit") and must return nil, so the caller
// proceeds to Remove and retires the worktree.
func TestSquashMergeToDefault_EmptySquashIsNoOp(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e967")
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
		"diff --cached --name-only": {Output: "", ExitCode: "0"},
	}}

	if err := SquashMergeToDefault(context.Background(), mock, "", root, abs, "asimi/e967", "bug: already landed e967"); err != nil {
		t.Fatalf("empty squash must be a successful no-op, got: %v", err)
	}
	joined := strings.Join(mock.commands, "\n")
	if !strings.Contains(joined, "merge --squash asimi/e967") {
		t.Errorf("expected squash merge, got:\n%s", joined)
	}
	if mock.contains("commit -m") {
		t.Errorf("must not commit when the squash staged nothing, got:\n%s", joined)
	}
}

func TestSquashMergeToDefault_DefaultMessage(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e5")
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
		"diff --cached --name-only": {Output: "widget.go\n", ExitCode: "0"},
	}}

	if err := SquashMergeToDefault(context.Background(), mock, "", root, abs, "asimi/e5", ""); err != nil {
		t.Fatalf("SquashMergeToDefault: %v", err)
	}
	if !mock.contains("commit -m") {
		t.Errorf("expected a commit command, got %v", mock.commands)
	}
}

func TestSquashMerge_ConflictLeavesWorktreeIntact(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e9")
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"symbolic-ref": {Output: "origin/main\n", ExitCode: "0"},
		"rebase":       {Output: "CONFLICT", ExitCode: "1"},
	}}

	err := SquashMergeToDefault(context.Background(), mock, "", root, abs, "asimi/e9", "feat: x e9")
	if err == nil {
		t.Fatal("expected rebase conflict error")
	}
	if mock.contains("merge --squash") {
		t.Error("must not attempt squash-merge after a failed rebase")
	}
	if mock.contains("worktree remove") {
		t.Error("must not remove the worktree on conflict — forge resolves it")
	}
}

// TestLooseObjectCorrupt: the predicate gates the seal's single retry, so it
// must match git's torn-read wording across git versions and nothing else.
// git 2.39 reports "loose object … is corrupt"; git 2.55 surfaces the same torn
// read mid-replay as "unable to unpack … header" / "inflate: data stream
// error". A conflict or a missing ref must not retry.
func TestLooseObjectCorrupt(t *testing.T) {
	// git 2.39's wording.
	if !LooseObjectCorrupt(errors.New("fatal: loose object 585ccf60 is corrupt")) {
		t.Error("the git 2.39 torn-read wording must be recognised")
	}
	// git 2.55's mid-replay wording: the fault surfaces on the unpack line, and
	// the "is corrupt" summary may not be present.
	git255 := "error: inflate: data stream error (incorrect header check)\n" +
		"error: unable to unpack 6ac66c5e0dbaedc985115ed3b13afe6d4c3b01a5 header\n" +
		"fatal: loose object 6ac66c5e0dbaedc985115ed3b13afe6d4c3b01a5 (stored in .git/objects/6a/c66c5e…) is corrupt"
	if !LooseObjectCorrupt(errors.New(git255)) {
		t.Error("the git 2.55 mid-replay wording must be recognised")
	}
	// The unpack/inflate lines alone (no "is corrupt" summary) are the same
	// torn-read condition and must still be recognised.
	if !LooseObjectCorruptMessage("error: unable to unpack abc123 header") {
		t.Error("an unable-to-unpack header line is a torn read")
	}
	if !LooseObjectCorruptMessage("error: inflate: data stream error (incorrect header check)") {
		t.Error("an inflate data-stream error is a torn read")
	}
	if LooseObjectCorrupt(errors.New("CONFLICT (content): merge conflict")) {
		t.Error("a conflict is not a corrupt loose object")
	}
	if LooseObjectCorrupt(errors.New("fatal: invalid reference: missing-branch")) {
		t.Error("a genuinely absent branch is not a corrupt loose object")
	}
	if LooseObjectCorrupt(nil) {
		t.Error("nil is not a corruption")
	}
}

// TestSquashMergeToDefault_FsyncsLooseObjects: durability is set per command,
// not left to git's defaults, so a just-written object is not a torn read for
// the process that re-reads it.
func TestSquashMergeToDefault_FsyncsLooseObjects(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e42")
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
		"diff --cached --name-only": {Output: "widget.go\n", ExitCode: "0"},
	}}

	if err := SquashMergeToDefault(context.Background(), mock, "", root, abs, "asimi/e42", "feat: widget e42"); err != nil {
		t.Fatalf("SquashMergeToDefault: %v", err)
	}
	// Every object-writing command (rebase, merge, commit) must carry the flag.
	writing := 0
	for _, cmd := range mock.commands {
		for _, sub := range []string{"rebase", "merge --squash", "commit -m"} {
			if strings.Contains(cmd, sub) {
				writing++
				if !strings.Contains(cmd, "-c core.fsync=loose-object") {
					t.Errorf("%q must fsync loose objects: %s", sub, cmd)
				}
			}
		}
	}
	if writing != 3 {
		t.Errorf("expected rebase, merge and commit to be checked, got %d:\n%s", writing, strings.Join(mock.commands, "\n"))
	}
}

// TestRemove_FsyncsLooseObjects: removal rewrites refs and prunes metadata, so
// it takes the same durability flag as the merge.
func TestRemove_FsyncsLooseObjects(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e42")
	mock := &recordingRunner{}

	if err := Remove(context.Background(), mock, "", root, abs, "asimi/e42"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	for _, cmd := range mock.commands {
		if !strings.Contains(cmd, "-c core.fsync=loose-object") {
			t.Errorf("removal command must fsync loose objects: %s", cmd)
		}
	}
}

// TestAbortRebase_ClearsStateAndToleratesNone: the abort runs before every
// retry, so "No rebase in progress?" (git's exit 128 with no state) must be
// treated as success — otherwise a torn read on the final pick, which leaves no
// rebase state, would fail the retry for no reason.
func TestAbortRebase_ClearsStateAndToleratesNone(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e984")

	mock := &recordingRunner{}
	if err := AbortRebase(context.Background(), mock, "", abs); err != nil {
		t.Fatalf("AbortRebase: %v", err)
	}
	if len(mock.commands) != 1 || !strings.Contains(mock.commands[0], "rebase --abort") {
		t.Fatalf("expected a single `git rebase --abort`, got %v", mock.commands)
	}

	// No rebase in progress: git's 128 answer is the clean case.
	none := &recordingRunner{outputs: map[string]runners.Output{
		"rebase --abort": {Output: "fatal: No rebase in progress?\n", ExitCode: "128"},
	}}
	if err := AbortRebase(context.Background(), none, "", abs); err != nil {
		t.Errorf("no rebase in progress must be a successful no-op, got: %v", err)
	}

	// git 2.56 (the CI runner's version) lowercases the same message: "fatal:
	// no rebase in progress". A case-sensitive match on the 2.39 form made the
	// abort "fail", the caller skipped its retry, and a transient torn loose
	// object surfaced as a hard seal failure (the red main this edict fixes).
	newer := &recordingRunner{outputs: map[string]runners.Output{
		"rebase --abort": {Output: "fatal: no rebase in progress\n", ExitCode: "128"},
	}}
	if err := AbortRebase(context.Background(), newer, "", abs); err != nil {
		t.Errorf("git 2.56's lowercase no-rebase answer must also be a successful no-op, got: %v", err)
	}

	// A genuine abort failure is surfaced so the caller does not retry on stale state.
	broken := &recordingRunner{outputs: map[string]runners.Output{
		"rebase --abort": {Output: "error: could not remove state", ExitCode: "1"},
	}}
	if err := AbortRebase(context.Background(), broken, "", abs); err == nil {
		t.Error("a real abort failure must be returned")
	}
}

// TestNoRebaseInProgress pins git's "nothing to abort" wording across versions.
// git 2.39 (the dev station) says "fatal: No rebase in progress?"; git 2.56
// (the CI runner) says "fatal: no rebase in progress". Matching only the 2.39
// form made AbortRebase report a failure on the CI runner, which short-circuits
// the loose-object retry in mergeEdictWorktree — so a transient torn object
// became a hard seal failure on main while passing locally. Every version's
// wording must be recognised, and an ordinary git error must not be.
func TestNoRebaseInProgress(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want bool
	}{
		{"git 2.39 no-rebase", "fatal: No rebase in progress?", true},
		{"git 2.56 no-rebase", "fatal: no rebase in progress", true},
		{"uppercase variant", "FATAL: NO REBASE IN PROGRESS", true},
		{"real abort failure", "error: could not remove state", false},
		{"rebase conflict", "CONFLICT (content): merge conflict in a.go", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NoRebaseInProgress(tc.msg); got != tc.want {
				t.Errorf("NoRebaseInProgress(%q) = %v, want %v", tc.msg, got, tc.want)
			}
		})
	}
}

func TestRemove_CommandSequence(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e11")
	mock := &recordingRunner{}

	if err := Remove(context.Background(), mock, "", root, abs, "asimi/e11"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	joined := strings.Join(mock.commands, "\n")
	if !strings.Contains(joined, "worktree remove") {
		t.Errorf("expected worktree remove, got:\n%s", joined)
	}
	if strings.Contains(joined, "--force") {
		t.Errorf("removal must not use the forbidden --force flag, got:\n%s", joined)
	}
	if !strings.Contains(joined, "update-ref -d refs/heads/asimi/e11") {
		t.Errorf("expected branch delete via update-ref, got:\n%s", joined)
	}
}

func TestDefaultBranch_FallsBackToMain(t *testing.T) {
	mock := &recordingRunner{}
	if got := DefaultBranch(context.Background(), mock, "", t.TempDir()); got != "main" {
		t.Errorf("DefaultBranch = %q, want main", got)
	}
}

func TestDefaultBranch_StripsRemotePrefix(t *testing.T) {
	// HEAD is detached, so root has no checked-out branch to prefer. origin/trunk
	// has no local counterpart, so the bare name would be an invalid upstream:
	// DefaultBranch must return the remote-tracking ref.
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"rev-parse --abbrev-ref HEAD": {Output: "HEAD\n", ExitCode: "0"},
		"symbolic-ref":                {Output: "origin/trunk\n", ExitCode: "0"},
		"refs/remotes/origin/trunk":   {Output: "abc123\n", ExitCode: "0"},
	}}
	if got := DefaultBranch(context.Background(), mock, "", t.TempDir()); got != "origin/trunk" {
		t.Errorf("DefaultBranch = %q, want origin/trunk", got)
	}
}

// TestDefaultBranch_LocalBranchWins: when the remote HEAD name also exists as
// a local branch, the bare name is a valid upstream and must be returned
// without the origin/ prefix (HEAD is detached here).
func TestDefaultBranch_LocalBranchWins(t *testing.T) {
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"rev-parse --abbrev-ref HEAD": {Output: "HEAD\n", ExitCode: "0"},
		"symbolic-ref":                {Output: "origin/trunk\n", ExitCode: "0"},
		"refs/heads/trunk":            {Output: "abc123\n", ExitCode: "0"},
		"refs/remotes/origin/trunk":   {Output: "abc123\n", ExitCode: "0"},
	}}
	if got := DefaultBranch(context.Background(), mock, "", t.TempDir()); got != "trunk" {
		t.Errorf("DefaultBranch = %q, want trunk", got)
	}
}

// TestDefaultBranch_PrefersCheckedOutBranch: the squash-merge target is root's
// checked-out branch, so the rebase base must equal it. Root's branch wins even
// when a remote HEAD names a different (stale) branch.
func TestDefaultBranch_PrefersCheckedOutBranch(t *testing.T) {
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"rev-parse --abbrev-ref HEAD": {Output: "release\n", ExitCode: "0"},
		"symbolic-ref":                {Output: "origin/trunk\n", ExitCode: "0"},
	}}
	if got := DefaultBranch(context.Background(), mock, "", t.TempDir()); got != "release" {
		t.Errorf("DefaultBranch = %q, want release", got)
	}
}

// TestDefaultBranch_FallsBackToMain: a detached HEAD and an origin/HEAD that
// names no valid upstream degrades to "main" rather than an invalid ref.
func TestDefaultBranch_FallsBackToMain_Detached(t *testing.T) {
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"rev-parse --abbrev-ref HEAD": {Output: "HEAD\n", ExitCode: "0"},
		"symbolic-ref":                {Output: "origin/trunk\n", ExitCode: "0"},
	}}
	if got := DefaultBranch(context.Background(), mock, "", t.TempDir()); got != "main" {
		t.Errorf("DefaultBranch = %q, want main", got)
	}
}

// TestDefaultBranch_QuotesRefInCommands pins the shell-quoting invariant:
// refExists interpolates a ref derived (via origin/HEAD) from the repository,
// and a git refname may legally contain shell metacharacters. Every ref must
// reach the shell quoted, mirroring the rest of the file.
func TestDefaultBranch_QuotesRefInCommands(t *testing.T) {
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"symbolic-ref": {Output: "origin/weird name\n", ExitCode: "0"},
	}}
	DefaultBranch(context.Background(), mock, "", t.TempDir())

	var found bool
	for _, c := range mock.commands {
		if !strings.Contains(c, "rev-parse --verify --quiet") {
			continue
		}
		found = true
		if !strings.Contains(c, "'refs/heads/weird name'") && !strings.Contains(c, "'refs/remotes/origin/weird name'") {
			t.Errorf("ref must be shell-quoted, got: %s", c)
		}
	}
	if !found {
		t.Error("expected rev-parse --verify --quiet calls, got none")
	}
}

// TestDefaultBranch_RealGit_CheckedOutBranchWins reproduces the seal failure:
// the checkout is on main (786 commits ahead of a stale origin/dev) while the
// remote HEAD points at dev, which exists only as origin/dev. DefaultBranch
// must return the checked-out main — the squash-merge target — so the worktree
// is not rebased back through ~780 already-landed commits, and the merge lands
// as a single squash commit.
func TestDefaultBranch_RealGit_CheckedOutBranchWins(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")

	// Pin origin/dev to the first commit — a stale ancestor of main.
	out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	stale := strings.TrimSpace(string(out))
	if err := os.WriteFile(filepath.Join(root, "landed.txt"), []byte("landed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "land later work")
	runGit(t, root, "update-ref", "refs/remotes/origin/dev", stale)
	runGit(t, root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/dev")

	runner := &realLightRunner{root: root}
	if got := DefaultBranch(context.Background(), runner, "", root); got != "main" {
		t.Fatalf("DefaultBranch = %q, want main (the squash-merge target)", got)
	}

	before := countCommits(t, root)

	abs := filepath.Join(root, ".agents", "worktrees", "e955")
	runGit(t, root, "worktree", "add", "-b", "asimi/e955", abs, "main")
	if err := os.WriteFile(filepath.Join(abs, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, abs, "add", ".")
	runGit(t, abs, "commit", "-m", "bug: feature e955")

	if err := SquashMergeToDefault(context.Background(), runner, "", root, abs, "asimi/e955", "bug: feature e955"); err != nil {
		t.Fatalf("SquashMergeToDefault: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "feature.txt")); err != nil {
		t.Errorf("squash-merge did not land feature.txt on main: %v", err)
	}
	if after := countCommits(t, root); after != before+1 {
		t.Errorf("expected exactly one new commit (a squash), got %d", after-before)
	}
	if err := Remove(context.Background(), runner, "", root, abs, "asimi/e955"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}

// TestSquashMergeToDefault_RealGit_SubsumedBranchIsNoOp reproduces the edict 967
// seal failure: the worktree's patch is already on main under a different
// commit (here, an identical cherry-pick). The rebase skips it, the squash
// merge stages nothing, and SquashMergeToDefault must return nil without
// creating a commit — a false "squash commit failed" left the worktree
// stranded after the edict was already sealed.
func TestSquashMergeToDefault_RealGit_SubsumedBranchIsNoOp(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")

	abs := filepath.Join(root, ".agents", "worktrees", "e967")
	runGit(t, root, "worktree", "add", "-b", "asimi/e967", abs, "main")
	if err := os.WriteFile(filepath.Join(abs, "fix.txt"), []byte("fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, abs, "add", ".")
	runGit(t, abs, "commit", "-m", "bug: fix e967")

	// Land the identical patch on main as a different commit (hand rescue).
	patch, err := exec.Command("git", "-C", abs, "format-patch", "-1", "--stdout").Output()
	if err != nil {
		t.Fatal(err)
	}
	patchPath := filepath.Join(root, "e967.patch")
	if err := os.WriteFile(patchPath, patch, 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "am", patchPath)

	before := countCommits(t, root)
	runner := &realLightRunner{root: root}

	if err := SquashMergeToDefault(context.Background(), runner, "", root, abs, "asimi/e967", "bug: fix e967"); err != nil {
		t.Fatalf("subsumed branch must be a successful no-op, got: %v", err)
	}
	if after := countCommits(t, root); after != before {
		t.Errorf("no-op squash must not create a commit: %d -> %d", before, after)
	}
	// Main already carries the fix; the no-op must not alter it.
	head, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	mainHead, err := exec.Command("git", "-C", root, "rev-parse", "main").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(head)) != strings.TrimSpace(string(mainHead)) {
		t.Errorf("main moved: HEAD=%s main=%s", head, mainHead)
	}

	if err := Remove(context.Background(), runner, "", root, abs, "asimi/e967"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Errorf("worktree directory still present after Remove")
	}
}

// TestDefaultBranch_RealGit_DetachedRemoteOnlyBranch: with a detached HEAD there
// is no checked-out branch to merge into, so the remote HEAD name is used. It
// exists only as origin/dev, so DefaultBranch returns origin/dev (a valid
// upstream) and SquashMergeToDefault rebases onto it rather than failing with
// "invalid upstream 'dev'".
func TestDefaultBranch_RealGit_DetachedRemoteOnlyBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	// origin/dev exists as a remote-tracking ref; there is no local dev.
	runGit(t, root, "update-ref", "refs/remotes/origin/dev", "HEAD")
	runGit(t, root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/dev")
	runGit(t, root, "checkout", "--detach", "HEAD")

	runner := &realLightRunner{root: root}
	if got := DefaultBranch(context.Background(), runner, "", root); got != "origin/dev" {
		t.Fatalf("DefaultBranch = %q, want origin/dev", got)
	}

	abs := filepath.Join(root, ".agents", "worktrees", "e955")
	runGit(t, root, "worktree", "add", "-b", "asimi/e955", abs, "main")
	if err := os.WriteFile(filepath.Join(abs, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, abs, "add", ".")
	runGit(t, abs, "commit", "-m", "bug: feature e955")

	if err := SquashMergeToDefault(context.Background(), runner, "", root, abs, "asimi/e955", "bug: feature e955"); err != nil {
		t.Fatalf("SquashMergeToDefault: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "feature.txt")); err != nil {
		t.Errorf("squash-merge did not land feature.txt: %v", err)
	}
	if err := Remove(context.Background(), runner, "", root, abs, "asimi/e955"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}

// countCommits returns the number of commits reachable from HEAD.
func countCommits(t *testing.T, dir string) int {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-list", "--count", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-list --count: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("rev-list --count: %v", err)
	}
	return n
}

// TestEnsure_RealGit exercises Ensure against a real repository. It skips when
// git or just is unavailable, since Ensure runs `just install`.
func TestEnsure_RealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	if _, err := exec.LookPath("just"); err != nil {
		t.Skip("just not available")
	}

	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("local.env\nlocked.local\n.gocache/\njobs/\nasimi\n.venv/\n.agents/worktrees/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(root, "Justfile"), []byte("install:\n    @true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "local.env"), []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Plant ignored artifacts that must NOT travel into the new worktree:
	// a build cache, a secrets-bearing jobs/ directory, and a built binary.
	if err := os.MkdirAll(filepath.Join(root, ".gocache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gocache", "trim.txt"), []byte("cache\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "jobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "jobs", "secret"), []byte("token\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "asimi"), []byte("binary\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A language dependency dir must not travel either.
	if err := os.MkdirAll(filepath.Join(root, ".venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".venv", "bin", "python"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// An allowlisted but unreadable entry: the copy is best-effort, so the
	// ritual must still succeed (the portable `cp -P -p` loop skips it and
	// emits a warning). Skipped when the test runs as root, where mode 000 is
	// still readable and the file simply travels.
	if os.Getuid() != 0 {
		if err := os.WriteFile(filepath.Join(root, "locked.local"), []byte("LOCKED\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, "locked.local"), 0o000); err != nil {
			t.Fatal(err)
		}
	}
	// Plant an ignored nested worktree copy that must not travel into the
	// new worktree.
	nested := filepath.Join(root, ".agents", "worktrees", "e999")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "nested.txt"), []byte("nested\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &realLightRunner{root: root}
	globs := []string{"local.env"}
	if os.Getuid() != 0 {
		globs = append(globs, "locked.local")
	}
	abs, _, branch, created, err := Ensure(context.Background(), runner, "", root, 123, globs)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !created {
		t.Error("expected created=true")
	}
	if _, err := os.Stat(filepath.Join(abs, ".git")); err != nil {
		t.Errorf("worktree .git missing: %v", err)
	}
	// copy-ignored carried the local-only env file.
	if _, err := os.Stat(filepath.Join(abs, "local.env")); err != nil {
		t.Errorf("ignored file not copied: %v", err)
	}
	// ...but the allowlist excluded caches, jobs/, and built binaries.
	for _, forbidden := range []string{".gocache", "jobs", "asimi", ".venv"} {
		if _, err := os.Stat(filepath.Join(abs, forbidden)); !os.IsNotExist(err) {
			t.Errorf("CopyIgnored must not copy %q, stat err = %v", forbidden, err)
		}
	}
	// ...and worktrees are never copied into worktrees.
	if _, err := os.Stat(filepath.Join(abs, ".agents", "worktrees")); !os.IsNotExist(err) {
		t.Errorf("CopyIgnored must not copy .agents/worktrees, stat err = %v", err)
	}

	// Commit work in the worktree and squash-merge it into main.
	if err := os.WriteFile(filepath.Join(abs, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, abs, "add", ".")
	runGit(t, abs, "commit", "-m", "feat: feature e123")

	if err := SquashMergeToDefault(context.Background(), runner, "", root, abs, branch, "feat: feature e123"); err != nil {
		t.Fatalf("SquashMergeToDefault: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "feature.txt")); err != nil {
		t.Errorf("squash-merge did not land feature.txt on main: %v", err)
	}
	if err := Remove(context.Background(), runner, "", root, abs, branch); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Errorf("worktree directory still present after Remove")
	}
}

// realLightRunner executes commands on the host via bash.
type realLightRunner struct{ root string }

func (r *realLightRunner) Run(ctx context.Context, input runners.Input) (runners.Output, error) {
	cmd := exec.CommandContext(ctx, "bash", "-c", input.Command)
	cmd.Dir = r.root
	out, err := cmd.CombinedOutput()
	exit := "0"
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exit = strconv.Itoa(ee.ExitCode())
		} else {
			return runners.Output{Output: string(out)}, err
		}
	}
	return runners.Output{Output: string(out), ExitCode: exit}, nil
}

func (r *realLightRunner) Restart(context.Context) error        { return nil }
func (r *realLightRunner) Close(context.Context) error          { return nil }
func (r *realLightRunner) AllowFallback(bool)                   {}
func (r *realLightRunner) RunnerType() string                   { return "host" }
func (r *realLightRunner) GetOS() string                        { return runtime.GOOS }
func (r *realLightRunner) SetMessageChannel(chan<- runners.Msg) {}
func (r *realLightRunner) HealthCheck(context.Context) error    { return nil }

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// TestEnsure_FailureAfterAddLeavesNoWorktree pins the atomicity invariant: a
// failure after `git worktree add` (a failed `just install`) must discard the
// partial worktree and its branch, so the idempotent reuse guard never accepts
// a half-built tree and a retry starts from scratch.
func TestEnsure_FailureAfterAddLeavesNoWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("local.env\n.agents/worktrees/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(root, "Justfile"), []byte("install:\n    @true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &failingInstallRunner{realLightRunner: realLightRunner{root: root}}
	abs, _, branch, _, err := Ensure(context.Background(), runner, "", root, 321, []string{"local.env"})
	if err == nil {
		t.Fatal("expected the failed install to be reported")
	}
	if _, statErr := os.Stat(abs); !os.IsNotExist(statErr) {
		t.Errorf("partial worktree must be removed on failure, stat err = %v", statErr)
	}
	// The branch is gone too, so a retry can re-create it.
	if out, err := exec.Command("git", "-C", root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		t.Errorf("partial worktree branch %s must be deleted", branch)
	}

	// The next ritual sees no reusable worktree and creates a fresh one.
	ok := &realLightRunner{root: root}
	abs2, _, _, created, err := Ensure(context.Background(), ok, "", root, 321, nil)
	if err != nil {
		t.Fatalf("re-run Ensure: %v", err)
	}
	if !created {
		t.Error("expected created=true after a failed Ensure was cleaned up")
	}
	if _, statErr := os.Stat(abs2); statErr != nil {
		t.Errorf("fresh worktree missing: %v", statErr)
	}
}

// TestEnsure_FailureInCopyIgnoredDiscardsWorktree extends the atomicity
// coverage: the copy of ignored files (the last prepare step) must tear the
// worktree down too, not just the dependency install.
func TestEnsure_FailureInCopyIgnoredDiscardsWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "test@example.com")
	runGit(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("local.env\n.agents/worktrees/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(root, "Justfile"), []byte("install:\n    @true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &failingCopyRunner{realLightRunner: realLightRunner{root: root}}
	abs, _, branch, _, err := Ensure(context.Background(), runner, "", root, 322, []string{"local.env"})
	if err == nil {
		t.Fatal("expected the failed copy to be reported")
	}
	if _, statErr := os.Stat(abs); !os.IsNotExist(statErr) {
		t.Errorf("partial worktree must be removed on copy failure, stat err = %v", statErr)
	}
	if out, err := exec.Command("git", "-C", root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		t.Errorf("partial worktree branch %s must be deleted", branch)
	}
}

// TestDiscardPartialWorktree_RemovesDirWhenGitRefuses covers the fallback that
// actually preserves the atomicity invariant: `git worktree remove` refuses a
// tree with untracked files (a partially installed dependency tree) and the
// sandbox forbids --force, so the directory must be dropped directly. If this
// branch did not run, a poisoned directory would survive and the reuse guard
// would accept it forever.
func TestDiscardPartialWorktree_RemovesDirWhenGitRefuses(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e9")
	if err := os.MkdirAll(filepath.Join(abs, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := &scriptedRunner{fail: []string{"worktree remove"}}

	if err := discardPartialWorktree(context.Background(), runner, "", root, abs, "asimi/e9"); err != nil {
		t.Fatalf("discardPartialWorktree: %v", err)
	}
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Errorf("directory must be removed when git worktree remove fails, stat err = %v", err)
	}
	// The branch ref and stale worktree metadata are still cleaned up.
	joined := strings.Join(runner.commands, "\n")
	for _, needle := range []string{"worktree prune", "update-ref -d refs/heads/asimi/e9"} {
		if !strings.Contains(joined, needle) {
			t.Errorf("discard must run %q: %s", needle, joined)
		}
	}
}

// TestFailEnsure_AnnotatesDiscardFailure pins the never-silently-poisoned
// contract: when the discard itself fails, the returned error must wrap the
// original cause and name the discard, so the operator knows a directory may
// still be present.
func TestFailEnsure_AnnotatesDiscardFailure(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, ".agents", "worktrees", "e9")
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	// Fail a discard command so discardPartialWorktree returns an error after
	// the directory fallback succeeds.
	runner := &scriptedRunner{fail: []string{"worktree prune"}}

	cause := os.ErrInvalid
	err := failEnsure(context.Background(), runner, "", root, abs, "asimi/e9", cause)
	if err == nil {
		t.Fatal("expected failEnsure to report the discard failure")
	}
	if !strings.Contains(err.Error(), "discard partial worktree") {
		t.Errorf("error must name the discard step: %v", err)
	}
	if !strings.Contains(err.Error(), cause.Error()) {
		t.Errorf("error must wrap the original cause %q: %v", cause.Error(), err)
	}
}

// failingInstallRunner fails the `just install` step after git worktree add
// succeeds, exercising Ensure's atomic-discard path.
type failingInstallRunner struct{ realLightRunner }

func (r *failingInstallRunner) Run(ctx context.Context, input runners.Input) (runners.Output, error) {
	if strings.Contains(input.Command, "just install") {
		return runners.Output{Output: "boom", ExitCode: "1"}, nil
	}
	return r.realLightRunner.Run(ctx, input)
}

// failingCopyRunner fails the ignored-file copy (the last prepare step) after
// the worktree and dependencies are in place.
type failingCopyRunner struct{ realLightRunner }

func (r *failingCopyRunner) Run(ctx context.Context, input runners.Input) (runners.Output, error) {
	if strings.Contains(input.Command, "git ls-files") {
		return runners.Output{Output: "boom", ExitCode: "1"}, nil
	}
	return r.realLightRunner.Run(ctx, input)
}

// scriptedRunner records every command and reports a non-zero exit for any
// command containing one of the configured failure substrings.
type scriptedRunner struct {
	commands []string
	fail     []string
}

func (r *scriptedRunner) Run(_ context.Context, input runners.Input) (runners.Output, error) {
	r.commands = append(r.commands, input.Command)
	for _, sub := range r.fail {
		if strings.Contains(input.Command, sub) {
			return runners.Output{Output: "boom", ExitCode: "1"}, nil
		}
	}
	return runners.Output{ExitCode: "0"}, nil
}

func (r *scriptedRunner) Restart(context.Context) error        { return nil }
func (r *scriptedRunner) Close(context.Context) error          { return nil }
func (r *scriptedRunner) AllowFallback(bool)                   {}
func (r *scriptedRunner) RunnerType() string                   { return "mock" }
func (r *scriptedRunner) GetOS() string                        { return runtime.GOOS }
func (r *scriptedRunner) SetMessageChannel(chan<- runners.Msg) {}
func (r *scriptedRunner) HealthCheck(context.Context) error    { return nil }

func TestResolve_MainAndMaster(t *testing.T) {
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"symbolic-ref": {Output: "origin/main\n", ExitCode: "0"},
	}}
	for _, target := range []string{"main", "master"} {
		got, err := Resolve(context.Background(), mock, "", t.TempDir(), target)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", target, err)
		}
		if got.Branch != "main" || got.WorktreeRel != "" || got.IsWorktree || got.EdictID != 0 {
			t.Errorf("Resolve(%q) = %+v, want main in-tree", target, got)
		}
	}
}

func TestResolve_EdictTarget(t *testing.T) {
	got, err := Resolve(context.Background(), &recordingRunner{}, "", t.TempDir(), "e123")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Branch != "asimi/e123" {
		t.Errorf("Branch = %q, want asimi/e123", got.Branch)
	}
	if got.WorktreeRel != filepath.Join(".agents", "worktrees", "e123") {
		t.Errorf("WorktreeRel = %q", got.WorktreeRel)
	}
	if !got.IsWorktree || got.EdictID != 123 {
		t.Errorf("Resolve(e123) = %+v, want worktree for edict 123", got)
	}
}

func TestResolve_PlainBranchWithNoWorktree(t *testing.T) {
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"worktree list": {Output: "worktree /tmp/repo\nbranch refs/heads/main\n", ExitCode: "0"},
	}}
	got, err := Resolve(context.Background(), mock, "", "/tmp/repo", "feature/x")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Branch != "feature/x" || got.WorktreeRel != "" || got.IsWorktree {
		t.Errorf("Resolve(feature/x) = %+v, want branch as-is", got)
	}
}

func TestResolve_PlainBranchMatchingLinkedWorktree(t *testing.T) {
	root := t.TempDir()
	porcelain := "worktree " + root + "\nHEAD abc\nbranch refs/heads/main\n\n" +
		"worktree " + filepath.Join(root, ".agents", "worktrees", "e55") + "\nHEAD def\nbranch refs/heads/feature/y\n"
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"worktree list": {Output: porcelain, ExitCode: "0"},
	}}
	got, err := Resolve(context.Background(), mock, "", root, "feature/y")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Branch != "feature/y" {
		t.Errorf("Branch = %q, want feature/y", got.Branch)
	}
	if !got.IsWorktree || got.WorktreeRel != filepath.Join(".agents", "worktrees", "e55") {
		t.Errorf("Resolve(feature/y) = %+v, want linked worktree path", got)
	}
}

// A path outside the project root must never be accepted, even when git
// reports a branch match: the sandbox only bind-mounts ProjectRoot.
func TestResolve_RejectsWorktreeOutsideRoot(t *testing.T) {
	root := t.TempDir()
	porcelain := "worktree /somewhere/else\nHEAD abc\nbranch refs/heads/feature/z\n"
	mock := &recordingRunner{outputs: map[string]runners.Output{
		"worktree list": {Output: porcelain, ExitCode: "0"},
	}}
	got, err := Resolve(context.Background(), mock, "", root, "feature/z")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.IsWorktree || got.WorktreeRel != "" {
		t.Errorf("Resolve(feature/z) = %+v, want no worktree path outside root", got)
	}
}

func TestResolve_EmptyTarget(t *testing.T) {
	if _, err := Resolve(context.Background(), &recordingRunner{}, "", t.TempDir(), "  "); err == nil {
		t.Error("expected error for empty target")
	}
}

// TestResolve_EmptyRootFails pins the guard that a worktree path is never
// constructed from an empty project root. Resolve guards root == "" and nothing
// else — relative roots are accepted for edict targets, so no relative-root
// assertion is made here (recorded as a finding, not an assertion gap).
func TestResolve_EmptyRootFails(t *testing.T) {
	if _, err := Resolve(context.Background(), &recordingRunner{}, "", "", "e1"); err == nil {
		t.Error("expected error for empty project root")
	}
}

// TestWorktreeCommandsCarryChannel pins e1175: every shell command the worktree
// package issues is tagged with the caller's channel, so a ritual's worktree
// output can never paint onto the active tab. A site that drops the channel is
// the leak this edict closes.
func TestWorktreeCommandsCarryChannel(t *testing.T) {
	const ch = "e42"

	assertAllTagged := func(t *testing.T, mock *recordingRunner) {
		t.Helper()
		if len(mock.inputs) == 0 {
			t.Fatal("no command was issued; the case proves nothing")
		}
		for i, got := range mock.channels() {
			if got != ch {
				t.Errorf("input %d (%q) ChannelID = %q, want %q",
					i, mock.commands[i], got, ch)
			}
		}
	}

	t.Run("Ensure", func(t *testing.T) {
		mock := &recordingRunner{}
		if _, _, _, _, err := Ensure(context.Background(), mock, ch, t.TempDir(), 42, []string{".env"}); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		assertAllTagged(t, mock)
	})

	t.Run("EnsureFailureDiscard", func(t *testing.T) {
		// Install fails after `worktree add`: failEnsure -> discardPartialWorktree
		// issues remove/prune/update-ref, and every one must stay tagged.
		mock := &recordingRunner{failOn: "just install"}
		if _, _, _, _, err := Ensure(context.Background(), mock, ch, t.TempDir(), 42, nil); err == nil {
			t.Fatal("expected the failed install to be reported")
		}
		assertAllTagged(t, mock)
		if !mock.contains("worktree remove") || !mock.contains("worktree prune") {
			t.Fatalf("discard path did not run: %v", mock.commands)
		}
	})

	t.Run("CopyIgnored", func(t *testing.T) {
		mock := &recordingRunner{outputs: map[string]runners.Output{
			"git ls-files -z": {Output: "", ExitCode: "0"},
		}}
		if err := CopyIgnored(context.Background(), mock, ch, t.TempDir(), t.TempDir(), []string{".env"}); err != nil {
			t.Fatalf("CopyIgnored: %v", err)
		}
		assertAllTagged(t, mock)
	})

	t.Run("SquashMergeToDefault", func(t *testing.T) {
		root := t.TempDir()
		mock := &recordingRunner{outputs: map[string]runners.Output{
			"symbolic-ref":              {Output: "origin/main\n", ExitCode: "0"},
			"diff --cached --name-only": {Output: "widget.go\n", ExitCode: "0"},
		}}
		abs := filepath.Join(root, ".agents", "worktrees", "e42")
		if err := SquashMergeToDefault(context.Background(), mock, ch, root, abs, "asimi/e42", "feat: widget e42"); err != nil {
			t.Fatalf("SquashMergeToDefault: %v", err)
		}
		assertAllTagged(t, mock)
	})

	t.Run("Remove", func(t *testing.T) {
		mock := &recordingRunner{}
		root := t.TempDir()
		abs := filepath.Join(root, ".agents", "worktrees", "e42")
		if err := Remove(context.Background(), mock, ch, root, abs, "asimi/e42"); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		assertAllTagged(t, mock)
	})

	t.Run("AbortRebase", func(t *testing.T) {
		mock := &recordingRunner{}
		if err := AbortRebase(context.Background(), mock, ch, t.TempDir()); err != nil {
			t.Fatalf("AbortRebase: %v", err)
		}
		assertAllTagged(t, mock)
	})

	t.Run("RefExists", func(t *testing.T) {
		mock := &recordingRunner{outputs: map[string]runners.Output{
			"rev-parse --verify": {Output: "abc123\n", ExitCode: "0"},
		}}
		if !RefExists(context.Background(), mock, ch, t.TempDir(), "refs/heads/asimi/e42") {
			t.Fatal("RefExists = false, want true")
		}
		assertAllTagged(t, mock)
	})

	t.Run("DefaultBranch", func(t *testing.T) {
		mock := &recordingRunner{outputs: map[string]runners.Output{
			"rev-parse --abbrev-ref HEAD": {Output: "main\n", ExitCode: "0"},
		}}
		if got := DefaultBranch(context.Background(), mock, ch, t.TempDir()); got != "main" {
			t.Fatalf("DefaultBranch = %q, want main", got)
		}
		assertAllTagged(t, mock)
	})

	t.Run("LinkedWorktreePath", func(t *testing.T) {
		mock := &recordingRunner{outputs: map[string]runners.Output{
			"worktree list": {Output: "worktree /tmp/repo\nbranch refs/heads/main\n", ExitCode: "0"},
		}}
		LinkedWorktreePath(context.Background(), mock, ch, t.TempDir(), "main")
		assertAllTagged(t, mock)
	})

	t.Run("ResolvePassesChannelThrough", func(t *testing.T) {
		// Resolve is `:switch`'s sole caller today: it carries its caller's
		// channel unchanged — empty for the Ruler's command (active-tab
		// fallback stays intact), non-empty when a ritual reaches it.
		empty := &recordingRunner{outputs: map[string]runners.Output{
			"worktree list": {Output: "worktree /tmp/repo\nbranch refs/heads/main\n", ExitCode: "0"},
		}}
		if _, err := Resolve(context.Background(), empty, "", t.TempDir(), "feature/x"); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		for i, got := range empty.channels() {
			if got != "" {
				t.Errorf("input %d (%q) ChannelID = %q, want empty for a Ruler-typed :switch", i, empty.commands[i], got)
			}
		}

		tagged := &recordingRunner{outputs: map[string]runners.Output{
			"worktree list": {Output: "worktree /tmp/repo\nbranch refs/heads/main\n", ExitCode: "0"},
		}}
		if _, err := Resolve(context.Background(), tagged, ch, t.TempDir(), "feature/x"); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		assertAllTagged(t, tagged)
	})
}

// TestWorktreeInputLiteralsCarryChannel is the e1175 source guard: a new
// runners.Input literal added to the worktree package must carry a ChannelID,
// or the site becomes a silent active-tab leak the moment its runner gains a
// message channel. The command text is unchanged by the tag, so only a source
// scan can catch a forgotten field at a call site that no test drives.
func TestWorktreeInputLiteralsCarryChannel(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	seen := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		text := string(src)
		for _, block := range scanInputLiterals(text) {
			seen++
			flat := strings.Join(strings.Fields(block), "")
			if !strings.Contains(flat, "ChannelID:") {
				t.Errorf("%s: runners.Input literal without ChannelID:\n%s", f, block)
				continue
			}
			if strings.Contains(flat, `ChannelID:"")`) || strings.Contains(flat, `ChannelID:""`) {
				t.Errorf("%s: runners.Input literal with a hard-coded empty ChannelID:\n%s", f, block)
			}
		}
	}
	if seen == 0 {
		t.Fatal("guard found no runners.Input literals; the scan needle is stale")
	}
}

// scanInputLiterals returns every brace-balanced runners.Input{...} literal in
// src.
func scanInputLiterals(src string) (blocks []string) {
	const needle = "runners.Input{"
	for i := 0; ; {
		idx := strings.Index(src[i:], needle)
		if idx < 0 {
			return blocks
		}
		start := i + idx
		depth := 0
		end := -1
		for j := start + len(needle) - 1; j < len(src); j++ {
			switch src[j] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = j
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return blocks
		}
		blocks = append(blocks, src[start:end+1])
		i = end + 1
	}
}

// TestRelativeWorktree_RejectsEscapeAndMainTree pins the security-critical
// guards: the main tree itself and any path escaping root must be rejected;
// a genuine child path must be accepted as a relative path.
func TestRelativeWorktree_RejectsEscapeAndMainTree(t *testing.T) {
	root := t.TempDir()

	if _, ok := relativeWorktree(root, root); ok {
		t.Error("the main tree itself must be rejected")
	}
	if _, ok := relativeWorktree(root, ""); ok {
		t.Error("empty worktree path must be rejected")
	}
	if _, ok := relativeWorktree(root, filepath.Join(root, "..", "escape")); ok {
		t.Error("a path escaping root must be rejected")
	}
	child := filepath.Join(root, ".agents", "worktrees", "e7")
	rel, ok := relativeWorktree(root, child)
	if !ok {
		t.Fatalf("child worktree %q under root must be accepted", child)
	}
	if rel != filepath.Join(".agents", "worktrees", "e7") {
		t.Errorf("rel = %q, want %q", rel, filepath.Join(".agents", "worktrees", "e7"))
	}
}
