# Changelog

All [Semantic Versions](https://semver.org/spec/v2.0.0.html) of this project and their user notable changes are documented in the file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), with
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Changed

- **The config template is trimmed to what a ruler actually sets** — `internal/config/default.conf` (the file `:init` copies into a new project and `EnsureUserConfigExists` writes on first run) no longer claims to list "all available configuration options with their default values": every option is commented out, `[storage]`, `[logging]`, `[ui]` and `[session]` collapse to a single comment line naming their keys, `[llm]` keeps `provider` and `model` with the rest of its keys listed in a comment, and `[court]` and `[sandbox]` keep their keys with short comments. The `[history]` block is dropped — `Config.History` is written by `DefaultConfig` and read only by its own tests, so the template advertised six knobs with no effect — the deprecated `[court] project` line is gone (scope comes from the checkout), the per-provider model list is cut in favour of `:model`, and three live fields that had no entry (`ui.command_timer_interval`, `mcp.servers[].ping`, `sandbox.additional_mounts[].read_only`) are now documented (6670bd32, 1a9206dc)

### Fixed

- **Long streaming sessions no longer crawl** — three separate costs made a large session sluggish while tokens streamed, and all three are gone. The transcript join no longer pads every line to the widest one (a bare newline join; the viewport still pads the visible frame, so what the ruler sees is unchanged), and each message's rendered view is cached under the inputs it was produced from — content, type, owner and its `[Ln]` ordinal, indent, neighbour indent, width, theme, markdown flag and table envelope — so a flush re-renders only the messages that changed and an unchanged flush renders none (a resize or theme change still invalidates everything, and ordinal assignment runs on every pass so numbering never depends on cache state). A streamed chunk appends through a growable buffer on the message instead of reallocating the accumulated string, so 4000 × 32 B chunks no longer allocate quadratically (about 269 MB for 125 KB before; far below 1 MB now), and a 5 s stream at 64 KB/s into a live-shaped transcript (1055 messages, ~1.9 MB) is pinned to under 1 GB allocated and fewer than 60 GC runs, against 3.1 GB and 188 before. Finally the render tick is paced by the measured flush cost — the next tick waits `max(configured interval, 2 × last flush)` — so a 117 ms median flush no longer runs back to back inside a 100 ms interval and saturates the UI loop (e1189)
- **Abort-recovery prompts are gone; the Court reports instead of asking** — a dead ritual execution no longer raises a Ruler abort-recovery zhengming prompt, and so can no longer block an edict's ascent or outvote a completed seal chain. At startup the guard auto-completes dead executions whose edict is sealed or cancelled, leaves `dismissed`/`recovering` rows alone as recorded decisions, and posts one line per unresolved execution — `- e<N> <ritual> aborted at step <n> (exec <id>)` — into an in-memory notice sink; a failure or abort event posts the same kind of line when it is dispatched, and a completed run of the same edict+ritual clears its scope. An abort that no longer stands (a later completed execution of the same edict+ritual, a live Ruler earth seal, or a cancelled edict) posts nothing — `supersedingCause` is the single owner of that rule. The held lines are prepended to the Secretary's next prompt as a `--- Court Notices ---` block (capped at 8 lines with `+N more`), never into the system prompt, which is frozen at session creation; `create_incident` posts a line and `resolve_incident` clears it. A notice writes no zhengming row and blocks nothing (e1149)
- **GLM 5.2–5.9 sessions get their 1M context window** — the context-window rule for the GLM family was `glm-5\.[23]` (1M tokens) and is now `glm-5\.[23456789]`, deliberately unanchored so it covers both delivery routes (a direct `z-ai` session has no `z-ai/` prefix in the model half, and OpenRouter's `z-ai/glm-5.x` carries it); near-miss variants (`glm-4.7`, `glm-5-air`) stay on the 128k OpenRouter provider fallback so the rule does not over-broaden (40139bb3)
- **`:resume` no longer takes over a tab that already has history** — resuming a session used to restore it over the active tab, mixing the resumed conversation with whatever the tab was already doing. A resume now reuses a tab of the session's type only when it is idle and holds nothing beyond its greeting (`ReusableTab`/`tabHasHistory` in `content.go`), preferring the active tab; a tab with history, a streaming tab, or no tab of that type gets a fresh one (e.g. `forge-2`), so the existing tab is left untouched. The restored court session is filed under the destination tab's target as its channel, so the history lands in the tab that shows it — and a normal resume whose session has an empty `TabType` (resolved to secretary) keeps the bare minister id when the active tab is of another type, rather than filing the history under an unrelated channel. Covered by six `TestHandleSessionSelected_*` cases and a new gherkin scenario for the suffixed-tab channel (issue #174, PR #184)

### Developer tooling

- **`just prune` reclaims what the court can regenerate, and the openpgp tag has one home** — the new `just prune` recipe clears the regenerable build output (`clean`'s files, `asimi_linux`, `dist/`), the dead worktrees and `asimi/*` branches (`just prune-branches`), and the project's shared Go build cache at `<root>/.gocache` (with `GOCACHE` set explicitly, never the user's default cache); it refuses to run inside the sandbox, reports what it reclaimed, never names `heaven/`, `intent/`, `agent/` or `.agents`, and never runs `git clean` or a force flag (a static invariant test and a real throwaway-repo run pin both the deletion set and the protected set). The `containers_image_openpgp` build tag is now stated once in the Justfile as a top-level `GOFLAGS` export that appends to an inherited `GOFLAGS` (the host's `-p=2` throttle survives) instead of being repeated per recipe, so `test-race` inherits it; the shipped-artifact builds keep `CGO_ENABLED=0` and `GOOS=linux` explicit (`hello-harbor`, `.goreleaser.yml`) and nothing exports either globally, since a global `CGO_ENABLED=0` would kill the `-race` gate and the SQLite cgo tests. The shared-cache TODO in `clean-sandbox` is gone (e1191)

## [0.19.3] - 2026-12-22

### Added

- **`ruler_revised_intent` is a ledger event of its own** — when the Ruler saves an edit at the intent gate (or answers the gate with freeform feedback), the Tian ledger records `ruler_revised_intent` instead of `step_failed`, carrying `ritual`, `execution_id`, `step`, `step_index` and — for the `$EDITOR` path — the byte count actually persisted. Its cell and detail columns name the step and the byte count (`ruler_revised_intent step #1: reviewing (21,386 bytes saved)`), so the act is legible in `tian_ledger` output and a failures query no longer matches it (e1168)
- **Bedrock works with no static AWS keys** — when `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` are both set they still win, but with neither set Asimi now probes the AWS default credential chain (profile, SSO, EC2 instance role) and, if it succeeds, treats Bedrock as available with the SDK resolving and refreshing credentials on every request instead of reporting the provider unconfigured. `AWS_USE_DEFAULT_CHAIN=true` forces the keyless path even when an apiKeys map is in use. The region comes from `AWS_REGION`, then `AWS_DEFAULT_REGION`, then `us-east-1`; the probe runs for a few seconds and its failures are logged at debug level (e5)

### Changed

- **Toolchain moves to Go 1.27.5 and `golang.org/x/net` to v0.64.0** — the floor moved first to Go 1.27.4 because the vendored provider bump below requires it: bifrost/core v1.20.0's `go.mod` declares `go 1.27.4`. The release `just get-vuln` gate then fails on six standard-library advisories published against go1.27.4 (GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051, GO-2026-7052), all fixed in go1.27.5; GO-2026-7051 and GO-2026-7052 also need `golang.org/x/net` v0.64.0 (from v0.62.0). `go.mod`, the root `Dockerfile` builder, the podman smoke image and both `go-version:` pins in `.github/workflows/ci.yml`, the podman integration image in `internal/runners/podman_test.go`, and the `README.md` prerequisite move together, and the vendor tree carries the bumped `golang.org/x` modules; two new tests (`TestCIGoVersionPinsMatchGoMod`, `TestCIDockerImagesMatchGoMod`) now fail when the CI pins drift from `go.mod` — the `ciGoVersions` helper that existed for that check but was never called is wired up — and the GO-2026-6809 floor (1.26.10) stays satisfied. The allowlist is untouched: GO-2026-6911 stays accepted, the six fixable findings are bumped rather than accepted (e1174, e1156)
- **A Ruler revision at the intent gate reads as a decision, not a failure** — saving an edit in `$EDITOR` at the consent gate no longer prints `Failed:` / `✗` / `⁉️` anywhere. The frame shows `✎ Ruler revised the intent — saved (21,386 bytes), back with the Chancellor` (the byte count comes from what was persisted, not a re-measure), the 📋 scheduled `request ruler intent approval` call is settled by that line instead of being left pending, a `ToolCallErrorMsg` is no longer emitted for the revision carrier, and the step's recorded status is `revised` — its `Message` keeps the "saved (N bytes)" sentence and its `retry_count` still increments once per revision. The loop still returns to `drafting`, but that pass is labelled a **revision pass** covering both the Secretary's `drafting` step and the Chancellor's `reviewing` step, instead of a bare `step: 1/2: drafting` that read as a ritual reset; the marker is its own, not `ruler_edited`, which drafting's own success clears. Every failed tool call now renders its stated error (`HandleToolCallError` reads `msg.Error`), and a failed ritual step prints the reason `describeFailure` already computed, in both the TUI and headless mode (e1168)
- **stdio MCP servers now spawn inside the sandbox** — an MCP server's child is no longer executed by whichever process runs asimi. The transport spawns `asimi mcp-relay`, which dials the Court's base runner, brings the container up, verifies the binary resolves inside it, resolves the server's `env` from the container rather than the host, and execs the configured command with stdio attached. A sandboxed child never rides the runner's host fallback and never degrades to a host exec: if the sandbox cannot serve it, it fails loudly with the server id and the container name instead of silently presenting a 0-tool server (the operator-facing surface for that failure remains a separate edict). Host spawn survives only under genuine isolated-host — `--isolated-host`, Cloud Run, headless — where no sandbox exists. `just bootstrap` now installs `gopls` pinned to v0.24.0 and `ht-mcp` pinned to v0.1.3 (checksum-verified release binary), so both configured servers exist in the sandbox image. MCP servers are no longer part of the trust dialog: because the child runs inside the sandbox it requests no authority beyond what the sandbox already governs, so `[[mcp.servers]]` is not a seam — no dialog row, no selection key, no stripping (`BuildMandate` and the no-dialog `RestrictiveMandate` keep every configured server), and the mandate, default config, trust dialog, and the docs say so. The dial waits for a **bound mandate** (bind-then-boot) so the container is never created under the raw requested config, and the container carries an `asimi.authority` label fingerprinting the granted mounts/env so a changed grant recreates it and the bridge re-dials (e1166)
- **`:export` speaks the court's vocabulary** — the exported conversation no longer says `### User` / `### Assistant`. Every user turn is headed `### Ruler`, and assistant turns carry the owning minister's English title (`### Forge`, `### Chancellor`), matching the TUI's tab labels; a session whose minister title cannot be resolved falls back to `### Assistant`. The label crosses the daemon wire as `assistant_label` (e1161, issue #175)

### Removed

- **`:models` is gone; `:model` is the only spelling** — the long-standing `:models` alias was dropped, leaving the picker registered solely as `:model` (with `:model refresh` for a live refetch). Because `:models` no longer prefix-matches a registered command, typing it now reports an unknown command rather than opening the picker, so anyone with the older spelling in muscle memory or in a script must switch to `:model` (2dc4e12e, issue #178)

### Fixed

- **`:1` now enters scroll mode so the view stays at the top while output streams** — the command re-locks the chat unconditionally and its exit path runs before the command itself, so `:1` no longer jumps to the top only to be pulled back to the bottom by the next streamed chunk (e29)
- **Bedrock no longer rejects Claude 5-series requests over `thinking.type`** — the vendored provider layer (bifrost/core, v1.5.17 → v1.20.0) classified Claude Sonnet 5.5 as a budget-tokens model and emitted `thinking:{type:"enabled", budget_tokens:…}`, which the Anthropic 5-series rejects with HTTP 400 ("`thinking.type.enabled` is not supported for this model. Use `thinking.type.adaptive` and `output_config.effort`") — a hard failure on every attempt, so the `swift-strike` forging step could not recover by retrying. The bumped provider classifies Opus 4.7+/Sonnet 5+/Haiku 5+/Fable as adaptive-only and sends `thinking.type: "adaptive"` with `output_config.effort`. asimi's own request shape is unchanged: it still sends only a reasoning effort, never a thinking type. Opus 4.5 and older keep the budget-tokens form, pinned by a test so a later "always adaptive" over-correction cannot pass. Two `schemas` MCP connection-state constants removed upstream are restored locally with identical wire values, `EnvVar`/`BifrostCost` field renames are carried through, and bifrost's `mark3labs/mcp-go` fork `replace` is repeated in `go.mod` (replace directives are not transitive). The GO-2026-6911 acceptance is re-reviewed: mcp-go moved to v1.5.0 through that fork, which still predates the upstream fix and drops the finding from govulncheck's view by renaming the module — the entry is deliberately kept rather than retired (e1156)
- **Shell tool lifecycle: no more frozen tabs** — a backgrounded descendant holding the capture pipes no longer blocks a tool call past the deadline (`WaitDelay` force-closes them; the child's own exit code is kept, with a truncation note, instead of a bogus `-1`); deadlines reap TERM-ignoring children by explicit descendant PID (never by process group, which could kill the daemon); a hung pipeline returns `124` at the cap while still being cleaned up; CTRL-C kills a running `:!` command and exits YESNO mode; and command output streams live into the chat (each Run owns its throttle, never the shared runner, so concurrent tool calls cannot mis-attribute output); a host-runner timeout keeps the partial output instead of discarding the `tail -80` it was run for (the sandbox runner still returns only the timeout message; retaining its capture is a follow-up); a cancellation answers 130 on both runners; CTRL-C exits a YESNO authorization prompt rather than doing nothing and quitting on a second press; and a cancelled `:!` command renders as "Command cancelled" instead of a runner error (e1112, absorbs e1145, e919; adopts PR #192's regression test)
- **Live shell progress lands on the tab that asked for it** — a streaming `run_shell_command` now carries the issuing session's channel, and the progress bridge is installed per run, so concurrent commands in different edict tabs can no longer paint their output into whichever tab happened to be active. A user-typed `:!` command carries an explicitly empty channel and keeps rendering in the active tab exactly as before (e1158)
- **Tool output with invalid UTF-8 no longer fails the provider request** — a tool result carrying stray bytes (a binary file read, a mis-decoded program's stdout) used to reach the provider verbatim and be rejected with HTTP 400, and could be persisted to the session store to poison a later `:resume`. Tool results are now sanitized to valid UTF-8 at the single boundary where raw bytes become a provider message — before the size cap, since a replacement run can be wider than the bytes it replaces — and the storage layer's per-message re-marshal repairs any session already carrying bad bytes, so a resumed session cannot resume the leak. Valid multi-byte text (CJK, box drawing, emoji) passes through byte-for-byte untouched (e1157)
- **A line of command output stays on one line and on one tab** — two separate leaks were putting a command's output on several tabs at once and superimposing a line on itself (`Updating  iles:  31% (3243/10459)459)seal` instead of `Updating files: 31% (3243/10459)`). Message content is now cleaned once, where it enters the rendering pipeline — shell progress, tool results, streamed text and streamed reasoning alike: CRLF is normalised, a remaining carriage return collapses the line to the segment a terminal would have settled on (the last non-empty one), and terminal control characters and escape sequences are stripped, tab and newline kept as layout. Separately, a channel-addressed event whose channel has no tab is no longer re-addressed to whichever tab is in front: `ChatByTab`/`StreamingChatByTab` are strict and return nil, and the handler drops the event with a `slog` record and a warning toast. An *empty* channel is still the genuinely unaddressed case and still resolves to the active tab, preserving `:!` (e1167)
- **The daemon's last unaddressed emitters now carry their edict's channel, and the dead health-check notify path is retired** — the `ritual_failed` message emitted when a ritual fails to start, and the live progress of a ritual's bash `given:` and `then:` steps, now carry the edict's channel, so they route to the edict's `e<N>` tab (or reach the attributed terminal guard if that tab is closed) instead of painting the active tab. The unused health-check notify path is deleted rather than given a channel (e1171)
- **A ritual's own worktree commands no longer paint on the active tab** — `internal/worktree` carried no channel plumbing at all, so the worktree preparation a ritual runs (`git worktree add -B asimi/e<N> …`, `just install`) streamed its output into whichever tab the Ruler was looking at. A channel is now threaded through the package's entry points — `Ensure`, `CopyIgnored`, `SquashMergeToDefault`, `Remove`, `Resolve`, `DefaultBranch`, `AbortRebase`, `RefExists` — and on into every `runners.Input`, so each command tags its edict's channel (e1175)
- **The reason on a failed tool call and a failed step is no longer discarded** — `HandleToolCallError` rendered `icon + " " + msg.Formatted` and never read `msg.Error`, so any failed `run_shell_command` or `replace_edict` in a ritual showed only the command name; the TUI's and headless's step-failure lines likewise dropped `RitualStepMsg.Message`. Both now render the reason, bounded (`TruncateMiddle`, 200) so an error that names a whole heredoc cannot undo the deliberate elision of a failed `given`'s chat line — the full text stays in `Error`/`Input` for raw history. `describeFailure`'s classification is untouched: a genuine step failure, a cancelled stream, a reaped ritual and a real tool error all still read as failures, now with their reason attached (e1168)
- **A revised step's record no longer reads as a failure in `ritual_step_states`** — the goto branch rewrote the step's `Message` into `Step '…' failed with error: …` even when the step's status was `revised`, so half the recorded state still described the Ruler's decision as a failure (visible only when the pass was interrupted, since a completed pass overwrites the row). The rewrite is skipped for a `revised` step; `retry_count` and the jump to the target step are unchanged. A genuine failure keeps its failure sentence (e1168)
- **The sandbox container is no longer destroyed by a second caller mid-create** — `PodmanRunner.initialize()` claimed the container with a plain flag rather than mutual exclusion, so two concurrent callers (the trust dialog's mandate rebind clears the flag) both saw no container and both called `CreateWithSpec` under the same name. The loser's 409 "container name already in use" stale-container cleanup then removed the container the winner had just created, and the winner's `Start` failed with `lstat …/overlay-containers/<id>: no such file or directory` — wedging the sandbox and leaving every MCP server undialed. The ensure path is now serialized behind `initMu`, with a lock-free fast path (`fastHealthy`) kept for the already-running case so concurrent shell commands do not queue behind one another, and the reset-and-retry recursion became a loop so a claimed flag is never observed half-built (e1187)

### Developer tooling

- **Tests no longer inherit production backoff and grace constants** — the retry-bound test families (RPC reconnect, court session retry, root TUI shell, runner reaping) now take their timings as injectable seams and set millisecond values instead of sleeping through the real production delays, so the suite stops paying seconds of wall clock per retry case; independent sleep-bound cases run in parallel. No assertion was weakened and the #169/#170 pins are preserved (e1159)
- **`bootstrap` installs what a tagless build needs, and `swift-strike`'s retry prompt is fixed** — `just bootstrap` now also installs the system headers a plain `go install` requires (without the `containers_image_openpgp` build tag the build links cgo gpgme and the btrfs graphdriver, so `libgpgme-dev`, `libbtrfs-dev` and `pkg-config` are grouped into one system-package step), tolerating both root and non-root invocation and skipping the install entirely when the packages are already present (a `dpkg-query` check — the sandbox image has no apt lists) rather than shelling out to `apt` mid-build; `swift-strike`'s forging prompt regained the missing `{{- else }}` so a retry shows the error and the edict separately (7d973187)
- **`just stop-sandbox` clears wedged sandbox containers** — `clean-sandbox` removes only the image and the startup janitor reaps only containers whose owner PID is dead, so neither can reach a container held by a still-live owner (the unreaped-children state of letter 0008). The new recipe stops and removes every sandbox container of *this* project: the `asimi.project` label is authoritative and a container labelled for another project is never selected whatever its name, the name-prefix fallback applies only to unlabeled containers, and a static safety-invariant test pins all three rules. It is documented as an interim clearing tool — the structural fix remains a reaping PID 1 (e1176)
- **The release workflow replaces existing artifacts on rerun** — `.goreleaser.yml` now sets `replace_existing_artifacts: true`, so re-running a release publishes its artifacts instead of failing on the ones the previous attempt left (4e6759d4)
- **Tests that dispatch a ritual end with a quiescence barrier** — three dispatch sites across two court tests now wait for the ritual to finish unwinding before the test returns, closing a `TempDir RemoveAll cleanup: directory not empty` flake class rather than its individual symptoms (e1165, letter 1165); the headless event family got the same treatment at the run level — a headless `--event` run now waits for a host-spawned MCP child to exit (e1172) and for the ritual goroutine it started to finish unwinding (e1177), the latter with a family-wide deterministic guard and a corrected `ritualRunningFor` comment
- **Test suites stranded in two dirty worktrees were rescued** — the uncommitted tests for `:switch` re-targeting (e952) and for the ensure-worktree paths landed in `main`, where the behaviour they cover already lived, before a `prune-branches` sweep could destroy them (e1173)
- **Docs catch up** — the base-URL environment variables and the limits of `OLLAMA_HOST` are now written down across the ruler guide, and a draft of the court diagram was added (6186eb63, 40a9d47d, efadef24, 5df96a42). The remaining commits in `v0.19.0..HEAD` carry no user-notable change of their own: `3f75c805` is changelog bookkeeping and `3cff6192` roadmap bookkeeping (the roadmap section it removed was not part of this release), and `6567bace` is the merge commit that brought the work into `main` — named here so the release arithmetic closes

## [0.19.0] - 2026-12-06

### Added

- **Draft edicts and the builtin `drafting` ritual** — every new edict now passes through the Chancellor before it reaches the Ruler. `new_edict` no longer raises a Ruler prompt against edict `0`: it allocates a real edict ID through an injectable allocator seam, writes a row that derives as `draft`, and publishes `edict_drafted`, which triggers the new builtin `drafting` ritual (Secretary authors or revises the intent, Chancellor reviews it and grants `(chancellor, intent)`, then the Ruler is asked). Title-first drafts with an empty intent share the same primitive, `replace_edict` updates a draft in place with no `$EDITOR` detour and no Ruler prompt, `intent_review` precedents no longer grant an Earth seal, and Earth rituals and Earth seals refuse a still-`draft` edict — so an intent the Ruler has not approved can never forge (e1009)
- **`gopls mcp` wired as a project MCP server** — this repository's `.agents/asimi.conf` now offers Go's own semantic server alongside `ht-mcp`, giving ministers symbol, reference, and diagnostic intelligence through the existing stdio MCP bridge and Three Realms gate; no tools are pre-classified in project config, so each discovered tool is still classified by Rites and sealed by the Ruler (e1126)

### Changed

- **Provider output cap is delegated to the provider** — chat requests no longer send `max_completion_tokens`. The field is left nil so bifrost supplies its own model-aware default, replacing an invented 262144 ceiling that Bedrock rejected outright (HTTP 400, "The maximum tokens you requested exceeds the model limit of 128000"). The machinery that existed only to repair that number goes with it: no error-text parsing of a learned cap, no one-shot learn-and-retry, no `maxCompletionTokens` resolver. The memoized provider ceiling and the resolver (now `outputReserve`) survive solely to size the compaction budget and never reach the wire. Accepted trade-off, recorded in the code: on a self-hosted OpenAI-compatible proxy with no model metadata, the proxy's own default (often 4096) now applies (e1135, supersedes e1132)
- **Ruler intent approval is a first-class Zhengming gate that shows the intent** — the `drafting` ritual now ends in `request ruler intent approval` instead of the ad-hoc yes/no prompt. The gate carries the full intent document in its body, and the TUI switches to the edict's `e<N>` tab and renders that document into the visible chat viewport, deduplicated per request, before it will accept an answer. The viewport stays scrollable while the gate is open (`pgup`/`pgdown`/`ctrl+u`/`ctrl+d` in insert *and* vi normal mode), so a long edict can be read without dismissing the prompt. The Ruler may **Approve intent** (grants `(ruler, intent)`, edict becomes `intent-approved`), **Chat** freeform revision feedback (loops the ritual back to the Secretary with the Ruler's own words, invalidating the stale Chancellor intent seal), or **Cancel edict**; `Esc` leaves the draft untouched. Gates live on per-edict tabs, so two drafts finishing at once no longer overwrite each other — `Tab`/`Shift+Tab` and `:gates` navigate between edicts and `ctrl+n`/`ctrl+p` rotate several gates sharing one tab. A pending intent gate for a draft edict also survives a daemon restart: it is no longer marked stale, stays listed in `:gates`, is redelivered to its `e<N>` tab on reconnect, and an answer given then applies the same four outcomes rather than falling through to a ritual resume (e1127)
- **A consent gate needs deliberate consent, and no automation may give it** — the intent gate is the one prompt whose entire purpose is the Ruler's consent, so it can no longer be answered by accident or on the Ruler's behalf. Zhengming rows now carry a persisted `kind` (`intent_approval`, `edict_suggestion`, `edict_replacement`, `proposal`, `clarification`) written by whoever raises them, with a one-time backfill for older rows from their stored options, so a gate's class no longer depends on the position of its first option. Answering requires the gate to have actually been *drawn*: the prompt records the request it last rendered and accepts keys only for that one, so a gate armed off screen cannot consume a keystroke meant for something else. A consent gate (and any gate whose kind cannot be established) refuses a bare `Enter` with a hint and is answered only by an explicit `ctrl+y`. Delivery is now recorded — `zhengming_requests.presented_at` is stamped and logged when a gate reaches a client, so "was the Ruler shown this gate?" is answerable from the record instead of by forensic reconstruction. The headless `--handsoff` sink refuses a consent gate loudly and leaves it open, and every automatic answer it does make is printed to the terminal and logged before it is submitted, so a silent decision is no longer possible (e1138, defense in depth after e1137)
- **The Ruler reviews an intent exactly once, in `$EDITOR`, at the consent gate** — the gate that asks the Ruler to approve an intent now opens the full stored document in `$EDITOR` before it raises Zhengming, with no character threshold, and the intent dialog shows the document rather than its one-line summary. Creation-time review is removed: `new_edict` no longer opens an editor (its `review_in_editor` parameter, notify seam and 500-character rule are gone), and `replace_edict`'s draft path applies the Secretary's revision without an editor, because every revision inside the drafting loop is upstream of the gate. A saved edit **is** the intent: it is persisted verbatim through the Court's draft path, the `(chancellor, intent)` seal earned against the old text goes stale, and the loop returns to `drafting`/`reviewing` before any second gate is raised — with an exhausted retry budget reporting failure while the Ruler's text stays saved. An untouched buffer and a deliberate `:q!` both still reach the gate, a failed review raises none, and with no host seam at all the full intent is written to stderr before the gate is raised (e1146, supersedes e1138's creation-time review)

### Fixed

- **`project-init` templates carry patterns again, not this repository's infrastructure** — a new project no longer inherits Asimi's base image, apt repositories, or package set: the template Dockerfile returns to a placeholder base image the establish-infrastructure step replaces, a generic package set (`git`, `curl`, `ripgrep`, `just`), no gcloud or gh apt repositories, and no `GOTOOLCHAIN` override. The unused template `.dockerignore` (which excluded `vendor`) is deleted, the template `build-sandbox` recipe drops one host's `--disk-size`/`prune` tuning, and the `PROJECT_NAME := "CHANGE_ME"` marker is restored so the configured slug reaches the generated Justfile and the image tag matches `.agents/asimi.conf` (e1154, supersedes e1131's template half)
- **A Bedrock model's first request no longer fails on an invented token ceiling** — the session sent a 262144 output cap that exceeded the model's real 128000 limit and the provider rejected the request outright (HTTP 400, "The maximum tokens you requested exceeds the model limit of 128000"). The request now carries no cap at all (see Changed, e1135), so the class is removed at the source rather than repaired after the fact; the earlier learn-the-cap-from-the-error-and-retry repair (e1069) is retired with it
- **Live MCP trial bugs: proposal dialogs were invisible, `stdio` `list_tools` could hang, a rejected batch was silently accepted, and the shell rubric was wrong** — proposals raised in a live MCP session now surface as visible dialogs instead of being lost behind the prompt, the `stdio` bridge treats connection teardown as terminal so `list_tools` cannot wait forever on a dead server, a rejected classification batch is checked and reported rather than counted as success, and the shell rubric's wording was corrected to match what it grades; the `list_tools` deadline and tool-count bound are configurable (e1106)
- **Legacy non-integer `edict_id` values no longer blind the ledger or raise phantom rituals** — rows carrying a garbage `edict_id` are healed once into the `EdictIDUnattributable` sentinel, audited across all three tables that store one, the migration read is hardened, and those newly-readable rows can no longer dispatch a ritual for an edict that never existed (e1153)

## [0.18.0] - 2026-11-29

### Added

- **`release-version` ritual preflight gate** — the ritual now opens with a `verify-worktree` gate (clean worktree, `main` pushed to `origin`, no failed CI runs via `just get-runs`) so a release can never be cut from dirty or red state; and a post-release `verify-release` step checks the GitHub release workflow, the one-liner installer, and Homebrew after the Ruler confirms the push
- **`review-contribution` built-in ritual** — reviews a foreign contributor's GitHub pull request (`pr` input) without checking out or executing untrusted code: the Judge reviews correctness, test coverage, and build/CI safety, the Chancellor checks adherence to the Imperial Code, and the Secretary synthesizes both reports to post an atomic GitHub review (`APPROVE` or `REQUEST_CHANGES`) with inline diff comments (0bb5c5fa4)
- **The Ruler's Guide (mdBook)** — added a structured, multi-chapter user guide under `intent/guides/ruler/` covering the Court, getting started, edicts, lings, rituals, zhengming, the TUI, models, configuration, and troubleshooting, linked from `README.md` with a `just serve-book <name>` recipe for live preview (e252441e8)
- **MCP support (`stdio`-only) and general `propose` tool** — Bifrost-native `stdio` MCP client integration with project `[[mcp.servers]]` gated in the launch-time trust dialog (`SeamMCPServer`), isolated Minister of Rites classification into Three Realms permissions, a general `propose` tool for Ruler sealing, persisted `mcp_tool_classifications` cache with cross-project reuse (`schema_hash` + `command_hash`, `---------` sealed deny), live-session permission gating, and daemon RPC status (e661)
- **Event-driven headless mode via `ASIMI_EVENT_JSON` and builtin `hello` ritual** — running `asimi --isolated-host --handsoff` with `ASIMI_EVENT_JSON` set parses the webhook envelope, publishes `webhook_received` after recovery completes, forwards payload fields into triggered ritual inputs, prints `out:` step output to stdout, and ships a deterministic builtin `hello` ritual matching `X-GitHub-Event: ping` (e1093)
- **Transient scratchpad buffer on `Session`** — ritual step context and retry/rejection notes are injected via a transient scratchpad buffer on sessions for court history visibility without polluting persisted chat history (e723)
- **Root `Dockerfile` and multi-arch GHCR publishing** — the repo now ships a root `Dockerfile` building the `asimi-factory` Cloud Run image, published multi-arch to GHCR (e1094)

### Changed

- **Webhook event renamed `webhook` with flattened trigger keys — real GitHub events drive rituals** — the headless event is now `webhook` (was `webhook_received`) and the delivery normalizes to short, payload-level keys: `type` (from `event_type`, replacing `github_event`), `action` (from `payload.action`), and `pr` (from `payload.pull_request.number` on `pull_request` deliveries); rituals gained flat `type`/`action` trigger keys (anchored regexes, alongside `match`), so `pull_request` `opened`/`synchronize` deliveries auto-run `review-contribution` (drafts and bot PRs reviewed alike, one code path) while `ping` keeps triggering `hello`; unmatched events (e.g. `push`) exit 0 as before (e1113)
- **`--event` replaces `ASIMI_EVENT_JSON`** — the webhook delivery is now passed as the `--event` CLI argument (the online service's delivery format: `{provider, event_type, delivery_id, received_at, payload}`) instead of the `ASIMI_EVENT_JSON` env var, and rides the shared headless launch path (no separate event-run code); malformed deliveries fail loudly with exit 1; the event is published to the court like any other event after recovery (e1107)
- **`release-version` race gate widened to all packages** — `verify-release-readiness` now runs `just test-race ./...` instead of the `./court/`-only default, making the race detector cover the full codebase; the `update-roadmap` step's instructions were rewritten to be unambiguous (mark landed items done, move missed items to the next version, keep the record)
- **Compact `[L1]`/`[L2]` ling prefixes (including tool calls) and `max_parallel_lings = 3` default** — every ling output in an edict tab (AI prose, thinking blocks, terminal banners, and tool calls) now renders with a compact per-tab ordinal prefix (`[L1] `, `[L2] `, …), introduced by a one-line start banner (`[L1] <minister> · <shortID> — <description>`) and a failure banner if a ling fails before streaming; non-ling ritual steps and interactive tabs remain unprefixed; `[court] max_parallel_lings` now defaults to `3` when unset while explicit `0` continues to disable automatic ling ignition (e1122)
- **`[court]` ling settings unified into `max_parallel_lings`** — replaced `ling_ignition_enabled` and `ling_parallelism` with a single `[court] max_parallel_lings` integer (`0` disables automatic ling ignition; `N > 0` runs up to `N` ready lings concurrently in the edict's worktree), and removed the unused legacy `ritual_timeout` config field (e1088)
- **Per-realm seal chain (`intent` vs `earth`) and six derived edict statuses** — split seals by realm (`intent` for `chancellor -> ruler`, `earth` for `judge -> chancellor -> ruler`) with a v8-to-v9 migration; expanded derived edict statuses to `draft`, `intent-approved`, `active` (ritual running), `blocked`, `sealed`, and `cancelled`, and wired the TUI to prompt for Ruler intent approval when `(chancellor, intent)` is granted (e713)
- **Zhengming answers no longer mutate edict intent/seals** — a Ruler's answer to a zhengming prompt is now applied to the prompt alone, never mutating the edict's intent or seals; triage also works for `intent-approved` and merging edicts (e1104)
- **Trust dialog centers and owns the viewport** — the prompt is hidden while the trust dialog is open, the dialog is centered in the viewport, and the shortened welcome banner is folded into it (e1102)
- **`--isolated-host` asks for YESNO host-mode approval instead of opening the trust dialog** — launching with `--isolated-host` now skips the sandbox-seams trust dialog and asks a direct YESNO confirmation to run commands on the host (declining exits the session, and `--handsoff` never auto-approves host execution); projects requesting no extra host assets now show a short single-line toast (`Sandbox: this project requests no extra host assets`) without a doc path (e1079)
- **Session retention off by default and per-project** — `max_sessions` now defaults to `0`, which disables retention limits entirely, and session cleanup is scoped per project (e1103)

### Fixed

- **`merge-worktree` guarded on a clean root working tree** — added `a clear working directory` to `merge-worktree`'s background guards and hardened `checkCleanWorkingDirectory` to inspect a fresh status of the root repository (`ProjectRoot`), failing immediately before any rebase or squash-merge runs when uncommitted changes are present instead of aborting mid-merge (e1120)
- **`merge-worktree` fails fast when the edict has no branch** — added `the edict branch exists` background guard so `merge-worktree` checks for the edict's branch before landing and fails once immediately instead of burning retries and model turns on an edict with nothing to merge (e1111)
- **Stale `:gates` pruning, honest resumed-gate framing, and ministers barred from sealing via `transition_edict`** — `:gates` now drops stale pending zhengming entries with no live waiter or running ritual; resuming a session after answering from `:gates` reports the elapsed days and the Ruler's verbatim answer; and `transition_edict` no longer accepts `sealed` (only `active` or `cancelled`), enforcing that sealing is exclusively the Ruler's act (e1087)
- **Worktree ignored-file copying on macOS and concurrent `PodmanRunner` connection race** — `worktree.CopyIgnored` no longer relies on GNU-only `tar --ignore-failed-read` (which failed silently under macOS BSD `tar` and copied zero gitignored files into new edict worktrees), and `PodmanRunner` no longer races on the shared Podman HTTP client transport during concurrent initialization and command execution (e1119)
- **All `[court]` config fields wired into Court construction** — both standalone (`ProvideCourt`) and daemon (`createCourt`) Court constructors previously cherry-picked only a subset of `[court]` settings and silently dropped fields like `step_idle_timeout` and ling configuration; they now forward all `[court]` fields via `CourtConfig.Resolved`, while keeping `project` checkout-derived and `isolated_host` caller-verified (e1088)
- **`list_edicts` filtered by derived status after `LIMIT`** — filtered queries (such as `status="cancelled"` or `status="sealed"`) previously truncated to the newest `limit` rows before checking derived status, falsely reporting "none match" when matches lay beyond the limit, and reported the limit as `in_scope`; `list_edicts` now resolves and filters across the full scope before applying `limit` and reports the true scope size in `in_scope` (e1080)
- **`castle-siege` 0-ling retry deadlock** — routed Judge and Chancellor failures back to `strategizing` when no lings exist instead of deadlocking on an empty forging retry loop (e1099)
- **"Allow all" now includes every requested seam** — the blanket choice ticked only a subset of rows; it now includes all requested assets (including MCP server rows), while the project directory stays read-write and mounts still never open for writing without an explicit per-mount grant (d4fb38c5, f36a7164)
- **Worktree prep no longer sinks the first ritual** — the ignored-copy allowlist is bounded, prep is best-effort, and failures clean up after themselves instead of wedging the ritual before it starts (e966, absorbs e946)
- **Network-dependent update check removed from CI** — `TestCheckForUpdates` no longer runs in CI (e1068)

### Removed

- **Non-functional "Edit" option in the zhengming dialog** — removed the dead menu entry (e1105)
- **Obsolete in-repo `nvim/` files** — removed the legacy `nvim/` plugin docs, loader, and test stubs ahead of the standalone `asimi.nvim` track (c9ededb74)

### Developer tooling

- **Vulnerability scan recipe renamed to `just get-vuln`** — renamed `just get-threats` to `just get-vuln` (writing reports to `heaven/vulns/`), updated the `release-version` ritual and `intent/docs/release-management.md` to match, consolidated `.agents/sandbox/Dockerfile` apt installs into one layer, and ignored generated `intent/guides/*/book/` mdBook build output in `.gitignore` (a54332af6, 63249954f)
- **`heaven/` output directory alignment and `test-diagnose` recipe docs** — aligned `AGENTS.md` and `Justfile` comments with `./heaven/` output paths (including `./heaven/vulns/`) and documented the `just test-diagnose` recipe for diagnosing test hangs (e1114)

## [0.17.1] - 2026-11-21

### Added

- **Minister of Rites (禮部)** — a new minister owns all documentation, and the docs tree moves to `intent/docs/` (e1017)
- **Retry on tranient provider errors** - completly with configs and exponential backoff timer
- **Trust dialog** — a genuinely untrusted or unknown seam request now opens an explicit trust dialog instead of being silently granted; the dialog applies the restrictive mandate with a disclosure toast so the Ruler can see exactly what a request was trusted to do (e1059)
- **Honest zhengming retirement vocabulary** — provably-dead prompts (edict ascended or cancelled, exec-marker supersession) now retire with distinct dispositions (`superseded_by_edict`, `dismissed`) that never write `answer`, and the triage pass is idempotent and retry-safe; the deadline stays deliberately unconsumed by Ruler ruling — a question is answered or ends when its edict seals (e1037)
- **Court project scope is `<verified user>`/`<origin repo>`, branch-invariant** — the daemon derives the project slug from the checkout's verified origin, never the client handshake, with a v7-to-v8 slug migration (e1005)
- **`suggest_edict` split into `new_edict` and `replace_edict`** — honest names and true semantics for the two write modes; a cancelled or Ruler-sealed edict is refused as a replacement target at call time AND at approval time (retiring leaked prompts as `superseded_by_edict`), so an approval can never again be silently absorbed by a dead edict; `issue_ref` links edicts to their GitHub issues; the `ruler_modified` contract is documented — the minister receives, integrates, and re-suggests (e873)
- **`create-sandbox` skill** — a skill for connecting the asimi sandbox to the host's container daemon (colima, Docker Desktop, or native Docker) on macOS, delivered alongside Letter 0006 answering the sending court (e1054)

### Changed

- **A daemon the client cannot speak to is refused** — when the on-disk daemon's protocol or build is incompatible with the client, the client now refuses it with an error instead of silently adopting it (e1056)
- **Edict 1 is drawn down** — Court infrastructure stops using reserved edict 1 for new work; system-level invariants use the id-0 Court key (`CourtEdictKey`), and the `CourtEdictKey` id-0 bug is fixed (e972)

### Fixed

- **Ritual failure shown twice in the TUI** — `startRitual` re-notified a failure the `Run` path had already reported, so every failed ritual displayed its failure twice (e1060)
- **Our own healthcheck discarded the `__ASIMI_HEALTHY` sentinel and exit status** — a silently-failing exec was declared healthy; the healthcheck now honours both the sentinel and the exit status (e1054)
- **All ministers can create incidents** — the `create_incident` tool was gated to a subset of ministers; every minister can now file an incident
- **Interactive Minister sessions read the main tree after `:switch`** — `RepoInfo` is now carried into `SessionConfig` and the registry is re-rooted in `ConfigureModel`, so a minister's `read_file` follows the Court into the new worktree (e1051)
- **`enact_ritual` silently succeeded for unknown ritual names** — the ritual name is now validated against the ritual registry in `StartRitual` and an error is returned (e841)

- go-jose/v4 bumped to v4.1.9 and OpenTelemetry to v1.47.0, clearing four Dependabot alerts (one high: DoS parsing malicious JWKs in the container-decryption path, pulled in via the podman bindings) (e1066)

## [0.16.1] - 2026-11-10

### Added

- **Per-ling attribution and transcripts** — `StreamChunkMsg` now carries the originating ling and minister, and per-ling transcripts are persisted, so a ling's streamed output can be attributed and replayed rather than merged into one undifferentiated channel (e994)
- **gcloud in the sandbox** — this repo's sandbox image now installs the Google Cloud CLI and `.agents/asimi.conf` bind-mounts the host's gcloud Application Default Credentials (read-write, so token refresh works, at the cost that a sandbox `gcloud` write mutates the host's real credentials); a missing `additional_mounts` source is now warned about and skipped instead of being silently auto-created on the host (e1023)
- **`--log-level` flag** — a new `--log-level` kong flag (`debug|info|warn|error`) sets the log level explicitly; `--debug` remains a shortcut for `--log-level=debug`, `--log-level=debug` mirrors `--debug`’s cwd log-dir and plain file-open behavior, and an unrecognized level exits 1 with a stderr message instead of silently defaulting to info (e1027)
- **`--handsoff` seals pending-ascension edicts** — in headless `--handsoff` mode, once the initial ritual run completes, every pending-ascension edict (judge and chancellor seals present) is sealed so `merge-worktree` lands it, the run waits (bounded per edict) for each landing, then exits 0; a landing failure or timeout exits non-zero (e1026)

### Changed

- **String fork work-units are xargs-splittable** — fork steps emitting a JSON-array work-unit can now have those units split across processes, so a large string-fork batch no longer has to run as a single unit (e1000)
- **Single-record Court reads render as markdown** — `get_incident` and `get_manifest_by_commit` now emit the TUI `markdown` result envelope (the e975/e988 path) instead of a bare indented JSON blob, keeping the untouched record under `raw` so the model keeps full structured fidelity (e1031)
- **`approve_doc` is now an unexported review helper** — the tool had no owner (its only caller constructed its own instance), so it is demoted to `reviewInEditor` inside `court/tools`, called directly by `suggest_edict`; the registry entry, the `SetNotify` re-registration block, and the `ministerHasTool` gate are gone, and `EditorResult` now carries an explicit `EditorOutcome` (`unchanged`/`modified`/`discarded`/`failed`) instead of the overloaded `Saved` bool, across the daemon RPC bridge too (e1034)

### Fixed

- **A Ruler gate is only satisfied when the Ruler acted on that request** — two defects violated one invariant, and both are fixed. An editor review that never reached the Ruler returned `status='rejected'` (twice in a row after a sandbox restart, a rejection the Ruler never made) because `Saved` was inferred from the temp file's mtime; and a second pending zhengming request erased the first, so two consecutive suggestions produced only one approval dialog. Editor reviews now compare content against the captured `OrigBytes` and report an explicit `EditorOutcome` (`unchanged` → reviewed/approved, `modified` → diff, `discarded` → rejected only on positive evidence, `failed` → error), and the prompt holds every open gate — a newcomer is queued behind the unanswered ones instead of clobbering them, the Ruler can see how many are waiting and switch between them, a typed reply is delivered to the gate being answered rather than the oldest one, and `:gates` lists every open request including those the session never surfaced (e1034)
- **Flatline reaper killed live, CPU-starved rituals** — a thin heartbeat margin plus a TOCTOU liveness check let the reaper abort a ritual whose host was merely CPU-starved; the margin is widened and liveness is re-checked before reaping (e1025)
- **Duplicate minister tabs** — opening a second tab for a minister no longer shares one prompt box; tabs are labelled "Secretary 2" and hold independent input (e1018)
- **`context.Canceled` mislabelled as “cancelled by ruler”** — a cancellation with no attributable cause (an OOM or timeout death) was reported as a human ruler interrupt; cancellations now carry an explicit cause, the ruler-interrupt path attaches `errRulerInterrupt`, and the guard’s own abort paths attach theirs, so a bare `context.Canceled` no longer stands in for “the ruler did this” (e1024)
- **Daemon restart read as a phantom abort** — when the daemon restarted mid-stream, the retried message surfaced the stale recovery abort as its own result; a restart is now distinguished from a socket drop before auto-retry, and recovery events are attributed to the execution that raised them (e1028)
- **Vertex AI project resolution** — the GCP project for Vertex AI is now resolved from `GOOGLE_CLOUD_PROJECT` when set, otherwise from the gcloud CLI’s active configuration, so `gcloud config set project` is enough and an exported variable is no longer required (e1030)
- **Stale abort-recovery prompts blocked ascent** — a pending abort-recovery zhengming prompt whose abort was later superseded (a later execution of the same edict+ritual completed, or the edict was sealed/cancelled) is now retired automatically — at boot, on a ritual's terminal completion, and on a granted Ruler seal — so a stale prompt can no longer outvote a completed seal chain. Retirement is a typed disposition (`zhengming_requests.status = 'dismissed'` with a `disposition_reason` naming the superseding cause, never `answered`), is idempotent (the conditional update touches one row at most and emits one `zhengming_dismissed` event), and is available to ministers through the new `dismiss_zhengming` tool instead of direct SQL. Genuinely actionable prompts are left pending (e1010)

### Security

- **Vulnerability gate repaired and re-baselined** — the `release-version` ritual invoked the Justfile recipe `vuln`, which was renamed to `get-threats` with no alias, so the release looped between `prepare-changelog` and `verify-release-readiness` and could never tag; the invocation and its seven stale doc references are corrected. `klauspost/compress` and `andybalholm/brotli` are bumped past GO-2026-6865 and GO-2026-6888, GO-2026-6911 (mcp-go, no upstream fix) is accepted in the allowlist and `docs/security.md` on the honest basis that Asimi never constructs bifrost’s MCP manager, and the stale GO-2026-5932 acceptance is retired (e1032)

### Developer tooling

- **Test lanes forked across dev and CI** — `just test` now runs the plain cached suite locally while CI adds the `-race` gate and uploads `heaven/` as the test artifact, so the slow race lane is no longer paid on every dev run (e1014)
- **GO\* host limits moved out of the Justfile into `.envrc`** — `GOFLAGS`/`GOMAXPROCS`/`GOMEMLIMIT` host limits are now exported by the direnv environment instead of being baked into the Justfile (e1)
- **Dependabot security-update noise silenced** — the chronic Dependabot security-update red on main (github.com/docker/distribution has no patched version) is suppressed so it stops reading as a CI failure (e1016)
- **`transmute-tests` ritual delivered to PoisonBench** — the ritual and its fork fix are delivered by letter as `0003-transmute-tests-ritual-and-fork-fix.md` (e1000)
- **`TestCoreToolScheduler_ClearQueue` premise fixed** — the test asserted a cleared queue but scheduled exactly `maxConcurrency` calls, so nothing was ever queued to clear; the premise is now deterministic (e1033)

## [0.15.0] - 2026-11-1

### Added

- **Per-edict git worktrees** — each edict now gets its own worktree at `.agents/worktrees/e{ID}` on branch `asimi/e{ID}`, created on first use and reused by every ritual of that edict, so concurrent edicts no longer mutate each other's working tree. The file tools (`read_file`, `write_file`, …) and `run_shell_command` run inside the edict's worktree instead of the project root, and the worktree is removed when the edict seals (e531, e943, e987)
- **`:switch <target>`** — move the whole Court between branches and edict worktrees in place, without exiting Asimi and starting a new instance: `:switch e123` enters (creating it when missing) edict 123's worktree on `asimi/e123`, `:switch main` returns to the main working tree, and `:switch <branch>` resolves a named branch to its linked worktree via `git worktree list`. The switch re-targets every minister, the RitualRunner, and the shell runner through the existing `SetContext` path, then resets all tabs to the default minister tabs; it refuses while any tab is streaming (e952)
- **`ignore_copy_globs`** — a new `[sandbox]` config option bounding which gitignored files travel from the main tree into a new edict worktree; the worktree is a fresh checkout, so this allowlist (common local-config names by default) carries the local-only files a worktree needs without copying build artifacts (e946)
- **Width-aware `tian_ledger` table** — the human-facing Heaven ledger now renders as a markdown table (`edict_id`, `event`, `time`, `detail`) whose columns are sized to the chat component, via a generic JSON→markdown-table opt-in any daemon-side tool may emit; the raw event summaries still ride along so the model keeps full fidelity (e939)
- **Edict details as a markdown block** — the swift-strike `given: "the edict details"` step now prints the edict's full, untruncated Intent as a rendered markdown block instead of the bare step name, so the Ruler can see what a ritual is about (e975)
- **`~` in mount sources** — a `[[sandbox.additional_mounts]]` `source` may now begin with `~/` (or be exactly `~`) and is expanded to the user's home directory at config load, so consumers only ever see absolute host paths; a leading tilde that cannot be resolved is a hard config error. `destination` is a container path and is deliberately left untouched (e992)
- **`gh` runs in the sandbox** — the sandbox image now installs the GitHub CLI (fixing the install to run as root and adding `wget`), and `gh` is no longer carved out to the host by default, so GitHub commands execute inside the sandbox; this repo's `.agents/asimi.conf` mounts `~/.config/gh` so auth travels with the worktree (303fb78ad, 0911315a2)
- **Warm-start sandboxes via cache volumes** — a new `[[sandbox.cache_volumes]]` config persists absolute in-container cache paths in named volumes keyed by the project slug (the runner expands a `<slug>` placeholder at container-create time, so all edicts of one project share a cache while different projects stay separate); it defaults to Go's module cache at `/go/pkg/mod`, so a recreated sandbox starts warm instead of re-downloading the world. `GOCACHE` is deliberately absent — it is already pinned to the project-root `.gocache` shared across worktrees (e977)
- **`disk_min_free_mib`** — a new `[sandbox]` free-space floor (default 4096 MiB; `0` disables): below it, reclaimable build artifacts (dangling images, builder cache) are pruned before a sandbox container is created, so a full podman store cannot wedge `podman build` (e985)

### Changed

- **Sandbox resource ceilings** — the sandbox image now sets `GOFLAGS=-p=1`, `GOMAXPROCS=2`, and `GOMEMLIMIT=1500MiB` to bound Go build parallelism and runtime memory, so concurrent edict rituals can no longer OOM-kill the compiler in the ~2 GiB podman VM (e948)
- **Single shared Go build cache** — every runner (host, podman, and each edict worktree) now points `GOCACHE` at one `<projectRoot>/.gocache`, so `go build`/`go test` reuse the same content-addressed cache instead of rebuilding the module graph per worktree; any inherited `GOCACHE` is dropped first (e946)
- **One project-slug resolver; fail-loud scoping** — project slug resolution is now shared, and Court read tools (`list_edicts`, `get_edict_status`, `list_ling`, …) that match zero rows in the queried scope now report where rows actually exist (naming the nearby `(username, project)` buckets) instead of letting an empty scope be mistaken for "no rows at all" (e968; its pinned-config and tracked-remote precedence is superseded by e1005 below)
- **Court project scope is `<verified user>/<origin repo>` and branch-invariant** — the slug's first segment is the OS user (the only identity the Court can verify, e1006) and the second is the origin remote's repo basename with the owner dropped, so `afittestide/asimi-cli` becomes `daonb/asimi-cli`. Origin is the only remote consulted, so a bare `git checkout` no longer re-scopes the Court and hides edicts (reversing e968's tracked-remote tiebreaker). A committed `[court] project` and the client handshake slug now have **no effect** on scope — it is always derived from the checkout — and an origin-less checkout whose remotes name different repos is a hard error naming the candidates. Existing rows are migrated in place to the new shape, with the rogue `forge`/NULL-username rows corrected to the verified user; the two empty-project rows are deliberately left untouched by Chancellor waiver (e1005)
- **Edict list previews** — the `:edict` selector now strips leading whitespace and `#` from each edict's intent preview, so a `# Goal: …` markdown heading no longer shows its hash (666df1530)
- **Tab-close messaging** — closing a tab now toasts "Tab closed; `:qa` to close all" instead of the ambiguous bare "Tab closed" (59753408f)
- **Toolchain security floors** — bumped to Go 1.26.10 and podman v6.1.3 (with a vendor refresh) to remediate the 2026-10-22 govulncheck findings (e986)
- **Empty `run_on_host` defaults** — the default `run_on_host` and `safe_run_on_host` pattern lists are now empty, so no command is silently diverted to the host by default; projects whose toolchains cannot run in the sandbox opt in explicitly via `[run_shell_command]` (0911315a2)
- **Court list tools render as markdown tables** — `list_edicts`, `list_ling`, `list_pending_manifests`, `list_quenched_manifests`, and `query_precedents` now return a width-aware markdown table instead of raw JSON, through the same generic envelope `tian_ledger` uses; the untruncated rows still ride along so the model keeps full structured fidelity, and each tool's one-line summary counts rows without re-parsing (e988)
- **`CI` is the only podman test lane** — the podman integration lane is selected solely by the `CI` env var (no second flag), and it now runs against the public `golang:1.26.10-bookworm` image with podman installed on the runner instead of requiring a locally built sandbox image; `just test` again runs the blocking `test-race` gate (e1004, e995)
- **`asimisql` schema hint is project-agnostic** — the tool's schema reference no longer points at this repo's source files (`storage/court_schema.go`, `storage/schema.go`), which do not exist in other projects; it now teaches introspection against the live DB (`sqlite_master`, `PRAGMA table_info`) and uses `<user>` / `<owner/repo>` placeholders in its example (e937)

### Fixed

- **Sealing a worktree edict** — sealing now rebases the edict branch onto the resolved default branch, commits any work still staged in the worktree, squash-merges it into the default branch as one commit, and removes the worktree and branch. Failed merges are surfaced (not silently swallowed), a fully-subsumed squash is treated as a no-op rather than a failure, and the rebase/merge runs through a host runner that retries once on an ephemeral corrupt loose object (e945, e955, e974, e984)
- **`run_shell_command` ignored the edict worktree** — shell steps that omitted an explicit `cd` executed in the project root and mutated the main tree; they now run inside the edict's worktree (e987)
- **File tools ignored the edict worktree** — `read_file`/`write_file` and friends now resolve paths against the edict's worktree root, closing the e531 isolation leak into the main tree (e943)
- **Ritual abort on tab close** — closing a tab (`:q`) after a CTRL-C now aborts the running ritual instead of leaving it stuck and queueing every later ritual until restart (e921)
- **Cancelling a ritual** — cancelling now context-cancels in-flight work and resolves the worktree branch even when the project root is nested inside another worktree (e928)
- **Stale seal tombstones** — the seal UI/decision path now counts only live seals (`stale_at IS NULL`), so an edict whose intent was clarified can be re-sealed instead of being blocked by invalidated tombstones (e967)
- **Runner restart aborting other sessions** — `PodmanRunner.Restart` now scopes its `ClearSchedulerMsg` abort to the restarted runner's own sessions instead of context-cancelling tool calls belonging to every other session (e957)
- **`approve_doc` with a nil Notify** — the tool is no longer registered with a zero-value struct and a permanently-nil callback; it uses a lazy `NotifyFn` getter, fixing "approve_doc requires TUI notify to open editor" (e970). *(Superseded: `approve_doc` is no longer a registered tool at all — see the 0.16.1 entry for its demotion.)*
- **OOM from duplicated git/Go caches** — added a `.dockerignore` and bounded the builder context (pruning before build) so edict worktrees, `vendor/`, `.git/`, and build logs are no longer shipped into the podman VM, fixing "no space left on device" (b1bde5b4c)
- **`:init` project-slug regression** — `:init` again trusts `repoInfo.Slug` (already resolved through the tracked-remote → origin → basename precedence) and only falls back to the shared resolver when it is empty, restoring the gitless `:init` flow that the e968 resolver change had broken (e996)
- **False flatline reaped healthy rituals** — a long-running step (a full `go test`, say) crossed no step boundary, so its execution row aged past the flatline window and was aborted as hung; a running step now heartbeats its row every 30s, the stale sweep only considers edicts whose ritual lock is free (a held lock proves a live goroutine, so live work is never reaped), and the queue path no longer sweeps at all. Re-enacting a ritual already running for the same edict is now rejected with the running execution id instead of restarting it (e1003)
- **Model-access denials misreported as key failures** — when every configured key returned a permanent per-key error, bifrost collapsed them into its synthetic `upstream_credentials_exhausted` 502 and the message blamed the keys; the error now appends a hint that the configured model may be the rejected party, since gateways also return 403 for model-access denials (e1008)
- **Orphaned sandbox containers wedged the podman VM** — containers left behind by dead processes accumulated until the store filled and `podman build` failed; sandbox containers now carry project/owner/edict labels, the Court reaps unowned orphans at startup (off the startup path, and only when the owner PID is provably gone), and the disk-pressure guard prunes reclaimable artifacts (e985)
- **Integration image was never pulled** — the preflight ran only `podman image exists` and rejected an absent image before any pull was attempted, so a cold CI machine failed five integration tests; an absent pullable remote reference is now pulled once and re-checked, while a `localhost/...` build local to the machine still reports `SandboxMissingError` (e1011)
- **Loose-object retry was git-version-specific** — the torn-read predicate required both `loose object` and `is corrupt`, which git 2.55 does not emit when the fault strikes mid-replay, so the seal aborted instead of retrying; the predicate now recognizes the `unable to unpack … header` / `inflate: data stream error` shape too, staying false for ordinary merge conflicts and absent branches and keeping the retry to exactly one attempt (e1011)
- **Tool-call results could beat their own notification** — a tool call's result channel was signalled *before* its terminal `success`/`error` message was dispatched, so a consumer that received the result could still be missing the complete terminal message sequence; the terminal notification now goes out first, and `ClearQueue` likewise delivers every aborted call's abort notification before its result channel yields (e982)

### Security

- **Court scope identity is no longer configurable** — a committed `[court] username` in a repository's `.agents/asimi.conf` could re-scope a session onto another user's ledger; the username is now resolved solely from the OS user (the per-uid socket's verified peer), the daemon refuses any connection whose socket-verified peer disagrees with the OS user, and the `[court] username` option — including its `[shogunate] username` backward-compat path — is removed (e1006)

### Developer tooling

- **New `just` recipes** — `just fetch-runs` downloads every CI run that failed since the last success (per-run `run.json` metadata plus full per-job logs) into the gitignored `heaven/runs/`, skipping runs already fetched; `just prune-branches` removes edict worktrees and `asimi/*` branches whose work has landed, leaving unlanded work and dirty worktrees alone. Both are additive and never overwrite (f2ca4c6c0, c8d62421c)
- **`heaven/` evidence archiving** — `just vuln` now writes each govulncheck report to `heaven/security/` and `just test` writes its output to `heaven/tests/` (write-only, timestamped, gitignored), so a release's evidence outlives the terminal (505db5e61)
- **`gh-issue-sync` skill** — a new minister skill that syncs GitHub issues to local Markdown under `intent/issues/`, for triaging, editing, and creating issues without leaving the editor (dd2b48a56)
- **三界 cosmology doc** — added `docs/the_three_realms.md` and sharpened the Judge/Chancellor role definitions in the minister config (e971)
- **`write-rituals` skill** — a new minister skill covering how to author Asimi rituals: step shape, `given:`/`then:` expressions, gates, and failure routing (e995)

## [0.14.5] - 2026-10-11

### Added

- **Private-network provider egress opt-in** — a new `llm.allow_private_network` config option lets the provider SDK reach RFC1918 (`10.x`/`172.16.x`/`192.168.x`) and ULA endpoints for self-hosted/on-prem models. Off by default because enabling it relaxes the SDK's SSRF egress guard for every provider; link-local/metadata addresses (`169.254.0.0/16`, `fe80::`) remain blocked regardless (e912)

### Fixed

- **Daemon disconnect recovery** — the TUI reconnects automatically when the daemon connection drops: the court client is wrapped in a reconnecting client that respawns a dead daemon and re-runs the SetContext handshake on every new connection, drop detection re-arms after each drop, and if reconnect does not complete within the poll window the user is told "Daemon unreachable — still trying to reconnect…" instead of being stranded on "Reconnecting…" (e911)
- **Judge evidence files no longer clutter the project root** — the Judge no longer writes `judge_evidence_*.json` files into the working tree; its treason clause now requires a verdict to include its evidence rather than render it to a JSON file

## [0.14.1] - 2026-10-06

### Added

- **Live model picker** — `:models` (alias `:model`) now enumerates models live from every configured provider's `/v1/models` and caches the catalog for the session (reopening is instant and makes no network calls); `:models refresh` forces a refetch. Rows carry per-model metadata (context window, price), list the current provider's models first followed by the others alphabetically, show provider icons, and render a dim `unavailable: <provider>` line when a provider cannot be reached (e903, e906, e910)
- **Direct model selection** — `:model <provider>/<name>`, `:model <provider> <name>`, and `:model <name>` (current provider) select a model without opening the picker; the picker also ends with a "Type a model name…" row for `provider/model` input (e903, e906, e910)

### Changed

- **Context window reporting** — the context window is now provider-reported when available, falling back to a local registry estimate rendered with a leading `~` (e.g. `~128.0k`) so an estimate is never shown as exact (e908)
- **Model rows drop the modality token** — model picker rows no longer show a `text->text`-style modality token (e910)

### Fixed

- **Automatic context overflow recovery** — a request rejected for exceeding the model's context window no longer halts the session: Asimi learns the true window from the provider's error, compacts the conversation to fit, and re-sends once; if it still cannot fit, the session stays alive with an actionable hint (`context window N exceeded — use :compact or :new`) (e908)
- **Malformed tool-call arguments** — a tool call whose `function.arguments` is not valid JSON is normalized to `{}` in place and reported back to the model as an error, instead of poisoning history and wedging the session on every later request (e854)
- **Unknown rituals** — `enact_ritual` now rejects an unknown ritual name with a clear error listing the available rituals, instead of emitting an event that can never run (e841)
- **Precedent verification on reforged manifests** — `check_precedent_approved` now evaluates only current manifests, so a rejected precedent left on a superseded manifest no longer blocks an edict from ascending (sibling of the verdict-gate bug)
- **Fork race condition** — removed a data race in fork/join ritual execution (e900)

## [0.13.7] - 2026-10-01

### Chaged

- vendored package where updated based on security requirments

## [0.13.6] - 2026-10-01

### Added

- **Gitless ground as a first-class mode** — `RepoInfo` now carries `HasVCS` as the single authoritative VCS-detection flag, so Asimi runs cleanly in a plain directory with no git repository: the project slug falls back to the directory basename, branch slugs stay empty, earth expressions and heaven snapshots report the condition explicitly, borderland manifests are built from a file inventory, and the honest "no VCS detected" log line replaces the previous false "git repository detected" (e888)

### Changed

- **Host runner timeout discipline** — commands run outside the sandbox (`--isolated-host` / host runner) now run under a command deadline (default 10m) and bounded approval waits (default 2m), matching the Podman runner. Both are configurable via `[run_shell_command].timeout_minutes` and the sandbox `approval_timeout`, and are plumbed through `SessionConfig` into every ephemeral `HostRunner` construction path (e886, e889)
- **Manifest permissions merge** — `create_manifest` is dual-registered under intent `Write` so the forge can record its own manifests; `registry.Register` now merges permissions instead of panicking on re-registration (e888)
- **`asimisql` uses the embedded driver** — court queries now go through the embedded driver (`ToolContext` DB) instead of shelling out to a `sqlite3` CLI binary (e888)

### Fixed

- **`ask_ruler` inside a ritual** — answers submitted on a ritual tab are now delivered as the zhengming answer instead of being treated as a ritual interjection (which paused or aborted the step); the TUI tracks pending zhengming per routing channel and the Court refuses to mint interactive sessions for ritual channels (e894)
- **Headless log noise** — headless mode (`-p`) now consumes tool-scheduling and stream-lifecycle events at debug level, so a headless run no longer floods its log with unhandled-event warnings (598d32e64)
- **`bash` step commands that are not found** — a given step failing with exit 127 (`command not found`) now produces a note for the minister instead of failing the ritual step, leaving the verdict gate as the single retry mechanism and ending the harbor timeout spiral (e888)

## [0.13.5] - 2026-09-29

### Added

- **Ling execution engine (built, default off)** — lings (task orders) can now execute over a shared DAG engine that honors declared dependencies; lings carry an owning minister and batches of `insert_ling` calls with satisfied dependencies can be ignited automatically. Ignition creates/reuses the edict's worktree and runs each ling inside it, so concurrent lings never share a working tree; on success a ling commits its own paths on the edict branch under a per-edict commit mutex (e923). **Ignition stays disabled by default** (`ling_ignition_enabled = false`) — flipping the default is a separate ruling (e923). The concurrent-ling bound is `court.ling_parallelism` (default 5)
- **Kimi K3** — added Moonshot's Kimi K3 to the model roster/config defaults

### Changed

- **Provider error reporting** — provider errors now carry provider name and HTTP status context, improving operator diagnosis (e879)

### Fixed

- **Release tarball wrapping** — release tarballs no longer double-wrap the `asimi` binary under an `./asimi` directory, fixing the checksum/installer layout (e864)
- **`OPENAI_BASE_URL` compatibility** — `openai`-compatible providers honor custom base URLs again (e863)
- **ask_ruler routing** — ruler questions are routed to the correct tab (e866)
- **`--isolated-host` log output** — headless-mode log output restored under `--isolated-host` (e881)
- **Precedent tools** — `record_precedent` / `query_precedents` fixes (e874, e875, e876)
- **Duplicate seal crash** — crash on duplicate seal grant; seal granting is now idempotent (e882)

## [0.13.4] - 2026-09-17

### Fixed

- Heaven's ledger
- support for clit prompts starting with `-` as in `-p "- <prompt>`
- ask_ruler chat option send the users prompt as the reply

## [0.13.3] - 2026-09-14

### Added

- **Minister communication over the Tian ledger** — ministers can now communicate through the Tian ledger

### Fixed

- **Harbor integration** — honor `ASIMI_HOME` for the court DB path and degrade gracefully when `$HOME` is unwritable, fixing the read-only-`$HOME` startup abort under `--isolated-host`; `initLogger` no longer panics when its log directory cannot be created (e836)
- **Init-project ritual TODO comments** — the ritual now uses TODO comments correctly
- **`suggest_edict` description** — improved the tool description for smoother activation

## [0.13.2] - 2026-09-08

### Fixed

- Aborted and failed ritual no longer blocks the rituals queue

### Changed

- Default context size set to 256K for unknown models

## [0.13.1] - 2026-09-07

### Added

- **`--reasoning-effort` flag** — new `--reasoning-effort` CLI flag (plus `ASIMI_REASONING_EFFORT` env, subcommand, and `[llm]` config plumbing) for setting the reasoning effort / model thinking level on supported providers, useful for harness-driven and headless runs (e798)

### Changed

- **Repo rename completed** — docs, `scripts/install.sh`, `.goreleaser.yml`, and version strings updated to finish the repository name change
- **TUI update speed (e780)** — chat content re-renders are now debounced while streaming via a new `[ui] tick_interval` config (default `100ms`), letting the TUI batch streaming updates for smoother, faster rendering
- **Edict selector seals use emojis** — the judge and chancellor seal glyphs in the `:edict` list are now rendered as emojis (👩‍⚖️ / ☯️) instead of kanji (刑 / 門)
- **Git diff TTL caching** — repo status/diff statistics (`internal/repo`) are now cached and refreshed with a TTL instead of being recomputed on every call, and tool-call messages are batched as dirty content updates instead of forcing full re-renders; both reduce unnecessary TUI work

### Fixed

- **ATIF trajectory completeness ** — fixes to the `--atif` recorder so recorded trajectories are well-formed
- **Slowdown** - getting context size from the provider in a loop led to sluginsh off the ui

## [0.13.0] - 2026-09-01

### Added

- **`--model` & `--provider` CLI flags** — new `--model` and `--provider` flags plus
  `ASIMI_MODEL` / `ASIMI_PROVIDER` environment-variable overrides, so the model can be
  selected from the command line or environment for harness-driven runs (terminal-bench).
  Precedence: CLI flag > env var > config `[llm]` section > defaults (e785)
- **Vertex AI provider** — new `vertex` provider that talks to Google Vertex AI via gcloud
  application-default credentials (ADC), with all gcloud-specific values read from
  environment variables (`GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_REGION`, optional
  `GOOGLE_APPLICATION_CREDENTIALS`); no `VERTEX_API_KEY` needed (e786)

## [0.12.0] - 2026-08-28

### Added

- **ATIF recording** — new `--atif` flag and an ATIF session recorder for capturing sessions (e746)

### Changed

- **`request_zhengming` renamed to `ask_ruler`** — the clarification tool is now called `ask_ruler` (e770)
- **Progressive session resume** — the chat rebuild is now fed through a batched render tick for smoother progressive resume (e771)
- **Per-model context sizes** — context sizes are now computed per model instead of assumed (e767)
- **Host runner note** — Asimi now notes when a session executes without a sandbox (host runner)
- **Rituals error handling** — improved error handling across rituals (e758)

### Fixed

- **Podman socket on macOS** — find the podman socket on macOS applehv machines (#165)
- **Sandbox image slugs with capitals** — lowercase the sandbox image slug so organizations with capitals in their names work (e775)
- **System prompt wording** — corrected spelling and improved the description in the system prompt (#163)
- **macOS peercred tests** — shorten the Unix socket path in peercred tests for macOS (#164)

## [0.11.0] - 2026-08-09

### Added

- **Skills discovery** — added support for the Agent Skills open standard (https://agentskills.io), a lightweight file-based format for giving AI agents specialized knowledge and workflows. Skills live in `.agents/skills/<skill-name>/SKILL.md` with optional supporting files and optional per-minister targeting (e662)

### Fixed

- **SelfUpdate checksum verification** — `SelfUpdate` now computes the SHA256 checksum against the tarball bytes (before extraction), not the extracted binary. This fixes a guaranteed mismatch because `checksums.txt` contains hashes of the `.tar.gz` archives, not the extracted binary (e749)

## [0.10.1] - 2026-08-05

### Added

- **Transient scratchpad** — court history (precedents, manifests, verdicts, seals, lings) is now loaded before each ritual step and injected into the next user message, then cleared. This makes court history visible to the minister on every turn, including during tool calls, without baking it into the immutable system prompt (e723)
- **Vi-like quit commands** — `:quit` now closes the current tab (or quits the application if it's the last tab). `:qa` and `:quitall` always quit the application, matching Vim conventions (e744)
- **Messages as toasts** — transient informational messages are now displayed as toast notifications instead of inline messages
- **Stale container cleanup** — podman container creation now handles 409 conflicts by removing stale containers and retrying, preventing stuck states after ungraceful shutdowns (e734)

### Fixed

- **Edict Chat action** — restored the "Chat" action on the edict dashboard, which creates an edict tab and restores the edict's birth session there for direct conversation within an edict context
- **Edict session resume** — fixed pending prompt display when restoring a session on a ritual tab, ensuring the Ruler's input is visible before the AI response arrives (e729)
- **Client identity validation** — daemon now validates the client identity against Unix socket peer credentials (SO_PEERCRED), preventing impersonation by other processes with socket access (e739)
- **Consulted minister output routing** — `consult_minister` now routes streaming output to the correct tab by using a channelID from context, rather than defaulting to the caller's minister ID (e719)
- **English follow-up text** — fixed English language follow-up text in prompts (#161)
- **Continue on non-paused ritual** — `:continue` now enacts a fresh swift-strike ritual when no ritual is paused, instead of showing "Ritual is not paused" (e740)
- **Isolated host per-connection** — `--isolated-host` is now per-connection rather than daemon-wide, fixing the issue where the TUI reusing an existing daemon would inherit the daemon's mode instead of its own intent (e742)
- **CTRL-C between ritual steps** — pressing CTRL-C between ritual steps now pauses the ritual for interjection instead of hard-aborting it (e732)
- **Sandbox creation race** — fixed a race condition where concurrent container creation attempts caused infinite error loops due to mismatched error string matching (e736)
- **Status bar tab switching** — the status bar's middle section (bucket utilization, stopwatch) now correctly updates when switching between tabs

## [0.10.0] - 2026-07-29

### Added

- **Classic ministers** — renamed ministers to align with the 三省六部 (Three Departments and Six Ministries) system: Sage → Chancellor (門下侍中), Strategist → War (兵部), Chancellor → Secretary (中書令). Seal chain is now Judge → Chancellor → Ruler (e629)
- **Zhengming as common tool** — `request_zhengming` is now a shared tool available to all ministers, not restricted to specific roles
- **CLI Zhengming support** — zhengming (clarification) requests can now be triggered from the CLI (4eb0ec760)
- **Stale seals on edict change** — seals are now invalidated when an edict's intent changes, ensuring re-review after modifications (e714)
- **Headless Prompt Mode** — `-p` flag for non-interactive execution with stdout output and exit codes, `--max-turns` for benchmark control (e684)
- **Isolated Host Mode** — `--isolated-host` flag bypasses podman sandbox and approval gates for already-isolated environments like terminal-bench and CI (e683)

### Changed

- **consult_minister scope** — `consult_minister` is now restricted to the Secretary only, concentrating cross-minister coordination through the secretary role (e706)
- **Removed update_edict tool** — the `update_edict` tool has been removed; edict updates are now handled through `suggest_edict` for refinement (e701)
- **Minister reordering** — reordered ministers to align with the 三省六部 hierarchy (772267426)
- **Messages converted to toasts** — transient messages are now displayed as toast notifications (ed38fefe3)

### Fixed

- **CI dependencies** — restored `libgpgme-dev` in CI dependencies (e1)
- **consult_minister self-call** — `consult_minister` can no longer call itself, preventing circular consultations (e688)
- **Earth-wide ritual edict** — earth-wide rituals now correctly use court edict 1 instead of edict 0 (e687)
- **DB seal migration** — fixed database seal migration for existing sessions
- **Zhengming routing** — zhengming prompts now route to the active tab; fixed hardcoded caller in `suggest_edict` (e704)
- **Zhengming↔Tab link** — fixed the link between zhengming prompts and tab routing (809463139)
- **tabnew default tab label** — fixed the default tab label when creating a new tab (242605fce)
- **SQLite3 error output** — surfaced SQLite3 error output in asimisql errors (e709)
- **TUI garbage characters** — fixed rendering artifacts (`bg:1e1e/...` codes) in the content renderer (e697)
- **Ritual input flattening** — `expandTemplate` now handles `map[string]string` inputs correctly (e685)

### Postponed

- **Handsoff Mode** — `--handsoff` flag auto-answers zhengming with the recommended option, enabling fully autonomous runs without human intervention (e682)
- **Realm-Aware File Permissions** — `RealmGuard` system for earth/intent file access control; proved more complex than expected, work stored on `realm-aware-permissions` branch for a future version (e695, e696, e698, e699, e702)


## [0.9.2] - 2026-07-21

### Added

- **Minister consultation** — all ministers can now consult another minister, enabling cross-minister collaboration (e653)
- **Chat action on edicts** — added a Chat action when interacting with an edict, allowing direct conversation within an edict context (e672)

### Changed

- **Documentation links** — added missing documentation links

### Fixed

- **Self-update asset name mismatch** — asset names in GitHub releases don't include the "v" prefix (e.g. `asimi_0.9.1_darwin_arm64.tar.gz`), but the code was looking for `asimi_v0.9.1_darwin_arm64.tar.gz`. The "v" is now stripped from the tag name before matching, fixing the "no matching asset found" error on `asimi update`
- **Prompting on edict tab** — fixed prompting behavior on the edict tab (e668)
- **Session ID storage for edicts** — fixed storing the session ID that mothered an edict (e674)
- **Multiple minister tabs** — `tabnew` now creates unique channel IDs so new tabs get independent streams (e680)
- **Template expansion with map inputs** — `expandTemplate` now handles `map[string]string` inputs correctly (e685)
- **consult_minister output routing** — minister responses now route to the correct tab
- **Chat on an edict** — fixed conversation flow when chatting within an edict context

## [0.9.1] - 2026-07-19

### Added
- **Parallel shell command execution** — sandbox shell now executes commands concurrently for faster builds (e657)
- **20+ LLM provider support** — expanded from 5 to 20+ supported providers (e658)
- **Clean-slate ritual** — review uncommitted changes, split them into logical commits, and link them to edicts
- **Glamour-based help rendering** — consolidated help topics into a single tutorial with rich formatting (e650)
- **YAML-based minister definitions** — ministers are now configured via YAML for easier customization (e625-7)
- **Parallel minister execution** — ministers can now perform tasks in parallel for faster rituals
- **Ritual tab routing** — ritual prompt routing with pause/resume interjection (e647)
- **Ritual queue reporting** — clear feedback when a ritual is queued
- **Sandbox OS detection** — `GetOS` on Runner interface for accurate sandbox OS reporting
- **suggest_edict intent replacement** — `suggest_edict` can now replace the edict intent (e634)
- **Unify ritual channel IDs** — ritual channels now use the `e<N>` convention consistently

### Changed
- **Ministers Order** - easier for the uninitiated, starting with Forge
- **Shogunate → Court rename** — renamed `shogunate/` package to `court/` (type `Shogunate` → `Court`, `NewShogunate` → `NewCourt`), config section `[shogunate]` → `[court]` (backward-compatible), event strings `shogunate_started` → `court_started`, `shogunate_ready` → `court_ready`, RPC types `ShogunateClient` → `CourtClient`, `internal/shogunateapi/` → `internal/courtapi/`
- **RPC protocol renamed** — "Shogunate RPC Protocol" → "Asimi's RPC Protocol"
- **Daemon extraction** — extracted daemon server code from root `daemon.go` into `internal/daemon/` package
- **DB schema migration v4→v5** — updates old event string values in `tian_events` and `tian_event_dlq`
- **Direct GitHub API for updates** — replaced `go-github-selfupdate` with direct GitHub API calls
- **Minister tool configuration** — replaced private tools with `extra_tools` in minister definitions
- **Removed the marshal role** (e624)
- **Simplified minister architecture** — streamlined minister definitions and removed dead code
- **Improved welcome screen** — updated with tutorial and quit commands
- **Improved ritual notifications** — better messaging and progress reporting (e664, e651)

### Fixed
- **Ritual extra params** — properly handling rituals extra parameters
- **run_on_host approval** — fixed approval request for `run_on_host` commands (e666)
- **Shell progress display** — fixed showing shell progress in rituals
- **Linux build** — fixed build on Linux (e663)
- **Detached HEAD project name** — fixed getting the right project name when on a detached HEAD
- **`:edicts` Edit flow** — fixed Edit action to exit answering mode and use `SetIntent` (e655)
- **Update notification** — fixed the update notification logic (e646)
- **Prompt height with word-wrapped options** — fixed prompt height calculation accounting for word-wrapped options
- **Ritual message routing** — fixed routing of ritual messages to per-edict channels with auto-created tabs (e640)
- **Zhengming minister blocking** — zhengming no longer stops all minister avatars (e642)
- **Container ID in status bar** — fixed container ID display
- **Post swift-strike staging** — fixed staging of changes after swift-strike (e637)
- **Bubbletea wordLeft infinite loop** — fixed infinite loop in word navigation (e635)
- **wire run_on_host** — fixed wiring of `run_on_host` (e631)
- **Podman sandbox errors** — clarified podman sandbox error messages (e131)

## [0.8.1] - 2026-07-09

### Changed

- podman is now v6 for safety & speed

## [0.8.0] - 2026-07-09

### Added

- **Context-aware onboarding** — onboarding flow now detects what's actually missing and provides targeted guidance (e617)

### Changed

- **`:edict` command** — replaced `:seal` with a unified `:edict` command for edict management: read dashboard, enact ritual, seal, resume session, cancel edict with action menu (e595)
- **Improved help text **

### Fixed

- **Edit action in edict menu** — fixed the "Edit" action in `:edict <id>` (e613)
- **Manifest-less ritual path** — edict-level verdicts and precedents are now visible to then-checks (e611)
- **Default menu options** — removed hardcoded "Edit" and "Chat" options, moved them into per-question Options slice (e609)
- **Superseded manifest checks** — `check_verdicts_passed` and related queries now respect superseded manifests, preventing false retries (e603)
- **PodmanRunner connection context** — fixed sandbox disconnection caused by context derived from streaming context (e601)
- **Lost sandbox handling** — improved recovery when sandboxes are lost (e589)
- **Empty forging handling** — fixed handling of empty forge results

### Known Bugs

- Codex OAuth login fails

## [0.7.0] - 2026-06-30

### Added

- **API keyring storage** — API keys are now stored securely in the OS keyring (e518)
- **Welcome screen** — dismissible on any key press, with restored home page
- **Ritual aborted message** — clear feedback when a ritual is aborted (e517)
- **Improved models command** — better model selection UX

### Changed

- **Swift-strike ritual routing** — replaced LLM-based ritual routing with a direct YESNO swift-strike prompt for edict enactment (e503)
- **Theme-based colors** — TUI now uses the theme system for consistent coloring
- **Aborted message styling** — improved messaging for aborted operations (e499)

### Fixed

- **Shell runner hangs** — resolved multiple shell runner deadlock issues (e528)
- **Config error reporting** — clearer error messages for configuration problems
- **Dismissed ritual handling** — dismissed rituals no longer cause issues
- **Double ABORTED message** — removed duplicate aborted notifications
- **In-ritual zhengming timeout** — removed premature timeout during zhengming flow (e502)
- **Tests opening browser** — tests no longer trigger browser launches
- **Welcome screen rendering** — fixed visual issues on the welcome screen

## [0.6.0] - 2026-06-17

### Added

- **Daemon mode** — `asimi daemon` subcommand serves the Shogunate over a Unix socket with msgpack-RPC, enabling persistent sessions, multi-project support, and TUI reconnection
- **TUI ↔ Daemon bridge** — bidirectional RPC with `ASIMI_DAEMON=1` auto-start and `ASIMI_DAEMON_SOCKET` for connecting a running TUI to an existing daemon
- **Shogunate (幕府)** — the six-minister governance system with strategist, forge, judge, censor, sage, and marshal roles, orchestrated by the chancellor
- **Rituals** — structured workflows (swift-strike, castle-siege, dawn-audience, review-borderlands, fix-lint) with step-level execution, recovery, and zhengming checkpoints
- **Edict system** — intent-driven work orders with seal chain ascension (judge → sage → ruler), zhengming (正名) clarification flow, and active/blocked/sealed/cancelled status
- **Fork/Join DAG execution** — parallel minister orchestration with dependency resolution
- **Tool Registry & Permission System Phase 1** — governable tool access for ministers
- **Bifrost migration** — replaced langchaingo with Bifrost for LLM provider routing, supporting OpenAI, Anthropic, Bedrock, and Minimax via a unified interface
- **Platform overlay volumes** — mount host directories into the sandbox with proper isolation
- **Sandbox isolation hardening** — ping liveness probe, host network support, and improved container lifecycle
- Tab and Shift+Tab keyboard shortcuts for navigating between TUI tabs (e498)
- **Per-tab streaming** — origin-based stream routing with per-tab CTRL-C context cancellation
- **Tab system** — `gt`/`gT` navigation across chancellor, forge, judge, and shogunate tabs
- **`:edict` command** — unified edict management (replaces `:seal`): read dashboard, enact ritual, seal, resume session, cancel edict with action menu
- **`:export` over the wire** — session export via `GetSessionExport` RPC
- **SetContext handshake** — multi-project daemon support with per-client project context
- **Ritual recovery** — resume interrupted rituals with zhengming confirmation
- **Welcome message** — onboarding greeting on startup
- **Ruler guide** — documentation for the ruler (user) role in the Shogunate
- **RPC protocol reference** — docs for the msgpack-RPC wire protocol
- **Li enforcement** — block destructive git flags (`--no-verify`, `--overwrite-ignore`, `git clean`) in sandbox
- **Asimi attribution headers** — send identification headers to LLM providers
- **Environment variable base URLs** — configure LLM provider endpoints via env vars

### Changed

- **Wire protocol migrated to msgpack-RPC** — standard msgpack-RPC for Neovim compatibility, replacing custom streaming
- **Persistent minister sessions** — ministers reuse conversation context across ritual steps with per-step effort control
- **Sage tools refactor** — consolidated censor into sage, reducing ministers from 6 to 5
- **Init workflow** — converted to ritual-native `project-init` with `:init clear` support
- **Message serialization** — extracted from storage layer to adapter pattern
- **Shogunate branding** — court-themed chat messages and tab styling
- **Config loader** — cleaned up and simplified
- **Stream chunk handling** — folded `StreamReasoningChunkMsg` into `StreamChunkMsg` for unified streaming
- **Podman bumped to 5.8.2**

### Fixed

- Daemon correctly receives working directory and environment variables from client
- RPC connection dropping and automatic reconnection
- Per-client runner isolation — each client uses its own sandbox runner
- Ritual step output rendering and completion handling
- Zhengming routing carries caller MinisterID correctly
- Provider status indicator reflects current state
- Resuming works on all tabs, not just the active one
- Bifrost log messages formatting
- Edict ID assignment on creation
- Bedrock connection initialization
- Court status limited to the current project
- Tool output truncation at proper boundaries
- Context sanitization and partial tool call cleanup
- Daemon liveness probing and eviction of wedged daemons
- Ritual step retry without reloading context
- Multi-project and multi-user session isolation
- Read file size limiting for safety
- Grep tool output correctness
- Tab name color and stream routing to correct tab
- `IsClean()` refreshes status cache before checking
- ANTHROPIC_API_KEY no longer leaks between tests
- Context canceled errors replaced with user-friendly 'aborted by user' message

## [0.5.0] - 2025-01-20

### Added

- Supporting `r` key in normal mode to replace character under cursor (#76)
- Adding tool execution and streaming support to Shogunate Session

### Changed

- Merging `[container]` and `[run_shell_command]` config sections into unified `[sandbox]` section
- Moving config loading functions to `internal/config` package for better code organization
- Replacing Chancellor's `Send()` method with `AskWithStreaming()` for proper tool execution

### Fixed

- Init workflow pre-checks now abort instead of retry when uncommitted changes are detected
- Skiping gitlinks and symlinks when checking for file changes
- Fixing :compact showing duplicate "Compacting..." messages (#121)
- Fixing arrow keys not working in normal mode with empty prompt (#120)
- Ignoring ghost CTRL-C, fix #115

## [0.4.2] - 2026-01-06

### Fixed

- Simplifying Justfile creation on init
- Using the latest langchaingo for OpenAI thoughts
- Retrying in workflow and error handling improvements
- Improving shell runner initialization
- Skipping inaccessible dirs instead of erroring
- Turning on live scroll at bottom
- Preventing file overwrite (#93)

### Changed

- Shortening sandbox id on the status line

## [0.4.1] - 2025-12-29

### Fixed

- .agents/asimi.conf is now properly created, even when there's an exiting CLAUDE.md

## [0.4.0] - 2025-12-28

### Added
- A one char gutter with top & bottom indicators for hidden lines
- One-liner installer script (`curl -fsSL https://asimi.dev/installer | bash`)
- Prompt now grows to `ui.prompt_expanded_height` (default:10) lines when user input is more than one line (including wrapped long text), and returns to 2-line height when in scroll mode or cleared (#31)

### Fixed
- Starting a new session with `:new` now picks up newly built sandbox images without requiring program restart
- Renewing OAuth token on 403 errors
- Clearing message queue on `:init` reinitialize (#107)
- Mouse scroll now properly enters SCROLL mode (#103)
- Background color removed from tool output for cleaner display
- Thinking output now styled consistently with tool output
- Tool denial output formatting improved

## [0.3.2] - 2025-12-15

### Fixed
- CTRL-C debounce time - default shortened to 100ms, added to conf

## [0.3.1] - 2025-12-14

### Added
- Alt+Enter (Option+Enter on Mac) now inserts a newline in the prompt instead of submitting (#101)
- `:logout` command to sign out from the current provider

### Fixed
- Login URL can now be copied
- Status line now fills the entire terminal width when sandbox is showing (#100)
- Resumed sessions now display tool calls exactly as they appeared during the original session (#102)

## [0.3.0] - 2025-01-27

### Changed
- Markdown renderer is on by default
- When no sandbox, use host as fallback
- Command approval now prints the command

### Fixed

- OAuth token refresh now works when server rejects token with 401 error before local expiry time
- Command line prompt now properly dismissed when switching modes

## [0.2.1] - 2025-01-15

### Fixed

- Closing instructions of :init
- Unified tool output
- Init verfication output format and strings

## [0.2.0] - 2025-12-04

### Added

- `:update` command to check for and install updates from GitHub releases
- Automatic update checking on startup (non-blocking, 5-second timeout)
- Self-update capability using go-github-selfupdate
- Support for `ANTHROPIC_OAUTH_TOKEN` environment variable to bypass keyring authentication
  - Accepts raw access token format
  - Accepts full JSON format with refresh token and expiry
  - Accepts base64-encoded JSON (useful when copying from macOS Keychain)
- Configuration option `run_shell_command.timeout_minutes` to set shell command timeout (default: 10 minutes)
- `:!` command prefix to run shell commands in the container (e.g., `:!uname -a`)
- `:resume` command to resume previous sessions
- `:init` command to analyze project and generate infrastructure files (AGENTS.md, Justfile, .agents/asimi.conf, Dockerfile)
  - Automatic verification with retry logic (up to 5 attempts)
  - `:init clear` to regenerate all files from scratch
- Per-branch prompt & command history
- `ui.markdown_enabled` configuration toggle to re-enable Glamour-based markdown rendering (defaults to off for faster resizing) (#53)
- Ctrl-B SCROLL mode for the chat viewport with vi-style paging and `:1` to jump to the first message without re-pinning
- Toast notification when container is launched (#77)

### Changed
- `:init` command now automatically retries with AI-generated fixes when verification fails

### Fixed
- OAuth token now automatically refreshes during chat sessions to prevent 401 errors when token expires mid-conversation
- Context validation error when interrupting tool execution (issue #37)
- Shell command timeouts now properly reported (exit code 124)
- Container connection failures now trigger automatic restart and retry
- Enter now submits prompts directly from vi normal mode when the prompt is non-empty (#32)
- ESC in NORMAL mode now switches to INSERT mode (#70)
- Prompt placeholder now shows helpful navigation hints in RESUME & MODEL modes (#69)
- Conversation history is now automatically compacted when context usage exceeds 90% (#54)
- Model thinking/reasoning messages are now displayed in the chat (e.g., Claude extended thinking) (#38)
- Status line now shows error emoji (❌) when model errors occur mid-conversation (#65)
- Current prompt text is now preserved when navigating history with up/down arrows (#71)

### Removed

- non-vi mode is no longer supported - vi FTW!
- `/` is just a slash. Use `:` to enter command mode



## [0.1.0] - 2025/11/1

A development snapshort made for a friend. Not production ready at all.
inking) (#38)
- Status line now shows error emoji (❌) when model errors occur mid-conversation (#65)
- Current prompt text is now preserved when navigating history with up/down arrows (#71)

### Removed

- non-vi mode is no longer supported - vi FTW!
- `/` is just a slash. Use `:` to enter command mode



[0.10.2]: https://github.com/daonb/asimi/compare/v0.10.1...v0.10.2
[0.10.1]: https://github.com/daonb/asimi/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/daonb/asimi/compare/v0.9.2...v0.10.0

## [0.1.0] - 2025/11/1

A development snapshort made for a friend. Not production ready at all.
