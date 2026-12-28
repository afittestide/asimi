# Sandbox image scope: "<username>/<origin repo basename>", mirroring the
# runner's slug (internal/repo/repo.go). The origin owner is dropped and the
# verified local user replaces it. Inside the sandbox this resolves as
# root/<repo>, so recipes that count on it must run on the host (host-only).
project_name := `user=$(id -un | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9]+/-/g; s/^-+//; s/-+$//'); url=$(git config --get remote.origin.url 2>/dev/null | sed -E 's/\.git$//; s/\/+$//'); [ -n "$url" ] || url=$PWD; repo=$(basename "$url" | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9]+/-/g; s/^-+//; s/-+$//'); printf '%s/%s' "$user" "$repo"`
now := `date +%Y%m%d_%H-%M-%S`

# The containers_image_openpgp build tag, stated once for every go invocation
# in this Justfile. An inherited GOFLAGS (the host's -p=2 throttle in .envrc)
# must survive the export, so the tag is appended rather than replacing it.
go_build_tags := "-tags=containers_image_openpgp"
export GOFLAGS := if env("GOFLAGS", "") == "" { go_build_tags } else { env("GOFLAGS") + " " + go_build_tags }

# List all available recipes
default:
    @just --list

# Install dependencies
install:
    go mod download
    go mod vendor

# Build the binary
build:
    go build -o asimi .


# Recipe: build the latest asimi for linux, then hand it to Harbor
hello-harbor *args:
    #!/usr/bin/env bash
    set -euo pipefail
    CGO_ENABLED=0 GOOS=linux go build -o asimi_linux .
    ROOT="$(pwd)"
    BIN="${ROOT}/asimi_linux"
    echo "==> linux binary: ${BIN}"
    file "${BIN}"
    echo "==> running harbor hello-world trial against ${BIN}"
    cd "${HARBOR_DIR:-../harbor}"
    echo "==> harbor: $(uv run which harbor) ($(uv run harbor --version))"
    uv run harbor run \
        -p examples/tasks/hello-world \
        -a asimi \
        -o "${ROOT}/jobs" \
        --model "openai/deepseek-v4.1-flash" \
        --ak "local_binary=${BIN}" \
        --ak "OPENAI_API_KEY=${OPENAI_API_KEY}" \
        --ak "OPENAI_BASE_URL=${OPENAI_BASE_URL}" \
        {{args}} 2>&1
    echo "<== results written to ${ROOT}/jobs"

# Fetch failed CI runs since the last success, with their entire logs, to heaven/runs.
get-runs:
    #!/usr/bin/env bash
    set -euo pipefail
    # gh is the instrument; a missing one is a hard failure, not an empty
    # success — the Judge must never mistake "no runs" for "tool absent".
    if ! command -v gh >/dev/null 2>&1; then
        echo "ERROR: gh (GitHub CLI) is not installed or not on PATH." >&2
        exit 1
    fi
    if ! gh auth status >/dev/null 2>&1; then
        echo "ERROR: gh is not authenticated. Run 'gh auth login' first." >&2
        exit 1
    fi

    dest="heaven/runs"
    mkdir -p "$dest"

    echo "==> listing runs (all workflows, all branches)"
    # Newest-first. Walking from the top, runs before the first success are
    # newer than it and in scope; the first success is the cutoff; everything
    # after is ignored. A run still in progress is neither. gh --jq is embedded
    # gojq, so this needs no external jq/python.
    ids="$(gh run list --limit 300 \
        --json databaseId,conclusion,status \
        --jq 'reduce .[] as $r ({cut: false, ids: []};
                if .cut then .
                elif ($r.conclusion == "success") then .cut = true
                elif ($r.conclusion == "failure" and $r.status == "completed")
                  then .ids += [$r.databaseId]
                else . end)
              | .ids[]')"

    if [ -z "$ids" ]; then
        echo "==> no failed runs since the last success; nothing to fetch"
        exit 0
    fi

    count="$(printf '%s\n' "$ids" | grep -c .)"
    echo "==> ${count} failed run(s) to fetch"
    printf '%s\n' "$ids" | while IFS= read -r id; do
        [ -z "$id" ] && continue
        dir="$dest/$id"
        if [ -f "$dir/run.json" ]; then
            echo "==> skip run $id (already fetched)"
            continue
        fi
        echo "==> fetching run $id"
        mkdir -p "$dir"
        gh run view "$id" \
            --json databaseId,displayTitle,name,number,attempt,workflowName,workflowDatabaseId,event,headBranch,headSha,status,conclusion,createdAt,startedAt,updatedAt,url \
            > "$dir/run.json"
        # One full log per job. Job names may contain spaces or slashes, so slug
        # them to a filesystem-safe name and prefix the job id for uniqueness.
        gh run view "$id" --json jobs \
            --jq '.jobs[] | [.databaseId, .name] | @tsv' \
        | while IFS=$'\t' read -r jobid jobname; do
            [ -z "$jobid" ] && continue
            safe="$(printf '%s' "$jobname" | tr -c '[:alnum:]._-' '_')"
            if ! gh run view "$id" --job "$jobid" --log > "$dir/${jobid}-${safe}.log" 2>/dev/null; then
                echo "WARN: could not fetch log for job $jobid ($jobname)" >&2
            fi
        done
    done
    echo "==> done; artifacts in $dest"

