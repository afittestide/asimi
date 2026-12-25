package court

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	cucumberexpressions "github.com/cucumber/cucumber-expressions/go/v19"

	"al.essio.dev/pkg/shellescape"

	"github.com/afittestide/asimi/court/tools"
	"github.com/afittestide/asimi/internal/config"
	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/internal/utils"
	"github.com/afittestide/asimi/internal/worktree"
	"github.com/afittestide/asimi/storage"
)

// StepDefKind distinguishes bash commands from builtin handlers
type StepDefKind int

const (
	StepDefBash    StepDefKind = iota // "!" prefix — inline bash command
	StepDefBuiltin                    // matched via cucumber-expressions registry
)

// StepDefEntry is a resolved step definition ready for execution
type StepDefEntry struct {
	Kind    StepDefKind
	Key     string // output key for given context (e.g. "edict", "manifests", or sanitized command)
	Command string // for bash: the raw command; for builtin: the handler name
}

// StepDef maps a cucumber expression pattern to a handler
type StepDef struct {
	Pattern    string // cucumber expression pattern
	HandlerKey string // key used to dispatch to runGiven/runThen
	OutputKey  string // key stored in exec.Data
	expression cucumberexpressions.Expression
}

// StepDefRegistry holds registered step definitions matched via cucumber-expressions
type StepDefRegistry struct {
	paramRegistry *cucumberexpressions.ParameterTypeRegistry
	defs          []StepDef
}

// NewStepDefRegistry creates a registry with built-in given step definitions
func NewStepDefRegistry() *StepDefRegistry {
	r := &StepDefRegistry{
		paramRegistry: cucumberexpressions.NewParameterTypeRegistry(),
	}
	// Register built-in given steps
	builtins := []struct {
		pattern    string
		handlerKey string
		outputKey  string
	}{
		{"the edict details", "get_edict", "edict"},
		{"an edict's worktree", "prepare_worktree", "worktree"},
		{"a lock on the blessed branch", "acquire_blessed_branch_lock", ""},
		{"the edict branch exists", "check_edict_branch", "edict_branch_exists"},
		{"the court status", "get_court_status", "court_status"},
		{"the manifests", "get_manifests", "manifests"},
		{"the verdicts", "get_verdicts", "verdicts"},
		{"the precedents", "get_precedents", "precedents"},
		{"the earth status", "get_earth_status", "earth_status"},
		{"the borderlands", "get_borderlands", "borderlands"},
		{"manifests for the borderlands", "create_borderland_manifests", "borderland_manifests"},
		{"the edict is sealed", "seal_edict", "sealed"},
		{"the ruler approves", "ask_ruler", "approved"},
		{"a clear working directory", "check_clean_working_directory", "working_directory_clean"},
		{"the infrastructure templates", "get_infrastructure_templates", "infrastructure_templates"},
		{"build the sandbox", "build_sandbox", "sandbox_build"},
		{"the sandbox is ready", "verify_sandbox_ready", "sandbox_ready"},
		{"the sandbox is healthy", "verify_sandbox_up", "sandbox_healthy"},
		{"the project metadata", "get_project_metadata", "project_metadata"},
		{"the edict awaits ruler's seal", "await_ruler_seal", "awaiting_seal"},
		{"the edict is merged", "merge_edict_worktree", ""},
		{"the edict ascended to heaven", "ascend_edict", ""},
		{"the infrastructure is staged", "stage_infrastructure", "infrastructure_staged"},
		{"record the judge's seal", "record_judge_seal", ""},
		{"record the chancellor's seal", "record_chancellor_seal", ""},
		{"record the chancellor's intent seal", "record_chancellor_intent_seal", ""},
		{"request ruler intent approval", "request_ruler_intent_approval", ""},
		{"record the ling completed", "record_ling_completed", ""},
		{"the verdicts are passed", "check_verdicts_passed", ""},
		{"the precedent is approved", "check_precedent_approved", ""},
		{"the unsealed edicts", "get_unsealed_edicts", "unsealed_edicts"},
		{"the edict lings", "get_lings", "lings"},
		{"the lings form a valid DAG", "check_ling_dag", ""},
		{"there are pending lings", "has_pending_lings", ""},
		{"a heaven's snapshot", "get_heaven_snapshot", "heaven_snapshot"},
		{"Asimi's versions", "check_asimi_version", "asimi_version"},
	}
	for _, b := range builtins {
		_ = r.Register(b.pattern, b.handlerKey, b.outputKey) // builtin patterns are known-good
	}
	return r
}

// Register adds a step definition to the registry
func (r *StepDefRegistry) Register(pattern, handlerKey, outputKey string) error {
	expr, err := cucumberexpressions.NewCucumberExpression(pattern, r.paramRegistry)
	if err != nil {
		return fmt.Errorf("invalid cucumber expression %q: %w", pattern, err)
	}
	r.defs = append(r.defs, StepDef{
		Pattern:    pattern,
		HandlerKey: handlerKey,
		OutputKey:  outputKey,
		expression: expr,
	})
	return nil
}

// Match finds the first step definition that matches the given text
func (r *StepDefRegistry) Match(text string) (*StepDef, error) {
	for i := range r.defs {
		args, err := r.defs[i].expression.Match(text)
		if err != nil {
			return nil, err
		}
		if args != nil {
			return &r.defs[i], nil
		}
	}
	return nil, nil
}

// execRunner returns the runner an execution uses. It falls back to the
// Court-wide runner for directly-constructed or system executions.
func (r *RitualRunner) execRunner(exec *RitualExecution) runners.Runner {
	if exec != nil && exec.runner != nil {
		return exec.runner
	}
	return r.runner
}

// ensureExecContext seeds an execution's runner/repoInfo from the runner's
// Court-wide defaults when they were not resolved by Start. It keeps direct
// runGiven/runThen invocations (tests, recovery) working without reading
// shared fields during a run. The Court-wide repoInfo is read under cfgMu so a
// concurrent SetConfig (a model switch or reconnect) cannot race the seed
// (edict 1036).
func (r *RitualRunner) ensureExecContext(exec *RitualExecution) {
	if exec == nil {
		return
	}
	if exec.runner == nil {
		exec.runner = r.runner
	}
	if exec.repoInfo.ProjectRoot == "" {
		_, _, repoTarget := r.sessionConfig()
		exec.repoInfo = repoTarget
	}
}

// seededExec returns a non-nil execution routed with the runner's defaults,
// creating a throwaway one for direct helper invocations that pass nil.
func (r *RitualRunner) seededExec(exec *RitualExecution) *RitualExecution {
	if exec == nil {
		exec = &RitualExecution{}
	}
	r.ensureExecContext(exec)
	return exec
}

// commitStagedWork commits whatever the manifest staging step left in the
// index, inside the execution's effective root (the worktree when the edict is
// routed into one). It is the seal-chain invariant: the edict branch must carry
// the work, otherwise the ruler's seal cannot rebase and squash-merge a clean
// worktree. It no-ops when nothing is staged, so an edict whose forge already
// committed does not trip an empty-commit error.
func (r *RitualRunner) commitStagedWork(ctx context.Context, exec *RitualExecution) error {
	if exec.runner == nil {
		return fmt.Errorf("no runner configured for committing manifests")
	}
	// Route into the worktree explicitly when we know it; otherwise fall back
	// to the runner's own working directory (direct test/recovery launches).
	prefix := "git "
	if root := exec.repoInfo.EffectiveRoot(); root != "" {
		prefix = fmt.Sprintf("git -C %s ", shellescape.Quote(root))
	}

	// `diff --cached --quiet` exits 0 when the index matches HEAD (nothing
	// staged) and 1 when there is staged work.
	diffOut, err := exec.runner.Run(ctx, runners.Input{
		Command:        prefix + "diff --cached --quiet",
		Description:    "check for staged work in the worktree",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	})
	if err != nil {
		return fmt.Errorf("failed to inspect the index: %w", err)
	}
	if diffOut.ExitCode == "0" {
		return nil // nothing staged — avoid an empty-commit error
	}
	if diffOut.ExitCode != "1" {
		return fmt.Errorf("git diff --cached failed (exit %s): %s", diffOut.ExitCode, diffOut.Output)
	}

	summary := edictCommitSummary(r.db, exec.Username, exec.Project, exec.EdictID)
	commitOut, err := exec.runner.Run(ctx, runners.Input{
		Command:        prefix + "commit -m " + shellescape.Quote(summary),
		Description:    "commit staged work in the worktree",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	})
	if err != nil {
		return fmt.Errorf("failed to commit staged work: %w", err)
	}
	if commitOut.ExitCode != "0" {
		return fmt.Errorf("git commit failed (exit %s): %s", commitOut.ExitCode, commitOut.Output)
	}
	return nil
}

// runGiven runs a builtin given function and returns the result
func (r *RitualRunner) runGiven(ctx context.Context, exec *RitualExecution, fn string) (interface{}, error) {
	r.ensureExecContext(exec)
	givenKey := exec.EdictKey()
	switch fn {
	case "get_edict":
		if exec.EdictID == 0 {
			r.logger.Warn("failed to get edict", "key", givenKey)
			return map[string]string{"status": "no edict (system event)"}, nil
		}
		return r.getEdict(givenKey)
	case "prepare_worktree":
		return r.prepareWorktree(ctx, exec)
	case "acquire_blessed_branch_lock":
		return r.acquireBlessedBranchLock(exec)
	case "check_edict_branch":
		return r.checkEdictBranch(ctx, exec)
	case "get_court_status":
		return r.getCourtStatus(givenKey)
	case "get_manifests":
		return r.arrangeGetManifests(givenKey)
	case "get_verdicts":
		return r.arrangeGetVerdicts(givenKey)
	case "get_precedents":
		return r.arrangeGetPrecedents(givenKey)
	case "get_earth_status":
		return r.getEarthStatus(ctx, exec)
	case "get_borderlands":
		return r.getBorderlands(ctx, exec)
	case "create_borderland_manifests":
		return r.createBorderlandManifests(ctx, exec)
	case "check_clean_working_directory":
		return r.checkCleanWorkingDirectory(ctx, exec)
	case "get_infrastructure_templates":
		return r.getInfrastructureTemplates(ctx, exec)
	case "build_sandbox":
		return r.buildSandbox(ctx, exec)
	case "verify_sandbox_ready":
		return r.verifySandboxReady(ctx, exec)
	case "get_project_metadata":
		return r.getProjectMetadata(ctx, exec)
	case "get_unsealed_edicts":
		return r.getUnsealedEdicts(ctx, exec)
	case "get_lings":
		return r.getLings(givenKey)
	case "get_heaven_snapshot":
		return r.getHeavenSnapshot(ctx, exec)
	case "check_asimi_version":
		return r.checkAsimiVersion(ctx)
	default:
		return nil, fmt.Errorf("unknown given function: %s", fn)
	}
}

