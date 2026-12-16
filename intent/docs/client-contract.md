# The Client Contract

**Status: normative prose.** This document defines the principles, obligations,
and shared vocabulary of the Asimi frontend surface, so that a client other than
the Bubbletea TUI — the Neovim plugin, the VS Code plugin — can be written
against a stated contract rather than against `tui.go`.

It is organised from the abstract to the concrete:

1. **Principles** — the invariants that survive any refactor or rewrite.
2. **Actors** — who exists and who may do what.
3. **Obligations** — what a conforming client MUST and MUST NOT do.
4. **Vocabulary and states** — the meaning of things that cross the wire.
5. **Process** — the lifecycle of a turn, a connection, a gate.

It deliberately does not catalogue methods, payload shapes, or transport rules;
the exhaustive wire catalogue lives in [`rpc-protocol.md`](rpc-protocol.md), and
how today's TUI implements this contract lives in
[`tui-architecture.md`](tui-architecture.md). One implementation is not the
definition. Related vocabulary:
[`the_three_realms.md`](the_three_realms.md).

A machine-readable schema is deliberately deferred until this vocabulary
settles. Until it exists, this contract (semantics) plus `rpc-protocol.md`
(catalogue) are the definition — and where either disagrees with the code, the
code wins and the document is defective.

---

## 1. Principles

### 1.1 One Court, many clients

The Court is one process. A client is any process that renders the Court to the
Ruler and carries the Ruler's will back. The Court never knows which client is
attached, and nothing in this contract may depend on the client's identity,
toolkit, or idiom. Today there is exactly one client (the TUI); the point of
this contract is that there could be three without the Court knowing.

### 1.2 The Court holds the truth; the client holds a view

Edicts, sessions, gates, streams, seals — the Court's. Tabs, prompt buffers,
scroll, keymaps, local history — the client's. Where the same fact exists on
both sides, the client's copy is a cache and the Court wins. A client that
treats its view as authoritative will faithfully render a Court that no longer
exists.

### 1.3 The daemon owns channels; the client owns tabs

A **channel** is a conversation the Court can address; a **tab** is a client-side
view of one channel. The sole join rule between them is the channel id: a tab
shows the channel whose id it holds, and nothing else joins anything to
anything.

Who mints a channel id follows from who created the conversation:

- A conversation born of the Court — a ritual — is **named by the Court** after
  its edict (`e<N>`, e.g. `e633`). The client must use that name verbatim and
  must never mint its own key for it.
- A conversation born at the client's request — an interactive minister
  session — is **named by the client**. The daemon treats the name as opaque:
  it keys the session by it and echoes it back on every event. A client may
  name these anything, provided two concurrent sessions of one minister get
  two distinct names.

