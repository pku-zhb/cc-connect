package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
	want := "💭 First step\n💭 Second step\n💭 with detail"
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
			want = "💭 Quantifying per-core bandwidth.\n💭 核对延迟。"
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
	want := "💭 First thought.\n💭 Second thought.\n💭 After tool.\n💭 Codex or OpenCode summary."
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
		want := "💭 First summary.\n💭 Second summary."
		if got := strings.TrimRight(s.render(), "\n"); got != want {
			t.Fatalf("chunks=%q progress=%q want=%q", parts, got, want)
		}
		if strings.Count(s.render(), "💭") != 2 {
			t.Fatalf("empty or duplicate marker for chunks=%q: %q", parts, s.render())
		}
	}
}

func TestNormalizeProgress_CompactsRealAgyThinkingStages(t *testing.T) {
	// Samples match Carbon Slack progress: trailing blank lines between
	// stages, and a thought_balloon left alone on its line with indented
	// content beneath it.
	input := "💭 Checking Obsidian vault name to ensure it matches the target.\n\n\n\n\n\n\n\n💭 Obsidian is running, and the vault is confirmed.\n\n\n\n\n\n\n\n💭 The `eval` environment supports await.\n💭 Checking for unexpected files.\n💭 The bounding rectangle calculation is suspect.\n💭\n    Examining the bounding box coordinates, specifically `leg.top`.\nThe initial hypothesis points to legend wrapping.\n\n"
	want := "💭 Checking Obsidian vault name to ensure it matches the target.\n💭 Obsidian is running, and the vault is confirmed.\n💭 The `eval` environment supports await.\n💭 Checking for unexpected files.\n💭 The bounding rectangle calculation is suspect.\n💭 Examining the bounding box coordinates, specifically `leg.top`. The initial hypothesis points to legend wrapping."
	if got := normalizeProgress(input); got != want {
		t.Fatalf("progress=%q want=%q", got, want)
	}
	if got := normalizeProgress(want); got != want {
		t.Fatalf("normalizeProgress is not idempotent: %q", got)
	}
}

func TestNormalizeProgress_PreservesToolCodeFencesAndJoinsToolMarker(t *testing.T) {
	input := "🔧\n\n**Bash**\n\n```\nls -la /tmp\n\necho done\n```\n\n💭\n  Next I will inspect the output.\n"
	want := "🔧 **Bash**\n```\nls -la /tmp\n\necho done\n```\n💭 Next I will inspect the output."
	if got := normalizeProgress(input); got != want {
		t.Fatalf("progress=%q want=%q", got, want)
	}
}

func TestSeparatedProgress_TrimsLeadingNewlinesOnThoughtChunks(t *testing.T) {
	var s separatedProgress
	display := DisplayCfg{ThinkingMessages: true}
	for _, text := range []string{
		"Checking the vault.\n\n\n\n\n\n",
		"\nExamining the bounding box coordinates.",
		"\n\nThe article's author and date metadata confirm it.",
	} {
		s.observe(Event{Type: EventThinking, Content: text, Metadata: map[string]any{"thinking_delta": true, "thinking_id": "new-" + text[:6]}}, display)
	}
	want := "💭 Checking the vault.\n💭 Examining the bounding box coordinates.\n💭 The article's author and date metadata confirm it."
	if got := s.render(); got != want {
		t.Fatalf("progress=%q want=%q", got, want)
	}
}