# Run with debug logging
run:
    pkill -9 asimi || true
    rm -f asimi.log asimi-daemon.log
    go build .
    ./asimi --debug

# Run the test suite, tee-ing output to `./heaven/tests/test-<datetime>.out`
test:
    #!/usr/bin/env bash
    set -euo pipefail
    export outfile="heaven/tests/test-{{now}}.out"
    mkdir -p $(dirname $outfile) 
    echo ">>> storing test output to $outfile"
    go test -v -timeout 5m ./... 2>&1 | tee $outfile
    [ -n "${CI:-}" ] && just test-race
    # The shell runners' shared state is driven from several goroutines, and
    # test-race's ./court/ default never reaches that package. Run its scoped
    # race gate every time; it is a few seconds and it caught the progress
    # throttle race that no other gate could see.
    just test-race-runners
    echo "<<< test output stored to $outfile"

# Diagnose a hang: run the suite serially (-p 1, no test cache) and, on
# timeout, preserve the goroutine dump and the SQLite sidecar/LOCK state of any
# database the failing test touched. Motivated by CI runs #293/#294: three
# distinct tests hung in exec/SQLite waits, none reproduced locally. This
# recipe converts the anomaly into evidence instead of guessing.
test-diagnose:
    #!/usr/bin/env bash
    set -uo pipefail
    stamp="{{now}}"
    dir="heaven/runs/diagnose-$stamp"
    mkdir -p "$dir"
    echo ">>> diagnosing; artifacts to $dir"
    # -p 1 serializes packages; -count=1 defeats the test cache so every test
    # actually runs. A serial run isolates inter-test HOME/SQLite contention.
    set +e
    go test -count=1 -p 1 -timeout 5m ./... > "$dir/go-test.out" 2>&1
    rc=$?
    set -e
    if [ $rc -ne 0 ]; then
      echo "=== go test exited $rc; preserving artifacts ==="
      # Goroutine dumps are already in the output (Go prints them on the
      # watchdog panic). Surface the hung test and its stack for triage.
      grep -nE 'panic: test timed out|^[[:space:]]+[A-Za-z].*\([0-9]+(m|s)\)' "$dir/go-test.out" || true
      # Preserve any SQLite database + WAL/SHM/LOCK sidecars a test left in the
      # temp-dir fallback, the shared path that 124 HOME-mutating tests hit.
      tmpdb="${TMPDIR:-/tmp}/asimi"
      if [ -d "$tmpdb" ]; then
        cp -a "$tmpdb" "$dir/asimi-tmpdb" 2>/dev/null || true
        ls -la "$dir/asimi-tmpdb" > "$dir/asimi-tmpdb.state" 2>&1 || true
        lsof +D "$tmpdb" > "$dir/asimi-tmpdb.lsof" 2>&1 || true
      fi
      # Snapshot any stray sqlite artifacts in the working tree too.
      find . -name '*.sqlite*' -o -name '*-wal' -o -name '*-shm' 2>/dev/null | head -50 > "$dir/sqlite-artifacts.txt" || true
      echo "=== artifacts in $dir ==="
      ls -la "$dir"
      exit $rc
    fi
    echo "<<< serial suite passed; no hang to diagnose ($dir/go-test.out)"

# Run tests under the race detector, tee-ing output to `./heaven/tests/test-race-<datetime>.out`
test-race *packages="./court/":
    #!/usr/bin/env bash
    set -o pipefail
    go test -race -parallel 1 -timeout 10m {{packages}} | tee "heaven/tests/test-race-{{now}}.out"