[ hmmm... isn't the pattern is for the channel to be named by the provider? ]

(The TUI happens to name a minister's channel after the minister, with a
numeric suffix for repeats: `forge`, `forge-2`. That coincidence is the TUI's
choice, not the contract.)

Tabs may exist with no live conversation (the welcome tab), and the Court
materialises conversations on demand — it never assumes a view pre-exists, and
it never waits for one.

### 1.4 The target selects the worker; the channel selects the conversation

Every prompt names two different things: the **target** — the minister who will
answer — and the **channel** — the conversation the turn belongs to and the
route every event of that turn takes back. They are not interchangeable, and
conflating them either merges two concurrent sessions of one minister into one
conversation, or sends a turn to a name no minister answers.

When the conversation is a ritual channel, the client must still name a worker,
and the Court resolves it by state: if a ritual is running, the prompt goes to
the current step's minister and the ritual is paused first, so the Ruler chats
without killing the ritual; if the step has raised a gate, the typed text is
that gate's answer, not a new turn; if no ritual runs, the prompt continues the
edict's birth-session conversation. Getting this ordering wrong aborts live
rituals — it is not a rendering detail.

[ sounds like we can simplify this ]

### 1.5 Attribution is not routing

One channel can carry many interleaved streams: all of an edict's lings share
its `e<N>` channel. The channel id **routes**; the ling id **attributes**. The
end of one stream is never the end of the channel — a client that treats one
stream's completion as "the channel is done" will truncate its siblings. A
conforming client tracks the set of live streams per channel.

### 1.6 Delivery is best effort; resynchronisation is the client's duty

Notifications arrive in order, per connection, fire-and-forget. Under load they
may be dropped; on reconnect they are never replayed (the single exception is
the crash-recovery drain). A client therefore cannot assume it has seen
everything — it must be able to ask the Court for the state of the world and
refresh from the answer, rather than reconstruct the truth from a stream it
half-heard.

### 1.7 Consent belongs to the Ruler alone, and must be deliberate

A gate is a question the Court cannot proceed without. Its class comes from its
declared `kind` — never from an option's position, never from the question's
wording. A consent gate cannot be answered by a keystroke the Ruler could press
by accident: it is answered by an explicit two-step choice (y or n, then Enter),
not by a modifier combo. And a prompt the Court retired (dismissed) must never
be rendered as the Ruler having spoken — dismissal is not an answer.

### 1.8 Power passes only through the mandate

Every mount, envoy, and capability exists only after the Ruler's selections are
granted. Seams are *requests*; the grant is a single deliberate act. Reach is
never write: a broad grant never opens a mount read-write. Host execution is
never implied: no other grant carries it, and it requires its own affirmative
field. The mandate dies with the client process that obtained it.

### 1.9 Refusal fails closed

A daemon of unknown protocol is refused — including a daemon that declares no
protocol; absence must never read as allow. A gate of unspecified kind is
treated as consent-class, not as an ordinary question. Absence of permission is
denial. Nowhere in this contract may absence mean yes.

### 1.10 Every conversation can be lost and rejoined

Connections drop; daemons restart. These are different calamities: after a
dropped socket the same Court still owns the work and the client may resume;
after a daemon restart all in-flight state is gone and resending anything
invents a phantom result the Court never produced. A client must distinguish
the two before it resends (the health call's instance identity exists for
exactly this).

### 1.11 The Court does no client filesystem work

Files the Ruler attaches, exports, notes, editor rounds — the client reads and
writes; the wire carries paths and content, never filesystem reach. A client
without filesystem access to the same tree the Court works in cannot offer
those gestures (§7).

---

## 2. Actors

| Actor | Realm | Owns | Does not own |
|---|---|---|---|
| **Ruler** | Intent | Consent. The only actor that may seal, approve intent, or answer a gate. | Nothing else. No automation may speak for the Ruler. |
| **Court** (daemon) | — (the threshold) | Ministers, sessions, edicts, seals, rituals, lings, gates, MCP envoys, the ledger. | Rendering, tabs, modes, keystrokes. |
| **Client** (frontend) | — (the threshold) | Tabs, prompt buffers, vi modes, scroll, keymaps, rendering, local history. | Any of the Court's authority. |
| **Ministers** | — | Their own session, their tool catalogue, their work. Ids: `secretary`, `forge`, `judge`, `chancellor`, `war`, `rites`. | Other ministers' sessions. |
| **Lings** | Earth | One work item of one edict, run under one minister, in that edict's worktree. | Attribution across the wire is theirs; the *ordinal* shown to the Ruler is the client's. |
| **Foreign envoys** (MCP servers) | — | Tools offered to a minister. Tools enter the registry only after the Ruler seals their classification. | Anything before sealing. |

---

## 3. Obligations of a conforming client

Each obligation cites the principle it serves.

**A conforming client MUST:**

1. Call the health check first, and refuse any daemon whose declared protocol
   is not the current one — including a daemon that declares none. (§1.9)
2. Establish context before the first request, and re-establish it after every
   change of project, worktree, branch, model, or credentials — sending the
   complete scope each time, because it *replaces* rather than merges. (§1.2)
3. Run the mandate sequence before granting the Court anything: read the
   requested seams, present them to the Ruler, apply the selections. Never
   imply host execution; never turn reach into write. (§1.8)
4. Route every notification by channel id to the view that owns that channel —
   and by no other key. Use the Court's name verbatim for Court-born channels;
   mint distinct names for client-born ones. (§1.3)
5. Track liveness per stream, not per channel: a channel is done only when
   every stream on it is done. (§1.5)
6. Present every gate to the Ruler; answer a consent gate by an explicit y/n
   choice confirmed by Enter; render a Court-side dismissal as exactly that.
   (§1.7)
7. Serve the Court's own requests (command approval, editor round-trip), or let
   them fail cleanly — the wire is symmetric. (§1.1, §4.8)
8. On connection loss, determine *drop* versus *restart* before resending
   anything. (§1.10)

**A conforming client MUST NOT:**

- Invent a routing key for a conversation the Court named, or assume a view
  pre-exists for a channel. (§1.3)
- Hold authoritative state. (§1.2)
- Send the channel where the target belongs, or the target where the channel
  belongs. (§1.4)
- Derive a gate's class from anything but its `kind`, or render "dismissed" as
  an answer. (§1.7, §1.9)
- Let a late notification resurrect a view the Ruler closed or a stream the
  Ruler cancelled — late chunks are dropped, never resurrected. (§1.5)

---

## 4. Vocabulary and states

The contract fixes the *meaning* of the following; their internal
representation is each client's own. Method and payload *shapes* live in
[`rpc-protocol.md`](rpc-protocol.md) §4–§5.

> **Naming warning for implementers.** Some session methods spell their
> parameter `tab_target` on the wire. The name is a TUI fossil; the value is
> always a **channel id**. Do not let the spelling suggest otherwise.

### 4.1 Connection

| State | Entered by | Meaning |
|---|---|---|
| `down` | start, or transport error | No connection. |
| `handshaking` | dial success | Health check, protocol check, context establishment in flight. |
| `live` | context established | Calls and notifications flow. |
| `incompatible` | declared protocol ≠ current, or absent | Refuse to adopt. Never fall back to a bare connection. (§1.9) |
| `reconnecting` | connection drop while live | Watch for the drop; re-dial; then distinguish drop from restart (§1.10). |

The health result's **instance identity** is what tells a socket drop (same
Court process, state intact) from a daemon restart (new process, in-flight
state gone).

