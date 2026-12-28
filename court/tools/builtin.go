package tools

import (
	"context"

	"github.com/afittestide/asimi/internal/runners"
)

// ToolRegistrationOpts bundles all dependencies needed to construct and
// register builtin tools. Ctx carries shared identity (RepoInfo, MinisterID,
// Username, Project, DB) — tools query the DB directly through Ctx.DB.
//
// Runtime-dispatch interfaces (ZhengmingRequester, MinisterConsultant,
// RitualLauncher) need runtime wiring that can't go through a DB handle.
// The Court owns these directly and passes them in.
//
// Nil fields are safe — the corresponding tools simply won't be registered.
type ToolRegistrationOpts struct {
	Ctx     ToolContext
	Runner  runners.Runner
	MsgChan *chan<- runners.Msg
	// HostChecker decides whether a command must run on the host. A non-nil
	// error is a refusal: the session's mandate carries no host-execution
	// grant, and the command must not run (edict 1036, seam 7).
	HostChecker func(cmd string) (runOnHost, needsApproval bool, err error)
	DBPath      string
	// Timeouts is a lazy getter returning the configured host command/approval
	// deadlines for ephemeral HostRunner instances. Host commands honor
	// run_shell_command.timeout_minutes, approval waits honor
	// sandbox.approval_timeout — two distinct deadlines. The getter is
	// re-read on every ephemeral host runner creation, so timeouts
	// configured after tool registration still take effect
	// (zero values → runner defaults).
	Timeouts func() runners.HostTimeouts

	// Runtime-dispatch interfaces owned by the Court
	ZhengmingRequester ZhengmingRequester
	WaitForZhengming   func(ctx context.Context, requestID string) (string, error)
	NotifyFn           func() func(any)

	MinisterConsultant MinisterConsultant
	RitualLauncher     RitualLauncher
	LingIgniter        LingIgniter

	// MinisterIDs lists all registered minister IDs, used to build
	// dynamic descriptions for tools like consult_minister.
	MinisterIDs []string

	// ZhengmingDisposer, when set, lets a minister close a pending
	// zhengming prompt on the Court's authority (e1010) instead of direct SQL.
	ZhengmingDisposer ZhengmingDisposer

	// DraftCreator and DraftUpdater back new_edict and draft-mode replace_edict.
	DraftCreator DraftCreator
	DraftUpdater DraftUpdater

	// NoticeSink receives raise-time abnormal-state lines (and their
	// resolution) from the incident tools.
	NoticeSink NoticeSink

	// ProposalRegistry, when set alongside ZhengmingRequester, registers the
	// general propose tool backed by registered ProposalHandlers.
	ProposalRegistry *ProposalRegistry
}

// RegisterBuiltinTools populates the registry with all builtin tools,
// classified by realm and access level.
func RegisterBuiltinTools(registry *ToolRegistry, opts ToolRegistrationOpts) {
	registerEarthTools(registry, opts)
	registerHeavenTools(registry, opts)
	registerIntentTools(registry, opts)
	registerExtraTools(registry, opts)
}

// registerEarthTools registers source code operation tools.
func registerEarthTools(r *ToolRegistry, opts ToolRegistrationOpts) {
	earthRead := Permissions{Earth: Access{Read: true}}
	earthWrite := Permissions{Earth: Access{Write: true}}
	earthExec := Permissions{Earth: Access{Execute: true}}

	// Resolve against the effective root (worktree when the edict is routed into
	// one) so the forge's file edits land in the worktree, not the main tree.
	projectRoot := opts.Ctx.EffectiveRoot()

	r.Register(NewReadFileTool(projectRoot), earthRead)
	r.Register(ReadManyFilesTool{ProjectRoot: projectRoot}, earthRead)
	r.Register(GlobTool{ProjectRoot: projectRoot}, earthRead)
	r.Register(GrepTool{ProjectRoot: projectRoot}, earthRead)
	r.Register(WriteFileTool{ProjectRoot: projectRoot}, earthWrite)
	r.Register(ReplaceTextTool{ProjectRoot: projectRoot}, earthWrite)

	if opts.Runner != nil {
		r.Register(NewRunShellCommand(opts.HostChecker, opts.Runner, opts.MsgChan, projectRoot, opts.Timeouts), earthExec)
	}
}

// registerHeavenTools registers test/verification tools.
func registerHeavenTools(r *ToolRegistry, opts ToolRegistrationOpts) {
	heavenRead := Permissions{Heaven: Access{Read: true}}
	heavenWrite := Permissions{Heaven: Access{Write: true}}

	r.Register(ListPendingManifestsTool{Ctx: opts.Ctx}, heavenRead)
	r.Register(GetManifestByCommitTool{Ctx: opts.Ctx}, heavenRead)

	r.Register(CreateManifestTool{Ctx: opts.Ctx}, heavenWrite)
	// The forge's constitution (internal/ministers/userconf/ministers.yaml)
	// makes finishing without create_manifest calls treason, yet the forge has
	// no heaven Write — only intent Write (人:-w-). Re-register with the intent
	// Write classification merged in so forge ministers can record their own
	// manifests. Register merges into the existing entry instead of panicking,
	// so the judge's heavenWrite assertions stay valid.
	r.Register(CreateManifestTool{Ctx: opts.Ctx}, Permissions{Intent: Access{Write: true}})
	r.Register(RecordVerdictTool{Ctx: opts.Ctx}, heavenWrite)
	r.Register(UpdateManifestStatusTool{Ctx: opts.Ctx}, heavenWrite)
}