# Race-check the shell runners. Shared output throttles and shared worker
# state are driven from several goroutines here, and test-race's ./court/
# default never enters this package. Scoped to the host wrapper and progress
# streaming: the podman mock server has pre-existing net/http races of its
# own (present before e1112) that would drown this signal.
test-race-runners:
    #!/usr/bin/env bash
    set -o pipefail
    go test -race -parallel 1 -timeout 10m \
        -run 'TestProgress|TestHostRunner' ./internal/runners/ \
        | tee "heaven/tests/test-race-runners-{{now}}.out"

# Run performance benchmarks and guardrail tests
test-performance:
    go test -run TestSchedulerConcurrencyGuardrail -timeout 30s ./internal/runners/
    go test -bench BenchmarkScheduler -benchmem -run '^$' -timeout 5m ./internal/runners/

# Run tests with coverage
test-coverage:
    go test -v -coverprofile=coverage.out ./...
    go tool cover -html=coverage.out -o coverage.html

# Run intent/gherkin BDD scenarios
test-intent:
    go test -mod=mod -run TestIntentGherkin -timeout 30s .

# Serve a guide book with live reload (mdbook serve intent/guides/<name>), e.g. `just serve-book ruler`
serve-book name:
    mdbook serve intent/guides/{{name}}

# Run the terminal-bench activation E2E test with a real LLM.
# Requires CI=1, LLM_E2E=1, and a provider API key in the environment
# (ANTHROPIC_API_KEY, OPENROUTER_API_KEY, or OPENAI_API_KEY).
# Uses whatever model/provider the caller has configured (config, ASIMI_MODEL,
# ASIMI_PROVIDER) — the test does not force a model.
test-atif:
    CI=1 go test -run TestActivation_ATIF_E2E -timeout 20m -v .

# Run linting
lint:
    go vet ./...

# Format code
fmt:
    go fmt ./...
    goimports -w .

# Freeze the log files to `./heaven/logs/asimi[-deamon]-<datetime>.log`
freeze-logs:
    mkdir -p heaven/logs
    cp asimi.log heaven/logs/asimi-{{now}}.log
    cp asimi-daemon.log heaven/logs/asimi-daemon-{{now}}.log

# Start neovim with the asimi plugin loaded (interactive dev session)
nvim:
    nvim -u nvim/tests/dev_init.lua

# Clean build artifacts
clean:
    rm -f asimi
    rm -f coverage.out coverage.html
    rm -f asimi.log
    rm -rf test_tmp
    rm -rf profiles

