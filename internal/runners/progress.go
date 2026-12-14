package runners

import (
	"sync"
	"time"
)

// ProgressFunc receives live output chunks of a running command.
//
// It is called from the runner's execution path with each new output
// fragment as it is captured, so a UI can stream command progress
// instead of silently waiting for completion. Callers must not block:
// a slow consumer delays only its own notification, never the command.
// Runners treat a nil ProgressFunc as "nobody is watching".
type ProgressFunc func(chunk string)

// progressThrottle coalesces progress chunks so a chatty command
// cannot flood the UI with a notification per line. Chunks received
// inside the quiet period are buffered; the first chunk after the
// period elapses (or the terminal Flush) emits the buffer as one
// notification.
//
// One throttle is shared by a command's stdout and stderr when the runner
// streams both, and os/exec copies each stream in its own goroutine — so
// every field below is guarded by mu. The callback runs outside the lock:
// a consumer must never be able to deadlock the output path.
type progressThrottle struct {
	mu       sync.Mutex
	interval time.Duration
	fn       ProgressFunc
	buf      []byte
	last     time.Time
}

// newProgressThrottle returns a coalescer around fn. interval <= 0
// degrades to pass-through: every chunk notifies immediately.
func newProgressThrottle(fn ProgressFunc, interval time.Duration) *progressThrottle {
	if fn == nil {
		return nil
	}
	return &progressThrottle{interval: interval, fn: fn}
}

// Add buffers chunk, notifying immediately when the quiet period has
// elapsed since the last notification. Safe for concurrent use.
func (t *progressThrottle) Add(chunk string) {
	if t == nil || t.fn == nil || chunk == "" {
		return
	}
	t.mu.Lock()
	t.buf = append(t.buf, chunk...)
	var out string
	if time.Since(t.last) >= t.interval {
		out = t.takeLocked()
	}
	t.mu.Unlock()
	if out != "" {
		t.fn(out)
	}
}

// Flush emits any buffered remainder. Safe for concurrent use.
func (t *progressThrottle) Flush() {
	if t == nil || t.fn == nil {
		return
	}
	t.mu.Lock()
	out := t.takeLocked()
	t.mu.Unlock()
	if out != "" {
		t.fn(out)
	}
}

// takeLocked drains the buffer into one notification body and restarts the
// quiet period. The caller must hold mu.
func (t *progressThrottle) takeLocked() string {
	if len(t.buf) == 0 {
		return ""
	}
	out := string(t.buf)
	t.buf = t.buf[:0]
	t.last = time.Now()
	return out
}
