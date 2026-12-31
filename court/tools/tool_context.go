package tools

import (
	"context"

	"github.com/afittestide/asimi/internal/repo"
	"github.com/afittestide/asimi/internal/runners"
	"github.com/afittestide/asimi/storage"
	"gorm.io/gorm"
)

// SessionIDKey is a context key for propagating the executing session's ID
// to tools via context.Context. This allows tools (e.g. RequestZhengming) to
// know which session invoked them, even when called through the scheduler
// or from a ritual step where the minister's own interactive session differs.
type SessionIDKey struct{}

// SessionIDFromContext extracts the session ID from the context, or returns
// "" if none is set.
func SessionIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(SessionIDKey{}).(string); ok {
		return v
	}
	return ""
}

// ChannelIDKey is a context key for propagating the executing session's
// ChannelID to tools via context.Context. This allows tools (e.g.
// ConsultMinisterTool) to route streaming output to the correct tab,
// rather than defaulting to the minister's static ID.
type ChannelIDKey struct{}

// ChannelIDFromContext extracts the channel ID from the context, or returns
// "" if none is set.
func ChannelIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(ChannelIDKey{}).(string); ok {
		return v
	}
	return ""
}

// RepoInfoKey carries the executing edict's repo info (worktree-aware) so path
// tools resolve against the edict's effective root rather than the Court-wide
// project root. Carried per call; never the shared Court RepoInfo pointer.
type RepoInfoKey struct{}

// RepoInfoFromContext returns the per-call repo info, or the zero value when unset.
func RepoInfoFromContext(ctx context.Context) (repo.RepoInfo, bool) {
	if v, ok := ctx.Value(RepoInfoKey{}).(repo.RepoInfo); ok {
		return v, true
	}
	return repo.RepoInfo{}, false
}

// RunnerKey carries the executing edict's (worktree-aware) shell runner. File
// tools resolve 地 through RepoInfoKey, but a shell command needs an actual
// runner, and the Court-wide registered runner is bound to the project root.
// Carrying the per-edict runner per call keeps shell execution in the same tree
// as the file tools. Never the shared, mutable Court runner unless the step
// really owns it.
type RunnerKey struct{}

// RunnerFromContext returns the per-call shell runner, or false when unset.
func RunnerFromContext(ctx context.Context) (runners.Runner, bool) {
	if v, ok := ctx.Value(RunnerKey{}).(runners.Runner); ok && v != nil {
		return v, true
	}
	return nil, false
}

// PermissionsKey carries the executing minister's permissions via context.Context
// so tools can enforce execution-time permission gating.
type PermissionsKey struct{}

// PermissionsFromContext returns the per-call minister permissions, or the zero
// value and false when unset.
func PermissionsFromContext(ctx context.Context) (Permissions, bool) {
	if ctx == nil {
		return Permissions{}, false
	}
	if v, ok := ctx.Value(PermissionsKey{}).(Permissions); ok {
		return v, true
	}
	return Permissions{}, false
}

// ToolContext carries shared identity and daemon-level resources to all tools.
// RepoInfo is a pointer so all contexts see live state (ProjectRoot, Branch, etc.)
// MinisterID is the one field that varies per minister tool set.
type ToolContext struct {
	RepoInfo   *repo.RepoInfo // shared pointer — all contexts see live state
	MinisterID string         // per-minister: "forge", "chancellor", etc.
	Username   string         // daemon-level: OS username for DB scoping
	Project    string         // daemon-level: project slug for DB scoping
	DB         *gorm.DB       // daemon-level singleton

	// OutputLimit bounds heavy output fields (e.g. last_step_output) in
	// summary mode (court-level setting).
	// The number is for how many characters from the end of the fields to store
	OutputLimit int
}

// ProjectRoot returns the project root from the shared RepoInfo, or "" if unset.
func (tc ToolContext) ProjectRoot() string {
	if tc.RepoInfo != nil {
		return tc.RepoInfo.ProjectRoot
	}
	return ""
}

// EffectiveRoot returns the working root the edict's work actually happens in:
// the worktree path when the edict is routed into one, otherwise the project
// root. Tools that read or write 地 must resolve against this.
func (tc ToolContext) EffectiveRoot() string {
	if tc.RepoInfo != nil {
		return tc.RepoInfo.EffectiveRoot()
	}
	return ""
}

// LingIgniter triggers execution of an edict's ready lings after a batch of
// insert_ling calls completes, and records ling_created events for
// observability. Implemented by the Court.
type LingIgniter interface {
	PublishLingCreated(key storage.EdictKey, lingID string)
	TriggerLingIgnition(key storage.EdictKey)
}

// RitualLauncher starts ritual workflows (implemented by MinisterBase).
type RitualLauncher interface {
	StartRitual(name string, key storage.EdictKey, inputs map[string]string) error
}

// NoticeSink receives abnormal-state lines posted at the moment the Court
// learns of them, and clears them on resolution. It is an in-memory list — no
// database read, no ledger read, no event emitted. Implemented by the Court.
type NoticeSink interface {
	AddNotice(key, line string)
	ClearNotice(key string)
}

// MinisterConsultant dispatches work to a minister (implemented by MinisterBase).
// callerMinisterID is the minister ID of the caller (used for session lookup and
// self-consult guard), and channelID is the routing target for streaming output.
type MinisterConsultant interface {
	ConsultMinister(ctx context.Context, callerMinisterID, ministerID, channelID string, key storage.EdictKey, work string) (string, error)
}

// EdictSealer grants the ruler's seal and hands the edict's worktree landing to
// the merge-worktree ritual (triggered by seal_granted{minister_id: ruler}), so
// sealing is never a silent no-op and un-merge worktrees can be left dangling.
// A terminal landing failure is reported
// durably via EventWorktreeMergeFailed by the ritual's failure path.
// Implemented by the Court. The Ruler's own paths (:seal, grantRulerSealCmd)
// call it directly; no minister tool holds it (e1087 — a minister must never
// seal).
type EdictSealer interface {
	SealEdict(edictID uint, notes string) error
}

// DraftCreator creates a new draft edict (no ruler intent seal) and publishes
// EventEdictDrafted so the drafting ritual runs Chancellor review before the
// Ruler is prompted. Implemented by the Court.
type DraftCreator interface {
	CreateDraftEdict(summary, issueRef, intent, kind, sessionID string) (*storage.Edict, error)
}

// DraftUpdater updates a draft edict's intent (and optional summary/issue_ref)
// in place without raising a Ruler Zhengming, preserving draft status and
// invalidating any stale intent seals. Implemented by the Court.
type DraftUpdater interface {
	UpdateDraftEdict(edictID uint, intent, summary, issueRef string) error
}
