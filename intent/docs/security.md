# Security

## Vulnerability scanning

The release gate runs `just get-vuln` (see `intent/docs/release-management.md`), which
builds the binary and runs `govulncheck -mode=binary` against it. The gate fails
the release if the scan reports any *new* reachable vulnerability.

Every run archives its full output under `heaven/vulns/` as
`<tool>-<datetime>.out` (e.g. `govulncheck-20261109T142655.out`). Reports are
append-only evidence — each run writes a new timestamped file and never
overwrites one — and `heaven/` is gitignored. Failed CI runs are a different
archive, fetched on demand by `just get-runs` into `heaven/runs/`.

### Accepted findings

A finding may be accepted only when it is present in `security/vuln-allowlist.txt`
with a written justification. The `just get-vuln` recipe subtracts the allowlist
from the scan output, so an accepted finding no longer fails the gate — but any
finding **not** on the allowlist, or any allowlist entry that stops matching,
is reported. This keeps the gate honest: it fails on the unknown, not on the
known-and-triaged.

An allowlist entry is a govulncheck vulnerability ID (e.g. `GO-2026-6911`) on
its own line; `#` starts a comment. **Do not** add an entry without a
justification in this document.

### GO-2026-6911 — `github.com/mark3labs/mcp-go` (accepted, still unfixed at e1156)

- **What it is**: SSRF and credential leak via unvalidated redirects and SSE
  endpoint origin in mcp-go's remote transports.
- **Re-review trigger fired (e1156)**: this section's standing condition was
  "re-review when bifrost next bumps mcp-go". Bifrost moved from v1.5.17 to
  v1.20.0 in e1156, and `github.com/mark3labs/mcp-go` moved with it — from
  v0.43.2 to **v1.5.0**, reached through the fork
  `github.com/maximhq/mcp-go v0.0.0-20261201222051-03f9d89f8289` that
  bifrost's own `go.mod` `replace` directive names. Asimi must repeat that
  `replace` in its own `go.mod`: replace directives are not transitive, and
  without it the build fails on `client.WithRequestClientCapabilities`.
- **Verdict: moved, but still vulnerable. Not a fix.** The fixed upstream
  release is `v1.5.1-0.20261109144041-2f5b9637ea84`, which adds
  `client/transport/redirect.go` with a `sameOriginRedirectPolicy` and routes
  the OAuth handler through `oauthRedirectPolicy`. The pinned fork has **no**
  `redirect.go`; its transports still build a bare `&http.Client{}` (no
  `CheckRedirect`) truncated at `client/transport/streamable_http.go:196`, and
  `NewStreamableHTTP` / `NewSSE` are present and reachable exactly as before.
  Its `git`-visible delta from v1.5.0 is body-close and retry-interval
  handling — nothing to do with redirects or origin validation.
- **Scanner blind spot this creates — state it plainly**: govulncheck no longer
  reports GO-2026-6911 for Asimi's binary. That is *not* evidence of a fix. The
  advisory is keyed to the module path `github.com/mark3labs/mcp-go`; the
  `replace` resolves the build to `github.com/maximhq/mcp-go`, which is absent
  from the vulnerability database, so the finding silently disappears from the
  scan (verified: a two-file probe importing `transport.NewStreamableHTTP`
  reports GO-2026-6911 against v1.5.0 and reports nothing with the `replace`
  applied). `just get-vuln` will therefore list GO-2026-6911 as a *stale*
  allowlist entry — a non-blocking note. The entry stays, because the
  vulnerability is present in the shipped code; retiring it would hide a live
  finding behind a renamed module. This is checkable from the repository:
  `go version -m <binary>` shows the `=>github.com/maximhq/mcp-go …` replace, and
  `go tool nm <binary> | grep 'transport.NewStreamableHTTP\|transport.NewSSE'`
  still finds both symbols in the built binary.
- **Where it comes from**: the module arrives transitively via Bifrost
  (`github.com/maximhq/bifrost/core/mcp` and `core/schemas`; `go mod why -m`
  confirms the chain). The vulnerable symbols are `transport.NewSSE`,
  `transport.NewStreamableHTTP` and the `transport.OAuthHandler` methods, which
  bifrost calls on its remote-MCP connection path.
- **Why it is accepted**: the vulnerable `transport.StreamableHTTP` code path in
  `mcp-go` is **not exercised by Asimi**. Asimi leaves
  `schemas.BifrostConfig.MCPConfig` nil in `court/llm_init.go` so Bifrost never
  auto-initializes an internal MCP client or bypasses Asimi's seal gate. Instead,
  Asimi enables Bifrost's `MCPManager` directly via `court/mcp` **strictly for
  `stdio` transport** (`schemas.MCPConnectionTypeSTDIO`). Any HTTP, SSE,
  Streamable-HTTP, or URL-based MCP server configuration is explicitly rejected
  both at config load and at bridge initialization in `court/mcp`, ensuring
  `transport.StreamableHTTP` is never instantiated or invoked. The honest basis
  for the acceptance is therefore "linked and reachable in the call graph, but
  never invoked because Asimi restricts MCP strictly to `stdio`", **not**
  "unreachable".
- **Residual risk & follow-up**: `stdio` remains the only permitted MCP
  transport, and that restriction is now the *sole* thing holding GO-2026-6911
  closed — the scan no longer watches the module. Enabling HTTP, SSE,
  Streamable-HTTP, or URL-based MCP servers (or wiring
  `schemas.BifrostConfig.MCPConfig`) would make the vulnerable
  `transport.StreamableHTTP` code path genuinely reachable with no gate left to
  notice. Re-review when bifrost's `replace` moves off this fork onto a release
  at or past `v1.5.1-0.20261109144041-2f5b9637ea84`; at that point the finding
  is genuinely fixed and the allowlist entry can be retired.

### GO-2026-5932 — retired

`GO-2026-5932` (`golang.org/x/crypto/openpgp`, accepted as unreachable) stopped
being reported by the scan at this dependency version and was removed from
`security/vuln-allowlist.txt`; a stale entry means the acceptance should be
re-reviewed, so it was retired rather than silently left in place.