### 4.2 Mandate

Seams are requests; only the grant makes them real. Until the grant returns,
envoys and mounts do not exist. Invariants every trust dialog must preserve
(§1.8): the broad grant confers reach, never write; host execution is granted
only by its own affirmative field, never as a side effect; the grant is void
when the granting process dies.

Envoy tools have a lifecycle visible to the client: `unclassified`, `proposed`,
`sealed`, `denied`, `preclassified`. Only **sealed** tools act. Classification
is by *effect*, not by name; tools that can spawn shells or inject keystrokes
are quarantined to the working ministers.

### 4.3 Channel views (tabs)

| Field | Meaning |
|---|---|
| `label` | Display name. Uniquified per client. Purely cosmetic — never a key. |
| `kind` | `minister` or `ritual`. |
| `channel` | The routing key. Immutable for the life of the tab. |
| `edict_id` | Set when the channel is an `e<N>` channel. |
| `streaming` | This tab is receiving at least one stream — see §4.4; insufficient on its own. |
| `chat_mode` | A ritual on this channel is paused; the Ruler is chatting. |
| `stopped` | The Ruler cancelled. Late chunks must be dropped, not resurrected. |
| `current_minister` | On a ritual tab: the minister of the running step. |

Plus, per §1.5, the set of live stream ids on the channel.

Two tabs may view the same channel (split view); two concurrent sessions of one
minister are two channels sharing one target. Labels are uniquified
(`Secretary`, `Secretary 2`) for humans; nothing on the wire uses them.

### 4.4 Streams

Per stream: `idle → start → chunk* → terminal`, where terminal is exactly one
of:

