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
				var posted []string
				for _, e := range []Event{{Type: EventText, Content: "Investigating"}, {Type: EventToolUse, ToolName: "Search", ToolInput: "query"}, {Type: EventToolResult, ToolName: "Search", ToolResult: "Found"}, {Type: EventThinking, Content: "Checking"}, {Type: EventText, Content: "Final "}, {Type: EventText, Content: "answer"}} {
					s.observe(e, display)
					posted = append(posted, s.takeMessages()...)
				}
				if len(posted) != 1 || posted[0] != "Investigating" {
					t.Fatalf("interim text must be its own message: %q", posted)
				}
				if got := s.answer(""); got != "Final answer" {
					t.Fatalf("final contaminated: %q", got)
				}
				if s.answer("Explicit result") != "Explicit result" {
					t.Fatal("result lost priority")
				}
				p := s.render()
				// Agent text never appears in progress; only thinking and tools do.
				if strings.Contains(p, "Investigating") || strings.Contains(p, "Final") || strings.Contains(p, "Checking") != thinking || strings.Contains(p, "Search") != tools || strings.Contains(p, "Found") != tools {
					t.Fatalf("visibility mismatch: %q", p)
				}
			})
		}
	}
}

// collect runs events through observe and returns the messages posted along
// the way plus the final answer, mirroring what the engine does.
func collect(events []Event, display DisplayCfg) (posted []string, final string, progress string) {
	var s separatedProgress
	for _, e := range events {
		s.observe(e, display)
		posted = append(posted, s.takeMessages()...)
	}
	final = s.answer("")
	return posted, final, s.render()
}

func TestSeparatedProgress_TextToolTextAreSeparateMessages(t *testing.T) {
	posted, final, progress := collect([]Event{
		{Type: EventText, Content: "I will look at "},
		{Type: EventText, Content: "the file."},
		{Type: EventToolUse, ToolName: "Read"},
		{Type: EventToolResult, ToolName: "Read", ToolResult: "ok"},
		{Type: EventText, Content: "Done."},
	}, DisplayCfg{ThinkingMessages: true})
	if len(posted) != 1 || posted[0] != "I will look at the file." {
		t.Fatalf("posted=%q", posted)
	}
	if final != "Done." {
		t.Fatalf("final=%q", final)
	}
	if progress != "" {
		t.Fatalf("progress must hold no agent text: %q", progress)
	}
}

// The ib-deck case: a long report followed by a background wake-up that
// starts with thinking and a short correction. The report must be its own
// message, not a progress line, and the correction is the final reply.
func TestSeparatedProgress_TextThinkingTextKeepsReportAsMessage(t *testing.T) {
	report := "# Report\n\nLong user-facing answer."
	posted, final, progress := collect([]Event{
		{Type: EventThinking, Content: "Reading sources"},
		{Type: EventText, Content: report},
		{Type: EventThinking, Content: "Background check finished"},
		{Type: EventText, Content: "Correction: one detail changes."},
	}, DisplayCfg{ThinkingMessages: true})
	if len(posted) != 1 || posted[0] != report {
		t.Fatalf("report must be posted as its own message: %q", posted)
	}
	if final != "Correction: one detail changes." {
		t.Fatalf("final=%q", final)
	}
	if strings.Contains(progress, "Report") || strings.Contains(progress, "Correction") {
		t.Fatalf("agent text leaked into progress: %q", progress)
	}
	if want := "💭 Reading sources\n💭 Background check finished"; progress != want {
		t.Fatalf("progress=%q want=%q", progress, want)
	}
}

func TestSeparatedProgress_SingleFinalTextIsOnlyTheFinalReply(t *testing.T) {
	posted, final, progress := collect([]Event{
		{Type: EventThinking, Content: "Thinking"},
		{Type: EventText, Content: "Just the answer."},
	}, DisplayCfg{ThinkingMessages: true})
	if len(posted) != 0 || final != "Just the answer." || progress != "💭 Thinking" {
		t.Fatalf("posted=%q final=%q progress=%q", posted, final, progress)
	}
}

