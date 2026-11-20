package acp

import (
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func bgUpdate(kind, extra string) string {
	return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"` + kind + `",` + extra + `}}}` + "\n"
}

func bgChunk(text string) string {
	return bgUpdate("agent_message_chunk", fmt.Sprintf(`"content":{"type":"text","text":%q}`, text))
}

func bgWrite(t *testing.T, w *io.PipeWriter, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if _, err := w.Write([]byte(l)); err != nil {
			t.Errorf("write: %v", err)
			return
		}
	}
}

// collect reads events until quiet elapses with nothing new.
func collect(s *acpSession, quiet time.Duration) []core.Event {
	var got []core.Event
	for {
		select {
		case ev := <-s.Events():
			got = append(got, ev)
		case <-time.After(quiet):
			return got
		}
	}
}

func countType(evs []core.Event, typ core.EventType) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// A wake-up reply streamed as many chunks must yield exactly one synthetic
// EventResult, emitted after the last chunk.
func TestBackgroundQuiet_ChunksMergeIntoOneResult(t *testing.T) {
	s, w, _ := newTestSession(t, nil)
	s.bg.quiet = 150 * time.Millisecond

	go func() {
		for i := 0; i < 8; i++ {
			bgWrite(t, w, bgChunk(fmt.Sprintf("part%d ", i)))
			time.Sleep(20 * time.Millisecond)
		}
	}()
	got := collect(s, 600*time.Millisecond)
	if n := countType(got, core.EventResult); n != 1 {
		t.Fatalf("EventResult count = %d, want 1 (events: %+v)", n, got)
	}
	if got[len(got)-1].Type != core.EventResult {
		t.Fatalf("EventResult must come last, got %+v", got[len(got)-1])
	}
	if n := countType(got, core.EventText); n != 8 {
		t.Fatalf("EventText count = %d, want 8", n)
	}
}

// A thought or tool update between chunks keeps resetting the timer; the
// result is not emitted until everything went quiet.
func TestBackgroundQuiet_ThoughtAndToolResetTimer(t *testing.T) {
	s, w, _ := newTestSession(t, nil)
	s.bg.quiet = 200 * time.Millisecond

	start := time.Now()
	go func() {
		bgWrite(t, w, bgChunk("first "))
		time.Sleep(120 * time.Millisecond)
		bgWrite(t, w, bgUpdate("tool_call_update", `"toolCallId":"tc1","status":"in_progress"`))
		time.Sleep(120 * time.Millisecond)
		bgWrite(t, w, bgChunk("second"))
	}()
	var resultAt time.Duration
	deadline := time.After(2 * time.Second)
loop:
	for {
		select {
		case ev := <-s.Events():
			if ev.Type == core.EventResult {
				resultAt = time.Since(start)
				break loop
			}
		case <-deadline:
			t.Fatal("no EventResult")
		}
	}
	// Last write at ~240ms, so the result must not fire before ~440ms.
	if resultAt < 400*time.Millisecond {
		t.Fatalf("result fired at %v, before the stream went quiet", resultAt)
	}
	if extra := collect(s, 400*time.Millisecond); countType(extra, core.EventResult) != 0 {
		t.Fatalf("second EventResult emitted: %+v", extra)
	}
}

// Two replies separated by more than the window stay two results.
func TestBackgroundQuiet_SeparateRepliesStaySeparate(t *testing.T) {
	s, w, _ := newTestSession(t, nil)
	s.bg.quiet = 80 * time.Millisecond

	go func() {
		bgWrite(t, w, bgChunk("reply one"))
		time.Sleep(400 * time.Millisecond)
		bgWrite(t, w, bgChunk("reply two"))
	}()
	got := collect(s, 500*time.Millisecond)
	if n := countType(got, core.EventResult); n != 2 {
		t.Fatalf("EventResult count = %d, want 2 (%+v)", n, got)
	}
}

// Tool-only out-of-turn updates never produce a synthetic result.
func TestBackgroundQuiet_ToolOnlyNoResult(t *testing.T) {
	s, w, _ := newTestSession(t, nil)
	s.bg.quiet = 40 * time.Millisecond
	go bgWrite(t, w, bgUpdate("tool_call_update", `"toolCallId":"tc1","status":"in_progress"`))
	if n := countType(collect(s, 300*time.Millisecond), core.EventResult); n != 0 {
		t.Fatalf("unexpected EventResult count %d", n)
	}
}

// A foreground prompt starting cancels the pending flush: no stray result.
func TestBackgroundQuiet_ForegroundPromptCancelsPending(t *testing.T) {
	s, w, _ := newTestSession(t, nil)
	s.bg.quiet = 300 * time.Millisecond

	bgWrite(t, w, bgChunk("pending text"))
	if ev := <-s.Events(); ev.Type != core.EventText {
		t.Fatalf("first event = %+v", ev)
	}
	s.bgCancel() // what runPrompt does before session/prompt
	if n := countType(collect(s, 600*time.Millisecond), core.EventResult); n != 0 {
		t.Fatalf("EventResult emitted after foreground prompt took over: %d", n)
	}
}

// If a prompt is in flight when the timer fires, nothing is emitted.
func TestBackgroundQuiet_PromptInFlightAtFireSuppresses(t *testing.T) {
	s, w, _ := newTestSession(t, nil)
	s.bg.quiet = 100 * time.Millisecond

	bgWrite(t, w, bgChunk("late"))
	if ev := <-s.Events(); ev.Type != core.EventText {
		t.Fatalf("first event = %+v", ev)
	}
	s.promptInFlight.Store(1)
	defer s.promptInFlight.Store(0)
	if n := countType(collect(s, 400*time.Millisecond), core.EventResult); n != 0 {
		t.Fatalf("EventResult emitted while prompt in flight: %d", n)
	}
}

// Closing with a timer pending must not panic or emit on a closed channel.
func TestBackgroundQuiet_CloseStopsTimer(t *testing.T) {
	s, w, _ := newTestSession(t, nil)
	s.bg.quiet = 100 * time.Millisecond
	bgWrite(t, w, bgChunk("x"))
	<-s.Events()
	s.bgClose()
	s.cancel()
	time.Sleep(300 * time.Millisecond)
}
