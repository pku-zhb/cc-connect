package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSeparatedProgress_VisibilityAndFinalBoundary(t *testing.T) {
	for _, thinking := range []bool{false, true} {
		for _, tools := range []bool{false, true} {
			t.Run(fmt.Sprintf("thinking=%v/tools=%v", thinking, tools), func(t *testing.T) {
				var s separatedProgress
				display := DisplayCfg{ThinkingMessages: thinking, ToolMessages: tools}
				for _, e := range []Event{{Type: EventText, Content: "Investigating"}, {Type: EventToolUse, ToolName: "Search", ToolInput: "query"}, {Type: EventToolResult, ToolName: "Search", ToolResult: "Found"}, {Type: EventThinking, Content: "Checking"}, {Type: EventText, Content: "Final "}, {Type: EventText, Content: "answer"}} {
					s.observe(e, display)
				}
				if got := s.answer(""); got != "Final answer" {
					t.Fatalf("final contaminated: %q", got)
				}
				if s.answer("Explicit result") != "Explicit result" {
					t.Fatal("result lost priority")
				}
				p := s.render()
				if strings.Contains(p, "Investigating") != thinking || strings.Contains(p, "Checking") != thinking || strings.Contains(p, "Search") != tools || strings.Contains(p, "Found") != tools || strings.Contains(p, "Final answer") {
					t.Fatalf("visibility mismatch: %q", p)
				}
			})
		}
	}
}

type separatedRecordingCard struct {
	recordingStreamCard
	progress, answer string
	fail             bool
}

func (c *separatedRecordingCard) UpdateProgress(_ context.Context, p string) error {
	c.progress = p
	return nil
}
func (c *separatedRecordingCard) FinalizeAnswer(_ context.Context, p, a string) error {
	c.progress = p
	c.answer = a
	if c.fail {
		return errors.New("delivery failed")
	}
	return nil
}
func (c *separatedRecordingCard) StopProgress(context.Context, bool) {}

type separatedRecordingPlatform struct {
	stubPlatformEngine
	card *separatedRecordingCard
}

func (p *separatedRecordingPlatform) CreateStreamingCard(context.Context, any) (StreamingCard, error) {
	return p.card, nil
}

func TestSeparatedDelivery_EngineSendsFinalWithoutProgressContamination(t *testing.T) {
	for _, result := range []string{"", "Authoritative answer", "NO_REPLY"} {
		t.Run(result, func(t *testing.T) {
			card := &separatedRecordingCard{}
			p := &separatedRecordingPlatform{stubPlatformEngine: stubPlatformEngine{n: "separated"}, card: card}
			agent := &stubAgent{}
			e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
			e.SetDisplayConfig(DisplayCfg{Mode: "quiet", ThinkingMessages: true, ToolMessages: true})
			session := e.sessions.GetOrCreateActive("test:thread")
			events := make(chan Event, 8)
			as := newControllableSession("test-agent")
			events = as.events
			state := &interactiveState{agentSession: as, agent: agent, platform: p, replyCtx: "ctx"}
			e.interactiveStates["test:thread"] = state
			events <- Event{Type: EventText, Content: "Investigating"}
			events <- Event{Type: EventToolUse, ToolName: "Search", ToolInput: "query"}
			events <- Event{Type: EventToolResult, ToolName: "Search", ToolResult: "Found"}
			events <- Event{Type: EventText, Content: "Final answer"}
			events <- Event{Type: EventResult, Content: result, Done: true}
			e.processInteractiveEvents(state, session, e.sessions, "test:thread", "msg", time.Now(), nil, nil, "ctx", 0)
			want := result
			if result == "" {
				want = "Final answer"
			}
			if result == "NO_REPLY" {
				want = ""
			}
			if card.answer != want {
				t.Fatalf("answer=%q want=%q", card.answer, want)
			}
			if !strings.Contains(card.progress, "Investigating") || !strings.Contains(card.progress, "Found") || strings.Contains(card.progress, "Final answer") {
				t.Fatalf("bad progress %q", card.progress)
			}
		})
	}
}