func TestSeparatedProgress_BlankThinkingDoesNotSplitTextRun(t *testing.T) {
	posted, final, _ := collect([]Event{
		{Type: EventText, Content: "Part one, "},
		{Type: EventThinking, Content: "  "},
		{Type: EventText, Content: "part two."},
	}, DisplayCfg{ThinkingMessages: true})
	if len(posted) != 0 || final != "Part one, part two." {
		t.Fatalf("posted=%q final=%q", posted, final)
	}
}

func TestSeparatedProgress_TurnEndingAfterToolHasNoDuplicateFinal(t *testing.T) {
	var s separatedProgress
	display := DisplayCfg{ThinkingMessages: true}
	s.observe(Event{Type: EventText, Content: "Working on it."}, display)
	s.observe(Event{Type: EventToolUse, ToolName: "Bash"}, display)
	if got := s.takeMessages(); len(got) != 1 || got[0] != "Working on it." {
		t.Fatalf("posted=%q", got)
	}
	// Draining twice never returns the same run again, and the already-posted
	// run is not the final answer.
	if got := s.takeMessages(); len(got) != 0 {
		t.Fatalf("run delivered twice: %q", got)
	}
	if got := s.answer(""); strings.TrimSpace(got) != "" {
		t.Fatalf("posted run repeated as final: %q", got)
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
			as := newControllableSession("test-agent")
			state := &interactiveState{agentSession: as, agent: agent, platform: p, replyCtx: "ctx"}
			e.interactiveStates["test:thread"] = state
			as.events <- Event{Type: EventText, Content: "Investigating"}
			as.events <- Event{Type: EventToolUse, ToolName: "Search", ToolInput: "query"}
			as.events <- Event{Type: EventToolResult, ToolName: "Search", ToolResult: "Found"}
			as.events <- Event{Type: EventText, Content: "Final answer"}
			as.events <- Event{Type: EventResult, Content: result, Done: true}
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
			if strings.Contains(card.progress, "Investigating") || !strings.Contains(card.progress, "Found") || strings.Contains(card.progress, "Final answer") {
				t.Fatalf("bad progress %q", card.progress)
			}
			// The interim run is its own message, delivered exactly once.
			if sent := p.getSent(); len(sent) != 1 || sent[0] != "Investigating" {
				t.Fatalf("interim message sent=%q", sent)
			}
		})
	}
}

// The 19:42 ib-deck case end to end: report, then a wake-up thought and a
// short correction. Both reach Slack as messages; nothing is duplicated and
// the report never lands in the progress card.
func TestSeparatedDelivery_ReportThenWakeCorrectionNoDuplicates(t *testing.T) {
	card := &separatedRecordingCard{}
	p := &separatedRecordingPlatform{stubPlatformEngine: stubPlatformEngine{n: "separated"}, card: card}
	agent := &stubAgent{}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetDisplayConfig(DisplayCfg{Mode: "full", ThinkingMessages: true})
	session := e.sessions.GetOrCreateActive("test:thread")
	as := newControllableSession("test-agent")
	state := &interactiveState{agentSession: as, agent: agent, platform: p, replyCtx: "ctx"}
	e.interactiveStates["test:thread"] = state
	as.events <- Event{Type: EventThinking, Content: "Reading sources"}
	as.events <- Event{Type: EventText, Content: "Meanwhile, read the core source."}
	as.events <- Event{Type: EventToolUse, ToolName: "Read"}
	as.events <- Event{Type: EventText, Content: "FULL REPORT"}
	as.events <- Event{Type: EventThinking, Content: "Background task finished"}
	as.events <- Event{Type: EventText, Content: "Correction"}
	as.events <- Event{Type: EventResult, Done: true}
	e.processInteractiveEvents(state, session, e.sessions, "test:thread", "msg", time.Now(), nil, nil, "ctx", 0)
	if sent := p.getSent(); len(sent) != 2 || sent[0] != "Meanwhile, read the core source." || sent[1] != "FULL REPORT" {
		t.Fatalf("interim messages=%q", sent)
	}
	if card.answer != "Correction" {
		t.Fatalf("final=%q", card.answer)
	}
	if strings.Contains(card.progress, "REPORT") || strings.Contains(card.progress, "Meanwhile") || !strings.Contains(card.progress, "Reading sources") {
		t.Fatalf("progress=%q", card.progress)
	}
}

