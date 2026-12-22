// Package worktree manages deterministic per-edict git worktrees.
//
// Each edict gets one worktree at .agents/worktrees/e{ID} on branch
// asimi/e{ID}, reused by every ritual of that edict. All git and shell
// work is delegated to a runners.Runner so the same code path works on
// the host and inside the podman sandbox. The package is deliberately
// small: create/enter, carry ignored files, squash-merge on seal, remove.
package worktree

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"al.essio.dev/pkg/shellescape"

	"github.com/afittestide/asimi/internal/runners"
)

// skippedFilePattern matches the per-file warning emitted by CopyIgnored's
// shell loop when an individual ignored file cannot be copied (e.g. permission
// denied or vanished mid-copy).
var skippedFilePattern = regexp.MustCompile(`(?m)^asimi-worktree-skipped: (.+)$`)

// Branch returns the deterministic branch name for an edict.
func Branch(edictID uint) string {
	return fmt.Sprintf("asimi/e%d", edictID)
}

// RelPath returns the worktree path relative to the project root.
func RelPath(edictID uint) string {
	return filepath.Join(".agents", "worktrees", fmt.Sprintf("e%d", edictID))
}

// Ensure idempotently creates the edict's branch and worktree, installs
// dependencies inside it, and carries over the gitignored files allowed by
// ignoreGlobs. It returns the absolute path, the project-root-relative path,
// the branch name, and whether the worktree was created (false when an
// existing one was reused).
//
// Atomicity invariant: the directory at abs only ever exists as a *fully
// prepared* worktree. The reuse guard at the top treats the directory's mere
// presence as "done", so any failure after `git worktree add` (a failed
// dependency install or ignored-file copy) must remove the partial worktree and
// its branch before returning. Otherwise the next ritual silently reuses the
// half-built directory and fails forever. Because creation is all-or-nothing,
// the guard never sees a poisoned tree.
//
// Creating depends on the runner supporting shell pipelines: dependency
// install and ignored-file copy are single shell invocations.
//
// ignoreGlobs is the allowlist of gitignore-style globs whose ignored files are
// carried into the worktree; nil or empty copies nothing.
func Ensure(ctx context.Context, r runners.Runner, channelID, root string, edictID uint, ignoreGlobs []string) (abs, rel, branch string, created bool, err error) {
	if root == "" {
		return "", "", "", false, fmt.Errorf("worktree: empty project root")
	}
	if r == nil {
		return "", "", "", false, fmt.Errorf("worktree: no runner configured")
	}

	rel = RelPath(edictID)
	abs = filepath.Join(root, rel)
	branch = Branch(edictID)

	// Idempotent reuse: all rituals of an edict share one worktree.
	if _, statErr := os.Stat(abs); statErr == nil {
		return abs, rel, branch, false, nil
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", "", "", false, fmt.Errorf("mkdir worktrees: %w", err)
	}

	addCmd := fmt.Sprintf("git worktree add -B %s %s", shellescape.Quote(branch), shellescape.Quote(abs))
	if _, err := run(ctx, r, channelID, addCmd, "create secluded worktree for edict"); err != nil {
		return "", "", "", false, err
	}

	// Past this point the worktree directory exists: every failure must
	// discard it so the reuse guard cannot accept a half-built tree.
	installCmd := fmt.Sprintf("cd %s && just install", shellescape.Quote(abs))
	if _, err := run(ctx, r, channelID, installCmd, "install dependencies in worktree"); err != nil {
		return "", "", "", false, failEnsure(ctx, r, channelID, root, abs, branch, err)
	}

	if err := CopyIgnored(ctx, r, channelID, root, abs, ignoreGlobs); err != nil {
		return "", "", "", false, failEnsure(ctx, r, channelID, root, abs, branch, err)
	}

	return abs, rel, branch, true, nil
}