# Remove edict worktrees whose branch has nothing left to land, and their
# asimi/* branches. Scoped to asimi/* : other local branches (adk, shifu, ...)
# are the ruler's and are never touched. A branch with unlanded work is left
# alone, and a dirty worktree is skipped (the git shim forbids force flags,
# Li 礼), so resolve those by hand.
prune-branches:
    #!/usr/bin/env bash
    set -euo pipefail
    # The merge target: local main/master, then origin/HEAD when it names a
    # locally valid branch (origin/HEAD may point at a remote-only branch such
    # as dev, which would make `branch --merged` fail).
    #
    # This precedence deliberately differs from worktree.DefaultBranch, which
    # prefers the root's checked-out branch first: that function's target must
    # be the branch the seal actually commits into, whereas this recipe prunes
    # in bulk and a checked-out side branch is not the land target. Ruler-ruled
    # 2026-10-21; documented here so the divergence reads as intent.
    default=""
    for cand in main master; do
        if git rev-parse --verify --quiet "refs/heads/${cand}" >/dev/null; then
            default="${cand}"
            break
        fi
    done
    if [ -z "${default}" ]; then
        cand="$(git symbolic-ref --short refs/remotes/origin/HEAD 2>/dev/null | sed 's#^origin/##' || true)"
        if [ -n "${cand}" ] && git rev-parse --verify --quiet "refs/heads/${cand}" >/dev/null; then
            default="${cand}"
        fi
    fi
    default="${default:-main}"
    default_tree="$(git rev-parse "${default}^{tree}")"
    current="$(git rev-parse --abbrev-ref HEAD)"

    # A branch is subsumed when nothing of it is left to land into the target.
    # Two cases: it is an ancestor of the target (fast-forward/true merge), or
    # the Court's squash-merge already landed its content. The latter is why
    # ancestry alone is not enough: SquashMergeToDefault rebases the branch onto
    # the target first, leaving a DESCENDANT of the target with no ancestral
    # relation, so `branch --merged` never lists it. Instead, ask what merging
    # the branch would change: if the merged tree is identical to the target's
    # tree, the branch adds nothing. Read-only introspection only (merge-tree
    # writes loose objects, no refs).
    subsumed() {
        local branch="$1" mt tree
        if git merge-base --is-ancestor "${branch}" "${default}"; then
            return 0
        fi
        if mt="$(git merge-tree --write-tree "${default}" "${branch}" 2>/dev/null)"; then
            tree="$(git rev-parse "${mt%%$'\n'*}^{tree}" 2>/dev/null || true)"
            [ -n "${tree}" ] && [ "${tree}" = "${default_tree}" ]
            return
        fi
        return 1
    }

    echo "==> pruning asimi/* worktrees subsumed by ${default} (current: ${current})"
    # Clear metadata for worktrees whose directories are already gone.
    git worktree prune
    git branch --list 'asimi/*' --format='%(refname:short)' | while read -r branch; do
        [ -z "${branch}" ] && continue
        [ "${branch}" = "${current}" ] && continue
        if ! subsumed "${branch}"; then
            echo "keep ${branch}: still has work to land into ${default}"
            continue
        fi
        # Resolve the branch's worktree, if it has one, and remove it first.
        wt="$(git worktree list --porcelain | awk -v ref="refs/heads/${branch}" \
            '$1=="worktree"{w=$2} $1=="branch"&&$2==ref{print w}')"
        if [ -n "${wt}" ]; then
            if git worktree remove "${wt}"; then
                echo "removed worktree ${wt}"
            else
                echo "SKIP ${branch}: worktree ${wt} is not clean; remove it by hand" >&2
                continue
            fi
        fi
        # Ancestry-merged branches go through `branch -d` (the shim permits -d
        # and it re-checks the merge). A squash-subsumed descendant is not an
        # ancestor, so `branch -d` would refuse it; retire its ref with the same
        # plumbing worktree.Remove uses, gated on the identical-tree proof above.
        if git merge-base --is-ancestor "${branch}" "${default}"; then
            git branch -d "${branch}"
        else
            git update-ref -d "refs/heads/${branch}"
            echo "deleted squash-subsumed branch ${branch}"
        fi
    done
    git worktree prune

# Reclaim everything the court can regenerate and nothing it cannot: the
# regenerable build output (via `clean`, plus `asimi_linux` and `dist/`), the
# dead worktrees and asimi/* branches (via `prune-branches`), and the shared
# project Go build cache at .gocache. Host-only: it mutates the repository tree
# and worktrees. Never touches heaven/, intent/, agent transcripts, or tracked
# files, and never runs `git clean` or a force flag.
prune:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ -n "${container:-}" ]; then
        echo "ERROR: prune must run on the host, not in the sandbox." >&2
        echo "       It mutates the repository tree and worktrees and clears the shared host Go cache." >&2
        exit 1
    fi
    # The shared cache lives at the MAIN project root (.git lives there), even
    # when prune is run from an edict worktree.
    root="$(cd "$(git rev-parse --git-common-dir)/.." && pwd)"
    cache="${root}/.gocache"
    report() {
        for p in "$@"; do
            [ -e "$p" ] && echo "    $(du -sh "$p" 2>/dev/null | awk '{print $1}')  ${p}"
        done
        return 0
    }
    echo "==> reclaiming build output (clean's files, asimi_linux, dist/)"
    report asimi coverage.out coverage.html asimi.log test_tmp profiles asimi_linux dist
    just clean
    rm -f asimi_linux
    rm -rf dist
    echo "==> reclaiming dead worktrees and asimi/* branches"
    just prune-branches
    echo "==> clearing the project Go build cache ${cache} (all-or-nothing; the next build is cold)"
    report "${cache}"
    mkdir -p "${cache}"
    GOCACHE="${cache}" go clean -cache
    echo "==> prune complete"

# Install development tools
bootstrap:
    #!/usr/bin/env bash
    set -euo pipefail
    go install golang.org/x/tools/cmd/goimports@latest
    go install golang.org/x/vuln/cmd/govulncheck@latest
    go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10
    go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1
    @command -v protoc > /dev/null 2>&1 || \
        echo "WARNING: protoc is not installed; 'just proto' will fail. Install it (e.g. apt-get install protobuf-compiler)." >&2