| Terminal event | Meaning |
|---|---|
| complete | Finished. |
| interrupted | Cancelled (carries partial content). |
| error | Failed (carries the error, partial content). |
| max_tokens | Truncated at the token limit. |
| context_overflow | Prompt exceeded the window; session stays alive, prompt recoverable. |

A retry warning is **not** terminal: the session is retrying with backoff and
the stream continues.

Ling streams carry their ling id on every event, and their terminal events
finalise only that stream. Non-ling streams carry no ling id, and their
terminal events are channel-wide.

### 4.5 Gates (zhengming)

A gate's class is its declared `kind`, never an option's position:

| `kind` | Purpose | Auto-answerable |
|---|---|---|
| `intent_approval` | The Ruler's consent to an intent. | **Never.** |
| `edict_suggestion` | A proposed new edict. | by declared rule |
| `edict_replacement` | A proposed replacement edict. | by declared rule |
| `proposal` | A general proposal (e.g. tool classification). | by declared rule |
| `clarification` | An ordinary question. | by declared rule |
| *(unspecified)* | A legacy row. | **No** — absent fails closed. (§1.9) |

Dispositions: `pending` → `answered` | `dismissed` | `cancelled` | `expired` |
`superseded_by_edict`. `dismissed` means the *Court* retired the prompt; it
must never be rendered as the Ruler having spoken (§1.7).

> Open question (recorded, undecided): `edict_suggestion`, `edict_replacement`,
> and `proposal` may be foldable into one kind.

### 4.6 Rituals

Ritual statuses: `pending`, `running`, `stopped`, `completed`, `failed`,
`aborted`, `recovering`, `dismissed`. Step-level statuses include `pending`,
`queued`, `started`, `info`, `completed`, `failed`, `retrying`, and three
**terminal** ones (`ritual_completed`, `ritual_failed`, `ritual_aborted`) that
daemon-startup recovery replays. Each ritual event carries an **execution
identity**, and a client must use it to tell a replayed terminal event for a
stale execution from the result of the prompt it just sent. Rendering a replay
as the live tab's result is a known incident class.

### 4.7 Edicts

`draft` → `intent-approved` → `active` → `sealed`; plus `blocked` (awaiting
review) and `cancelled`. Edict 1 is the reserved Court Infrastructure key; new
work must not use it — system invariants use the id-0 Court key.

### 4.8 The Court's requests to the client

The envelope is symmetric: the daemon calls the client too, for **command
approval** and for the **editor round-trip**. A client must register handlers
for both, or the calling tool fails.

**Approval is a hard gate.** A host shell command routed through the daemon
waits on this call. A client that silently auto-approves has removed the Ruler
from the loop; a client that never answers wedges the tool call until the
daemon's context expires. Either failure is a violation of §1.7.

The editor round-trip returns an explicit outcome (`saved` / `cancelled` /
`failed`) so that "no change" is never ambiguous. A Neovim or VS Code client has
a natural advantage here — the editor round-trip *is* its native gesture; the
TUI's temp-file-plus-`$EDITOR` is one option, not the contract.

---

## 5. Process

### 5.1 The lifecycle of a turn

1. **Connect.** Health check → protocol check → establish context.
2. **Mandate.** Read seams → present to the Ruler → grant. (§1.8)
3. **Compose.** The client edits the message locally; attached files are read
   by the client and sent as content. (§1.11)
4. **Submit.** The prompt names target *and* channel (§1.4). The submission
   result only acknowledges dispatch — the turn itself arrives as events.
5. **Stream.** Route by channel; attribute by ling; never merge blocks across
   owners. (§1.3, §1.5)
6. **Gate.** If the Court needs the Ruler, a gate arrives. Answer it by its
   request id. The client may offer a "chat" escape — ask a question instead of
   answering — which is a client-side affordance (§5.3). (§1.7)
7. **Terminate.** A terminal stream event, a terminal ritual status, or the
   channel-wide done. Save, refresh, render.

