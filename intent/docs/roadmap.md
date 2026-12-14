# Roadmap

## v0.18.0

### Full Parallelism
- [x] Ling ignition on by default — the engine runs each ling in the edict's
  worktree (e923), e1088 wired `[court] max_parallel_lings` into Court
  construction, and e1122 flips the default to `max_parallel_lings = 3` (with
  explicit `0` still disabling ignition) alongside compact per-tab
  `[L1]`/`[L2]` attribution across prose, thinking, banners, and tool calls

### Headless Cloud Factory (asimi-factory)
- [x] Event-driven headless mode via `--event` and the builtin `hello`
  ritual (e1093, e1107, e1113)
- [x] Root `Dockerfile` and multi-arch GHCR publishing (`ghcr.io/afittestide/asimi`)
  for the Cloud Run Job image (e1094)

### MCP Support (e661)

e661 adds the Minister of Rites to ingest MCP servers as foreign envoys: it
classifies each offered tool into the three-realm permission model
(Earth/Heaven/Intent, read/write/execute) for the Ruler to seal; only sealed
tools enter the registry, gated by minister realm permissions. Landing in
v0.18.0 makes a headless terminal emulator MCP server available ahead of
v0.20.0 nvim client development.

- [x] Bifrost-native `stdio`-only MCP client (connection, discovery, reconciliation)
- [x] Project `[[mcp.servers]]` gated in the launch-time trust dialog (`SeamMCPServer`);
  only user config (`~/.config/asimi/asimi.conf`) may pre-classify without Rites
  + `propose`
- [x] General `propose` tool backed by a Court `ProposalHandler` registry for Ruler sealing
- [x] `mcp_tool_classifications` cache (per-project + cross-project reuse keyed by
  `schema_hash` and `command_hash`, `---------` sealed deny)
- [x] After e661, a headless terminal emulator (for nvim + terminal-bench drives) is
  added via config alone (`ht-mcp` configured in `.agents/asimi.conf`).

Ref: https://github.com/afittestide/asimi/issues/158

## v0.19.0

The drafting line. An intent now reaches the Ruler once, deliberately: the
Chancellor reviews the draft first, and the Ruler's consent is a recorded,
deliberate act against a document actually laid before him.

### Drafting ritual — shipped
- [x] Drafting ritual (e1009) — draft edicts (`CreateDraftEdict`), `edict_drafted`
  event, builtin `drafting` ritual (`drafting -> reviewing` through Chancellor before
  Ruler intent approval), and draft guards on Earth rituals and seals
- [x] Ruler intent approval routed through Zhengming with the full intent rendered
  in the edict's own tab (e1127), and a consent gate that cannot be answered on
  the Ruler's behalf (e1138), with one deliberate `$EDITOR` review at the gate
  (e1146)
- Follow-up still open: long-lived per-minister sessions and serialized lings
  (see `intent/letters/e940.md`, Letter 4)

## v0.20.0

### Carried forward from v0.19.0

Planned for v0.19.0 and not delivered there. The drafting line took the
release; these carry their order unchanged.

### Software Factory sandbox
- Upgrade the per-project sandbox to a software factory built on a common lean
  base infrastructure: `Dockerfile`, `bashrc`, `Justfile`, with `./heaven/` and
  `./intent/` serving as the local cache for Heaven and Intent
- The `project-init` ritual detects the project's ecosystem and wires per-project
  external tools (e.g., GitHub/GitLab/Jira, Netlify/Vercel, etc.)

### Letters as the court's message — `send_letter` replaces `consult_minister` (e1076)

A conversation that outgrows its minister no longer needs the Ruler as courier,
and a minister needing another's counsel no longer blocks on a synchronous
consult. Ministers write letters with the existing YAML front matter
(`from`, `to`, `edict`, `subject`, `severity`, `requested_remedies`) and send
them with `send_letter`: the letter is persisted to `intent/letters/` and
routed by its address — another court leaves it in the outbox as today; a
minister of this court opens a new letter-keyed tab with the letter as its
opening prompt, quietly, the sender's session continuing untouched. The
system stamps each letter with its originating session as metadata, so no
reply field is needed: a responding letter is injected into that conversation
while it is still active, and opens a new tab only when it is not.
`consult_minister` retires in the same motion, with its recursion guards and
ExcludeTools plumbing — nothing depends on it.

### Court Alignment
- Realign ministers to the full Three Departments (https://github.com/afittestide/asimi/issues/154)
- Sharpen roles into classical court prose (https://github.com/afittestide/asimi/issues/156),
  tools (https://github.com/afittestide/asimi/issues/155), and DB schema
  (https://github.com/afittestide/asimi/issues/152)

### The nvim base

The plugin era begins — building `asimi.nvim` here dogfoods the Software Factory,
MCP terminal emulator, parallel lings, and aligned court from v0.18.0 and v0.19.0.
`asimi.nvim` talks to the daemon over msgpack-RPC. It is distributed two ways:
`lazy-asimi` (a drop-in lazy.nvim config that auto-installs `asimi.nvim` and
pre-configures it) and as a reusable plugin for a user's own nvim. The Bubbletea
TUI still ships.

- [x] The client contract — actors, actions, states, events, and the
  client-local gaps a plugin must close, stated in prose so nvim and VS Code can
  be written to one definition (`intent/docs/client-contract.md`)
- `asimi.nvim` core — msgpack-RPC client against the daemon
- `lazy-asimi` start config (install + preconfigure `asimi.nvim`, `~/.config/nvim`)

## v0.21.0

### nvim parity with the TUI court surface
- Ritual tabs w/ step folding, sticky active step, 5-row thinking scroll,
  replace-file view, native modes, CTRL-C resume on a ritual tab (e681)
- Non-blocking rendering (debounce/tick) on nvim buffers

## V1.0 — the polished court

The Bubbletea TUI is retired; its legacy features (vim clone, sticky messages, step
folding, thinking scroll, replace view, mode sharpening) live on as nvim-plugin
features, delivered by the 0.20/0.21 parity line. Nothing new is added — 1.0 is the
release that certifies the 0.x polish line complete: nvim is the only frontend, the
court is aligned, and the old UI is gone. Full documentation is available (e1077).

## V1.1

### Integrate diffView plugin
- Seal edict command to have review/comment/approval UI

### Realm-aligned permissions & BDD rituals
- Realm-aligned minister permissions: the repo is earth + intent; tests/docs are
  intent content (https://github.com/afittestide/asimi/issues/160)
- Update `swift-strike` to BDD

## V2.0

An `archive_url` config points to an Archive server bridging the external
record store and the Court. It speaks the published `ArchiveClient` contract
(`archive/v1/archive.proto`); Earth is git and is referenced only by commit,
while Intent and Heaven records live in the archive, fed by webhooks/cron (CI,
issues, TODOs, brand, analytics). The Court is a process engine (seal chain,
ritual DAGs, permissions) reading the archive at startup and pulling records as
ritual context. A second Archive server — for digital marketers — proves the
abstraction.