# Regenerate the archive protobuf/gRPC code from archive/v1/archive.proto.
# The generated files are committed: this repo builds offline from vendor/.
proto:
    #!/usr/bin/env bash
    set -euo pipefail
    for tool in protoc protoc-gen-go protoc-gen-go-grpc; do
        if ! command -v "$tool" > /dev/null 2>&1; then
            echo "ERROR: $tool is not installed. Run 'just bootstrap' first." >&2
            exit 1
        fi
    done
    protoc -I archive/v1 \
        --go_out=. --go_opt=module=github.com/afittestide/asimi \
        --go-grpc_out=. --go-grpc_opt=module=github.com/afittestide/asimi \
        archive/v1/archive.proto
    echo "==> regenerated archive/v1/archive.pb.go and archive/v1/archive_grpc.pb.go"

    # gopls serves this repository's `gopls mcp` stdio MCP server
    # (.agents/asimi.conf). It is PINNED: an unpinned tool would drift with the
    # Go module graph between image builds, and the MCP child is spawned inside
    # the sandbox from /go/bin (edict 1166).
    go install golang.org/x/tools/gopls@v0.24.0

    # ht-mcp is the headless-terminal MCP server (memextech/ht-mcp, Rust). It is
    # not a Go module, so it comes from the project's pinned GitHub release
    # binary; both platform artifacts are covered and every download is checked
    # against the release's published sha256 (edict 1166).
    ht_mcp_version="v0.1.3"
    case "$(uname -s)-$(uname -m)" in
        Linux-aarch64)  ht_mcp_asset="ht-mcp-aarch64-unknown-linux-gnu" ;;
        Linux-x86_64)   ht_mcp_asset="ht-mcp-x86_64-unknown-linux-gnu" ;;
        Darwin-arm64)   ht_mcp_asset="ht-mcp-aarch64-apple-darwin" ;;
        Darwin-x86_64)  ht_mcp_asset="ht-mcp-x86_64-apple-darwin" ;;
        *)              ht_mcp_asset="" ;;
    esac
    if [ -n "$ht_mcp_asset" ]; then
        ht_mcp_base="https://github.com/memextech/ht-mcp/releases/download/${ht_mcp_version}"
        gobin="$(go env GOBIN)"
        [ -n "$gobin" ] || gobin="$(go env GOPATH)/bin"
        mkdir -p "$gobin"
        tmp="$(mktemp -d)"
        trap 'rm -rf "$tmp"' EXIT
        curl -fsSL -o "$tmp/ht-mcp" "$ht_mcp_base/$ht_mcp_asset"
        curl -fsSL -o "$tmp/ht-mcp.sha256" "$ht_mcp_base/$ht_mcp_asset.sha256"
        want="$(awk '{print $1}' "$tmp/ht-mcp.sha256")"
        if command -v sha256sum >/dev/null 2>&1; then
            got="$(sha256sum "$tmp/ht-mcp" | awk '{print $1}')"
        else
            got="$(shasum -a 256 "$tmp/ht-mcp" | awk '{print $1}')"
        fi
        if [ "$want" != "$got" ]; then
            echo "ERROR: ht-mcp checksum mismatch (want $want, got $got)" >&2
            exit 1
        fi
        install -m 0755 "$tmp/ht-mcp" "$gobin/ht-mcp"
    else
        echo "==> ht-mcp: no release asset for $(uname -s)-$(uname -m); skipping"
    fi

    # Building without the containers_image_openpgp tag links cgo gpgme and the
    # btrfs graphdriver, so a plain `go install .` needs headers a fresh machine
    # lacks. Debian/Ubuntu only; elsewhere the tag or the sandbox image is used.
    if ! command -v apt-get >/dev/null 2>&1; then
        echo "==> no apt-get; skipping system packages"
        exit 0
    fi

    # The sandbox image runs this recipe as root with its apt lists removed, so
    # sudo must stay optional and an already-installed package must not shell
    # out to apt at all — that would need a network update mid-build.
    sudo=""
    if [ "$(id -u)" -ne 0 ]; then
        if ! command -v sudo >/dev/null 2>&1; then
            echo "ERROR: need root or sudo to install system packages." >&2
            exit 1
        fi
        sudo="sudo"
    fi

    missing=""
    for pkg in libgpgme-dev libbtrfs-dev pkg-config; do
        dpkg-query -W -f='${Status}' "$pkg" 2>/dev/null | grep -q "install ok installed" \
            || missing="$missing $pkg"
    done
    if [ -z "$missing" ]; then
        echo "==> system packages already installed"
        exit 0
    fi

    $sudo apt-get update
    # shellcheck disable=SC2086 # $missing is a package list meant to split
    $sudo apt-get install -y $missing

