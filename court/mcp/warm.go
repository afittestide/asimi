package mcp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/afittestide/asimi/internal/runners"
	"github.com/maximhq/bifrost/core/schemas"
)

// warmResult is what a pre-warm actually observed. "The exec returned nil" is
// not evidence of warmth, so the pre-warm speaks the same handshake the
// transport will and reports the measured latency of the answer.
type warmResult struct {
	ServerID  string
	Container string
	Answered  bool
	Latency   time.Duration
	Err       error
	// Tail is the child's last output. A silent pre-warm reports it so the
	// warning carries the reason the server gave, not just its absence.
	Tail string
}

// initializeRequest is a well-formed LEGACY MCP `initialize` request.
//
// It is deliberately not claimed to be "the message Bifrost sends": mcp-go's
// client tries `server/discover` first (negotiateModern) and only falls through
// to `initializeLegacy`, whose protocol version is capped at the legacy maximum.
// What makes this the right probe is narrower and true — `initialize` is what
// makes gopls load the package graph, which is the 30s-plus cost the pre-warm
// exists to pay, and every server that answers the legacy handshake answers
// this one. The dial's own first message may be `server/discover`; the warmth
// is in the package load, which both paths trigger.
//
// clientInfo is included because MCP declares it required: a probe that only
// works because a server tolerates a malformed request is not a reliable
// measurement.
func initializeRequest(id int) []byte {
	return []byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%d,"method":"initialize","params":`+
			`{"protocolVersion":%q,"capabilities":{},`+
			`"clientInfo":{"name":"asimi-mcp-prewarm","version":"1"}}}`+"\n",
		id, legacyProtocolVersion))
}

// legacyProtocolVersion is the version the probe advertises. It is a legacy
// revision on purpose: it is the one every stdio server must accept.
const legacyProtocolVersion = "2025-06-18"

// handshakeProbe is an io.Writer over the child's stdout that watches for the
// initialize reply and stamps when it arrived. It never blocks the child: it
// copies nothing and returns len(p) unconditionally.
type handshakeProbe struct {
	mu       sync.Mutex
	start    time.Time
	answered bool
	latency  time.Duration
	tail     bytes.Buffer
}

func (p *handshakeProbe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.answered && bytes.Contains(b, []byte(`"result"`)) {
		p.answered = true
		p.latency = time.Since(p.start)
	}
	// Keep a bounded tail so a silent child's last words reach the warning.
	if p.tail.Len() < 2048 {
		p.tail.Write(b)
	}
	return len(b), nil
}

// tailText returns what the child last wrote, trimmed — reported when a
// pre-warm gets no initialize reply, so the warning names the reason instead of
// only the absence.
func (p *handshakeProbe) tailText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.TrimSpace(p.tail.String())
}

func (p *handshakeProbe) result() (bool, time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.answered, p.latency
}

// prewarmOne starts the server once inside the container, sends initialize,
// waits for the reply (or the bound), then closes stdin so the child exits —
// every stdio MCP server's contract. The reported latency is the number that
// decides whether the 30s establish timeout is beaten.
func (b *Bridge) prewarmOne(ctx context.Context, streamer SandboxStreamer, relay RelayTarget) warmResult {
	res := warmResult{ServerID: relay.ServerID, Container: relay.Container}

	stdinR, stdinW := io.Pipe()
	probe := &handshakeProbe{start: time.Now()}
	stdout := io.MultiWriter(probe, discardWriter{})

	go func() {
		_, _ = stdinW.Write(initializeRequest(1))
	}()

	execDone := make(chan error, 1)
	go func() {
		_, err := streamer.ExecStream(ctx, runners.ExecStreamSpec{
			Argv:    append([]string{relay.Command[0]}, relay.Args...),
			Workdir: relay.Workdir,
			Env:     relay.Env,
			Stdin:   stdinR,
			Stdout:  stdout,
			Stderr:  discardWriter{},
		})
		execDone <- err
	}()

	// Wait for the answer, the child's exit, or the bound. A child that exits
	// without answering can never warm anything, so its exit ends the wait
	// immediately rather than burning the whole timeout.
	answered := false
	timeout := b.prewarmTimeoutOrDefault()
	deadline := time.After(timeout)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	exited := false
wait:
	for {
		select {
		case <-tick.C:
			if ok, latency := probe.result(); ok {
				answered, res.Latency = true, latency
				break wait
			}
		case err := <-execDone:
			exited, res.Err = true, err
			break wait
		case <-deadline:
			break wait
		case <-ctx.Done():
			break wait
		}
	}
	_ = stdinW.Close()

	if !exited {
		select {
		case err := <-execDone:
			res.Err = err
		case <-time.After(time.Second):
			res.Err = fmt.Errorf("pre-warm child did not exit after stdin EOF")
		}
	}
	// A child may answer and exit in the same instant; the probe is the record,
	// so consult it once more after the loop rather than losing a fast answer.
	if !answered {
		if ok, latency := probe.result(); ok {
			answered, res.Latency = true, latency
		}
	}
	res.Answered = answered
	if !answered {
		res.Tail = probe.tailText()
	}
	return res
}

// prewarmSandboxedServers starts each configured server once inside the
// container before the transport dials it, and logs the measured initialize
// latency. A pre-warm that never gets an answer is logged as a warning with the
// reason, not as a success — the decision to rely on pre-warm rests on this
// number (heaven/runs/e1166-sandbox-cold-start.md).
//
// The warmed state lives in GOCACHE, which ExecStream pins to
// <projectRoot>/.gocache on the same base environment a shell command gets
// (PodmanRunner.baseExecEnv). That path is a host bind mount into every
// container of this project, so the warmth survives the janitor, `build-sandbox`
// and a runner replacement — a container-local cache would not (edict 1166).
func (b *Bridge) prewarmSandboxedServers(ctx context.Context, streamer SandboxStreamer, cfgs []*schemas.MCPClientConfig) {
	for _, client := range cfgs {
		relay, err := relayTargetFromEnv(client.StdioConfig.Envs)
		if err != nil {
			continue
		}
		res := b.prewarmOne(ctx, streamer, relay)
		switch {
		case res.Err != nil && ctx.Err() == nil:
			b.logger.Warn("mcp server pre-warm failed; dialing anyway",
				"server_id", res.ServerID, "container", res.Container, "error", res.Err)
		case !res.Answered:
			b.logger.Warn("mcp server pre-warm got no initialize reply; the establish timeout may still be lost",
				"server_id", res.ServerID, "container", res.Container,
				"error", res.Err, "server_output", res.Tail)
		default:
			b.logger.Info("mcp server pre-warmed in sandbox",
				"server_id", res.ServerID, "container", res.Container,
				"initialize_latency", res.Latency.Round(time.Millisecond))
		}
	}
}

// DefaultPrewarmTimeout bounds a single server's pre-warm: both the wait for
// the initialize reply and the wait for the child to exit after stdin EOF. A
// server that exits on stdin EOF returns long before it; the bound only catches
// a wedged child.
const DefaultPrewarmTimeout = 60 * time.Second

// prewarmTimeout is the bridge's bound, test-overridable so a unit test does not
// sit on it. Zero means DefaultPrewarmTimeout.
func (b *Bridge) prewarmTimeoutOrDefault() time.Duration {
	if b.prewarmTimeout > 0 {
		return b.prewarmTimeout
	}
	return DefaultPrewarmTimeout
}

// relayTargetFromEnv decodes the relay target back out of a client's inline env
// entry, so pre-warming spawns exactly what the dial will spawn.
func relayTargetFromEnv(envs []string) (RelayTarget, error) {
	for _, kv := range envs {
		if raw, ok := strings.CutPrefix(kv, RelayEnvVar+"="); ok {
			return UnmarshalRelayTarget(raw)
		}
	}
	return RelayTarget{}, fmt.Errorf("no relay target in mcp client env")
}

// discardWriter is an io.Writer sink for pre-warm output.
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
