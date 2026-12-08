FROM <a debian 13 "trixie" base, slim if available>
# This is the pattern stamped into a new project, not this repository's image:
# the gcloud and gh apt repositories and every package only they needed were
# removed because they serve Asimi's own podman/Cloud Run work, not a fresh
# project. The base image above is deliberately a placeholder — the
# establish-infrastructure step replaces it with what the project needs.

# Bound Go build parallelism and runtime memory so concurrent edict rituals
# cannot OOM-kill the compiler in the ~2 GiB sandbox VM. Without these, cold
# parallel compilation of modernc.org/sqlite/libc produces `signal: killed`
# => `[build failed]`, which the swift-strike judge gate reads as a test failure.
ENV GOFLAGS=-p=2 \
    GOMAXPROCS=8 \
    GOMEMLIMIT=3000MiB

# Install common development tools and libraries
RUN apt-get update && apt-get install -y --no-install-recommends \
    git \
    curl \
    ripgrep \
    just && rm -rf /var/lib/apt/lists/*

COPY Justfile .
# Runs as root inside the container — bootstrap must NOT use sudo.
# Cache mounts keep the Go module and build caches OUT of the committed image
# layer: without them bootstrap bakes ~180 MB into the layer and a build on a
# nearly-full podman VM fails committing it with
#   unpacking failed ... /root/.cache/go-build/...: no space left on device
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    just bootstrap
# Asimi runtime — appended to /etc/bash.bashrc so the git shim and environment
# defaults are sourced by every interactive bash shell BEFORE /root/.bashrc,
# regardless of user customizations.
COPY .agents/sandbox/asimi_runtime.sh /tmp/asimi_runtime.sh
RUN cat /tmp/asimi_runtime.sh >> /etc/bash.bashrc && rm /tmp/asimi_runtime.sh

COPY .agents/sandbox/bashrc /root/.bashrc

# Default command: start a shell (bashrc handles startup tasks).
# NOTE: do NOT use exec-form ["just install && /bin/bash"] — exec form does not
# interpret `&&`, so the whole string would be execve'd as one literal binary
# name and fail. Host-side `just install` per worktree already covers deps.
CMD ["/bin/bash"]
