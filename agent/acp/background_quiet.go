package acp

import (
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// defaultBackgroundQuiet is how long out-of-turn updates must stop before the
// accumulated wake-up reply is closed with a synthetic EventResult.
const defaultBackgroundQuiet = 3 * time.Second

// bgQuietState debounces the synthetic EventResult for out-of-turn output.
//
// agy (>= 1.5.10) streams the reply of a background-task or subagent wake-up
// as many small agent_message_chunk updates while no session/prompt is in
// flight. Closing each chunk with its own EventResult made the engine post one
// Slack message per chunk. Instead every out-of-turn update resets a quiet
// timer, and only when it fires is a single EventResult emitted.
type bgQuietState struct {
	mu     sync.Mutex
	timer  *time.Timer
	gen    uint64 // bumped on every reset/cancel so a stale fire is ignored
	text   bool   // visible text arrived since the last synthetic result
	sid    string
	closed bool
	quiet  time.Duration // 0 = defaultBackgroundQuiet (tests override)
}

func (s *acpSession) bgQuietWindow() time.Duration {
	if s.bg.quiet > 0 {
		return s.bg.quiet
	}
	return defaultBackgroundQuiet
}

// bgNoteUpdate records one out-of-turn session/update (text, thought or tool)
// and restarts the quiet timer. A synthetic result is only emitted if visible
// text arrived, matching the previous behaviour for tool-only updates.
func (s *acpSession) bgNoteUpdate(sid string, hasText bool) {
	b := &s.bg
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if hasText {
		b.text = true
	}
	if !b.text {
		return
	}
	b.sid = sid
	b.gen++
	gen := b.gen
	if b.timer != nil {
		b.timer.Stop()
	}
	b.timer = time.AfterFunc(s.bgQuietWindow(), func() { s.bgFire(gen) })
}

func (s *acpSession) bgFire(gen uint64) {
	b := &s.bg
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || gen != b.gen || !b.text || s.promptInFlight.Load() != 0 {
		return
	}
	b.text = false
	// Held under b.mu so Close cannot close the events channel mid-send.
	s.emit(core.Event{Type: core.EventResult, SessionID: b.sid, Done: true})
}

// bgCancel drops a pending synthetic result because a foreground prompt starts.
func (s *acpSession) bgCancel() {
	b := &s.bg
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gen++
	b.text = false
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}

// bgClose stops the timer for good; called from Close before the events
// channel is closed.
func (s *acpSession) bgClose() {
	b := &s.bg
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.gen++
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}