// prepareWorktree gives the ritual an isolated per-edict git worktree at
// .agents/worktrees/e{ID} on branch asimi/e{ID}. It is idempotent: every
// ritual of the edict reuses the same worktree. Isolation is achieved by
// routing the execution's runner into the worktree via RepoInfo.WorktreePath —
// ProjectRoot is never mutated, because the sandbox bind-mounts only
// ProjectRoot. The worktree path is stored on the execution's own runner and
// repoInfo, so concurrent edicts never race on shared runner state.
func (r *RitualRunner) prepareWorktree(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	root := exec.repoInfo.ProjectRoot
	if root == "" {
		return nil, fmt.Errorf("prepare_worktree: empty project root")
	}
	if exec.runner == nil {
		return nil, fmt.Errorf("prepare_worktree: no runner configured")
	}
	abs, rel, branch, _, err := worktree.Ensure(ctx, exec.runner, exec.ChannelID(), root, exec.EdictID, r.ignoreCopyGlobs())
	if err != nil {
		return nil, err
	}
	exec.repoInfo.WorktreePath = rel
	exec.repoInfo.IsWorktree = true
	if setter, ok := exec.runner.(runners.RepoInfoSetter); ok {
		setter.SetRepoInfo(exec.repoInfo)
	}
	r.logger.Info("worktree prepared", "path", abs, "edict", exec.EdictID, "branch", branch)
	return map[string]string{"path": abs, "branch": branch}, nil
}

// checkEdictBranch is the merge-worktree fail-fast guard (e1111): verify the
// edict's branch resolves before any merge work starts. Running it as a
// background given makes the ritual fail once, immediately — a background
// failure has no retry loop and never routes the forge a model turn — instead
// of burning retries on an edict that has nothing to merge.
//
// It must see the repo the merge itself will mutate, so the check runs on the
// mutation runner, not the sandboxed execution runner (e984). System/gitless
// ground no-ops exactly like mergeEdictWorktree, so those still ascend.
func (r *RitualRunner) checkEdictBranch(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	root := exec.repoInfo.ProjectRoot
	if root == "" || exec.repoInfo.Gitless() {
		return map[string]string{"status": "no branch to check (system/gitless ground)"}, nil
	}
	if exec.EdictID == 0 {
		return map[string]string{"status": "no branch to check (system event)"}, nil
	}
	branch := worktree.Branch(exec.EdictID)
	runner := r.mutationRunnerFor(root)
	if runner == nil {
		return nil, fmt.Errorf("check_edict_branch: no runner configured")
	}
	if !worktree.RefExists(ctx, runner, exec.ChannelID(), root, "refs/heads/"+branch) {
		return nil, fmt.Errorf(
			"edict has no branch to merge: %s is not a ref in %s — nothing to land, the ritual must not retry",
			branch, root)
	}
	return map[string]string{"status": "ok", "branch": branch}, nil
}

// acquireBlessedBranchLock takes the repo-scoped lease that serializes rituals
// mutating the repository root (the blessed branch: its index, HEAD and
// worktree registry) and stamps it on the execution. It is a background given
// for merge-worktree, so the lease spans the whole run — the forge's conflict
// retries included — and a queued merge rebases onto the already-landed first
// merge. Run's unwind defer releases it.
//
// A non-blocking probe comes first so the uncontended case emits no "queued"
// chatter: a merge that never waits must not flash a queue toast.
func (r *RitualRunner) acquireBlessedBranchLock(exec *RitualExecution) (interface{}, error) {
	root := exec.repoInfo.ProjectRoot
	if root == "" {
		return nil, nil // system/no-git — nothing to protect
	}
	if exec.repoInfo.Gitless() {
		// No heaven to ascend to: mergeEdictWorktree is a no-op here, so the
		// lease would guard nothing.
		return nil, nil
	}
	if r.blessedBranchLock == nil {
		// No guard to lease from: a wiring error, not a runtime condition.
		// Fail loudly rather than silently running the merge unserialized —
		// a silent unserialized merge is exactly the corruption this lease
		// exists to prevent. In production the Court always injects it.
		return nil, fmt.Errorf("acquire_blessed_branch_lock: no lease configured")
	}
	lock := r.blessedBranchLock(root)

	if !lock.TryLock() {
		// Contended: count the wait and tell the ruler what we are waiting
		// for. WaitOn distinguishes this from a same-edict queue wait, which
		// would otherwise render as "waiting for another ritual to finish" —
		// untrue here.
		var n int32
		if r.blessedWaiters != nil {
			n = r.blessedWaiters.Add(1)
		}
		exec.Notify(RitualStepMsg{
			Status:   "queued",
			WaitOn:   BlessedBranchWaitOn,
			QueueLen: int(n),
			Message:  "merge queued — waiting for another merge to finish",
		})
		lock.Lock()
		if r.blessedWaiters != nil {
			r.blessedWaiters.Add(-1)
		}
	}

	exec.repoLease = &repoLease{lock: lock, root: root}
	r.logger.Info("blessed-branch lease acquired", "root", root, "edict", exec.EdictID)
	return nil, nil
}

// mergeEdictWorktree lands the edict's worktree on the default branch as one
// squash commit and retires it. It is the step-def behind the merge-worktree
// ritual's "the edict is merged" then-step.
//
// It always operates on the project ROOT (exec.repoInfo.ProjectRoot), never
// the worktree-routed runner: the ritual deliberately declares no `given: an
// edict's worktree`, so prepare_worktree never runs and exec.runner stays the
// root runner. The git commands run through the Court-injected mutation
// runner, which is a host runner — the container bind-mounts a single
// worktree, so a sandboxed shell cannot mutate the shared repo (e984).
//
// Returns nil (a landed, ascending no-op) when there is no repository, no
// worktree, or the squash is fully subsumed (e974: the branch's patch is
// already on the target). Returns an error on a real failure — a rebase
// conflict — so the ritual's on_failure: retry re-invokes it after the forge
// resolves the conflict; the worktree is left intact for that resolution.
func (r *RitualRunner) mergeEdictWorktree(ctx context.Context, exec *RitualExecution, key storage.EdictKey) error {
	root := exec.repoInfo.ProjectRoot
	if root == "" {
		return nil // system/no-git ritual — nothing to land
	}
	if exec.repoInfo.Gitless() {
		return nil // no heaven to ascend to
	}
	rel := worktree.RelPath(exec.EdictID)
	abs := filepath.Join(root, rel)
	if _, err := os.Stat(abs); err != nil {
		return nil // no worktree → nothing to land; the ritual still ascends
	}
	branch := worktree.Branch(exec.EdictID)
	msg := edictCommitSummary(r.db, key.Username, key.Project, exec.EdictID)
	runner := r.mutationRunnerFor(root)

	// Nested per-ling worktrees under a live edict worktree cannot be removed
	// with their parent, so sweep them first (e984).
	if r.sweepLingWorktrees != nil {
		r.sweepLingWorktrees(ctx, exec.EdictID)
	}

	err := worktree.SquashMergeToDefault(ctx, runner, exec.ChannelID(), root, abs, branch, msg)
	if worktree.LooseObjectCorrupt(err) {
		// A torn read of a just-written loose object, not disk rot. Clear any
		// stale rebase state first — git refuses a fresh rebase while a
		// half-finished one exists — then retry the whole operation exactly
		// once. No loop (e984).
		r.logger.Warn("retrying worktree merge after a corrupt loose object",
			"edict", exec.EdictID, "err", err)
		if abortErr := worktree.AbortRebase(ctx, runner, exec.ChannelID(), abs); abortErr != nil {
			r.logger.Error("could not clear stale rebase state before retry",
				"edict", exec.EdictID, "err", abortErr)
		} else {
			err = worktree.SquashMergeToDefault(ctx, runner, exec.ChannelID(), root, abs, branch, msg)
		}
	}
	if err != nil {
		// A conflict is the forge's to resolve; the ritual retries this step
		// after the `resolving` turn. Do NOT remove the worktree.
		return fmt.Errorf("land worktree: %w", err)
	}
	if err := worktree.Remove(ctx, runner, exec.ChannelID(), root, abs, branch); err != nil {
		// The work landed; only cleanup failed. The worktree is left intact
		// for inspection. Record that the merge itself succeeded so the
		// terminal failure event is explicit about which case this is — a
		// reader must never see "not merged" for a merge that succeeded.
		if exec.Data == nil {
			exec.Data = storage.JSON{}
		}
		exec.Data["merge_landed"] = true
		return fmt.Errorf("worktree landed but removal failed (left intact): %w", err)
	}
	// The worktree is gone; tear down the edict's container too. A missing
	// hook must not fail an already-landed merge.
	if r.closeEdictRunner != nil {
		r.closeEdictRunner(ctx, exec.EdictID)
	}
	return nil
}

// mutationRunnerFor resolves the runner used for repository mutations. It
// prefers the Court-injected host mutation runner (e984); a directly
// constructed runner without the hook falls back to its own runner.
func (r *RitualRunner) mutationRunnerFor(root string) runners.Runner {
	if r.mutationRunner != nil {
		return r.mutationRunner(root)
	}
	return r.runner
}

// ignoreCopyGlobs returns the configured allowlist of gitignored files to
// carry into a new edict worktree. It falls back to the built-in safe
// defaults when no sandbox config was injected, so a worktree always gets
// local config and never an unbounded ignored-file sweep.
func (r *RitualRunner) ignoreCopyGlobs() []string {
	r.cfgMu.RLock()
	globs := r.sandboxConfig
	r.cfgMu.RUnlock()
	if globs != nil && globs.IgnoreCopyGlobs != nil {
		return globs.IgnoreCopyGlobs
	}
	return config.DefaultIgnoreCopyGlobs()
}

func (r *RitualRunner) getUnsealedEdicts(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	sealService := storage.NewSealService(r.db)
	edicts, err := sealService.ListActiveEdicts(exec.Username, exec.Project)
	if err != nil {
		return nil, err
	}
	result := make([]map[string]interface{}, len(edicts))
	for i, e := range edicts {
		result[i] = map[string]interface{}{
			"edict_id":       e.ID,
			"summary":        e.IssueRef,
			"status":         "active",
			"updated_at":     e.UpdatedAt,
			"has_judge":      e.HasJudgeSeal,
			"has_chancellor": e.HasChancellorSeal,
		}
	}
	return result, nil
}