// failEnsure discards a worktree that failed to finish preparing and returns
// err, annotated when the discard itself fails so the operator knows the
// directory may still be present (never silently poisoned).
func failEnsure(ctx context.Context, r runners.Runner, channelID, root, abs, branch string, cause error) error {
	if discardErr := discardPartialWorktree(ctx, r, channelID, root, abs, branch); discardErr != nil {
		return fmt.Errorf("%w (discard partial worktree: %v)", cause, discardErr)
	}
	return cause
}

// discardPartialWorktree removes a half-prepared worktree and its branch,
// mirroring Remove. `git worktree remove` refuses a tree with untracked files
// (e.g. partially installed dependencies) and the sandbox forbids --force, so
// when the clean removal fails the directory is dropped directly and its
// metadata pruned — the point is that no reusable directory survives.
func discardPartialWorktree(ctx context.Context, r runners.Runner, channelID, root, abs, branch string) error {
	removeCmd := fmt.Sprintf("git -C %s worktree remove %s", shellescape.Quote(root), shellescape.Quote(abs))
	if _, err := run(ctx, r, channelID, removeCmd, "discard partial worktree"); err != nil {
		if rmErr := os.RemoveAll(abs); rmErr != nil {
			return fmt.Errorf("git worktree remove: %v; remove dir: %w", err, rmErr)
		}
	}
	pruneCmd := fmt.Sprintf("git -C %s worktree prune", shellescape.Quote(root))
	if _, err := run(ctx, r, channelID, pruneCmd, "prune partial worktree metadata"); err != nil {
		return err
	}
	branchCmd := fmt.Sprintf("git -C %s update-ref -d refs/heads/%s", shellescape.Quote(root), shellescape.Quote(branch))
	if _, err := run(ctx, r, channelID, branchCmd, "delete partial worktree branch"); err != nil {
		return err
	}
	return nil
}

// CopyIgnored copies the gitignored files matching globs from root into the
// worktree at abs, so local-only files (env files) travel with the worktree.
//
// The allowlist is bounded on purpose: the list is passed to git as pathspecs
// (`-- <glob>`) instead of copying every ignored file, so caches, built
// binaries, logs and jobs/ do not multiply per edict. An empty globs list is an
// explicit no-op — there is nothing to carry.
//
// The copy is best-effort: the portable `git ls-files -z` + `cp -P -p` shell
// loop skips an individual unreadable (or vanished) entry and still exits zero,
// and each skipped entry is surfaced as a slog.Warn naming its path. A single
// bad ignored file must not sink a ritual.
func CopyIgnored(ctx context.Context, r runners.Runner, channelID, root, abs string, globs []string) error {
	if r == nil {
		return fmt.Errorf("worktree: no runner configured")
	}
	if len(globs) == 0 {
		return nil
	}
	// Build the pathspec: `-- <glob>...` restricts git to the declared
	// allowlist, so an unbounded `--ignored` sweep can never happen. Quoted
	// globs survive the shell, but git expands them as pathspecs (shell
	// globbing does not apply to an unexpanded literal in a non-matching
	// directory).
	quoted := make([]string, 0, len(globs))
	for _, g := range globs {
		quoted = append(quoted, shellescape.Quote(g))
	}
	// .agents/worktrees is itself gitignored, so the loop skips it to prevent
	// a new worktree from copying every other worktree into itself.
	// set -o pipefail ensures a git ls-files failure is never silently
	// swallowed as EOF by the consumer loop.
	cmd := fmt.Sprintf(
		"set -o pipefail && cd %s && git ls-files -z --others --ignored --exclude-standard -- %s | "+
			"while IFS= read -r -d '' f; do "+
			"case \"$f\" in .agents/worktrees/*) continue ;; esac; "+
			"dest=%s/\"$f\"; "+
			"if ! mkdir -p -- \"$(dirname -- \"$dest\")\" 2>/dev/null || ! cp -P -p -- \"$f\" \"$dest\" 2>/dev/null; then "+
			"printf 'asimi-worktree-skipped: %%s\\n' \"$f\"; "+
			"fi; "+
			"done",
		shellescape.Quote(root), strings.Join(quoted, " "), shellescape.Quote(abs))
	out, err := run(ctx, r, channelID, cmd, "copy gitignored files into worktree")
	if err != nil {
		return err
	}
	for _, m := range skippedFilePattern.FindAllStringSubmatch(out.Output, -1) {
		slog.Warn("worktree: skipped ignored file during copy", "path", m[1])
	}
	return nil
}