// ProcessMessages is the Grok/Cursor display mode the user asked for:
// the progress message collects only the agent's user-facing interim
// narration (process), one prefixed entry per segment, while thinking
// and tool events stay hidden and merely mark segment boundaries.
func TestSeparatedProgress_ProcessMessagesShowsNarrationOnly(t *testing.T) {
	var s separatedProgress
	display := DisplayCfg{ThinkingMessages: false, ToolMessages: false, ProcessMessages: true}
	for _, e := range []Event{
		{Type: EventThinking, Content: "Secret reasoning"},
		{Type: EventText, Content: "First step"},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		{Type: EventThinking, Content: "More secret reasoning"},
		{Type: EventText, Content: "Second step\nwith detail"},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "cat"},
		{Type: EventText, Content: "Final answer"},
	} {
		s.observe(e, display)
	}
	want := "💭 First step\n\n💭 Second step\n💭 with detail"
	if got := s.render(); got != want {
		t.Fatalf("progress=%q want=%q", got, want)
	}
	if got := s.answer(""); got != "Final answer" {
		t.Fatalf("final=%q want last narration segment", got)
	}
}

// Engine-level check of process mode with a separated card: interim
// narration lands in the progress message with the process prefix, the
// final segment is delivered as an independent answer.
func TestSeparatedDelivery_ProcessModeProgressAndFinal(t *testing.T) {
	card := &separatedRecordingCard{}
	p := &separatedRecordingPlatform{stubPlatformEngine: stubPlatformEngine{n: "separated"}, card: card}
	agent := &stubAgent{}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetDisplayConfig(DisplayCfg{Mode: "full", ThinkingMessages: false, ToolMessages: false, ProcessMessages: true})
	session := e.sessions.GetOrCreateActive("test:thread")
	as := newControllableSession("test-agent")
	state := &interactiveState{agentSession: as, agent: agent, platform: p, replyCtx: "ctx"}
	e.interactiveStates["test:thread"] = state
	as.events <- Event{Type: EventThinking, Content: "Secret reasoning"}
	as.events <- Event{Type: EventText, Content: "Step one"}
	as.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"}
	as.events <- Event{Type: EventText, Content: "Done"}
	as.events <- Event{Type: EventResult, Done: true}
	e.processInteractiveEvents(state, session, e.sessions, "test:thread", "msg", time.Now(), nil, nil, "ctx", 0)
	if card.progress != "💭 Step one" {
		t.Fatalf("progress=%q want process entries only", card.progress)
	}
	if card.answer != "Done" {
		t.Fatalf("answer=%q want final segment", card.answer)
	}
}

func TestSeparatedProgress_EmptyPendingTextDoesNotCreateThinkingEmoji(t *testing.T) {
	var progress separatedProgress
	display := DisplayCfg{ThinkingMessages: true}
	for _, event := range []Event{{Type: EventThinking, Content: "Checking"}, {Type: EventToolUse, ToolName: "Search"}, {Type: EventText, Content: " \n "}, {Type: EventToolUse, ToolName: "Search"}} {
		progress.observe(event, display)
	}
	if progress.render() != "💭 Checking" {
		t.Fatalf("empty thinking entries leaked: %q", progress.render())
	}
}

func TestSeparatedProgress_MuseThoughtDeltasContinueWithoutPollutingFinal(t *testing.T) {
	for _, visible := range []bool{true, false} {
		var s separatedProgress
		display := DisplayCfg{ThinkingMessages: visible}
		for _, text := range []string{"Quantifying", " ", "per-core bandwidth.", "\n\n", "核对延迟。"} {
			s.observe(Event{Type: EventThinking, Content: text, Metadata: map[string]any{"thinking_delta": true, "thinking_id": "thought-1"}}, display)
		}
		s.observe(Event{Type: EventText, Content: "先给一个结论。"}, display)
		if s.answer("") != "先给一个结论。" {
			t.Fatalf("final contaminated: %q", s.answer(""))
		}
		want := ""
		if visible {
			want = "💭 Quantifying per-core bandwidth.\n\n💭 核对延迟。"
		}
		if got := s.render(); got != want {
			t.Fatalf("visible=%v progress=%q want=%q", visible, got, want)
		}
	}
}

func TestSeparatedProgress_ThoughtDeltaBoundariesPreserveOtherAgents(t *testing.T) {
	var s separatedProgress
	display := DisplayCfg{ThinkingMessages: true}
	thought := func(id, text string) Event {
		return Event{Type: EventThinking, Content: text, Metadata: map[string]any{"thinking_delta": true, "thinking_id": id}}
	}
	for _, event := range []Event{
		thought("one", "First"), thought("one", " thought."),
		thought("two", "Second thought."),
		{Type: EventToolUse, ToolName: "Search"},
		thought("", "After tool."),
		{Type: EventThinking, Content: "Codex or OpenCode summary."},
		{Type: EventText, Content: "Final answer."},
	} {
		s.observe(event, display)
	}
	want := "💭 First thought.\n\n💭 Second thought.\n\n💭 After tool.\n\n💭 Codex or OpenCode summary."
	if s.render() != want || s.answer("") != "Final answer." {
		t.Fatalf("progress=%q final=%q", s.render(), s.answer(""))
	}
}

