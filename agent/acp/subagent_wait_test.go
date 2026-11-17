package acp

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
)

// fakeSubagentAgent mimics agy acp with asynchronous subagents: a prompt
// containing "delegate" (or every prompt in "always" mode) launches a
// subagent and ends the turn at once; the follow-up bridge notice is
// answered with the subagent result.
func fakeSubagentAgent(mode string) {
	enc := json.NewEncoder(os.Stdout)
	var mu sync.Mutex
	write := func(v any) { mu.Lock(); _ = enc.Encode(v); mu.Unlock() }
	update := func(u map[string]any) {
		write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "fake-1", "update": u}})
	}
	text := func(t string) {
		update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": t}})
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	n := 0
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Prompt []struct{ Text string } `json:"prompt"`
			} `json:"params"`
		}
		_ = json.Unmarshal(sc.Bytes(), &req)
		reply := func(result any) { write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) }
		switch req.Method {
		case "initialize":
			reply(map[string]any{"protocolVersion": 1})
		case "session/new":
			reply(map[string]any{"sessionId": "fake-1"})
		case "session/prompt":
			n++
			prompt := ""
			if len(req.Params.Prompt) > 0 {
				prompt = req.Params.Prompt[0].Text
			}
			notice := strings.HasPrefix(prompt, "[Bridge notice")
			if notice {
				text("[NUDGE]")
			}
			if mode == "always" || strings.Contains(prompt, "delegate") {
				id := "sub" + string(rune('0'+n))
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "status": "in_progress", "title": "Run invoke_subagent", "kind": "other"})
				update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "completed"})
				text("LAUNCHED;")
			} else if notice {
				text("SUBAGENT_RESULT;")
			} else {
				text("plain:" + prompt + ";")
			}
			reply(map[string]any{"stopReason": "end_turn"})
		}
	}
}

func TestFakeSubagentAgentHelper(t *testing.T) {
	if mode := os.Getenv("CC_ACP_FAKE_SUBAGENT"); mode != "" {
		fakeSubagentAgent(mode)
		os.Exit(0)
	}
}

func startFakeSubagentSession(t *testing.T, mode, midTurn string, wait bool) *acpSession {
	t.Helper()
	s, err := newACPSession(t.Context(), acpSessionConfig{
		command:      os.Args[0],
		args:         []string{"-test.run=TestFakeSubagentAgentHelper"},
		extraEnv:     []string{"CC_ACP_FAKE_SUBAGENT=" + mode},
		workDir:      t.TempDir(),
		midTurnInput: midTurn,
		subagentWait: wait,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSubagentWaitFollowsUpWithinOneTurn(t *testing.T) {
	for _, midTurn := range []string{midTurnPrompt, midTurnQueue} {
		t.Run("mid_turn="+midTurn, func(t *testing.T) {
			s := startFakeSubagentSession(t, "once", midTurn, true)
			go func() { _ = s.Send("please delegate", "", nil, nil) }()
			text, results, errs := collectTurn(t, s)
			if results != 1 || len(errs) != 0 {
				t.Fatalf("results=%d errs=%v", results, errs)
			}
			if text != "LAUNCHED;[NUDGE]SUBAGENT_RESULT;" {
				t.Fatalf("follow-up missing from the turn: %q", text)
			}
			// A turn without subagents is not followed up.
			go func() { _ = s.Send("hello", "", nil, nil) }()
			text, results, _ = collectTurn(t, s)
			if results != 1 || text != "plain:hello;" {
				t.Fatalf("plain turn: results=%d text=%q", results, text)
			}
		})
	}
}

func TestSubagentWaitIsBounded(t *testing.T) {
	s := startFakeSubagentSession(t, "always", midTurnPrompt, true)
	go func() { _ = s.Send("go", "", nil, nil) }()
	text, results, errs := collectTurn(t, s)
	if results != 1 || len(errs) != 0 {
		t.Fatalf("results=%d errs=%v", results, errs)
	}
	if got := strings.Count(text, "[NUDGE]"); got != maxSubagentFollowUps {
		t.Fatalf("follow-ups=%d want %d: %q", got, maxSubagentFollowUps, text)
	}
	// The budget resets for the next logical turn.
	go func() { _ = s.Send("again", "", nil, nil) }()
	text, _, _ = collectTurn(t, s)
	if got := strings.Count(text, "[NUDGE]"); got != maxSubagentFollowUps {
		t.Fatalf("next turn follow-ups=%d: %q", got, text)
	}
}

func TestSubagentWaitDisabledByDefault(t *testing.T) {
	s := startFakeSubagentSession(t, "once", midTurnPrompt, false)
	go func() { _ = s.Send("please delegate", "", nil, nil) }()
	text, results, _ := collectTurn(t, s)
	if results != 1 || text != "LAUNCHED;" {
		t.Fatalf("results=%d text=%q", results, text)
	}
}

func TestSubagentWaitOption(t *testing.T) {
	for in, want := range map[any]bool{nil: false, false: false, true: true, "follow_up": true, "off": false, " ON ": true} {
		got, err := normalizeSubagentWait(in)
		if err != nil || got != want {
			t.Fatalf("%v -> %v, %v", in, got, err)
		}
	}
	if _, err := normalizeSubagentWait("poll"); err == nil {
		t.Fatal("unknown value accepted")
	}
	a, err := New(map[string]any{"cmd": "echo", "subagent_wait": "follow_up"})
	if err != nil {
		t.Fatal(err)
	}
	if got := a.(*Agent).WorkspaceAgentOptions()["subagent_wait"]; got != true {
		t.Fatalf("workspace agents lose subagent_wait: %v", got)
	}
}