// fsyncLooseObjects is git's per-invocation durability switch: it makes git
// fsync each loose object it writes. The default does not, so a just-written
// object can be a torn read for a concurrent process on a stacked filesystem
// (incident 9f8b980c998a6c32: "loose object … is corrupt" after git re-read a
// tree it had itself just written, the object later proving byte-valid).
const fsyncLooseObjects = "-c core.fsync=loose-object"

// LooseObjectCorrupt reports whether err is git's torn read of a freshly
// written loose object. That failure is transient rather than disk rot, so the
// caller may retry the operation once before giving up.
//
// The wording is git-version-specific. git 2.39 reports
// "fatal: loose object … is corrupt"; git 2.55 reports the same torn read on
// "error: unable to unpack … header" and "error: inflate: data stream error"
// lines (the "is corrupt" line may not reach the caller). The predicate matches
// any of those shapes so the single retry fires on both. It stays false for
// ordinary merge conflicts and for a genuinely absent branch, which carry none
// of these markers.
func LooseObjectCorrupt(err error) bool {
	if err == nil {
		return false
	}
	return LooseObjectCorruptMessage(err.Error())
}

// LooseObjectCorruptMessage reports whether msg (git's output, whether or not it
// was wrapped into an error) describes a torn loose-object read. Callers that
// see git's output as text — the retry heal hook, for instance — use it so they
// cannot drift from the production condition.
func LooseObjectCorruptMessage(msg string) bool {
	if strings.Contains(msg, "loose object") && strings.Contains(msg, "is corrupt") {
		return true
	}
	// git 2.55's mid-replay wording: the torn object surfaces as an unpack or
	// inflate failure rather than the "is corrupt" summary line.
	if strings.Contains(msg, "unable to unpack") && strings.Contains(msg, "header") {
		return true
	}
	return strings.Contains(msg, "inflate: data stream error")
}

// AbortRebase clears leftover rebase state in the worktree at abs so a retry can
// start. A rebase writes a tree for every replayed commit, so a torn read at any
// pick other than the last leaves .git/rebase-merge behind (or rebase-apply for
// the apply backend); git then refuses a fresh `git rebase` with "It seems that
// there is already a rebase-merge directory". Without this the seal's single
// retry is a no-op that wedges the worktree (incident 9f8b980c998a6c32).
//
// The command is unconditional — git's "No rebase in progress?" answer is the
// common case and is treated as success (abort has nothing to undo), so the
// caller never needs to probe the git dir. A real abort failure is returned: the
// retry must not proceed on stale in-progress rebase state.
func AbortRebase(ctx context.Context, r runners.Runner, channelID, abs string) error {
	if r == nil {
		return fmt.Errorf("worktree: no runner configured")
	}
	if abs == "" {
		return fmt.Errorf("worktree: missing path")
	}
	const description = "abort stale rebase before retry"
	abortCmd := fmt.Sprintf("git -C %s rebase --abort", shellescape.Quote(abs))
	out, err := r.Run(ctx, runners.Input{
		Command:        abortCmd,
		Description:    description,
		ChannelID:      channelID,
		BypassApproval: true,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", description, err)
	}
	if out.ExitCode != "" && out.ExitCode != "0" {
		// git exits 128 when there is nothing to abort; that is the clean
		// case, not a failure.
		if NoRebaseInProgress(out.Output) {
			return nil
		}
		return fmt.Errorf("%s: exit %s: %s", description, out.ExitCode, strings.TrimSpace(out.Output))
	}
	return nil
}

// NoRebaseInProgress reports whether msg is git's "nothing to abort" answer,
// which AbortRebase treats as success. The wording is git-version-specific and
// differs only in case: git 2.39 says "fatal: No rebase in progress?" and git
// 2.56 says "fatal: no rebase in progress". A case-sensitive match on the 2.39
// form misses the CI runner's 2.56, so the abort "fails", the caller skips its
// retry, and a transient torn loose object surfaces as a hard seal failure.
// Matching case-insensitively keeps the abort a clean no-op on every git.
func NoRebaseInProgress(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "no rebase in progress")
}

