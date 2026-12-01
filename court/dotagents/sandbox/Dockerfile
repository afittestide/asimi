FROM golang:1-trixie

# The golang base image sets GOTOOLCHAIN=local, which makes the toolchain
# refuse to fetch a newer Go when go.mod requires one (e.g. after a dependency
# bump). Override it so the sandbox can self-heal to the go.mod toolchain
# instead of failing with "go.mod requires go >= X (running go Y)".
ENV GOTOOLCHAIN=auto

# Bound Go build parallelism and runtime memory so concurrent edict rituals
# cannot OOM-kill the compiler in the ~2 GiB sandbox VM. Without these, cold
# parallel compilation of modernc.org/sqlite/libc produces `signal: killed`
# => `[build failed]`, which the swift-strike judge gate reads as a test failure.
ENV GOFLAGS=-p=2 \
    GOMAXPROCS=8 \
    GOMEMLIMIT=3000MiB

ENV CLOUDSDK_CORE_DISABLE_PROMPTS=1

# add gcloud source
RUN curl -fsSL https://packages.cloud.google.com/apt/doc/apt-key.gpg \
       | gpg --dearmor -o /usr/share/keyrings/cloud.google.gpg \
    && echo "deb [signed-by=/usr/share/keyrings/cloud.google.gpg] https://packages.cloud.google.com/apt cloud-sdk main" \
       > /etc/apt/sources.list.d/google-cloud-sdk.list
# add gh source
RUN mkdir -p -m 755 /etc/apt/keyrings \
	&& out=$(mktemp) && wget -nv -O$out https://cli.github.com/packages/githubcli-archive-keyring.gpg \
	&& cat $out | tee /etc/apt/keyrings/githubcli-archive-keyring.gpg > /dev/null \
	&& chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
	&& mkdir -p -m 755 /etc/apt/sources.list.d \
	&& echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" | tee /etc/apt/sources.list.d/github-cli.list > /dev/null

# Install common development tools and build dependencies
RUN apt-get update && apt-get install -y --no-install-recommends \
    apt-transport-https \
    ca-certificates \
    curl \
    gh \
    git \
    gnupg \
    google-cloud-cli \
    just \
    libbtrfs-dev \
    libdevmapper-dev \
    libgpgme-dev \
    pkg-config \
    ripgrep \
    sqlite3 \
    wget \
    && rm -rf /var/lib/apt/lists/*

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
