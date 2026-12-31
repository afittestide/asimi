package court

import (
	"fmt"
	"strings"
	"sync"
)

// noticeCap bounds the lines a noticeSink holds. When full, the oldest line is
// dropped and counted so noticeBlock can report "+N more".
const noticeCap = 8

// notice is one abnormal-state line held by the sink.
type notice struct {
	key   string // dedup identity: re-posting under the same key replaces the line
	scope string // resolution group: clearScope removes every line in it
	line  string
}

// noticeSink is a bounded, keyed, in-memory list of abnormal-state lines
// posted by producers at the moment they learn of them. No database read, no
// ledger read, no event emitted. Gone when the process ends.
type noticeSink struct {
	mu      sync.Mutex
	entries []notice
	dropped int
}

func newNoticeSink() *noticeSink {
	return &noticeSink{}
}

// AddNotice posts line under key, replacing any line already held under that
// key instead of duplicating it. It implements tools.NoticeSink.
func (s *noticeSink) AddNotice(key, line string) {
	s.addNotice(key, line)
}

// ClearNotice removes the line held under key, if any. It implements
// tools.NoticeSink.
func (s *noticeSink) ClearNotice(key string) {
	s.clearNotice(key)
}

// addNotice posts an unscoped line (one not cleared by any ritual's completion).
func (s *noticeSink) addNotice(key, line string) {
	s.addScopedNotice(key, "", line)
}

// addScopedNotice posts line under key and files it in scope, so a resolution
// that clears the scope clears this line too. The incident tools post an
// unscoped line ("" scope) — only ritual lines are cleared by a completed run.
func (s *noticeSink) addScopedNotice(key, scope, line string) {
	if s == nil || key == "" || line == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.entries {
		if s.entries[i].key == key {
			s.entries[i].line = line
			s.entries[i].scope = scope
			return
		}
	}
	if len(s.entries) >= noticeCap {
		s.entries = s.entries[1:]
		s.dropped++
	}
	s.entries = append(s.entries, notice{key: key, scope: scope, line: line})
}

// clearNotice removes the line held under key, if any.
func (s *noticeSink) clearNotice(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.entries {
		if s.entries[i].key == key {
			s.entries = append(s.entries[:i], s.entries[i+1:]...)
			return
		}
	}
}

// clearScope removes every line posted in scope.
func (s *noticeSink) clearScope(scope string) {
	if s == nil || scope == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.entries[:0]
	for _, e := range s.entries {
		if e.scope != scope {
			kept = append(kept, e)
		}
	}
	s.entries = kept
}

// noticeBlock renders the held lines as a section for the secretary's turn
// prompt, or "" when nothing is held.
func (s *noticeSink) noticeBlock() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("--- Court Notices ---\n")
	for _, e := range s.entries {
		b.WriteString(e.line)
		if !strings.HasSuffix(e.line, "\n") {
			b.WriteString("\n")
		}
	}
	if s.dropped > 0 {
		fmt.Fprintf(&b, "+%d more\n", s.dropped)
	}
	b.WriteString("--- End of Court Notices ---")
	return b.String()
}

// ritualNoticeScope names the resolution group for one edict's ritual lines, so
// a completed run of that ritual clears the notices its dead predecessors left.
func ritualNoticeScope(edictID uint, ritualName string) string {
	return fmt.Sprintf("ritual:%d:%s", edictID, ritualName)
}
