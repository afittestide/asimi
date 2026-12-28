# Sandbox seams

Inventory of every seam through which host assets reach an asimi sandbox
session. Written for edict 1036 (gh #180, "Start with a trust dialog").

A *seam* is any path by which authority over a host asset crosses into a
session. The invariant this inventory serves:

> Authority to touch host assets must be granted by the Ruler to a specific
> session, and must not outlive the client process that holds it.

A committed file may **request** a seam; it may never grant one.

## The seams

| # | Seam | Code | Exposes | Consent today |
|---|------|------|---------|---------------|
| 1 | Working-tree bind | `internal/runners/podman.go` (createContainer, project-root bind) | project root, **rw** | implicit, always |
| 2 | Additional mounts | `internal/runners/podman.go` (`SandboxConfig.AdditionalMounts`) | host paths (gh, gcloud), **ro by default** | repository config *requests*; Ruler grants at the trust dialog |
| 3 | Passthrough env | `internal/runners/podman.go` (`SandboxConfig.PassthroughEnv`) | named host env vars (ADC, project, region) | repository config *requests*; Ruler grants at the trust dialog |
| 4 | Platform overlays | `internal/runners/podman.go` (`SandboxConfig.PlatformOverlays`) | named volumes over project paths (dirs **and** files) | repository config only |
| 5 | Cache volumes | `internal/runners/podman.go` (`namedCacheVolumes`) | slug-keyed named volumes | repository config only |
| 6 | **Host network** | `internal/runners/podman.go` — `s.NetNS = {NSMode: Host}` | **entire host network namespace**; localhost services reachable | implicit, unconditional — **NOT GATED** |
| 7 | Host runner / `run_on_host` | `court/tool_dispatch.go`, `court/tools/shell.go` | commands run **on the host**, unsandboxed | **GATED**: a `run_on_host`/`safe_run_on_host` pattern is only a *request*; execution requires the mandate's explicit `SeamHostExec` grant, checked in `Court.CheckHostCommand`. No grant (the no-dialog case) → typed refusal |
| 8 | `--isolated-host` | `court/court.go`, `headless.go` | bypasses the sandbox entirely | CLI flag — **NOT GATED, deliberately**: an operator's explicit command-line choice, outside the mandate's reach. No seam row corresponds to it and the dialog never implies it is covered |
| 9 | MCP servers (`[[mcp.servers]]`) | `court/mcp/bridge.go`, `court/mcp/relay.go`, `internal/runners/sandbox_stream.go` | `stdio` children spawned **inside the sandbox**, executed through the project runner (an asimi relay execs the binary in the container) | **NOT A SEAM (edict 1166)**: the child runs inside the sandbox, so it exercises only the authority the sandbox already governs — the mounts and passthrough env the Ruler granted, and the host-execution grant they did not. No dialog row, no `Selections` key, no stripping: `BuildMandate` and `RestrictiveMandate` (headless / no-dialog) keep every configured server. The dial still requires a **bound mandate** (bind-then-boot) so the container is never created under the raw requested config, and the container records the granted authority (`asimi.authority`) so a changed grant recreates it |

## What edict 1036 scoped

- **Seams 2 and 3**: now presented as *requests* in the launch-time trust
dialog and stripped into the session **mandate** by the Ruler's answers.
Additional mounts default to **read-only** (`read_only = false` in the config
only *requests* a writable bind; the Ruler must still open it in the dialog).
- **Seam 1** (working-tree bind): structural — the session cannot execute at all
  without the project root. Not grantable; recorded here.
- **Seams 4 and 5**: platform overlay/cache volumes derived from the repository
  config. Narrowed to the mandate's granted config (they are read from the
  mandate), but not individually choosable in the dialog yet.

## Recorded gaps (follow-up lings)