### 5.2 Reconnect

On connection loss: stop optimistic rendering, remember each streaming
channel's last prompt, re-dial, and compare instance identity (§1.10):

- **Same instance** — a transient drop; the same Court still owns the work.
  Resubmit the saved prompt.
- **Different instance** — a daemon restart; all in-flight state is gone.
  Resubmitting would present a dead stream's answer as the Ruler's prompt's
  answer. Drop the prompt and say so.

That phantom-result incident has a hash: `6c763d82ec035aa6`.

### 5.3 The gate protocol

Gates are the Ruler's sovereignty made operational. Four rules are normative.

1. **Class comes from `kind`.** Never from option index, never from wording. A
   `.kind`-blind client once turned a bare Enter into a Ruler seal (e1138).
2. **Consent is an explicit YESNO answer: y or n, then Enter.** A consent-class
   gate — the `Consent` bit of a Court gate: `kind.IsRulerConsent()` or the
   kind unspecified (fail closed); never an empty `Kind` on a locally-built
   state — is answered by an explicit `y` or `n` choice confirmed by `Enter`.
   A bare Enter MUST be refused, and the refusal MUST be legible ("choose y or
   n first, then Enter — esc dismisses without answering"). The pending choice
   MUST be visible before Enter is pressed, so what Enter will confirm is
   legible at all times. The answer keys MUST reach the gate in vi normal mode
   too: `Enter`, `y` and `n` are delivered to the gate before vi handling,
   exactly as `esc` already is. `Esc` is a dismissal, not an answer (rule 4).
   No new key combinations: `y`, `n`, `Enter`, `Esc` (and clearing the pending
   choice with backspace/ctrl+h) are all existing keys. The former `ctrl+y`
   rule is retired; `ctrl+y` answers nothing on a consent gate. The mapping is
   bound to `kind`, never to option position: `y` approves the intent and `n`
   cancels the edict for an intent-approval gate; for a gate of unspecified
   kind, `y` commits its own `Options[0]` and `n` its own `Options[1]`.
3. **"Chat" remains on ordinary gates; a consent gate has no in-prompt ask
   path.** The TUI appends a *Chat* option to every ordinary (non-consent)
   question at render time; it is not on the wire. Choosing it arms the next
   typed prompt as that gate's answer — the Ruler's question reaches the
   minister without answering. A client that does not reproduce this is still
   conforming, but it removes the Ruler's only way to ask what a gate means
   before deciding. A consent gate carries **no** in-prompt ask path — no
   *Chat* option — because it is answered by the two-key YESNO affordance (rule
   2, no new key combinations). The revision route for an intent is therefore
   (a) the `$EDITOR` round-trip that precedes any gate (a saved edit is
   persisted verbatim and the loop returns to drafting/reviewing before a
   second gate is raised), and (b) asking the Court to re-enact the `drafting`
   ritual for the draft, which raises a fresh consent gate. A bare
   `replace_edict` rewrites the intent and raises **no** gate.
4. **Dismissal is not an answer.** Dismissing records that the *Court* retired
   the prompt. It must never surface as the Ruler having spoken. Likewise a
   reconnect-triage summary states dispositions written, not intentions.

---

## 6. What the Court will not do for the client

The portability ledger. Each item is client-local by §1.11 (or by §1.1), and
together they are the gap between "conforming" and "at parity with the TUI" for
the plugins.

| Area | What is client-local | Why / notes |
|---|---|---|
| Minister metadata | Tab labels and greetings come from the client's *own* copy of the minister roster. | The wire offers existence (`HasMinister`), no metadata. A plugin ships the roster, or a new method must expose it. |
| `@file` context | The client scans the tree, reads the file, sends its content. | The daemon never reads it. In worktree mode the tree is *not* necessarily the editor's cwd (§1.11). |
| Session persistence | Saving sessions needs a wire method or daemon-side autosave. | **Recorded as a defect, not a design choice.** In daemon mode today's autosave writes the client's local court, not the daemon's, so daemon sessions are never auto-saved. A ling should carry this. |
| Learning notes | `#` appends a note to the standing-law file directly from the client. | No wire method. Semantically: Intent written to Earth by the client; the plugin must resolve the same path the Court reads as law. |
| `:export` | Data comes over the wire; the file write and editor invocation are client-local. | Straightforward for any client. |
| Credentials & models | Login writes the OS keyring and user config; context carries the result. Model *selection* is persisted client-side and pushed via context. | Two clients sharing one config will fight over the selection. |
| `:init` | Enacting a ritual is wire; seeding config files and clearing are client-local file operations. | |
| `:switch`, status line | Worktree creation and context are wire; branch/worktree resolution, branch and diff statistics, and the refusal to switch mid-stream are client-local. | There is no "what branch is the Court on" wire method — the client is the source and pushes it via context. |
| Trust dialog | The seams come over the wire; the dialog, its defaults, and the hands-off policy are client policy. | Hands-off may auto-answer YESNO prompts and the editor request, but **never** a gate (§1.7, §5.3). |
| Shell gesture (`:!`) | The client runs it or routes it through the daemon. | When routed, the client marks it Ruler-typed, because it is. |
| Command surface | All `:` commands are client-local syntax over the wire actions. | Nothing obliges a plugin to use `:` at all (§1.1). |

---

## 7. Conformance checklist

- [ ] Health check first; refuse a protocol mismatch, including absent. (§1.9)
- [ ] Context established before the first call and after every scope change,
      with the *full* scope (it replaces, never merges). (§1.2)
- [ ] Mandate sequence run: seams → Ruler → grant; host execution never
      implied; the broad grant never opens a mount writable. (§1.8)
- [ ] Route by channel id; key sessions by channel id; send the target as the
      minister, never the channel. (§1.3, §1.4)
- [ ] Track live streams per channel; a single stream's completion does not end
      a channel. (§1.5)
- [ ] Drop chunks for cancelled streams. (§1.5)
- [ ] Distinguish a replayed terminal ritual event (stale execution identity)
      from the live tab's result. (§4.6)
- [ ] Render gates by `kind`; refuse bare Enter on consent; answer consent by y
      or n then Enter. (§5.3)
- [ ] Serve the approval and editor requests. (§4.8)
- [ ] On reconnect, compare instance identity before resubmitting a prompt.
      (§5.2)
- [ ] Never let a late notification materialise a closed view. (§3)

---

## 8. Open questions

Recorded so they are not lost; undecided, and blocking nothing here.

1. **The reserved `e1` channel.** Edict 1 is the reserved Court Infrastructure
   channel; the TUI labels it specially. Can it be removed without losing
   integrity, given the id-0 Court key now exists? (Touches the Court schema —
   not decidable in this document.)
2. **Gate kinds.** `edict_suggestion`, `edict_replacement`, and `proposal` may
   be foldable into one kind. (§4.5)
3. **Liveness on the wire.** This contract requires per-stream liveness
   tracking (§1.5), which every client must build itself — the TUI keeps a
   live-ling set per channel. Should the Court expose channel liveness on the
   wire instead?

---

## 9. Where the truth lives

| Question | File |
|---|---|
| Transport, framing, error codes | `internal/wire/` |
| Method names | `internal/rpc/court_methods.go` |
| Notification names | `internal/rpc/notifications.go` |
| Wire DTOs | `internal/rpc/court_types.go` |
| Full method & notification catalogue | [`rpc-protocol.md`](rpc-protocol.md) §4–§5 |
| Client interface (single source of truth) | `internal/courtapi/client.go` |
| Client-rendered requests | `internal/rpc/approval.go`, `internal/rpc/editor.go` |
| Gate classes | `storage/court_schema.go` (`ZhengmingKind`) |
| Ledger event vocabulary | `storage/court_schema.go` (`CourtEvent`) |
| Ritual step vocabulary | `court/ritual.go` |
| This contract | `intent/docs/client-contract.md` |