// SquashMergeToDefault rebases the branch at abs onto the repository's default
// branch, then squash-merges it into root as a single commit with the given
// message. On a rebase conflict it returns an error and leaves the worktree
// intact so the forge (工部) can resolve the conflict before the ruler reviews.
//
// Loose-object writes are fsynced (core.fsync=loose-object) rather than left to
// git's default: the object writer and the reader that rejected it can be the
// same process, so an unsynced object is a retryable torn read, not corruption.
//
// A fully-subsumed branch is a successful no-op, not an error: when the
// branch's patch is already on the target under a different commit (hand
// rescue, cherry-pick, a sibling pane), the rebase skips it and the squash
// merge stages nothing — git reports "Already up to date" and exits 0. The
// commit is then skipped and nil is returned, so the caller proceeds to Remove
// and the edict ascends with its worktree retired.
//
// The caller owns the commit message shape (AGENTS.md: feat:/bug:/chore: … e<N>).
func SquashMergeToDefault(ctx context.Context, r runners.Runner, channelID, root, abs, branch, summary string) error {
	if r == nil {
		return fmt.Errorf("worktree: no runner configured")
	}
	if root == "" || abs == "" || branch == "" {
		return fmt.Errorf("worktree: missing root, path or branch")
	}

	defaultBranch := DefaultBranch(ctx, r, channelID, root)

	rebaseCmd := fmt.Sprintf("git -C %s %s rebase %s", shellescape.Quote(abs), fsyncLooseObjects, shellescape.Quote(defaultBranch))
	if _, err := run(ctx, r, channelID, rebaseCmd, "rebase edict worktree onto default branch"); err != nil {
		return fmt.Errorf("rebase onto %s failed (worktree left intact): %w", defaultBranch, err)
	}

	mergeCmd := fmt.Sprintf("git -C %s %s merge --squash %s", shellescape.Quote(root), fsyncLooseObjects, shellescape.Quote(branch))
	if _, err := run(ctx, r, channelID, mergeCmd, "squash-merge edict worktree"); err != nil {
		return fmt.Errorf("squash-merge failed: %w", err)
	}

	// A branch whose patch is already on the target rebases to an ancestor of
	// HEAD, so merge --squash succeeds having staged nothing. Committing then
	// fails with "no changes added to commit" and the seal would report a false
	// failure; an empty index means the work is already landed.
	stagedCmd := fmt.Sprintf("git -C %s diff --cached --name-only", shellescape.Quote(root))
	staged, err := run(ctx, r, channelID, stagedCmd, "check squash-merge staged changes")
	if err != nil {
		return fmt.Errorf("inspect staged changes: %w", err)
	}
	if strings.TrimSpace(staged.Output) == "" {
		return nil
	}

	msg := strings.TrimSpace(summary)
	if msg == "" {
		msg = "chore: merge edict worktree"
	}
	commitCmd := fmt.Sprintf("git -C %s %s commit -m %s", shellescape.Quote(root), fsyncLooseObjects, shellescape.Quote(msg))
	if _, err := run(ctx, r, channelID, commitCmd, "commit squashed edict worktree"); err != nil {
		return fmt.Errorf("squash commit failed: %w", err)
	}

	return nil
}

