# Rituals

Rituals are the operational workflows of Asimi. Each ritual defines a sequence of steps that ministers execute to accomplish a task. Users can define custom rituals in `.agents/rituals.yaml` to extend Asimi's capabilities.

## Table of Contents

- [Quick Start](#quick-start)
- [Ritual Structure](#ritual-structure)
- [Triggers](#triggers)
- [Inputs](#inputs)
- [Steps](#steps)
- [Context Variables](#context-variables)
- [The Fork/Join Pattern](#the-forkjoin-pattern)
- [Failure Handling](#failure-handling)
- [Full Example](#full-example)
- [Built-in Rituals](#built-in-rituals)

---

## Quick Start

Create `.agents/rituals.yaml` with your custom ritual:

```yaml
- name: my-ritual
  description: What this ritual does
  steps:
    - name: my-step
      minister: forge
      act: |
        Perform the action here.
```

---

## Ritual Structure

Each ritual is a YAML object with these fields:

| Field | Type | Description |
|-------|------|-------------|
| `name` | string | Unique identifier for the ritual |
| `description` | string | Human-readable description |
| `triggers` | array | What activates this ritual |
| `inputs` | object | Input parameters (optional) |
| `max_retries` | integer | Max retry attempts on failure (default: 1) |
| `background` | array | Context pre-loaded before steps (see [Background](#background)) |
| `then` | array | Outcomes the ritual as a whole produces |
| `steps` | array | Ordered sequence of steps to execute |

### Background

The `background` field pre-loads context variables before any steps run. This is useful when multiple steps need the same context:

```yaml
background:
  - the edict details
  - the earth status
```

### Ritual-level `then`

A ritual can declare outcomes at the top level, separate from step-level `then`. These describe what the ritual as a whole produces once all steps complete:

```yaml
- name: swift-strike
  steps:
    # ...
  then:
    - the edict awaits ruler's seal
```

---

## Triggers

Triggers define when a ritual activates. If omitted, the ritual is manual by default.

### Event Trigger

```yaml
triggers:
  - event: court_started
  - event: edict_drafted
```

The ritual activates when a specific event occurs.

---

## Inputs

Define parameters the ritual accepts:

```yaml
inputs:
  edict_id:
    type: string
    required: true
  verbose:
    type: boolean
    required: false
    default: false
```

| Field | Description |
|-------|-------------|
| `type` | Parameter type (string, boolean, integer) |
| `required` | Whether the parameter must be provided |
| `default` | Default value if not required |

Inputs become available as context variables, prefixed with `.`:

```
{{ .edict_id }}
{{ .verbose }}
```

---

## Steps

Steps are the core of a ritual. Each step specifies:

```yaml
steps:
  - name: step-name           # Unique identifier
    minister: forge           # Which ministry executes this
    act: |                    # The action/prompt to execute
      Your prompt here.
    given:                    # Context to provide (optional)
      - the manifests
      - the verdicts
    then:                     # Outcomes produced (optional)
      - the verdicts are passed
    out: |                    # Output format template (optional)
      {{ .result }}
    on_failure: retry        # Failure handling (optional)
```

### Ministers

Each minister has a specific role. These are the *actual* minister ids used in
ritual steps — see `internal/ministers/userconf/ministers.yaml` for the canonical
roster:

| Minister | Chinese | Role |
|----------|---------|------|
| `secretary` | 中書令 | Distills intent into edicts; court business |
| `chancellor` | 門下侍中 | Reviews code quality, holds the veto (封駁), records precedents |
| `war` | 兵部 | Analyzes requirements, produces technical plans, creates lings |
| `forge` | 工部 | Implements changes, writes code (地) |
| `judge` | 刑部 | Runs tests, verifies correctness, renders verdicts (天) |
| `rites` | 禮部 | Owns documentation and the written word (典籍) |

### Step Fields

| Field | Type | Description |
|-------|------|-------------|
| `name` | string | Step identifier (unique within ritual) |
| `minister` | string | Ministry that executes this step |
| `act` | string | The prompt/action to execute |
| `given` | array | Context variables to provide |
| `then` | array | Outcomes this step produces |
| `out` | string | Output format template |
| `on_failure` | string | Action on failure: `retry`, `goto`, `zhengming` |
| `on_failure_target` | string | Target step name for `goto` |
| `effort` | string | Reasoning effort for this step: `low`, `medium`, or `high`. Only set when the step declares an `effort:` key; a step with no `effort:` key inherits the user-configured default (from `[llm] reasoning_effort` / `--reasoning-effort` / `ASIMI_REASONING_EFFORT`, or the provider default if unset). Forwarded as `reasoning_effort` to providers that support it (e.g. Fireworks Kimi K2). |

---

## Context Variables

Context variables provide information to steps. They are referenced in templates using `{{ .variable }}`.

### Built-in Context Variables

| Variable | Description |
|----------|-------------|
| `the edict` / `the edict details` | The current edict being processed |
| `the manifests` | List of file changes (manifests) |
| `the borderlands` | Unstaged changes (git status) |
| `the middle kingdom` | Staged changes |
| `the capital` | Committed changes |
| `the verdicts` | Test results from the judge |
| `the earth status` | Full git status (borderlands, middle kingdom, capital) |
| `manifests for the borderlands` | File-level diffs for unstaged changes |
| `the court status` | Status of the court and ministers |
| `the unsealed edicts` | Edicts awaiting approval |
| `a heaven's snapshot` | Heaven's current state |
| `the project metadata` | Project language, structure info |
| `the infrastructure templates` | Template files for project init |
| `Asimi's versions` | Current and latest version info |
| `a clear working directory` | Verifies a fresh status of the root working tree (`ProjectRoot`) has no uncommitted changes without mutating it; fails if dirty, or reports the gitless state explicitly when no git repository is present |

### Providing Context with `given`

Use `given` to explicitly pass context to a step:

```yaml
steps:
  - name: review-code
    minister: judge
    given:
      - the manifests
      - the verdicts
    act: |
      Review these changes:
      {{ .manifests }}
```

Prefix an entry with `!` to run a shell command and inject its output as context:

```yaml
given:
  - the manifests
  - "!just test"
```

### System Steps (No Minister)

A step without a `minister` field is a system step — it is handled by the runtime rather than dispatched to a minister. System steps are useful for built-in checks like sandbox health or version checks:

```yaml
- name: check-sandbox
  then:
    - the sandbox is healthy
- name: check-asimi-version
  given:
    - Asimi's versions
  out: |
    {{- if .asimi_version.has_update }}
    Update available: {{ .asimi_version.latest_version }} (current {{ .asimi_version.current_version }})
    {{- else }}
    Running latest Asimi version {{ .asimi_version.current_version }}
    {{- end }}
```

### Producing Context with `then`

Use `then` to declare what a step produces:

```yaml
steps:
  - name: run-tests
    minister: judge
    act: |
      Run the test suite.
    then:
      - the verdicts are passed
```

### Referencing a Prior Step's Output

A step's Act result is automatically published under its name and is reachable from any later step's templates as `{{ .stepName }}`. Use this to chain a heavy summarization step into a chancellor-facing step without re-templating the raw inputs:

```yaml
steps:
  - name: summarize
    minister: war
    given:
      - the earth status
    act: |
      Condense the data below into a short briefing.
      {{ .earth_borderlands }}
      {{ .earth_middle_kingdom }}
      {{ .earth_capital }}

  - name: next
    minister: secretary
    act: |
      Court briefing:
      {{ .summarize }}
      Decide the next move.
```

### Minister Session Semantics

Ritual Acts dispatched to a minister run in a throwaway session created per step.
Retries share the same session but the session has no persister attached, so its conversation history is discarded once the step completes and large `given:` payloads (diffs, DB dumps) do not leak into any user-facing chat.

This holds for **every** ministerlor` included: a ritual Act never touches the minister's interactive session, and its prompts and outputs are not added to the user's chat history. A step that is retried keeps its own throwaway session, so the minister retains its conversation from the previous attempt.

To carry a digest from a heavy step into a later step, chain on step output: each step's Act result is published under its `name` as `{{ .stepName }}` (and other steps' results are reachable via `{{ .step_results }}`), as in the example above. Pre-digesting in a `war` (or `judge`) step still keeps each step's prompt smaller and cheaper.

---

## The Fork/Join Pattern

For parallel execution over a list of items, use `fork`:

```yaml
steps:
  - name: lint
    minister: forge
    act: |
      Run the linter and return a JSON array of files with errors.
      Format: [{"file": "path.go", "errors": ["error1"]}]
    then:
      - the edict is blocked

  - name: fix-all-files
    fork:
      over: lint          # Iterate over the "lint" step's results
      batch_size: 5       # Process 5 items in parallel
    work:
      - name: fix-file
        minister: forge
        act: |
          Fix all linter errors in file {{ .item.file }}.
          The errors to fix are: {{ .item.errors }}.
      - name: verify-file
        minister: judge
        act: |
          Run tests for file {{ .item.file }}.
        on_failure: retry
        on_failure_target: fix-file

  - name: commit-all
    minister: forge
    act: |
      Stage and commit all changes.
```

Within fork work steps, use `{{ .item }}` to access the current item being processed.

---

## Failure Handling

### Retry

Retry the same step:

```yaml
on_failure: retry
```

### Goto

Jump to a specific step:

```yaml
on_failure: goto
on_failure_target: forging
```

### Zhengming

Request clarification from the ruler:

```yaml
on_failure: zhengming
```

This is used when requirements are unclear and the minister needs guidance to proceed.

---

## Built-in Drafting Ritual & Draft Guard

The built-in `drafting` ritual (`drafting -> reviewing`) is triggered automatically by `edict_drafted`.
It takes a required `kind` input that states the **altitude of the edict's intent**: `strike` drafts the detailed edict we write today; `castle` drafts a high-level intent that states only the why and what we want to add and leaves the how to the minister of War. The kind is chosen when the edict is created, another way of saying what that edict is — and it decides which ritual implements it: a `strike` edict runs `swift-strike`, a `castle` edict runs `castle-siege`. The `edict_drafted` trigger carries the edict's own kind into the ritual, so drafting and implementation always agree on the same kind.
Populated drafts skip the `drafting` step and go straight to Chancellor `reviewing`, which records an `intent_review` precedent, grants the `(chancellor, intent)` seal, and runs `request ruler intent approval` — a Zhengming gate routed to the edict's `"e<N>"` tab displaying the full intent document with options to **Approve intent** (granting the `(ruler, intent)` seal), **Chat** (providing freeform revision feedback that loops back to `drafting`), or **Cancel edict**.

**The Ruler reviews the intent exactly once, in `$EDITOR`, at that gate.** `request ruler intent approval` opens the stored intent before it raises the gate — with no size threshold — so what the Ruler edits is the text the Chancellor approved, and what the Ruler approves is the text they read. Creation-time review is gone: `new_edict` opens no editor, and `replace_edict`'s draft path applies a revision with no editor either, because every revision inside the loop is upstream of the gate. A saved edit **is** the intent: it is persisted verbatim, the `(chancellor, intent)` seal earned against the old text goes stale, and the loop returns to `drafting`/`reviewing` before any second gate is raised.
What the Ruler sees after saving is his own decision: the frame prints `✎ Ruler revised the intent — saved (N bytes), back with the Chancellor` (the byte count is what was actually persisted) with no `Failed:` line and no failed tool call, the ledger records `ruler_revised_intent` rather than a step failure, and the pass that follows — the Secretary's `drafting` step and the Chancellor's `reviewing` step — is labelled a **revision pass** rather than a bare `step: 1/2: drafting` that would read as a ritual reset.
If the Chancellor rejects the draft or the Ruler requests revisions via **Chat**, `on_failure: goto drafting` hands revision back to the Secretary via `replace_edict`. A freeform Chat answer at the gate is a revision too and gets the same ✎ notice and `ruler_revised_intent` record (without a byte count); a bare Chat dismissal is not a revision and changes nothing.
Title-first drafts (empty intent) run the `drafting` step first to author the intent.

**Draft guard:** Earth rituals (`swift-strike`, `castle-siege`, `merge-worktree`, etc.) abort up front when invoked on a `draft` edict — only `drafting` (and read-only `print-edict`) may run before the Ruler grants the `(ruler, intent)` seal.

---

## Full Example

Here's `swift-strike`, one of the built-in rituals — a tight forge/judge/chancellor loop for small changes:

```yaml
- name: swift-strike
  description: A tight loop for implementing edicts
  inputs:
    edict_id:
      type: string
      required: true
  max_retries: 3
  background:
    - an edict's worktree
    - the edict details
  steps:
    - name: forging
      minister: forge
      effort: low
      act: |
        Implement the changes for the edict:
        {{ .edict }}
      then:
        - "!just test"
      on_failure: retry

    - name: judging
      minister: judge
      act: |
        If any tests were changed, verify they were not weakened.
        If tests fail, provide clear feedback for the Forge.
        When judgement is done, call record_verdict.
      then:
        - the verdicts are passed
        - record the judge's seal
      on_failure: goto
      on_failure_target: forging

    - name: reviewing
      minister: chancellor
      act: |
        Review the code changes for the edict.
        Check for style violations, security concerns, and architectural issues.
        Record your insights using record_precedent.
        {{ .edict }}
      then:
        - the precedent is approved
        - record the chancellor's seal
      on_failure: goto
      on_failure_target: forging
  then:
    - the edict awaits ruler's seal
```

---

## Built-in Rituals

Asimi ships with built-in rituals in [`builtin_rituals.yaml`](../../court/builtin_rituals.yaml).

### swift-strike

A tight forge/judge/chancellor loop for small, targeted changes. The forge implements the edict and runs the tests, the judge verifies coverage and renders a verdict, and the chancellor reviews for style and security. On failure, control loops back to forging. The ritual ends with the edict awaiting the ruler's seal.

**Steps:** forging → judging → reviewing

### castle-siege

A medium-complexity workflow that adds a War planning phase before forging. War analyzes the edict and produces a Battle Plan, recording its lings via `insert_ling`; the implementing step then **forks** over those lings (batch size 1), before judging and reviewing. When judging or reviewing fails, the ritual loops back to `strategizing` with the failure feedback so War inserts targeted pending fix lings, and `implementing` executes only the new pending lings while skipping already-completed ones.

**Steps:** strategizing → implementing (fork over lings) → judging → reviewing

### merge-worktree

Lands a sealed edict's worktree as a single squash commit into the blessed branch. Triggered by the `seal_granted` event for the ruler's seal; the forge resolves any conflicts. Before running `landing`, `background` enforces three guards:

- `the edict branch exists` — confirms the edict's branch is present.
- `a lock on the blessed branch` — acquires the lock so landings serialize cleanly.
- `a clear working directory` — checks a fresh status of the root working tree and fails immediately before any rebase or squash-merge runs if uncommitted changes are present, without mutating the tree.

**Steps:** landing

### dawn-audience

The startup ritual. It pings the model, checks sandbox health, checks for Asimi updates, has War condense the state of the three realms into a short briefing, and finally has the secretary present that briefing and request zhengming for the next step. Contains system steps (no minister) for sandbox and version checks.

**Steps:** ping-model → check-sandbox → check-asimi-version → summarize → next

### clean-slate

Reviews all uncommitted changes (staged and unstaged), splits them into logical commits, determines if any should amend HEAD, and links commits to edicts for the seal chain. War surveys the changes and produces a commit plan; the secretary executes the commits.

**Steps:** survey → commit

### fix-lint

Fixes linter errors in parallel using fork/join. The forge runs the linter and parses its output into a JSON list of files with errors; the `fix-all-files` step forks over that list (batch size 5), fixing and verifying each file.

**Steps:** lint → fix-all-files (fork) → commit-all

### project-init

Initializes a project for Asimi. The forge customizes infrastructure templates (Justfile, Dockerfile, bashrc, asimi.conf, AGENTS.md) for the detected language. The judge verifies the sandbox is operational (must return Linux from `uname -a`). The chancellor reviews the infrastructure files for quality and seals the review. Accepts optional `clearMode` and `agentsFile` inputs.

**Steps:** establish-infrastructure → sandbox-ready → chancellor-reviews

### review-contribution

Reviews a foreign contributor's GitHub pull request without checking out or executing untrusted foreign code. Fetches PR metadata (including `headRefOid`) and diff once in `background` via `gh pr view` and `gh pr diff` (using the required `pr` input — PR number, URL, or branch). The judge checks correctness, test coverage, and build/config safety; the chancellor reviews against the Imperial Code and precedents; both separate diff-hunk inline comments from broader summary findings. The secretary synthesizes both reports and posts the review atomically via `gh api repos/{owner}/{repo}/pulls/<number>/reviews` with inline line comments and `APPROVE` (only if both pass) or `REQUEST_CHANGES` (otherwise), folding rejected coordinates into the summary on HTTP 422 or falling back to `gh pr review`, and leaving merging to the ruler.

**Steps:** judging → censoring → posting

---

## See Also

- [builtin_rituals.yaml](../../court/builtin_rituals.yaml) — Reference implementation of all built-in rituals
- [Edicts](./court_guide.md#edicts) — How edicts flow through the seal chain
- [The Three Realms](./the_three_realms.md) — Understanding 天, 地, and 人
