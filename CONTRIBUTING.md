# Contributing to Asimi

Asimi is a court that writes software. This guide tells you how to bring work to
it, and what it will expect of you.

New here? Read [The Ruler's Guide](intent/guides/ruler/) first. It explains the
court in plain terms. Come back when you have the shape of it.

## The shift you are walking into

Producing a plausible contribution is now cheap. Deciding whether it is *wanted*
is not.

In Asimi this is written into the architecture. The court will happily generate
more code than any person can read. So the scarce resource is not output — it is
judgment.

Two consequences follow, and they are the whole of this document:

1. **Accountability rests with people, not tools.** You stand behind what you
   send, however it was produced.
2. **Human attention is the thing the court exists to protect.** Machine review
   is free here. A person's seal is not.

## The one rule

**Review your own contribution before you ask anyone else to.**

That includes code, commit messages, documentation, and bug reports. Curation of
machine-generated material is part of the work, not an optional extra.
Read your own diff first, whether you or your agent wrote it, and remove anything that can go.

You should be able to explain **every line you changed**. If a reviewer asks why
a line is there, "the model wrote it" is not an answer — it is a confession.

This is not a formality. It is the only thing separating a contribution from
toil dropped on someone else's desk.

## Where the human gates are

The court separates the work of producing from the work of judging, and it does
so with names. Three gates, each held by a different hand:

| Gate | Who | Certifies | Machine or person |
|------|-----|-----------|-------------------|
| **Judge's Seal** | Judge | The tests pass — the change is sound | machine |
| **Chancellor's Seal** | Chancellor | The change obeys the Imperial Code (`AGENTS.md`) | machine |
| **Ruler's Seal** | the Ruler | The change is *willed* — a person authorizes it | **person** |

A change that clears the first two gates has been weighed. It has not been
*wanted*. Only the Ruler's Seal makes it law.

There is a matching gate earlier in the process, on **intent**: before any code
exists, a person approves what the work is even about. That is the gate your bug
report or feature request walks through.

The order is not arbitrary. Each gate reasons about a different question, and
reviewing a moving target wastes the scarcest thing in the building. See
[The Seal Chain](intent/guides/ruler/src/court/seal-chain.md).

You will not generally hold any of these seals. Hold up your end anyway — the
court is only as honest as what is fed into it.

## Two ways to contribute

### Bring intent

Issues are the front door. A good issue is worth more than a mediocre patch.

- **Report a bug.** State what you observed, what you expected, and how to
  reproduce it. Say why it matters: who is hurt by it, how often, how badly. A
  bug with no stated impact is a hypothesis, and the court has plenty.
- **Request a feature.** Say what problem you are actually trying to solve.
  Propose a shape if you have one, but do not pretend certainty you lack.

Ministers can read issues, and an edict may cite one (`owner/repo#N`), so a
well-written issue carries forward into the work almost verbatim. Write it for
the person who will read it in a month with no memory of you.

Not every issue deserves to be fixed. We would rather say so plainly than let it
sit.

### Bring code

Pull requests are welcome, with one condition: they arrive self-reviewed.

- Match the existing style. The binding rules are in [`AGENTS.md`](AGENTS.md) —
  read it before you write, not after.
- Keep the change focused. One concern per contribution.
- Say what it does and why, in your own words, at the top of the description.
- Mark rough work as rough: `WIP`, or "unreviewed draft, seeking direction". A
  question is a fine thing to send. An unreviewed wall is not.

A pull request that reads as machine output, unread by its author, may be closed
without review. Repeatedly doing so may get you barred from contributing.

## On using AI tools

Use them. They are genuinely powerful. Then take responsibility for what they
produce.

Specifically:

- **AI tools must not be listed as co-authors.** Accountability cannot be
  delegated to a tool — a tool cannot be asked why, cannot be corrected, and
  cannot be held to anything.
- **Self-review the output** as though a stranger wrote it — because effectively
  one did. It has no stake in this codebase and no memory of why it is shaped
  this way.
- **Curb the prose.** Machine-written descriptions run long and bury the point.
  A person summarizing their own change picks the load-bearing sentence.

A machine can write a coherent description. Only you can write an *honest* one.

## Commit messages

The format is fixed, and it is enforced: **`fix:`, `feat:`, or `chore:`, a short
description, ending with `e<edict>`** for the edict the work belongs to.

```
feat: <short description> e<N>
fix: <short description> e<N>
chore: <short description> e<N>
```

Lowercase after the colon, imperative description, one line, ending with the
edict the work belongs to. If you have no edict — an outside contribution, say —
say so and let the court sort it.

`AGENTS.md` is the single source of truth for this. If another document
disagrees with it, that document is wrong.

## Getting set up

Two tools are required: [Podman](https://podman.io/docs/installation) for the
sandbox, and [Just](https://github.com/casey/just) for the recipes.

```bash
gh repo fork afittestide/asimi --clone
cd asimi
just bootstrap          # goimports, govulncheck, and the C headers a tagless build needs
just build              # build the binary
just build-sandbox      # build the sandbox image
just test               # run the suite
```

`just` with no arguments lists every recipe. The ones you will reach for:

| Recipe | What it does |
|--------|--------------|
| `just test` | Full suite; output tees to `heaven/tests/` |
| `just lint` | Linting |
| `just fmt` | Format |
| `just test-race` | Race detector (default scope `./court/`) |
| `just test-intent` | Gherkin/BDD scenarios from `intent/gherkin/` |
| `just test-diagnose` | A serial, uncached run for chasing a hang |
| `just get-vuln` | Vulnerability scan into `heaven/vulns/` |
| `just serve-book ruler` | Serve the Ruler's Guide with live reload |

Builds use `-tags containers_image_openpgp`. A bare `go install .` without the
tag instead links `libgpgme` and `libbtrfs`; `just bootstrap` installs those on
Debian/Ubuntu.

## Where things live

The repository is arranged in three realms, and knowing which one you are
touching tells you which rules apply.

| Realm | Path | Holds |
|-------|------|-------|
| **Intent** | `intent/` | What the court means — docs, tests-as-intent, letters, issues |
| **Earth** | the working tree | What the court has built — code, config, scripts |
| **Heaven** | `heaven/` | What the court has observed — test output, CI runs, logs, vulnerability scans |

Within `intent/`:

- `intent/docs/` — architecture, protocol, security, roadmap
- `intent/guides/` — the guide books, maintained with `mdbook`
- `intent/gherkin/` — behavioural scenarios
- `intent/letters/` — cross-court correspondence, with YAML front matter
- `intent/issues/` — a local mirror of the GitHub issue tracker

Earth also has staging states, which the court names: the **Capital** (committed,
unpushed), the **Middle Kingdom** (staged), and the **Borderlands** (unstaged).
The distinction matters at seal time. See
[The Three Realms](intent/docs/the_three_realms.md).

## Project conventions

The full list lives in [`AGENTS.md`](AGENTS.md). The ones most often broken:

- **Keep it flat.** Do not add directories or files without need. This is a
  deliberate constraint, not an oversight.
- **No wrappers.** If a thin abstraction is not pulling weight, delete it.
- **Few test files.** Do not start a new test file when an existing one can host
  the test.
- **Idiomatic Go.** Simple, direct, short names, comments only where the code is
  not obvious on its own.
- **No build tags.**

## Tests

Tests are intent made executable. A change without a way to verify it is a
change the court cannot seal.

- Put new tests in the existing file that fits, not a new one.
- Behavioural scenarios go in `intent/gherkin/`.
- `just test` must pass before you ask for review. Not "mostly passes" — passes.

## Ask, do not guess

If a requirement is ambiguous, stop and ask. The court calls this *rectification
of names*: proceed on a guess and you are building the wrong thing, beautifully.

The same applies to your contribution. Stuck on direction? Say so in the issue
or the pull request. "I got stuck here, how would you proceed?" is a welcome
message. A confident wrong answer is not.

## What review looks like

You will get a real answer, eventually — this is a small project with one person
holding the final seal.

You may also get a fast "no". A closed contribution is not a verdict on you; it
is usually a statement about scope, timing, or fit with the vision. The court
would rather be honest early than polite and slow.

If a contribution is not self-reviewed, expect it to be closed unread.

## Sources

This guide follows the spirit of the Go project's policy for contributions in
the LLM era, adapted to a court that already separates producing from judging:
[Go Contributions in the LLM Era](https://go.dev/blog/llm-era).

It agrees with, among others, [Flutter's AI contribution policy](https://github.com/flutter/flutter/blob/master/CONTRIBUTING.ai.md),
the [LLVM AI Tool Use Policy](https://llvm.org/docs/AIToolPolicy.html), and the
[Bytecode Alliance AI Tool Use Policy](https://github.com/bytecodealliance/governance/blob/main/AI_TOOL_POLICY.md).