// Remove detaches and deletes the worktree at abs and deletes its branch. root
// is the main working tree the commands run against.
//
// The force flags (`git worktree remove --force`, `git branch -D`) are
// forbidden by the sandbox git shim (Li 礼), so removal requires a clean
// worktree (the forge commits its work before the ruler's seal) and the branch
// is deleted via the update-ref plumbing instead. Removal failures are
// surfaced to the caller, which leaves the worktree intact for inspection.
func Remove(ctx context.Context, r runners.Runner, channelID, root, abs, branch string) error {
	if r == nil {
		return fmt.Errorf("worktree: no runner configured")
	}
	removeCmd := fmt.Sprintf("git -C %s %s worktree remove %s", shellescape.Quote(root), fsyncLooseObjects, shellescape.Quote(abs))
	if _, err := run(ctx, r, channelID, removeCmd, "remove sealed worktree"); err != nil {
		return err
	}
	pruneCmd := fmt.Sprintf("git -C %s %s worktree prune", shellescape.Quote(root), fsyncLooseObjects)
	if _, err := run(ctx, r, channelID, pruneCmd, "prune worktree metadata"); err != nil {
		return err
	}
	branchCmd := fmt.Sprintf("git -C %s %s update-ref -d refs/heads/%s", shellescape.Quote(root), fsyncLooseObjects, shellescape.Quote(branch))
	if _, err := run(ctx, r, channelID, branchCmd, "delete sealed worktree branch"); err != nil {
		return err
	}
	return nil
}

// DefaultBranch resolves the branch edict worktrees are rebased onto and
// squash-merged into. SquashMergeToDefault commits into root's checked-out
// branch, so that branch is the merge target and the rebase base must equal
// it — otherwise the worktree is replayed through history the target already
// carries. Root's checked-out branch is therefore preferred, then origin/HEAD
// (when it is a locally valid upstream), then "main". Resolution never fails:
// an unreadable answer degrades to the next candidate.
//
// The remote HEAD name is only used when it is a locally valid upstream: a
// local branch b, else the remote-tracking ref origin/b. Returning the bare b
// when only origin/b exists makes git rebase/merge fail with "invalid upstream
// 'b'" (see edict 955).
func DefaultBranch(ctx context.Context, r runners.Runner, channelID, root string) string {
	if r == nil || root == "" {
		return "main"
	}
	head := fmt.Sprintf("git -C %s rev-parse --abbrev-ref HEAD", shellescape.Quote(root))
	if out, err := run(ctx, r, channelID, head, "resolve default branch"); err == nil {
		// "HEAD" means detached — no checked-out branch to merge into.
		if b := strings.TrimSpace(out.Output); b != "" && b != "HEAD" {
			return b
		}
	}
	symRef := fmt.Sprintf("git -C %s symbolic-ref --short refs/remotes/origin/HEAD", shellescape.Quote(root))
	if out, err := run(ctx, r, channelID, symRef, "resolve default branch"); err == nil {
		if b := strings.TrimSpace(out.Output); b != "" {
			b = strings.TrimPrefix(b, "origin/")
			if RefExists(ctx, r, channelID, root, "refs/heads/"+b) {
				return b
			}
			if RefExists(ctx, r, channelID, root, "refs/remotes/origin/"+b) {
				return "origin/" + b
			}
		}
	}
	return "main"
}

// RefExists reports whether ref resolves in root. It is exported so the
// merge-worktree guard can fail fast on a missing edict branch.
func RefExists(ctx context.Context, r runners.Runner, channelID, root, ref string) bool {
	cmd := fmt.Sprintf("git -C %s rev-parse --verify --quiet %s", shellescape.Quote(root), shellescape.Quote(ref))
	out, err := run(ctx, r, channelID, cmd, "check ref "+ref)
	if err != nil {
		return false
	}
	return strings.TrimSpace(out.Output) != ""
}

// run executes a command with approval bypassed and treats a non-zero exit
// code as an error. Runners report command failures through ExitCode rather
// than the returned error, so both must be checked.
func run(ctx context.Context, r runners.Runner, channelID, command, description string) (runners.Output, error) {
	out, err := r.Run(ctx, runners.Input{
		Command:        command,
		Description:    description,
		ChannelID:      channelID,
		BypassApproval: true,
	})
	if err != nil {
		return out, fmt.Errorf("%s: %w", description, err)
	}
	if out.ExitCode != "" && out.ExitCode != "0" {
		return out, fmt.Errorf("%s: exit %s: %s", description, out.ExitCode, strings.TrimSpace(out.Output))
	}
	return out, nil
}