func TestSeparatedProgress_ThoughtParagraphEmojiIsIndependentOfChunkBoundaries(t *testing.T) {
	for _, parts := range [][]string{
		{"First summary.\n\nSecond summary."},
		{"First", " summary.", "\n\nSecond", " summary."},
		{"First summary.", "\n", "\n", "Second summary."},
		{"First summary.", "\n\n", "Second summary.", "\n\n"},
	} {
		var s separatedProgress
		for _, part := range parts {
			s.observe(Event{Type: EventThinking, Content: part, Metadata: map[string]any{"thinking_delta": true}}, DisplayCfg{ThinkingMessages: true})
		}
		want := "💭 First summary.\n\n💭 Second summary."
		if got := strings.TrimRight(s.render(), "\n"); got != want {
			t.Fatalf("chunks=%q progress=%q want=%q", parts, got, want)
		}
		if strings.Count(s.render(), "💭") != 2 {
			t.Fatalf("empty or duplicate marker for chunks=%q: %q", parts, s.render())
		}
	}
}

type reanchorCard struct {
	separatedRecordingCard
	mu      sync.Mutex
	stopped bool
}

func (c *reanchorCard) UpdateProgress(ctx context.Context, p string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.separatedRecordingCard.UpdateProgress(ctx, p)
}
func (c *reanchorCard) StopProgress(_ context.Context, completed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = completed
}
func (c *reanchorCard) snapshot() (progress string, stopped bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.progress, c.stopped
}

type reanchorPlatform struct {
	stubPlatformEngine
	mu    sync.Mutex
	cards []*reanchorCard
}

func (p *reanchorPlatform) CreateStreamingCard(context.Context, any) (StreamingCard, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := &reanchorCard{}
	p.cards = append(p.cards, c)
	return c, nil
}
func (p *reanchorPlatform) card(i int) *reanchorCard {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i < len(p.cards) {
		return p.cards[i]
	}
	return nil
}

// After the user replies mid-turn (for example answering a Codex question),
// the progress that follows must open a NEW message and append to it, instead
// of editing the earlier progress message above the reply.
func TestSeparatedDelivery_NewProgressMessageAfterMidTurnReply(t *testing.T) {
	p := &reanchorPlatform{stubPlatformEngine: stubPlatformEngine{n: "separated"}}
	agent := &stubAgent{}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetDisplayConfig(DisplayCfg{Mode: "full", ThinkingMessages: true})
	session := e.sessions.GetOrCreateActive("test:thread")
	as := newControllableSession("test-agent")
	state := &interactiveState{agentSession: as, agent: agent, platform: p, replyCtx: "ctx"}
	e.interactiveStates["test:thread"] = state

	done := make(chan struct{})
	go func() {
		defer close(done)
		e.processInteractiveEvents(state, session, e.sessions, "test:thread", "msg", time.Now(), nil, nil, "ctx", 0)
	}()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if ok() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	as.events <- Event{Type: EventThinking, Content: "before the reply"}
	waitFor("first progress", func() bool {
		c := p.card(0)
		if c == nil {
			return false
		}
		pr, _ := c.snapshot()
		return strings.Contains(pr, "before the reply")
	})

	// The user answers mid-turn: the same anchor push the engine does.
	state.pushBoundaryAnchor(boundaryAnchor{replyCtx: "ctx-reply", messageID: "m-reply"})
	as.events <- Event{Type: EventThinking, Content: "after the reply"}
	waitFor("second progress message", func() bool {
		c := p.card(1)
		if c == nil {
			return false
		}
		pr, _ := c.snapshot()
		return strings.Contains(pr, "after the reply")
	})
	as.events <- Event{Type: EventResult, Content: "done", Done: true}
	<-done

	first, stopped := p.card(0).snapshot()
	second, _ := p.card(1).snapshot()
	if strings.Contains(first, "after the reply") {
		t.Fatalf("old progress message was still edited after the reply: %q", first)
	}
	if !stopped {
		t.Fatal("old progress message was not closed as completed")
	}
	if strings.Contains(second, "before the reply") {
		t.Fatalf("new progress message repeated old entries: %q", second)
	}
	if p.card(1).answer != "done" {
		t.Fatalf("final answer = %q, want it delivered through the new card", p.card(1).answer)
	}
}