// registerIntentTools registers edict/ling/zhengming tools.
func registerIntentTools(r *ToolRegistry, opts ToolRegistrationOpts) {
	intentRead := Permissions{Intent: Access{Read: true}}
	intentWrite := Permissions{Intent: Access{Write: true}}
	intentExec := Permissions{Intent: Access{Execute: true}}

	r.Register(ListLingTool{Ctx: opts.Ctx}, intentRead)
	r.Register(GetEdictStatusTool{
		DB:       opts.Ctx.DB,
		Username: opts.Ctx.Username,
		Project:  opts.Ctx.Project,
	}, intentRead)
	r.Register(ListEdictsTool{DB: opts.Ctx.DB, Username: opts.Ctx.Username, Project: opts.Ctx.Project}, intentRead)
	r.Register(ListQuenchedManifestsTool{Ctx: opts.Ctx}, intentRead)
	r.Register(QueryPrecedentsTool{Ctx: opts.Ctx}, intentRead)
	r.Register(GetIncidentTool{Ctx: opts.Ctx}, intentRead)

	r.Register(InsertLingTool{Ctx: opts.Ctx, Igniter: opts.LingIgniter}, intentWrite)
	r.Register(UpdateLingStatusTool{Ctx: opts.Ctx}, intentWrite)
	r.Register(TransitionEdictTool{DB: opts.Ctx.DB, Username: opts.Ctx.Username, Project: opts.Ctx.Project}, intentWrite)
	if opts.ZhengmingDisposer != nil {
		r.Register(DismissZhengmingTool{Ctx: opts.Ctx, Disposer: opts.ZhengmingDisposer}, intentWrite)
	}
	r.Register(ResolveIncidentTool{Ctx: opts.Ctx, Notices: opts.NoticeSink}, intentWrite)

	if opts.DraftCreator != nil {
		r.Register(NewEdictTool{
			Ctx:    opts.Ctx,
			Drafts: opts.DraftCreator,
		}, intentExec)
	}
	if opts.ZhengmingRequester != nil && opts.NotifyFn != nil {
		r.Register(ReplaceEdictTool{
			Ctx:       opts.Ctx,
			Requester: opts.ZhengmingRequester,
			NotifyFn:  opts.NotifyFn,
			Drafts:    opts.DraftUpdater,
		}, intentExec)
	}
	r.Register(RecordPrecedentTool{
		Ctx: opts.Ctx,
	}, intentExec)
}

// registerExtraTools registers static and factory-based extra tools.
// Static extra tools (enact_ritual) are registered once
// and returned to any minister whose def lists them in extra_tools.
// Factory extra tools (consult_minister, ask_ruler) produce a per-minister instance
// so the tool carries the correct MinisterID for routing.
func registerExtraTools(r *ToolRegistry, opts ToolRegistrationOpts) {
	if opts.MinisterConsultant != nil {
		r.RegisterExtraFactory("consult_minister", func(mid string) Tool {
			ctx := opts.Ctx
			ctx.MinisterID = mid
			return ConsultMinisterTool{Ctx: ctx, Consultant: opts.MinisterConsultant, MinisterIDs: opts.MinisterIDs}
		})
	}
	if opts.RitualLauncher != nil {
		r.RegisterExtra("enact_ritual", InvokeRitualTool{Ctx: opts.Ctx, Launcher: opts.RitualLauncher})
	}
	r.RegisterExtra("tian_ledger", TianLedgerTool{Ctx: opts.Ctx})
	// Incidents are recordable by every minister: a court that cannot file what
	// it observes loses the observation. Registered as an extra so the grant
	// does not depend on the intent-Write permission bit.
	r.RegisterExtra("create_incident", CreateIncidentTool{Ctx: opts.Ctx, Notices: opts.NoticeSink})
	// Raw SQL is not ambient: only the minister whose def names asimisql in
	// extra_tools receives it (today, the secretary). No DB handle, no tool.
	if opts.DBPath != "" {
		r.RegisterExtra("asimisql", AsimiSQLTool{DB: opts.Ctx.DB, ProjectRoot: opts.Ctx.ProjectRoot()})
	}
	if opts.ZhengmingRequester != nil {
		r.RegisterExtraFactory("ask_ruler", func(mid string) Tool {
			return AskRulerTool{
				MinisterID:    mid,
				Requester:     opts.ZhengmingRequester,
				WaitForAnswer: opts.WaitForZhengming,
				Username:      opts.Ctx.Username,
				Project:       opts.Ctx.Project,
			}
		})
		if opts.ProposalRegistry != nil {
			r.RegisterExtraFactory("propose", func(mid string) Tool {
				ctx := opts.Ctx
				ctx.MinisterID = mid
				return ProposeTool{
					Ctx:       ctx,
					Registry:  opts.ProposalRegistry,
					Requester: opts.ZhengmingRequester,
					NotifyFn:  opts.NotifyFn,
				}
			})
		}
	}
}