func (r *RitualRunner) getLings(key storage.EdictKey) (interface{}, error) {
	var lings []storage.Ling
	if err := r.db.Where("edict_id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).
		Order("created_at ASC").
		Find(&lings).Error; err != nil {
		return nil, fmt.Errorf("failed to get lings: %w", err)
	}
	if len(lings) == 0 {
		return nil, fmt.Errorf("no lings found for edict %d", key.ID)
	}
	// Return as JSON-friendly maps for template expansion and fork iteration
	result := make([]map[string]interface{}, len(lings))
	for i, l := range lings {
		result[i] = map[string]interface{}{
			"ling_id":      l.LingID,
			"edict_id":     l.EdictID,
			"description":  l.Description,
			"dependencies": l.Dependencies,
			"status":       string(l.Status),
		}
	}
	return result, nil
}

// checkLingDAG ensures ling dependencies form a DAG (no cycles) using DFS.
func checkLingDAG(lingList []storage.Ling) error {
	deps := make(map[string][]string)
	for _, ling := range lingList {
		deps[ling.LingID] = ling.Dependencies
	}

	visited := make(map[string]bool)
	inStack := make(map[string]bool)

	var hasCycle func(id string) bool
	hasCycle = func(id string) bool {
		visited[id] = true
		inStack[id] = true

		for _, dep := range deps[id] {
			if !visited[dep] {
				if hasCycle(dep) {
					return true
				}
			} else if inStack[dep] {
				return true
			}
		}

		inStack[id] = false
		return false
	}

	for _, ling := range lingList {
		if !visited[ling.LingID] {
			if hasCycle(ling.LingID) {
				return fmt.Errorf("circular dependency detected involving ling %s", ling.LingID)
			}
		}
	}
	return nil
}

func (r *RitualRunner) getHeavenSnapshot(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	repoInfo := exec.repoInfo

	if repoInfo.Gitless() {
		return map[string]string{
			"branch":        "",
			"latest_commit": "",
			"age":           "(no git repository — there is no heaven to snapshot)",
		}, nil
	}

	// Get the main branch name (default to "main")
	branch := repoInfo.BranchSlugOrDefault()

	// Get latest commit info from upstream branch
	output, err := runners.HostRun(ctx, runners.Input{
		Command:        fmt.Sprintf("git log -1 --format='%%H' origin/%s", branch),
		Description:    "get latest commit on upstream branch",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	}, repoInfo.ProjectRoot)
	latestCommit := ""
	if err == nil {
		latestCommit = strings.TrimSpace(output.Output)
		if len(latestCommit) > 7 {
			latestCommit = latestCommit[:7]
		}
	}

	// Calculate age of the commit
	ageStr := ""
	output2, err := runners.HostRun(ctx, runners.Input{
		Command:        fmt.Sprintf("git log -1 --format='%%cr' origin/%s", branch),
		Description:    "get age of upstream commit",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	}, repoInfo.ProjectRoot)
	if err == nil {
		ageStr = strings.TrimSpace(output2.Output)
	}

	return map[string]string{
		"branch":        branch,
		"latest_commit": latestCommit,
		"age":           ageStr,
	}, nil
}

func (r *RitualRunner) checkAsimiVersion(ctx context.Context) (interface{}, error) {
	latest, hasUpdate, err := utils.CheckForUpdates(ctx)
	if err != nil {
		r.logger.Debug("asimi version check failed", "error", err)
		return map[string]interface{}{
			"current_version": utils.AsimiVersion,
			"has_update":      false,
			"error":           err.Error(),
		}, nil
	}

	result := map[string]interface{}{
		"current_version": utils.AsimiVersion,
		"latest_version":  latest.Version,
		"has_update":      hasUpdate,
		"url":             latest.URL,
	}

	if hasUpdate {
		r.logger.Info("asimi update available",
			"current", utils.AsimiVersion,
			"latest", latest.Version,
			"url", latest.URL,
		)
	} else {
		r.logger.Debug("running latest asimi version", "version", utils.AsimiVersion)
	}

	return result, nil
}

func (r *RitualRunner) getEdict(key storage.EdictKey) (interface{}, error) {
	var edict storage.Edict
	if err := r.db.First(&edict, "id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).Error; err != nil {
		r.logger.Warn("Ritual runner failed to get edict", "key", key)
		return nil, err
	}
	sealService := storage.NewSealService(r.db)
	status, err := sealService.GetEdictStatus(key)
	if err != nil {
		status = storage.EdictActive // default if error
	}
	text := edict.Intent
	if text == "" {
		text = edict.Summary
	}
	return displayEnvelope{
		Data: map[string]interface{}{
			"edict_id": edict.ID,
			"summary":  edict.Summary,
			"intent":   edict.Intent,
			"status":   string(status),
		},
		Markdown: text,
	}, nil
}

func (r *RitualRunner) getCourtStatus(key storage.EdictKey) (interface{}, error) {
	// Refuse to run without a project — the shared SQLite database stores
	// edicts from every project under the same user, so an empty project
	// would return everyone's edicts.
	if key.Project == "" {
		return nil, fmt.Errorf("get_court_status: project is required")
	}
	// Use a single SQL query to fetch and filter edicts by derived status.
	// Scope every table — edicts and the seals/zhengming subqueries — to
	// (username, project), since edict IDs are not globally unique across
	// projects sharing the same SQLite database.
	var result []map[string]interface{}
	query := `
SELECT
    e.id, e.session_id, e.issue_ref, e.intent, e.created_at, e.updated_at,
    CASE
        WHEN e.cancelled_at IS NOT NULL THEN 'cancelled'
        WHEN EXISTS (SELECT 1 FROM seals s WHERE s.edict_id = e.id AND s.username = e.username AND s.project = e.project AND s.minister_id = 'ruler' AND s.realm = 'earth' AND s.stale_at IS NULL) THEN 'sealed'
        WHEN NOT EXISTS (SELECT 1 FROM seals s WHERE s.edict_id = e.id AND s.username = e.username AND s.project = e.project AND s.minister_id = 'ruler' AND s.realm = 'intent' AND s.stale_at IS NULL) THEN 'draft'
        WHEN EXISTS (SELECT 1 FROM zhengming_requests z WHERE z.edict_id = e.id AND z.username = e.username AND z.project = e.project AND z.status = 'pending') THEN 'blocked'
        WHEN EXISTS (SELECT 1 FROM ritual_executions re WHERE re.edict_id = e.id AND re.username = e.username AND re.project = e.project AND re.state = 'running') THEN 'active'
        ELSE 'intent-approved'
    END as status
FROM edicts e
WHERE e.username = ? AND e.project = ?
  AND NOT EXISTS (SELECT 1 FROM seals s WHERE s.edict_id = e.id AND s.username = e.username AND s.project = e.project AND s.minister_id = 'ruler' AND s.realm = 'earth' AND s.stale_at IS NULL)
ORDER BY e.updated_at DESC
`
	if err := r.db.Raw(query, key.Username, key.Project).Scan(&result).Error; err != nil {
		return nil, err
	}
	return result, nil
}

func (r *RitualRunner) arrangeGetManifests(key storage.EdictKey) (interface{}, error) {
	var manifests []storage.ForgeManifest
	if err := r.db.Where("edict_id = ? AND username = ? AND project = ?", key.ID, key.Username, key.Project).Find(&manifests).Error; err != nil {
		return nil, err
	}
	result := make([]map[string]interface{}, len(manifests))
	for i, m := range manifests {
		result[i] = map[string]interface{}{
			"manifest_id": m.ManifestID,
			"edict_id":    m.EdictID,
			"ling_id":     m.LingID,
			"file_path":   m.FilePath,
			"func_name":   m.FuncName,
			"content_sha": m.ContentSHA,
			"commit_hash": m.CommitHash,
			"status":      string(m.Status),
			"verdict_id":  m.VerdictID,
			"created_at":  m.CreatedAt,
			"updated_at":  m.UpdatedAt,
		}
	}
	return result, nil
}

func (r *RitualRunner) arrangeGetVerdicts(key storage.EdictKey) (interface{}, error) {
	var verdicts []storage.JudgeVerdict
	err := r.db.Joins("JOIN forge_manifests ON forge_manifests.manifest_id = judge_verdicts.manifest_id").
		Where("forge_manifests.edict_id = ? AND forge_manifests.username = ? AND forge_manifests.project = ?", key.ID, key.Username, key.Project).
		Find(&verdicts).Error
	if err != nil {
		return nil, err
	}
	result := make([]map[string]interface{}, len(verdicts))
	for i, v := range verdicts {
		result[i] = map[string]interface{}{
			"verdict_id":  v.VerdictID,
			"manifest_id": v.ManifestID,
			"outcome":     string(v.Outcome),
		}
	}
	return result, nil
}

func (r *RitualRunner) arrangeGetPrecedents(key storage.EdictKey) (interface{}, error) {
	var precedents []storage.CensorPrecedent
	err := r.db.Joins("JOIN forge_manifests ON forge_manifests.manifest_id = censor_precedents.manifest_id").
		Where("forge_manifests.edict_id = ? AND forge_manifests.username = ? AND forge_manifests.project = ?", key.ID, key.Username, key.Project).
		Find(&precedents).Error
	if err != nil {
		return nil, err
	}
	result := make([]interface{}, len(precedents))
	for i, p := range precedents {
		result[i] = map[string]interface{}{
			"precedent_id":  p.PrecedentID,
			"manifest_id":   p.ManifestID,
			"ruling":        string(p.Ruling),
			"principle":     p.Principle,
			"justification": p.Justification,
		}
	}
	return result, nil
}

// arrangeGetSeals queries the edict's seals and returns them as a slice of maps.
// Non-stale seals only — stale seals (invalidated by intent change) are excluded.
func (r *RitualRunner) arrangeGetSeals(key storage.EdictKey) (interface{}, error) {
	var seals []storage.Seal
	if err := r.db.Where("edict_id = ? AND username = ? AND project = ? AND stale_at IS NULL",
		key.ID, key.Username, key.Project).
		Order("sealed_at ASC").
		Find(&seals).Error; err != nil {
		return nil, err
	}
	result := make([]map[string]interface{}, len(seals))
	for i, s := range seals {
		result[i] = map[string]interface{}{
			"seal_id":     s.SealID,
			"minister_id": s.MinisterID,
			"realm":       s.Realm,
			"sealed_at":   s.SealedAt,
		}
	}
	return result, nil
}

// arrangeGetLings queries the edict's lings (sub-tasks) and returns them as a
// slice of maps. Unlike getLings (which errors on empty), this returns an empty
// slice for use in the scratchpad where no lings is a valid state.
func (r *RitualRunner) arrangeGetLings(key storage.EdictKey) (interface{}, error) {
	var lings []storage.Ling
	if err := r.db.Where("edict_id = ? AND username = ? AND project = ?",
		key.ID, key.Username, key.Project).
		Order("created_at ASC").
		Find(&lings).Error; err != nil {
		return nil, err
	}
	result := make([]map[string]interface{}, len(lings))
	for i, l := range lings {
		result[i] = map[string]interface{}{
			"ling_id":      l.LingID,
			"description":  l.Description,
			"dependencies": l.Dependencies,
			"status":       string(l.Status),
		}
	}
	return result, nil
}

// gitlessEarthMarker is the explicit marker returned by earth expressions when
// the project root has no git repository, so ministers cannot hallucinate git
// state on gitless ground.
const gitlessEarthMarker = "(no git repository — the borderlands are all)"

// getEarthStatus captures the three parts of the Earth realm:
// the capital (git log), the middle kingdom (git diff --staged), and the borderlands (git diff).
func (r *RitualRunner) getEarthStatus(ctx context.Context, exec *RitualExecution) (map[string]string, error) {
	exec = r.seededExec(exec)
	result := map[string]string{
		"earth_capital":        "",
		"earth_middle_kingdom": "",
		"earth_borderlands":    "",
	}

	if exec.repoInfo.Gitless() {
		result["earth_capital"] = gitlessEarthMarker
		result["earth_middle_kingdom"] = gitlessEarthMarker
		result["earth_borderlands"] = gitlessEarthMarker
		return result, nil
	}

	// Git operations always run on host (not in sandbox)
	gitRun := func(cmd, desc string) string {
		if exec.runner == nil {
			return ""
		}
		output, err := exec.runner.Run(ctx, runners.Input{
			Command:     cmd,
			Description: desc,
			ChannelID:   exec.ChannelID(),
		})
		if err == nil {
			return output.Output
		}
		return ""
	}

	result["earth_capital"] = gitRun("git log --oneline -20", "get capital status (git log)")
	result["earth_middle_kingdom"] = gitRun("git diff --staged", "get middle kingdom (git diff --staged)")
	result["earth_borderlands"] = gitRun("git diff", "get earth status: borderlands (git diff)")

	return result, nil
}

// getBorderlands captures unstaged changes and untracked files.
func (r *RitualRunner) getBorderlands(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	if exec.repoInfo.Gitless() {
		return map[string]string{
			"borderlands:changes":   gitlessEarthMarker,
			"borderlands:untracked": gitlessEarthMarker,
		}, nil
	}
	result := map[string]string{
		"borderlands:changes":   "",
		"borderlands:untracked": "",
	}
	// Git operations always run on host
	diff, err := runners.HostRun(ctx, runners.Input{
		Command:        "git diff",
		Description:    "get borderlands (git diff)",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	}, exec.repoInfo.ProjectRoot)
	if err == nil {
		result["borderlands:changes"] = diff.Output
	}
	untracked, err := runners.HostRun(ctx, runners.Input{
		Command:        "git ls-files --others --exclude-standard",
		Description:    "get borderlands (untracked files)",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	}, exec.repoInfo.ProjectRoot)
	if err == nil {
		result["borderlands:untracked"] = untracked.Output
	}
	return result, nil
}

// createBorderlandManifests creates forge manifests from unstaged changes.
// It runs git diff --name-only to get changed files, then creates a ForgeManifest
// for each one so the judge can verdict against them through the standard pipeline.
// On gitless ground there is no diff, so it falls back to a file inventory of
// the project root (skipping VCS, tooling, and build artifacts).
func (r *RitualRunner) createBorderlandManifests(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	key := exec.EdictKey()

	var files []string
	if exec.repoInfo.Gitless() {
		var err error
		files, err = inventoryProjectFiles(exec.repoInfo.ProjectRoot)
		if err != nil {
			return nil, fmt.Errorf("file inventory: %w", err)
		}
	} else {
		if exec.runner == nil {
			return nil, fmt.Errorf("no runner configured for borderland manifests")
		}
		output, err := exec.runner.Run(ctx, runners.Input{
			Command:        "git diff --name-only",
			Description:    "list borderland changed files",
			BypassApproval: true,
			ChannelID:      exec.ChannelID(),
		})
		if err != nil {
			return nil, fmt.Errorf("git diff --name-only: %w", err)
		}
		for _, f := range strings.Split(strings.TrimSpace(output.Output), "\n") {
			f = strings.TrimSpace(f)
			if f != "" {
				files = append(files, f)
			}
		}
	}

	var manifests []map[string]interface{}
	for _, f := range files {
		manifestID := GenerateID("manifest", fmt.Sprintf("%d", key.ID), "borderland", f)
		manifest := storage.ForgeManifest{
			ManifestID: manifestID,
			EdictID:    key.ID,
			Username:   key.Username,
			Project:    key.Project,
			FilePath:   f,
			Status:     storage.ManifestForged,
		}
		if err := r.db.FirstOrCreate(&manifest).Error; err != nil {
			return nil, fmt.Errorf("failed to create borderland manifest for %s: %w", f, err)
		}
		manifests = append(manifests, map[string]interface{}{
			"manifest_id": manifestID,
			"edict_id":    key.ID,
			"file_path":   f,
			"status":      string(storage.ManifestForged),
		})
	}

	if len(manifests) == 0 {
		return "no borderland changes found", nil
	}
	return manifests, nil
}

// gitlessExcludedDirs are directories skipped by the gitless file inventory:
// VCS internals, asimi tooling, and common dependency/build artifact dirs.
var gitlessExcludedDirs = map[string]bool{
	".git":         true,
	".agents":      true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"bin":          true,
	"target":       true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
}

// gitlessExcludedExts are build-artifact extensions skipped by the gitless
// file inventory.
var gitlessExcludedExts = map[string]bool{
	".o": true, ".a": true, ".so": true, ".dylib": true, ".dll": true,
	".exe": true, ".pyc": true, ".class": true, ".jar": true,
}

// inventoryProjectFiles walks the project root and returns tracked-relevant
// source files, used as the borderland manifest source on gitless ground.
func inventoryProjectFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if gitlessExcludedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if gitlessExcludedExts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// checkCleanWorkingDirectory verifies the root working tree is clean (no uncommitted changes).
// It always inspects exec.repoInfo.ProjectRoot (the root working tree that
// merge-worktree would mutate), never a worktree-routed view, and evaluates a
// fresh status rather than trusting a stale cached RepoInfo.
// On gitless ground cleanliness is not defined — report the gitless state
// explicitly instead of vacuously claiming a clean tree.
func (r *RitualRunner) checkCleanWorkingDirectory(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	repoInfo := exec.repoInfo
	if repoInfo.Gitless() {
		return map[string]string{
			"status": "no git repository — the borderlands are all",
		}, nil
	}
	if repoInfo.ProjectRoot != "" {
		fresh := repo.GetRepoInfoForRoot(repoInfo.ProjectRoot)
		if !fresh.IsClean() {
			return nil, fmt.Errorf("working directory is not clean: %v", fresh)
		}
		return map[string]string{"status": "clean"}, nil
	}
	if !repoInfo.IsClean() {
		return nil, fmt.Errorf("working directory is not clean: %v", repoInfo)
	}
	return map[string]string{"status": "clean"}, nil
}

// mergeSandboxRecipes appends the template's build-sandbox and clean-sandbox
// recipes to justfile when they are missing; recipes already present are kept.
func mergeSandboxRecipes(justfile string) (string, error) {
	const buildMark, cleanMark, installMark = "# Build the sandbox container", "# Clean up the sandbox container", "# Install project dependencies"
	tpl := dotagentsJustfile
	b, c, i := strings.Index(tpl, buildMark), strings.Index(tpl, cleanMark), strings.Index(tpl, installMark)
	if b < 0 || c <= b || i <= c {
		return justfile, fmt.Errorf("sandbox recipe markers missing or out of order in Justfile template")
	}
	build, clean := tpl[b:c], tpl[c:i]

	var add []string
	if !sandboxRecipeRe("build-sandbox").MatchString(justfile) {
		add = append(add, build)
	}
	if !sandboxRecipeRe("clean-sandbox").MatchString(justfile) {
		add = append(add, clean)
	}
	if len(add) == 0 {
		return justfile, nil
	}
	return strings.TrimRight(justfile, "\n") + "\n\n" + strings.TrimRight(strings.Join(add, ""), "\n") + "\n", nil
}

// sandboxRecipeRe matches a recipe header for name, allowing a quiet `@`
// prefix and parameters such as `build-sandbox env:`.
func sandboxRecipeRe(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^@?` + name + `(\s[^:\n]*)?:`)
}

// getInfrastructureTemplates creates infrastructure files from embedded templates and returns their paths
func (r *RitualRunner) getInfrastructureTemplates(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	// Ensure directory structure exists — use os.MkdirAll with ProjectRoot so
	// paths resolve consistently regardless of process CWD.
	r.logger.Debug("making dirs", "project root", exec.repoInfo.ProjectRoot)
	sandboxDir := filepath.Join(exec.repoInfo.ProjectRoot, ".agents", "sandbox")
	if err := os.MkdirAll(sandboxDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create .agents/sandbox directory: %w", err)
	}

	// Pre-fill project-specific values so the LLM doesn't need to touch these
	// lines. LLM edits that duplicate keys / headers are a common failure mode
	// (toml rejects duplicates, just rejects malformed recipes), so we do the
	// boilerplate substitution deterministically here.
	//
	// Slug precedence: injected projectSlug from config (set explicitly by the user
	// via the :init prompt or the project's asimi.conf) → git remote slug →
	// "local" as a last-ditch fallback. The config value is the source of truth
	// because the user may have set it before any git remote was configured.
	r.cfgMu.RLock()
	slug := r.projectSlug
	r.cfgMu.RUnlock()
	if slug == "" {
		slug = exec.repoInfo.Slug
	}
	if slug == "" {
		slug = "local"
	}
	justfile := strings.Replace(dotagentsJustfile, `PROJECT_NAME := "CHANGE_ME"`,
		fmt.Sprintf(`PROJECT_NAME := "%s"`, slug), 1)
	asimiConf := strings.Replace(config.DefaultConfContent(), `image_name = ""`,
		fmt.Sprintf(`image_name = "localhost/asimi/sandbox/%s:latest"`, slug), 1)
	asimiConf = strings.Replace(asimiConf, `project = ""`,
		fmt.Sprintf(`project = "%s"`, slug), 1)

	// Write embedded templates to project root.
	// All paths are prefixed with ProjectRoot via filepath.Join so os.Stat and
	// os.WriteFile resolve against the project root, not the process CWD.
	files := map[string]string{
		filepath.Join(exec.repoInfo.ProjectRoot, "Justfile"):                         justfile,
		filepath.Join(exec.repoInfo.ProjectRoot, ".agents/asimi.conf"):               asimiConf,
		filepath.Join(exec.repoInfo.ProjectRoot, ".agents/sandbox/Dockerfile"):       dotagentsDockerfile,
		filepath.Join(exec.repoInfo.ProjectRoot, ".agents/sandbox/bashrc"):           dotagentsBashrc,
		filepath.Join(exec.repoInfo.ProjectRoot, ".agents/sandbox/asimi_runtime.sh"): dotagentsAsimiRuntime,
	}

	// Only seed files that don't already exist — preserve any prior customization
	// (LLM edits from a previous step, manual user edits, etc.). Retries receive
	// the Forge's prior output and the failure error in the work prompt, giving the
	// fresh session enough context to correct its approach without resetting files.
	// An existing Justfile is kept, but the sandbox recipes the init flow relies
	// on are backfilled when it lacks them.
	justfilePath := filepath.Join(exec.repoInfo.ProjectRoot, "Justfile")
	existing, err := os.ReadFile(justfilePath)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to read %s: %w", justfilePath, err)
	}
	if err == nil {
		merged, mergeErr := mergeSandboxRecipes(string(existing))
		if mergeErr != nil {
			return nil, mergeErr
		}
		if merged != string(existing) {
			if err := os.WriteFile(justfilePath, []byte(merged), 0o644); err != nil {
				return nil, fmt.Errorf("failed to write %s: %w", justfilePath, err)
			}
		}
	}

	createdFiles := []string{}
	for destPath, content := range files {
		if _, err := os.Stat(destPath); err == nil {
			continue
		}
		if err := os.WriteFile(destPath, []byte(content), 0o644); err != nil {
			return nil, fmt.Errorf("failed to write %s: %w", destPath, err)
		}
		createdFiles = append(createdFiles, destPath)
	}

	// Sort createdFiles for deterministic output (map iteration order is random).
	sort.Strings(createdFiles)

	return map[string]interface{}{
		"template_files": createdFiles,
		"directories":    []string{filepath.Join(exec.repoInfo.ProjectRoot, ".agents"), filepath.Join(exec.repoInfo.ProjectRoot, ".agents", "sandbox")},
	}, nil
}

// buildSandbox builds the sandbox container image via `just build-sandbox`.
// Infrastructure files are baselined by getInfrastructureTemplates, which the
// establish-infrastructure step resolves (via its background) before each
// attempt — including on retry — so this function does not need to reset them.
func (r *RitualRunner) buildSandbox(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	if r.isolatedHost {
		return map[string]string{"status": "skipped", "output": "isolated-host mode: sandbox not needed"}, nil
	}
	// Building the sandbox is a Court-wide infrastructure operation that
	// targets the Court's main runner. Inside an edict's worktree we must not
	// tear down the Court runner: the edict has its own runner, and the image
	// is shared.
	if exec != nil && exec.repoInfo.IsWorktree {
		return map[string]string{"status": "skipped", "output": "inside an edict worktree: sandbox image is managed by the Court runner"}, nil
	}
	_, _, buildTarget := r.sessionConfig()
	output, err := runners.HostRun(ctx, runners.Input{
		Command:        "just build-sandbox",
		Description:    "build the sandbox",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	}, buildTarget.ProjectRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to build the sandbox image: %w", err)
	}
	if output.ExitCode != "0" {
		r.logger.Warn("just build-sandbox failed", "exit_code", output.ExitCode, "output", output.Output)
		return nil, fmt.Errorf("just build-sandbox exited with code %s:\n%s", output.ExitCode, output.Output)
	}

	// Stop and remove the old container so verifySandboxReady creates a fresh
	// one from the rebuilt image. Confined to the Court's main runner so a
	// per-edict runner is never clobbered.
	if r.runner != nil {
		if closeErr := r.runner.Close(ctx); closeErr != nil {
			r.logger.Warn("failed to close old sandbox container after rebuild", "error", closeErr)
		}
	}

	return map[string]string{"status": "built", "output": output.Output}, nil
}

// verifySandboxUp runs a quick smoke test and verify it's on linux
// It distinguishes between configuration failures (blocking) and transient failures (non-blocking).
func (r *RitualRunner) verifySandboxUp(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	if r.isolatedHost {
		return map[string]string{"status": "ready", "output": "isolated-host mode: sandbox check skipped"}, nil
	}
	runner := r.runner
	if exec != nil && exec.runner != nil {
		runner = exec.runner
	}
	if runner == nil {
		return map[string]string{"status": "failed", "output": "no runner configured"},
			fmt.Errorf("no runner configured for sandbox smoke test")
	}
	output, err := runner.Run(ctx, runners.Input{
		Command:        "echo $container",
		Description:    "print podman if in a sandbox",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	})
	if err != nil {
		return map[string]string{
			"status": "failed",
			"output": "sandbox is broken. To fix :init\n" + output.Output,
		}, fmt.Errorf("sandbox smoke test failed: %w", err)
	}
	if !strings.Contains(output.Output, "podman") {
		return map[string]string{
			"status": "failed",
			"output": "container env var has no podman: " + output.Output,
		}, fmt.Errorf("sandbox smoke test failed. Use `:init` to fix")
	}
	return map[string]string{
		"status": "ready",
		"output": output.Output,
	}, nil
}

func (r *RitualRunner) verifySandboxReady(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	if r.isolatedHost {
		return map[string]string{"status": "ready", "output": "isolated-host mode: sandbox check skipped"}, nil
	}
	// Step 1: Reload the runner to pick up the newly built sandbox image.
	// Use the injected sandbox config instead of reloading from disk.
	sandboxCfg, mandate, repoTarget := r.sessionConfig()
	if sandboxCfg == nil {
		return map[string]string{
			"status": "failed",
			"output": "sandbox configuration not available",
		}, fmt.Errorf("sandbox configuration not available (SetConfig not called)")
	}
	// The Court-wide upgrade is confined to the non-worktree path. Inside a
	// worktree the execution already has its own per-edict runner; rebuilding
	// the Court runner would clobber it and race concurrent edicts.
	runner := r.runner
	if exec != nil && exec.runner != nil {
		runner = exec.runner
	}
	inWorktree := exec != nil && exec.repoInfo.IsWorktree
	if !inWorktree {
		// Recreate the Court's main runner with the same container-naming
		// identifier the initial InitShellRunner used (the process ID), so the
		// rebuilt container keeps the connection runner's name. The injected
		// config, mandate and repoInfo came from one snapshot above, so a
		// concurrent re-injection cannot pair a narrowed mandate with a
		// stale config (edict 1036).
		runner = runners.InitShellRunner(sandboxCfg, repoTarget, strconv.FormatUint(uint64(os.Getpid()), 10))
		if setter, ok := runner.(interface{ SetMandate(*config.Mandate) }); ok {
			setter.SetMandate(mandate)
		}
		r.runner = runner
		if exec != nil {
			exec.runner = runner
		}
		if runner == nil {
			return map[string]string{
				"status": "failed",
				"output": "container runner not available",
			}, fmt.Errorf("container runner not available")
		}
		if runner.RunnerType() != "podman" {
			return map[string]string{
				"status": "failed",
				"output": "failed to bring the container up",
			}, fmt.Errorf("container runner type is %s, expected podman", runner.RunnerType())
		}
		// Propagate runner upgrade to Court and all ministers
		if r.onRunnerUpgrade != nil {
			r.onRunnerUpgrade(runner)
		}
	}
	if runner == nil {
		return map[string]string{
			"status": "failed",
			"output": "container runner not available",
		}, fmt.Errorf("container runner not available")
	}

	// Step 2: Smoke-test the newly built sandbox container
	output, err := runner.Run(ctx, runners.Input{
		Command:        "uname",
		Description:    "smoke test the sandbox",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	})
	if err == nil && output.ExitCode != "0" {
		r.logger.Warn("sandbox smoke test failed", "exit_code", output.ExitCode, "output", output.Output)
		err = fmt.Errorf("sandbox smoke test exited with code %s: %s", output.ExitCode, output.Output)
	}
	if err != nil {
		return map[string]string{
			"status": "failed",
			"output": "sandbox smoke test failed. Start RCA with .agents/sandbox/Dockerfile and build output:\n" + output.Output,
		}, fmt.Errorf("sandbox smoke test failed: %w", err)
	}
	if !strings.Contains(output.Output, "Linux") {
		return map[string]string{
			"status": "failed",
			"output": "uname output has no Linux: " + output.Output,
		}, fmt.Errorf("sandbox smoke test failed. Use `:init` to fix")
	}

	// Step 3: Install dependencies inside the sandbox (BLOCKING - configuration failure)
	installOutput, installErr := runner.Run(ctx, runners.Input{
		Command:        "just install",
		Description:    "install dependencies in sandbox",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	})
	if installErr == nil && installOutput.ExitCode != "0" {
		r.logger.Error("just install failed",
			"exit_code", installOutput.ExitCode,
			"output", installOutput.Output)
		return map[string]string{
			"status": "failed",
			"output": "dependency installation failed. Start RCA with dependency versions and install output:\n" + installOutput.Output,
		}, fmt.Errorf("just install failed with exit code %s: %s", installOutput.ExitCode, installOutput.Output)
	}
	if installErr != nil {
		r.logger.Error("just install failed", "error", installErr)
		return map[string]string{
			"status": "failed",
			"output": "dependency installation failed: " + installErr.Error(),
		}, fmt.Errorf("just install failed: %w", installErr)
	}

	// Step 4: Build inside the sandbox to verify it works (BLOCKING)
	output, err = runner.Run(ctx, runners.Input{
		Command:        "just build",
		Description:    "verify sandbox by building inside container",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	})
	if err == nil && output.ExitCode != "0" {
		r.logger.Warn("just build failed", "exit_code", output.ExitCode, "output", output.Output)
		err = fmt.Errorf("just build exited with code %s: %s", output.ExitCode, output.Output)
	}
	if err != nil {
		return map[string]string{
			"status": "failed",
			"output": "sandbox build failed. Start RCA with build output:\n" + output.Output,
		}, fmt.Errorf("sandbox build failed: %w", err)
	}

	// Step 5: Run tests as non-blocking smoke test (TRANSIENT - may fail due to incomplete test data)
	testOutput, testErr := runner.Run(ctx, runners.Input{
		Command:        "just test",
		Description:    "smoke test: verify tests run in sandbox",
		BypassApproval: true,
		ChannelID:      exec.ChannelID(),
	})
	if testErr == nil && testOutput.ExitCode != "0" {
		r.logger.Warn("just test failed (non-blocking)",
			"exit_code", testOutput.ExitCode,
			"output", testOutput.Output)
		// Don't return error - tests are optional during sandbox verification
		// They may fail due to missing test data or incomplete setup, not sandbox issues
	}

	return map[string]string{
		"status": "ready",
		"output": output.Output,
	}, nil
}

// getProjectMetadata captures repository information for use in ritual templates
func (r *RitualRunner) getProjectMetadata(ctx context.Context, exec *RitualExecution) (interface{}, error) {
	exec = r.seededExec(exec)
	repoInfo := exec.repoInfo

	// Use ProjectRoot for remote URL lookup
	root := repoInfo.ProjectRoot

	// Parse host, org, project from remote URL
	host, org, project := "local", "local", "unknown"
	if remote, err := repo.GitRemoteOriginURL(root); err == nil && remote != "" {
		host, org, project = parseHostOrgProject(remote)
	}

	// Derive slug: prefer repoInfo.Slug, fall back to org-project from remote
	slug := repoInfo.Slug
	if slug == "" && org != "local" && project != "unknown" {
		slug = org + "-" + project
	}

	// Extract project name from slug
	projectName := slug
	if idx := strings.LastIndex(slug, "-"); idx >= 0 {
		projectName = slug[idx+1:]
	}
	if projectName == "" {
		projectName = "unknown"
	}

	return map[string]string{
		"project_slug": slug,
		"project_name": projectName,
		"branch":       repoInfo.Branch,
		"host":         host,
		"org":          org,
		"project":      project,
	}, nil
}

// parseHostOrgProject extracts host, organization, and project from a git remote URL
func parseHostOrgProject(remote string) (host, org, project string) {
	host = "github.com" // default
	if strings.Contains(remote, "://") {
		if u, err := url.Parse(remote); err == nil {
			host = u.Host
		}
	} else if strings.Contains(remote, "@") {
		// SSH format: git@github.com:owner/repo.git
		parts := strings.SplitN(remote, "@", 2)
		if len(parts) == 2 {
			hostPart := strings.SplitN(parts[1], ":", 2)
			if len(hostPart) >= 1 {
				host = hostPart[0]
			}
		}
	}

	owner, repoName := repo.ParseGitRemote(remote)
	if owner == "" || repoName == "" {
		return host, "unknown", "unknown"
	}

	return host, repo.SanitizeSegment(owner), repo.SanitizeSegment(repoName)
}

// runThen runs a builtin then function (extensible via step registry)
func (r *RitualRunner) runThen(ctx context.Context, exec *RitualExecution, fn string) error {
	r.ensureExecContext(exec)
	// Non-edict operations run regardless of EdictID
	switch fn {
	case "build_sandbox":
		_, err := r.buildSandbox(ctx, exec)
		return err
	case "verify_sandbox_up":
		_, err := r.verifySandboxUp(ctx, exec)
		return err
	case "verify_sandbox_ready":
		_, err := r.verifySandboxReady(ctx, exec)
		return err
	case "stage_infrastructure":
		// Stage infrastructure files on the host (git runs on host, not in sandbox).
		// On gitless ground there is nothing to stage — skip gracefully.
		if exec.repoInfo.Gitless() {
			r.logger.Info("no git repository — the edict is sealed in the court ledger only; no commit was made")
			return nil
		}
		// Only stage files that actually exist — AGENTS.md may not be present if
		// the LLM chose a different conventions filename, and the core ritual
		// should still succeed.
		paths := []string{"Justfile", ".agents/"}
		for _, p := range []string{"AGENTS.md", "CLAUDE.md"} {
			if _, err := os.Stat(filepath.Join(exec.repoInfo.ProjectRoot, p)); err == nil {
				paths = append(paths, p)
			}
		}
		output, err := runners.HostRun(ctx, runners.Input{
			Command:        "git add " + strings.Join(paths, " "),
			Description:    "stage infrastructure files",
			BypassApproval: true,
			ChannelID:      exec.ChannelID(),
		}, exec.repoInfo.ProjectRoot)
		if err != nil {
			return fmt.Errorf("failed to stage infrastructure: %w", err)
		}
		if output.ExitCode != "0" {
			return fmt.Errorf("git add failed (exit %s): %s", output.ExitCode, output.Output)
		}
		return nil
	}

	// Edict-specific operations require an active edict
	if exec.EdictID == 0 {
		r.logger.Debug("skipping edict operation for system ritual", "fn", fn)
		return nil
	}
	thenKey := exec.EdictKey()
	switch fn {
	case "seal_edict":
		// Sealing goes through the same path as `:edict seal`: grant the ruler
		// seal, then publish EventSealGranted so the merge-worktree ritual
		// lands and removes the edict's worktree. Granting the seal without
		// the event would seal the edict but silently leave its work unmerged
		// on the edict branch.
		sealService := storage.NewSealService(r.db)
		if err := sealService.GrantSeal(thenKey, "ruler", "earth", storage.JSON{"ritual": exec.RitualName}); err != nil {
			return err
		}
		if r.publishEvent != nil {
			r.publishEvent(thenKey, storage.EventSealGranted, storage.JSON{
				"minister_id": "ruler",
				"realm":       "earth",
				"ritual":      exec.RitualName,
			})
		}
		return nil
	case "ask_ruler":
		// Use the chancellor for zhengming requests, as it's the minister that interacts with the ruler
		// and has a corresponding tab for displaying zhengming questions
		minister := r.getMinister("secretary")
		if minister == nil {
			return fmt.Errorf("minister not found: secretary")
		}
		type zhengmingGate interface {
			RequestZhengming(ctx context.Context, key storage.EdictKey, questions storage.ZhengmingQuestions, kind storage.ZhengmingKind, priority storage.ZhengmingPriority, callerMinisterID string) (string, error)
		}
		gate, ok := minister.(zhengmingGate)
		if !ok {
			return fmt.Errorf("minister secretary does not support zhengming")
		}
		// Get the step that just completed to include in the question
		stepName := ""
		if exec.CurrentStep >= 0 && exec.CurrentStep < len(exec.def.Steps) {
			stepName = exec.def.Steps[exec.CurrentStep].Name
		}
		questions := storage.ZhengmingQuestions{{
			Text:    fmt.Sprintf("The %s has completed work on edict %d. Do you approve?", stepName, exec.EdictID),
			Options: []string{tools.AnswerApproveAndProceed, tools.AnswerLetMeClarify, tools.AnswerReject},
		}}
		requestID, err := gate.RequestZhengming(ctx, thenKey, questions, storage.ZhengmingKindClarification, storage.PriorityUrgent, "secretary")
		if err != nil {
			return fmt.Errorf("failed to request zhengming: %w", err)
		}
		// Store request_id in execution data (UI notification via zhengming_requested event)
		if exec.Data == nil {
			exec.Data = storage.JSON{}
		}
		exec.Data["pending_zhengming"] = requestID
		// Return sentinel so the caller can block until the ruler answers
		return ErrZhengmingPending
	case "the changes are staged":
		// Stage all changes in the working directory (Borderlands → Middle Kingdom)
		if exec.repoInfo.Gitless() {
			// No heaven to ascend to — the borderlands are all there is.
			// Nothing to stage; ascension stops after the chancellor's seal.
			r.logger.Info("no git repository — the edict is sealed in the court ledger only; no commit was made")
			return nil
		}
		if exec.runner == nil {
			return fmt.Errorf("no runner configured for staging changes")
		}
		output, err := exec.runner.Run(ctx, runners.Input{
			Command:        "git add -A",
			Description:    "stage all changes (Borderlands → Middle Kingdom)",
			BypassApproval: true,
			ChannelID:      exec.ChannelID(),
		})
		if err != nil {
			return fmt.Errorf("failed to stage changes: %w", err)
		}
		if output.ExitCode != "0" {
			return fmt.Errorf("git add failed (exit %s): %s", output.ExitCode, output.Output)
		}
		return nil
	case "await_ruler_seal":
		// Stage only files from manifests (not git add -A)
		if exec.repoInfo.Gitless() {
			// No git repository — nothing to stage, no commit will be made.
			// The edict is sealed in the court ledger only.
			r.logger.Info("no git repository — the edict is sealed in the court ledger only; no commit was made")
			return nil
		}
		var manifests []storage.ForgeManifest
		if err := r.db.Where("edict_id = ? AND username = ? AND project = ?", thenKey.ID, thenKey.Username, thenKey.Project).Find(&manifests).Error; err != nil {
			return fmt.Errorf("failed to query manifests: %w", err)
		}

		if len(manifests) > 0 {
			// Extract file paths, splitting comma-separated paths
			var files []string
			for _, m := range manifests {
				for _, f := range strings.Split(m.FilePath, ",") {
					f = strings.TrimSpace(f)
					if f != "" {
						files = append(files, f)
					}
				}
			}

			if exec.runner == nil {
				return fmt.Errorf("no runner configured for staging manifests")
			}
			// Stage specific files
			cmd := "git add " + strings.Join(files, " ")
			output, err := exec.runner.Run(ctx, runners.Input{
				Command:        cmd,
				Description:    "stage manifest files",
				BypassApproval: true,
				ChannelID:      exec.ChannelID(),
			})
			if err != nil {
				return fmt.Errorf("failed to stage manifests: %w", err)
			}
			if output.ExitCode != "0" {
				return fmt.Errorf("git add failed (exit %s): %s", output.ExitCode, output.Output)
			}

			// Commit inside the worktree so the edict branch carries the work
			// and the worktree is clean when the ruler's seal later rebases it.
			// Skip the commit when nothing is staged (avoids empty-commit
			// errors when the forge already committed).
			if err := r.commitStagedWork(ctx, exec); err != nil {
				return err
			}
		}

		// The edict now waits on the Ruler. Nothing is published here on
		// purpose: the Ruler's pending seal is already a first-class fact of
		// the ledger (the judge/chancellor seals exist and the ruler's does
		// not), the TUI renders it as an open [○ Ruler] link in the seal
		// chain, and publishing an event with no consumer would add a second,
		// weaker source of truth for the same state. When a consumer exists
		// (a nudge, a digest), it reads the seals — not a new event type.
		return nil
	case "merge_edict_worktree":
		return r.mergeEdictWorktree(ctx, exec, thenKey)
	case "ascend_edict":
		// Revive the dead EventEdictSealed: publish it so the ruler gets the
		// durable "✅ Edict N sealed and ascended to Heaven" chat line.
		r.emitEvent(thenKey, storage.EventEdictSealed, storage.JSON{
			"ritual": exec.RitualName,
		})
		return nil
	case "record_judge_seal":
		// Record the judge's earth seal on the edict (refuse while still a draft)
		sealService := storage.NewSealService(r.db)
		if status, err := sealService.GetEdictStatus(thenKey); err == nil && status == storage.EdictDraft {
			return fmt.Errorf("cannot record judge's earth seal on draft edict %d: intent not yet approved by ruler", thenKey.ID)
		}
		if err := sealService.GrantSeal(thenKey, "judge", "earth", storage.JSON{"ritual": exec.RitualName}); err != nil {
			return fmt.Errorf("failed to record judge's seal: %w", err)
		}
		return nil
	case "record_chancellor_seal":
		// Record the chancellor's earth seal on the edict (refuse while still a draft)
		sealService := storage.NewSealService(r.db)
		if status, err := sealService.GetEdictStatus(thenKey); err == nil && status == storage.EdictDraft {
			return fmt.Errorf("cannot record chancellor's earth seal on draft edict %d: intent not yet approved by ruler", thenKey.ID)
		}
		if err := sealService.GrantSeal(thenKey, "chancellor", "earth", storage.JSON{"ritual": exec.RitualName}); err != nil {
			return fmt.Errorf("failed to record chancellor's seal: %w", err)
		}
		return nil
	case "record_chancellor_intent_seal":
		// Require the latest edict-level precedent for this (edict, username, project)
		// to be approved before granting the intent seal.
		var latest []storage.CensorPrecedent
		if err := r.db.Model(&storage.CensorPrecedent{}).
			Where("manifest_id = '' AND edict_id = ? AND (username = '' OR username = ?) AND (project = '' OR project = ?)",
				thenKey.ID, thenKey.Username, thenKey.Project).
			Order("created_at DESC").
			Limit(1).
			Find(&latest).Error; err != nil {
			return fmt.Errorf("failed to query edict-level precedents: %w", err)
		}
		if len(latest) == 0 || latest[0].Ruling != storage.PrecedentApproved {
			return fmt.Errorf("cannot record chancellor's intent seal: latest edict-level precedent for edict %d is not approved", thenKey.ID)
		}
		sealService := storage.NewSealService(r.db)
		if err := sealService.GrantSeal(thenKey, "chancellor", "intent", storage.JSON{"ritual": exec.RitualName}); err != nil {
			return fmt.Errorf("failed to record chancellor's intent seal: %w", err)
		}
		r.emitEvent(thenKey, storage.EventSealGranted, storage.JSON{
			"minister_id": "chancellor",
			"realm":       "intent",
			"ritual":      exec.RitualName,
		})
		return nil
	case "request_ruler_intent_approval":
		if r.requestZhengming == nil {
			return fmt.Errorf("requestZhengming not configured on RitualRunner")
		}
		var edict storage.Edict
		if err := r.db.Where("id = ? AND username = ? AND project = ?",
			thenKey.ID, thenKey.Username, thenKey.Project).First(&edict).Error; err != nil {
			return fmt.Errorf("failed to load edict %d for intent approval: %w", thenKey.ID, err)
		}
		if edict.Intent == "" {
			return fmt.Errorf("edict %d has empty intent", thenKey.ID)
		}

		// The Ruler reviews the document before being asked to consent to it
		// (R1, e1146). No size threshold: the Ruler asked to see the intent,
		// not the intents longer than 500 characters.
		//
		// There is exactly one outcome mapping in package court, and it is
		// here, on tools' own vocabulary — no status of our own is invented.
		if !exec.hasNotify() {
			// No editor host: there is no notify seam to carry the request.
			// A nil seam is not a review and not consent, so the document is
			// written to the named carrier, the fact is logged, and only then
			// is the gate raised (R3, e1146). Headless is not this case — it
			// has a seam and answers EditorUnchanged after printing.
			out := r.reviewOut
			if out == nil {
				out = os.Stderr
			}
			fmt.Fprintf(out, "\n--- Edict %d intent for review (no editor available; shown in full) ---\n%s\n--- End ---\n", thenKey.ID, edict.Intent)
			r.logger.Info("no editor seam for intent review; full intent written to reviewOut",
				"edict_id", thenKey.ID, "bytes", len(edict.Intent))
		} else {
			review, reviewErr := tools.ReviewInEditor(ctx, func(msg any) { exec.notifyAny(msg) }, edict.Intent, fmt.Sprintf("edict_%d_intent.md", thenKey.ID))
			if reviewErr != nil {
				// A failed review is not a review. Surface it and do not raise
				// the gate as though the Ruler had seen the document; this
				// fails the step and spends a retry (R2, e1146).
				return fmt.Errorf("edict %d intent review failed: %w", thenKey.ID, reviewErr)
			}
			switch review.Outcome {
			case tools.EditorModified:
				// The Ruler's saved bytes ARE the intent. Persist before
				// anything else so the text survives even if a later attempt
				// exhausts the retry budget (R2, e1146).
				if r.updateDraftIntent == nil {
					return fmt.Errorf("cannot persist the Ruler's edited intent for edict %d: updateDraftIntent not configured", thenKey.ID)
				}
				if err := r.updateDraftIntent(thenKey, review.Content); err != nil {
					return fmt.Errorf("failed to persist the Ruler's edited intent for edict %d: %w", thenKey.ID, err)
				}
				// Routing through the Court's draft path invalidated the
				// (chancellor, intent) seal earned against the old text, so no
				// gate can be raised on it. Flag the drafting act to preserve
				// the Ruler's text verbatim, and carry the Ruler's revision back
				// to Chancellor review through the loop's only carrier.
				if exec.Data == nil {
					exec.Data = storage.JSON{}
				}
				exec.Data["ruler_edited"] = true
				// This path raises no Zhengming, so no request ID may be left
				// behind for the then loop to wait on.
				delete(exec.Data, "pending_zhengming")
				return &RulerRevisionError{Bytes: len(review.Content)}
			case tools.EditorUnchanged, tools.EditorDiscarded:
				// Unchanged means reviewed and left as it was; a discard refuses
				// the document, not the decision. Both raise the gate so the
				// Ruler answers Approve/Cancel/Chat deliberately (R3, e1146).
				// Neither grants a seal by itself.
			case tools.EditorFailed:
				// A failed review is not a review. ReviewInEditor reports it as
				// an error too, so this case exists only to keep the type
				// switch honest: without it a failed outcome would fall through
				// to raising the gate, which is consent nobody gave (R3, e1146).
				return fmt.Errorf("edict %d intent review failed: the editor reported a failure", thenKey.ID)
			default:
				// Fail closed on any outcome this gate does not know. A new
				// EditorOutcome must become an error, never a silent approval.
				return fmt.Errorf("edict %d intent review returned an unrecognised outcome %q; refusing to treat it as consent", thenKey.ID, review.Outcome)
			}
		}

		summary := fmt.Sprintf("Approve intent for edict %d", thenKey.ID)
		if edict.Summary != "" {
			summary = fmt.Sprintf("Approve intent for edict %d: %s", thenKey.ID, edict.Summary)
		}
		questions := storage.ZhengmingQuestions{{
			Text:    fmt.Sprintf("📜 Edict %d intent ready for Ruler approval\n\n%s", thenKey.ID, edict.Intent),
			Summary: summary,
			Options: []string{tools.AnswerApproveIntent, tools.AnswerCancelEdict},
		}}
		zmCtx := context.WithValue(ctx, tools.ChannelIDKey{}, exec.ChannelID())
		requestID, err := r.requestZhengming(zmCtx, thenKey, questions, storage.ZhengmingKindIntentApproval, storage.PriorityNormal, "chancellor")
		if err != nil {
			return fmt.Errorf("failed to request ruler intent approval: %w", err)
		}
		if exec.Data == nil {
			exec.Data = storage.JSON{}
		}
		exec.Data["pending_zhengming"] = requestID
		answer, err := r.waitForZhengming(ctx, exec, requestID)
		if err != nil {
			return fmt.Errorf("waiting for ruler intent approval failed: %w", err)
		}
		switch answer.Answer {
		case tools.AnswerApproveIntent:
			sealService := storage.NewSealService(r.db)
			if err := sealService.GrantSeal(thenKey, "ruler", "intent", storage.JSON{"ritual": exec.RitualName}); err != nil {
				return fmt.Errorf("failed to record ruler's intent seal: %w", err)
			}
			r.emitEvent(thenKey, storage.EventSealGranted, storage.JSON{
				"minister_id": "ruler",
				"realm":       "intent",
				"ritual":      exec.RitualName,
			})
			return nil
		case tools.AnswerCancelEdict:
			now := time.Now()
			if err := r.db.Model(&storage.Edict{}).
				Where("id = ? AND username = ? AND project = ?", thenKey.ID, thenKey.Username, thenKey.Project).
				Update("cancelled_at", &now).Error; err != nil {
				return fmt.Errorf("failed to cancel edict %d: %w", thenKey.ID, err)
			}
			r.emitEvent(thenKey, storage.EventEdictCancelled, storage.JSON{})
			return nil
		case tools.AnswerChat, "":
			return nil
		default:
			// A freeform answer at the gate is a Ruler revision: it carries the
			// same notice as an $EDITOR save, without a byte count (the gate
			// saved no text of its own).
			return &RulerRevisionError{Answer: answer.Answer}
		}
	case "record_ling_completed":
		// Mark the current fork item's ling as completed
		if item, ok := exec.Data["item"].(map[string]interface{}); ok {
			lingID, ok := item["ling_id"].(string)
			if !ok || lingID == "" {
				return nil // no ling_id in item, skip silently
			}
			result := r.db.Model(&storage.Ling{}).
				Where("ling_id = ? AND username = ? AND project = ?", lingID, thenKey.Username, thenKey.Project).
				Update("status", storage.LingDone)
			if result.Error != nil {
				return fmt.Errorf("failed to mark ling completed: %w", result.Error)
			}
			if result.RowsAffected == 0 {
				return fmt.Errorf("ling not found: %s", lingID)
			}
		}
		return nil
	case "check_verdicts_passed":
		// Check all manifests for this edict - fail if any of the latest per file_path are rejected.
		// Only the most recent manifest per file_path matters; superseded rejected manifests
		// should not trigger false failures after reforging.
		var manifests []storage.ForgeManifest
		if err := r.db.Raw(`
			SELECT * FROM forge_manifests fm
			WHERE fm.edict_id = ? AND fm.username = ? AND fm.project = ?
			  AND fm.created_at = (
			    SELECT MAX(fm2.created_at) FROM forge_manifests fm2
			    WHERE fm2.edict_id = fm.edict_id
			      AND fm2.username = fm.username
			      AND fm2.project = fm.project
			      AND fm2.file_path = fm.file_path
			  )`,
			thenKey.ID, thenKey.Username, thenKey.Project).
			Scan(&manifests).Error; err != nil {
			return fmt.Errorf("failed to query manifests: %w", err)
		}
		var rejected []string
		for _, m := range manifests {
			if m.Status == storage.ManifestRejected {
				rejected = append(rejected, m.FilePath)
			}
		}
		if len(rejected) > 0 {
			return fmt.Errorf("verdict check failed: %d manifest(s) rejected: %v", len(rejected), rejected)
		}

		// Check JudgeVerdict outcomes using latest-wins per manifest, but ONLY
		// over CURRENT manifests — the same latest-per-(edict, username,
		// project, file_path) set as the query above. A reforge mints a NEW
		// manifest_id for the same file_path, so keying latest-wins by
		// manifest_id alone would keep a failed verdict on a superseded
		// manifest as "latest" forever, and the edict could never ascend
		// (the e883 regression; same defect family as the e875/e876
		// precedent gate).
		//
		// No weakening: a failed verdict on a CURRENT manifest still blocks.
		//
		// Verdict rows with NULL created_at are structurally invisible to the
		// gate: SQL NULL never satisfies jv.created_at = MAX(...). This is the
		// same e874-style contract the precedent gate documents — hand-inserted
		// rows without timestamps (e.g. the manual ledger surgery on e883) can
		// neither block nor unblock the gate; operators must record a new
		// verdict row with a proper timestamp instead.
		var failedVerdicts []storage.JudgeVerdict
		if err := r.db.Raw(`
			SELECT jv.* FROM judge_verdicts jv
			JOIN forge_manifests fm ON fm.manifest_id = jv.manifest_id
			WHERE fm.edict_id = ? AND fm.username = ? AND fm.project = ?
			  AND fm.created_at = (
			    SELECT MAX(fm2.created_at) FROM forge_manifests fm2
			    WHERE fm2.edict_id = fm.edict_id
			      AND fm2.username = fm.username
			      AND fm2.project = fm.project
			      AND fm2.file_path = fm.file_path
			  )
			  AND jv.created_at = (
			    SELECT MAX(jv2.created_at) FROM judge_verdicts jv2
			    WHERE jv2.manifest_id = jv.manifest_id
			  )
			  AND jv.outcome = ?`,
			thenKey.ID, thenKey.Username, thenKey.Project, storage.VerdictFailed).
			Scan(&failedVerdicts).Error; err != nil {
			return fmt.Errorf("failed to query verdicts: %w", err)
		}
		if len(failedVerdicts) > 0 {
			// Collect manifest IDs for error reporting
			manifestIDs := make([]string, len(failedVerdicts))
			for i, v := range failedVerdicts {
				manifestIDs[i] = v.ManifestID
			}
			return fmt.Errorf("verdict check failed: %d verdict(s) with failed outcome: %v", len(failedVerdicts), manifestIDs)
		}

		// Also check edict-level verdicts (manifest_id = ''), scoped to the
		// CURRENT edict via edict_id. An edict-level verdict only has force
		// over the edict it belongs to; without this scoping, one failed
		// account-level row would block every subsequent ritual for the
		// entire account. Rows with edict_id = 0 (legacy, or deliberately
		// account-level) are gate-irrelevant and deliberately excluded.
		var failedEdictVerdicts []storage.JudgeVerdict
		if err := r.db.Raw(`
			SELECT * FROM judge_verdicts jv
			WHERE jv.manifest_id = '' AND jv.test_suite = 'edict'
			  AND jv.edict_id = ?
			  AND jv.username = ? AND jv.project = ?
			  AND jv.created_at = (
			    SELECT MAX(jv2.created_at) FROM judge_verdicts jv2
			    WHERE jv2.manifest_id = '' AND jv2.test_suite = 'edict'
			      AND jv2.edict_id = jv.edict_id
			      AND jv2.username = jv.username AND jv2.project = jv.project
			  )
			  AND jv.outcome = ?`,
			thenKey.ID, thenKey.Username, thenKey.Project, storage.VerdictFailed).
			Scan(&failedEdictVerdicts).Error; err != nil {
			return fmt.Errorf("failed to query edict-level verdicts: %w", err)
		}
		if len(failedEdictVerdicts) > 0 {
			return fmt.Errorf("verdict check failed: edict-level verdict %s has failed outcome", failedEdictVerdicts[0].VerdictID)
		}
		return nil
	case "check_precedent_approved":
		// Check censor precedents using latest-wins per manifest, but ONLY over
		// CURRENT manifests — the same latest-per-(edict, username, project,
		// file_path) set the verdict gate uses. A reforge mints a NEW manifest_id
		// for the same file_path, so keying latest-wins by manifest_id alone
		// would keep a rejected precedent on a superseded manifest as "latest"
		// forever, and the edict could never ascend (the e874/e876 defect; the
		// sibling of the e883/e885 verdict bug).
		//
		// No weakening: a rejected precedent on a CURRENT manifest still blocks.
		//
		// Precedent rows with NULL created_at are structurally invisible to the
		// gate: SQL NULL never satisfies cp.created_at = MAX(...) — the same
		// e874-style contract the verdict gate documents.
		var rejectedPrecedents []storage.CensorPrecedent
		if err := r.db.Raw(`
			SELECT cp.* FROM censor_precedents cp
			JOIN forge_manifests fm ON fm.manifest_id = cp.manifest_id
			WHERE fm.edict_id = ? AND fm.username = ? AND fm.project = ?
			  AND fm.created_at = (
			    SELECT MAX(fm2.created_at) FROM forge_manifests fm2
			    WHERE fm2.edict_id = fm.edict_id
			      AND fm2.username = fm.username
			      AND fm2.project = fm.project
			      AND fm2.file_path = fm.file_path
			  )
			  AND cp.created_at = (
			    SELECT MAX(cp2.created_at) FROM censor_precedents cp2
			    WHERE cp2.manifest_id = cp.manifest_id
			  )
			  AND cp.ruling = ?`,
			thenKey.ID, thenKey.Username, thenKey.Project, storage.PrecedentRejected).
			Scan(&rejectedPrecedents).Error; err != nil {
			return fmt.Errorf("failed to query precedents: %w", err)
		}
		if len(rejectedPrecedents) > 0 {
			// Build detailed error with principle + justification for each rejection
			var details []string
			for _, p := range rejectedPrecedents {
				detail := fmt.Sprintf("principle=%q", p.Principle)
				if p.Justification != "" {
					detail += fmt.Sprintf(" justification=%q", p.Justification)
				}
				details = append(details, detail)
			}
			return fmt.Errorf("precedent check failed: %d precedent(s) rejected — %s", len(rejectedPrecedents), strings.Join(details, "; "))
		}

		// Also check edict-level precedents (manifest_id = ''), scoped to the
		// CURRENT edict via edict_id. An edict-level precedent only has force
		// over the edict it belongs to. If the current edict owns no edict-level
		// record at all, the check is satisfied — a rejection for another edict
		// must NOT block this one. Block only if the LATEST edict-level record
		// for THIS edict is rejected.
		var rejectedEdictPrecedents []storage.CensorPrecedent
		if err := r.db.Raw(`
			SELECT * FROM censor_precedents cp
			WHERE cp.manifest_id = ''
			  AND cp.edict_id = ?
			  AND cp.created_at = (
			    SELECT MAX(cp2.created_at) FROM censor_precedents cp2
			    WHERE cp2.manifest_id = '' AND cp2.edict_id = cp.edict_id
			  )
			  AND cp.ruling = ?`,
			thenKey.ID, storage.PrecedentRejected).
			Scan(&rejectedEdictPrecedents).Error; err != nil {
			return fmt.Errorf("failed to query edict-level precedents: %w", err)
		}
		if len(rejectedEdictPrecedents) > 0 {
			p := rejectedEdictPrecedents[0]
			detail := fmt.Sprintf("principle=%q", p.Principle)
			if p.Justification != "" {
				detail += fmt.Sprintf(" justification=%q", p.Justification)
			}
			return fmt.Errorf("precedent check failed: edict-level precedent %s is rejected — %s", p.PrecedentID, detail)
		}
		return nil
	case "check_asimi_version":
		// Warn if not running the latest Asimi version - non-blocking check
		// This is handled as a "then" step that logs a warning but doesn't fail
		return nil
	case "check_ling_dag":
		// Validate that the edict's lings form a valid DAG (no cycles)
		var lings []storage.Ling
		if err := r.db.Where("edict_id = ? AND username = ? AND project = ?", thenKey.ID, thenKey.Username, thenKey.Project).
			Find(&lings).Error; err != nil {
			return fmt.Errorf("failed to query lings for DAG check: %w", err)
		}
		if len(lings) == 0 {
			return nil // no lings, nothing to validate
		}
		return checkLingDAG(lings)
	case "has_pending_lings":
		var count int64
		if err := r.db.Model(&storage.Ling{}).
			Where("edict_id = ? AND username = ? AND project = ? AND status = ?", thenKey.ID, thenKey.Username, thenKey.Project, storage.LingPending).
			Count(&count).Error; err != nil {
			return fmt.Errorf("failed to query pending lings: %w", err)
		}
		if count == 0 {
			return fmt.Errorf("no pending lings for edict %d: strategizing must insert at least one pending ling", thenKey.ID)
		}
		return nil
	default:
		return fmt.Errorf("unknown then function: %s", fn)
	}
}

// resolveStepDef resolves a raw step string into a StepDefEntry.
// "!" prefix → bash command, else matched via cucumber-expressions registry.
func (r *RitualRunner) resolveStepDef(raw string) (StepDefEntry, error) {
	if strings.HasPrefix(raw, "!") {
		cmd := strings.TrimPrefix(raw, "!")
		// Sanitize command into a key: take first word
		key := strings.Fields(cmd)[0]
		key = strings.ReplaceAll(key, "/", "_")

		// Check for ` # variable_name` suffix to override the storage key.
		// Only treat # as a comment when preceded by whitespace (bash convention)
		// so that # inside arguments (e.g., sed 's/#//') is not mistaken.
		if idx := strings.Index(cmd, " #"); idx >= 0 {
			comment := strings.TrimSpace(cmd[idx+2:])
			if parts := strings.Fields(comment); len(parts) > 0 {
				key = parts[0]
			}
			cmd = strings.TrimSpace(cmd[:idx])
		}

		return StepDefEntry{
			Kind:    StepDefBash,
			Key:     key,
			Command: cmd,
		}, nil
	}

	def, err := r.stepDefs.Match(raw)
	if err != nil {
		return StepDefEntry{}, fmt.Errorf("step matching error: %w", err)
	}
	if def == nil {
		return StepDefEntry{}, fmt.Errorf("no step definition matches %q", raw)
	}
	return StepDefEntry{
		Kind:    StepDefBuiltin,
		Key:     def.OutputKey,
		Command: def.HandlerKey,
	}, nil
}