# Run vulnerability scanning, save output to ./heaven/vulns/<tool>-<datetime>.out
get-vuln:
    #!/usr/bin/env bash
    set -o pipefail
    tool="govulncheck"
    if ! command -v "$tool" > /dev/null 2>&1; then
        echo "ERROR: $tool is not installed. Run 'just bootstrap' first."
        exit 1
    fi
    allowlist="security/vuln-allowlist.txt"
    report_dir="heaven/vulns"
    mkdir -p "$report_dir"
    report="$report_dir/${tool}-{{now}}.out"
    go build -o /tmp/asimi-vuln .
    out=$("$tool" -mode=binary /tmp/asimi-vuln 2>&1)
    status=$?
    rm -f /tmp/asimi-vuln
    printf '%s\n' "$out" > "$report"
    echo "==> report saved to $report"
    if [ "$status" -eq 0 ]; then
        echo "$out"
        exit 0
    fi
    # Collect accepted IDs (one per line, '#' comments ignored).
    accepted=""
    if [ -f "$allowlist" ]; then
        accepted=$(grep -v '^[[:space:]]*#' "$allowlist" | grep -v '^[[:space:]]*$' || true)
    fi
    # Find the vulnerability IDs the scan actually reported.
    found=$(echo "$out" | grep -oE 'GO-[0-9]{4}-[0-9]+' | sort -u)
    unaccepted=""
    for id in $found; do
        if ! echo "$accepted" | grep -qx "$id"; then
            unaccepted="$unaccepted $id"
        fi
    done
    # A stale allowlist entry (no longer reported) is also a failure: it means
    # the acceptance should be re-reviewed. But it does not block the release.
    stale=""
    for id in $accepted; do
        if ! echo "$found" | grep -qx "$id"; then
            stale="$stale $id"
        fi
    done
    echo "$out"
    echo
    if [ -n "$unaccepted" ]; then
        echo "VULN GATE FAILED: unaccepted vulnerabilities:$unaccepted"
        echo "Fix them, or add a justified entry to $allowlist (see intent/docs/security.md)."
        echo "report saved to $report"
        exit 1
    fi
    if [ -n "$stale" ]; then
        echo "NOTE: allowlist entries no longer reported (re-review and remove):$stale"
    fi
    echo "VULN GATE PASSED: all reported findings are accepted in $allowlist."

# Init and start the podman machine 
init-podman: host-only
    podman machine init --disk-size 30 --memory 8192 >/dev/null 2>&1 || true
    podman machine start >/dev/null 2>&1 || true
# Fail fast with a clear error when run inside the sandbox: the sandbox's
# user is root, so project_name resolves differently there (root/<repo> vs
# <username>/<repo> on the host), and podman cannot reach the host machine.
host-only:
    #!/usr/bin/env bash
    if [ -n "${container:-}" ]; then
        echo "ERROR: this recipe must run on the host, not in the sandbox." >&2
        echo "       project_name is user-scoped ('$(id -un)/<repo>') and the sandbox user is root," >&2
        echo "       so building here tags an image the runner will never look for." >&2
        exit 1
    fi

# Build the sandbox container.
build-sandbox: init-podman
    podman builder prune -f >/dev/null 2>&1 || true
    podman build -t localhost/asimi/sandbox/{{project_name}}:latest -f .agents/sandbox/Dockerfile .

# Clean up the sandbox container
clean-sandbox: host-only
    podman rmi localhost/asimi/sandbox/{{project_name}}:latest