- **Seam 6 — host network namespace** (`NetNS: Host`): unconditional, no consent
  at all, and it makes every localhost service on the host reachable from inside
  the sandbox. **Deferred by the Ruler's ruling:** defaulting the host network
  OFF may break sandboxes that reach host services, so this seam needs its own
  ruling rather than a default flip. It stays `NOT GATED` pending that ruling;
  the follow-up ling is deliberately left open. Do not narrow it as a side
  effect of another change.
- **Seam 7 — host runner / `run_on_host`**: **gated.** The inventory's reading
  was confirmed against the code: the only thing separating `run_on_host` from
  `safe_run_on_host` was that one asked and the other did not — both reached the
  host, and a repository file decided which. Since host execution is strictly
  more authority than the sandbox, both now need an affirmative Ruler grant.
  The mechanism:
  - **vocabulary** — `config.SeamHostExec` / `config.SeamHostRunner` is the
    grant, and `Selections.HostExec` is the only field that sets it. The
    requested config is deliberately not consulted: `run_on_host` is a request,
    and a request is not a grant.
  - **gate** — `Court.CheckHostCommand` matches the pattern (which commands
    *belong* on the host) and then consults `Mandate.GrantFor(SeamHostExec,
    SeamHostRunner)` (whether they *may* run there). No grant →
    `court.HostExecRefusedError`, a typed refusal naming the reason.
  - **fail closed** — with no dialog the mandate is `RestrictiveMandate`, which
    records `Granted: false`, so headless `-p` and daemon-with-no-TUI sessions
    refuse host execution instead of running it silently.
  - **no blanket grant** — "Allow all" grants requested assets inside the
    sandbox and never ticks the host row; only that row by name grants it. The
    dialog now presents it as `host run_on_host (commands run OFF the sandbox,
    on this machine)`.
  - **no fallback escape** — a refusal is returned before any runner runs, so
    it cannot be caught by the sandbox-missing fallback and re-run on the host.
    The same check now covers that fallback: an unavailable sandbox is not
    consent to execute unsandboxed, and the old approval bypass inferred from a
    nil approval channel (`bypassApproval := msgChan == nil`) is gone — it
    required approval instead, failing closed when nobody can be asked.

  `run_on_host` keeps its per-command approval on top of the grant; that
  difference between the two pattern lists is the one thing that was ever
  legitimately theirs.
- **Seam 8 — `--isolated-host`**: bypasses the sandbox entirely. **Ruled: not
  gated, deliberately.** This is an explicit operator flag, not a
  repository-requested seam: it is not in any committed file, so there is
  nothing for the Ruler to grant or deny, and it is outside the mandate's
  reach by construction. The trust dialog does not present it and must never
  imply it is covered. Two things make that a guarantee rather than a
  comment:
  - **no seam row can correspond to it** — `config.SessionSeams` derives rows
    from `AdditionalMounts` and `PassthroughEnv` only, and no `SeamKind`
    represents a flag, so no `Selections` key can grant or deny it;
  - **the rendered text names it** — the footer states that running with
    `--isolated-host` is the operator's command-line choice and that no dialog
    answer turns it on or off, and the dialog never asserts a sandbox is in
    force. `trust_dialog.go` exposes `TrustDialog.Covers`, and
    `TestCourt_IsolatedHostIsNotADialogSeam` (`court/court_test.go`) plus
    `TestTrustDialog_DoesNotClaimToCoverIsolatedHost` (`tui_test.go`) assert
    both halves.

  Changing the flag's behaviour is explicitly out of scope: it stays a
  deliberate operator act.