// A turn that ends right after a tool call has no trailing text: the last
// posted run must not be sent again as the final reply.
func TestSeparatedDelivery_NoDuplicateWhenTurnEndsAfterTool(t *testing.T) {
	card := &separatedRecordingCard{}
	p := &separatedRecordingPlatform{stubPlatformEngine: stubPlatformEngine{n: "separated"}, card: card}
	agent := &stubAgent{}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
	e.SetDisplayConfig(DisplayCfg{Mode: "full", ThinkingMessages: true})
	session := e.sessions.GetOrCreateActive("test:thread")
	as := newControllableSession("test-agent")
	state := &interactiveState{agentSession: as, agent: agent, platform: p, replyCtx: "ctx"}
	e.interactiveStates["test:thread"] = state
	as.events <- Event{Type: EventText, Content: "Only message"}
	as.events <- Event{Type: EventToolUse, ToolName: "Bash"}
	as.events <- Event{Type: EventResult, Done: true}
	e.processInteractiveEvents(state, session, e.sessions, "test:thread", "msg", time.Now(), nil, nil, "ctx", 0)
	if sent := p.getSent(); len(sent) != 1 || sent[0] != "Only message" {
		t.Fatalf("sent=%q", sent)
	}
	if card.answer != "" {
		t.Fatalf("posted run repeated as final: %q", card.answer)
	}
}

// Process mode keeps thinking and tool entries out of progress; agent text is
// still delivered as messages.
func TestSeparatedProgress_ProcessModeHidesThinkingAndTools(t *testing.T) {
	posted, final, progress := collect([]Event{
		{Type: EventThinking, Content: "Secret reasoning"},
		{Type: EventText, Content: "First step"},
		{Type: EventToolUse, ToolName: "Bash", ToolInput: "ls"},
		{Type: EventText, Content: "Final answer"},
	}, DisplayCfg{ThinkingMessages: true, ToolMessages: true, ProcessMessages: true})
	if len(posted) != 1 || posted[0] != "First step" || final != "Final answer" || progress != "" {
		t.Fatalf("posted=%q final=%q progress=%q", posted, final, progress)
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

// Background-wake output (the unsolicited reader) follows the same rule: a
// thinking or tool event closes the text run, each run is posted once as its
// own message, and the run open at EventResult is not sent a second time.
func TestUnsolicitedReader_TextRunsAreSeparateMessagesWithoutDuplicates(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newControllableSession("unsol-runs")
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.Stop()
	session := e.sessions.GetOrCreateActive("test:ch1:u1")
	state := &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx"}
	iKey := "test:ch1:u1"
	e.interactiveMu.Lock()
	e.interactiveStates[iKey] = state
	e.interactiveMu.Unlock()
	e.startUnsolicitedReader(state, session, e.sessions, iKey, "")
	defer e.stopUnsolicitedReader(state)

	sess.events <- Event{Type: EventThinking, Content: "Woken by a background task"}
	sess.events <- Event{Type: EventText, Content: "Checking "}
	sess.events <- Event{Type: EventText, Content: "the result."}
	sess.events <- Event{Type: EventToolUse, ToolName: "Read"}
	sess.events <- Event{Type: EventText, Content: "FULL REPORT"}
	sess.events <- Event{Type: EventThinking, Content: "One more check"}
	sess.events <- Event{Type: EventText, Content: "Correction"}
	sess.events <- Event{Type: EventResult, Done: true}

	sent := waitForPlatformSend(p, 3, 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	sent = p.getSent()
	want := []string{"Checking the result.", "FULL REPORT", "Correction"}
	if len(sent) != len(want) {
		t.Fatalf("sent=%q want=%q", sent, want)
	}
	for i := range want {
		if sent[i] != want[i] {
			t.Fatalf("sent=%q want=%q", sent, want)
		}
	}
}