# INTERIM clearing tool — NOT the remedy for the zombie leak. The structural
# fix is letter 0008's reaping PID 1
# (intent/letters/0008-sandbox-pid1-does-not-reap-zombies.md); this recipe only
# clears containers that are already wedged.
#
# Distinct from clean-sandbox (which removes only the IMAGE, leaving every
# container behind) and from the startup janitor (which reaps only containers
# whose owner PID is provably dead). This stops and removes EVERY sandbox
# container of this project, including ones a live daemon still holds — that is
# the point: a container wedged while its owner still holds it (unreaped MCP
# children reparented to PID 1) is unreachable by either.
#
# Selection mirrors internal/runners and is fail-safe against other projects,
# which share the host daemon:
#   - the label is authoritative: a container labeled asimi.project=<slug> is
#     selected, and one labeled with any other value is never selected;
#   - the name fallback applies ONLY to containers with no asimi.project label,
#     and only when the whole name is asimi-shell-<slug>-<numeric id> or
#     asimi-shell-<slug>-e<digits> (internal/runners/podman.go:79).
# The anchored identifier form is what keeps sibling slugs apart: '-' separates
# and may also appear inside a slug, so the prefix asimi-shell-daonb-asimi-
# would also prefix-match project daonb/asimi-cli's container
# asimi-shell-daonb-asimi-cli-e1.
#
# Stop and remove every sandbox container for this project.
stop-sandbox: host-only
    #!/usr/bin/env bash
    set -euo pipefail
    proj="{{project_name}}"
    slug="${proj//\//-}"
    label="asimi.project=${slug}"
    prefix="asimi-shell-${slug}-"
    # Whole-name anchor over the identifier forms the runner mints: a numeric
    # connection id or e<digits> for a per-edict container. A foreign project
    # whose slug merely extends ours is rejected here.
    name_re="^${prefix}([0-9]+|e[0-9]+)$"

    # Two listings, each in its OWN command substitution: with two commands in
    # one $(), `set -e` does not see the first failure and a dead podman would
    # be misreported as "no containers".
    #
    # -a/--all: a stopped container still holds its writable layer and anonymous
    # volumes (mirrors ListSandboxes' WithAll(true)), so listing only running
    # containers would miss half the reason this recipe exists.
    by_label="$(podman ps -a --filter "label=${label}" --format '{{ "{{" }}.ID{{ "}}" }}')"
    # The name fallback is constrained to containers with NO asimi.project
    # label, so a labeled foreign container can never enter through this path.
    by_name="$(podman ps -a --filter "label!=asimi.project" --format '{{ "{{" }}.ID{{ "}}" }} {{ "{{" }}.Names{{ "}}" }}' | awk -v re="${name_re}" '$2 ~ re { print $1 }')"

    # Assembled from those two results only: no podman call here, so no
    # unchecked failure can hide inside this substitution.
    ids="$(printf '%s\n%s\n' "${by_label}" "${by_name}" | sed '/^$/d' | sort -u)"

    if [ -z "${ids}" ]; then
        echo "No sandbox containers for ${slug}."
        exit 0
    fi

    echo "This stops and removes this project's sandbox containers (${slug}),"
    echo "including ones a live daemon still holds. clean-sandbox is the"
    echo "image-only sibling: it leaves containers behind."
    echo "Removing sandbox containers for ${slug}:"
    printf '%s\n' "${ids}" | sed 's/^/  /'

    failed=0
    while IFS= read -r id; do
        [ -n "${id}" ] || continue
        # Stop first, then remove with anonymous volumes. --force applies to the
        # removal of an id already resolved, never to the selection.
        #
        # A failed stop must not abandon the sweep: a single wedged container
        # refusing stop is the exact state being cleared, so the failure is
        # recorded, the removal is still attempted, and the loop continues.
        if ! podman stop "${id}" >/dev/null 2>&1; then
            echo "ERROR: failed to stop container ${id}" >&2
            failed=1
        fi
        if ! podman rm --force --volumes "${id}" >/dev/null; then
            echo "ERROR: failed to remove container ${id}" >&2
            failed=1
        fi
    done <<<"${ids}"

    if [ "${failed}" -ne 0 ]; then
        exit 1
    fi
    echo "Done. Rebuild the image with: just build-sandbox"

# Measure run_shell_command tool performance
measure:
    @echo "=== Measuring run_shell_command Tool Performance ==="
    @echo ""
    @echo "Sending performance test prompt to asimi..."
    @echo ""
    go run . -p 'Performance test: measure the run_shell_command tool overhead by executiing exactly 12 run_shell_command commands in a SINGLE function_calls block (all at once, not sequentially): 1. First command: date +%s%N, 2-11. Ten commands: : (colon command, does nothing), 12. Last command: date +%s%N. After receiving both the timestamps, calculates the per call overhead'