- **MCP servers (`[[mcp.servers]]`) — not a seam (edict 1166).** Bifrost's
  `stdio` transport spawns a child, and that child is an asimi relay which execs
  the configured command **inside the podman sandbox**, through the same project
  runner that serves shell commands; its `env` is resolved from the container,
  not from the host. Because the child runs in the sandbox, it requests no
  authority beyond what the sandbox already withholds or grants, so edict 1166
  took it out of the trust dialog:
  - **no dialog row, no selection key** — `config.SessionSeams(cfg)` no longer
    enumerates `[[mcp.servers]]`, and `config.SeamKind` has no `mcp_server`
    value: there is nothing for the Ruler to grant or deny.
  - **no stripping** — `BuildMandate` does not narrow `MCP.Servers`, so every
    configured server is dialable under every mandate. `RestrictiveMandate`
    (no-dialog / headless) keeps them too: they add no authority it withholds.
  - **bind-then-boot** — nothing is dialed before a mandate is bound. The dial
    creates the sandbox container, and a container must never be created under
    the raw requested config (`Court` holds the request until `ApplyMandate` or
    `ApplyRestrictiveMandate` publishes a mandate).
  - **the grant still reaches the container** — the container carries an
    `asimi.authority` label fingerprinting the granted mounts/env, so a mandate
    re-bound with a different grant recreates it and the bridge re-dials. Without
    this, the first `startMCPBridgeAsync` would create the container before the
    Ruler answered (baking in the ungranted mounts), and the later grant would
    never land.
  - **user-vs-project pre-classification isolation** — repo-level
    `default_permissions` and `[[mcp.servers.tools]]` overrides in
    `.agents/asimi.conf` are stripped at config load. Only user config
    (`~/.config/asimi/asimi.conf`) may pre-classify MCP tools without going
    through the Minister of Rites + `propose` + Zhengming.
  - **stdio-only transport (`GO-2026-6911`)** — HTTP, SSE, Streamable-HTTP, and
    URL-based MCP server configs are rejected fail-closed at load and bridge
    initialization.

## The mandate

The Ruler's dialog answers strip the repository-requested config to the granted
set. That stripped config *is* the mandate (`config.Mandate`):

- owned by the **client process's PID** — the process that established the
  session, i.e. the same PID stamped on the sandbox container. In-process
  (TUI loopback / headless) that is `os.Getpid()`; in daemon mode the Court
  lives *inside the daemon*, so the owner is the socket peer's PID
  (`unixPeerPID`, `SO_PEERCRED` / `LOCAL_PEERPID`) recorded by
  `Court.SetClientPID`, never the daemon's own PID. A mandate owned by the
  daemon would outlive the client that granted it;
- holding a **reference** to the granted config, not a copy;
- carrying the explicit **grant record** (`Grants`), which any future
  re-widening check must consult rather than the effective config;
- **void once the owner PID is gone** — no new container may be created under
  it (see `MandateVoidError` and the sandbox janitor).

A mandate is **read-only by default**. The only widening path is an explicit
Ruler grant. Unsandboxed host execution is seam 7 only (host runner —
`Selections.HostExec`). MCP `stdio` servers are not in that group at all: their
children run inside the sandbox through the project runner (edict 1166), so
they request no authority beyond the sandbox the Ruler answered for. "Allow
all" covers the in-sandbox assets and never grants host execution
(`SeamHostExec` is only ever granted by its own row).

## The no-dialog default

When no trust dialog is presented (headless `-p`, a daemon with no TUI,
handsoff mode), the mandate is the **most restrictive** reading: no additional
host mounts, no passthrough env vars, and **no host execution**. The committed
config still records the *request*, but a request is not a grant — so a
repository that asks for `run_on_host` gets a typed refusal
(`court.HostExecRefusedError`). Configured `[[mcp.servers]]` are not stripped:
their children run inside that same most-restrictive sandbox, so they add no
authority it withholds.

## e838 reconciliation

There is **one** mandate concept. The client that e838's earlier draft called
`MandateClient` is `ArchiveClient` — the durable-record contract in package
`archive` (edict 838), served in-process by `LocalArchiveClient` and, in the
follow-up, by a remote **Archive server**. An archive archives records and
holds no keys, so it never rivals the mandate. Wielding granted authority stays
a grant **strategy** (brokering): where a credential can be brokered, the
sandbox never receives the raw secret and the mandate need not carry a mount
for it at all. No `internal/mandate` package exists in this tree; nothing is
duplicated, and a revived client must fulfil a `Grant` here rather than mint a
second `Mandate` type.