// storeGivenResult stores a given step result directly into exec.Data.
// map[string]string results are flattened into the parent object for convenience.
func storeGivenResult(exec *RitualExecution, key string, result interface{}) {
	if exec.Data == nil {
		exec.Data = storage.JSON{}
	}
	if m, ok := result.(map[string]string); ok {
		for k, v := range m {
			exec.Data[k] = v
		}
	} else {
		exec.Data[key] = result
	}
}

// displayEnvelope is a given result that also carries a markdown block for
// the TUI reply line. Data is what gets stored for templates; Markdown is
// what the ruler sees.
type displayEnvelope struct {
	Data     interface{}
	Markdown string
}

// markdownResultFormat matches the TUI's markdown result-envelope format. The
// daemon duplicates the constant because the two binaries share no constants
// package (cf. court/tools/tian_events_tool.go).
const markdownResultFormat = "markdown"

// formatMarkdownResult encodes md as the TUI "markdown" result envelope.
func formatMarkdownResult(md string) string {
	b, _ := json.Marshal(map[string]string{"format": markdownResultFormat, "content": md})
	return string(b)
}

// runGivenStep executes a single given step and returns its result
// Ported from PR #135 (Nanook contribution): cmd_running/cmd_done
// notifications for shell steps, complementary to ToolCallScheduled/Success.

// missingBinaryPatterns match shell "command not found" stderr wording per
// shell, in priority order: zsh ("zsh:1: command not found: just" — binary
// after the wording), bash ("/bin/sh: line 1: just: command not found" —
// binary before it), and bare ("podman: not found").
var missingBinaryPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?m)^\s*\S+?:\d+:\s*command not found:\s*(\S+)`),
	regexp.MustCompile(`(?m)^\s*\S*sh:\s*(?:line \d+: )?(\S+): command not found`),
	regexp.MustCompile(`(?m)^\s*(\S+): not found\s*$`),
}

// missingBinary extracts the missing binary name from a command-not-found
// stderr. Returns "" when the output does not name a missing binary.
func missingBinary(stderr string) string {
	for _, re := range missingBinaryPatterns {
		if m := re.FindStringSubmatch(stderr); m != nil && m[1] != "" {
			return m[1]
		}
	}
	return ""
}

// runMissingToolNote builds a note block for the minister explaining that a
// tool required by a given step is not installed. The verdict gate stays the
// single retry mechanism: the judge reads the note and records its verdict.
func runMissingToolNote(cmd string, stderr string) string {
	var b strings.Builder
	b.WriteString("(given step skipped — tool missing, this is not a test failure)\n")
	b.WriteString(fmt.Sprintf("The command `%s` could not run: its binary is not installed on this ground.\n", cmd))
	b.WriteString(strings.TrimRight(stderr, "\n"))
	b.WriteString("\n\nDo NOT try to install tools, reverse-engineer binaries, or fix this.\n")
	b.WriteString("Judge the edict on the evidence you have (manifests, file contents, this note),\n")
	b.WriteString("then record your verdict with record_verdict as usual. The verdict gate,\n")
	b.WriteString("not this note, decides whether the ritual retries the forge.\n")
	return b.String()
}

// isMissingToolFailure reports whether a failed bash given step failed because
// the command's binary is not installed (as opposed to the command itself
// returning a non-zero exit). Only exit code 127 with a matching stderr line
// counts — a genuine failure must still fail the step.
func isMissingToolFailure(output runners.Output) bool {
	if output.ExitCode != "127" {
		return false
	}
	return missingBinary(output.Output) != ""
}

func (r *RitualRunner) runGivenStep(ctx context.Context, exec *RitualExecution, entry StepDefEntry) (interface{}, error) {
	switch entry.Kind {
	case StepDefBash:
		runner := r.execRunner(exec)
		if runner == nil {
			return nil, fmt.Errorf("no runner configured for bash given step")
		}
		cmd := r.expandTemplate(entry.Command, exec)
		exec.Notify(RitualStepMsg{
			StepName: entry.Key,
			Status:   "cmd_running",
			Message:  cmd,
		})
		output, err := runner.Run(ctx, runners.Input{
			Command:        cmd,
			Description:    fmt.Sprintf("given: %s", entry.Command),
			BypassApproval: true,
			ChannelID:      exec.ChannelID(),
		})
		exec.Notify(RitualStepMsg{
			StepName: entry.Key,
			Status:   "cmd_done",
			Message:  output.Output,
		})
		if err != nil {
			return nil, err
		}
		if isMissingToolFailure(output) {
			// A missing binary is not a failure of the edict's work: hand
			// the situation to the minister as context and let the step
			// proceed. The verdict gate remains the single retry mechanism.
			note := runMissingToolNote(cmd, output.Output)
			r.logger.Warn("given step tool missing, continuing with note",
				"step", entry.Key, "command", cmd, "binary", missingBinary(output.Output))
			storeGivenResult(exec, entry.Key, note)
			exec.Data[entry.Key+"_missing_tool"] = note
			return note, nil
		}
		if output.ExitCode != "0" {
			storeGivenResult(exec, entry.Key, output.Output)
			exec.Data["error"] = output.Output
			return nil, fmt.Errorf("given failed (exit %s): %s", output.ExitCode, utils.TruncateMiddle(output.Output, 500))
		}
		return output.Output, nil
	case StepDefBuiltin:
		return r.runGiven(ctx, exec, entry.Command)
	default:
		return nil, fmt.Errorf("unknown step kind: %d", entry.Kind)
	}
}

// runThenStep executes a single then step and returns an error if it fails
func (r *RitualRunner) runThenStep(ctx context.Context, exec *RitualExecution, entry StepDefEntry) error {
	switch entry.Kind {
	case StepDefBash:
		runner := r.execRunner(exec)
		if runner == nil {
			return fmt.Errorf("no runner configured for bash then step")
		}
		cmd := r.expandTemplate(entry.Command, exec)
		exec.Notify(RitualStepMsg{
			StepName: entry.Key,
			Status:   "cmd_running",
			Message:  cmd,
		})
		output, err := runner.Run(ctx, runners.Input{
			Command:        cmd,
			Description:    fmt.Sprintf("then: %s", entry.Command),
			BypassApproval: true,
			ChannelID:      exec.ChannelID(),
		})
		exec.Notify(RitualStepMsg{
			StepName: entry.Key,
			Status:   "cmd_done",
			Message:  output.Output,
		})
		if err != nil {
			return err
		}
		if output.ExitCode != "0" {
			return fmt.Errorf("then failed (exit %s): %s", output.ExitCode, utils.TruncateMiddle(output.Output, 500))
		}
		return nil
	case StepDefBuiltin:
		return r.runThen(ctx, exec, entry.Command)
	default:
		return fmt.Errorf("unknown step kind: %d", entry.Kind)
	}
}
