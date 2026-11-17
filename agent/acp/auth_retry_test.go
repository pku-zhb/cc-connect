package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const fake401 = "\n⚠ UNAUTHENTICATED (code 401): Request had invalid authentication credentials. Expected OAuth 2 access token, login cookie or other valid authentication credential."

// fakeAuthAgent is a scripted ACP agent. Modes (CC_ACP_FAKE_AUTH):
//
//	once     the first prompt ends with the 401 message, later prompts work
//	always   every prompt ends with the 401 message
//	rpcerror the first prompt ends with the 401 message, later prompts fail
//	chunked  like once, but the 401 message arrives in two chunks
//	never    every prompt works
//
// Each prompt text is appended to the file named by CC_ACP_FAKE_LOG.
func fakeAuthAgent(mode string) {
	enc := json.NewEncoder(os.Stdout)
	write := func(v any) { _ = enc.Encode(v) }
	text := func(t string) {
		write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "fake-1",
			"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": t}}}})
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	prompts := 0
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Prompt []struct{ Text string } `json:"prompt"`
			} `json:"params"`
		}
		_ = json.Unmarshal(sc.Bytes(), &req)
		switch req.Method {
		case "initialize":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": 1}})
		case "session/new":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"sessionId": "fake-1"}})
		case "session/prompt":
			prompts++
			prompt := ""
			if len(req.Params.Prompt) > 0 {
				prompt = req.Params.Prompt[0].Text
			}
			if f, err := os.OpenFile(os.Getenv("CC_ACP_FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString(prompt + "\n")
				_ = f.Close()
			}
			switch {
			case mode == "always" || (prompts == 1 && (mode == "once" || mode == "rpcerror")):
				text(fake401)
			case prompts == 1 && mode == "chunked":
				text("\n⚠ UNAUTHENTICATED (code 401): Request had invalid ")
				text("authentication credentials.")
			case mode == "rpcerror":
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32603, "message": "boom"}})
				continue
			default:
				text("done: " + prompt)
			}
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
		}
	}
}

func TestFakeAuthAgentHelper(t *testing.T) {
	if mode := os.Getenv("CC_ACP_FAKE_AUTH"); mode != "" {
		fakeAuthAgent(mode)
		os.Exit(0)
	}
}

func startFakeAuthSession(t *testing.T, mode string, cfg authRetryConfig, midTurn string) (*acpSession, string) {
	t.Helper()
	logFile := t.TempDir() + "/prompts.log"
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s, err := newACPSession(ctx, acpSessionConfig{
		command:      os.Args[0],
		args:         []string{"-test.run=TestFakeAuthAgentHelper"},
		extraEnv:     []string{"CC_ACP_FAKE_AUTH=" + mode, "CC_ACP_FAKE_LOG=" + logFile},
		workDir:      t.TempDir(),
		midTurnInput: midTurn,
		authRetry:    cfg.withDefaults(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, logFile
}

func fastRetry() authRetryConfig {
	return authRetryConfig{enabled: true, delay: 50 * time.Millisecond}
}

func promptLog(t *testing.T, path string) []string {
	t.Helper()
	b, _ := os.ReadFile(path)
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func TestIsAuthErrorText(t *testing.T) {
	for in, want := range map[string]bool{
		fake401:                                        true,
		"⚠ UNAUTHENTICATED (code 401): x":              true,
		"  \n⚠ UNAUTHENTICATED (code 401)":             true,
		"The server said ⚠ UNAUTHENTICATED (code 401)": false,
		"UNAUTHENTICATED (code 401)":                   false,
		"⚠ UNAUTHENTICATED (code 403)":                 false,
		"":                                             false,
	} {
		if got := isAuthErrorText(in); got != want {
			t.Errorf("isAuthErrorText(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestAuthRetryOptionsAndWorkspaceCarryOver(t *testing.T) {
	c := authRetryConfigFromOptions(map[string]any{})
	if c.enabled || c.delay != defaultAuthRetryDelay || c.prompt != defaultAuthRetryPrompt {
		t.Fatalf("defaults: %+v", c)
	}
	a, err := New(map[string]any{"cmd": "echo", "retry_unauthenticated": true, "retry_unauthenticated_delay_secs": int64(7), "retry_unauthenticated_prompt": "go on"})
	if err != nil {
		t.Fatal(err)
	}
	opts := a.(*Agent).WorkspaceAgentOptions()
	b, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	got := b.(*Agent).authRetry
	if !got.enabled || got.delay != 7*time.Second || got.prompt != "go on" {
		t.Fatalf("workspace agents lose the auto-retry options: %+v", got)
	}
	if off, _ := New(map[string]any{"cmd": "echo"}); off.(*Agent).WorkspaceAgentOptions()["retry_unauthenticated"] != nil {
		t.Fatal("disabled auto-retry must not be advertised to workspace agents")
	}
}

func TestAuthErrorRetriedOnceAndHidden(t *testing.T) {
	for _, midTurn := range []string{midTurnQueue, midTurnPrompt} {
		s, logFile := startFakeAuthSession(t, "once", fastRetry(), midTurn)
		go func() { _ = s.Send("the task", "", nil, nil) }()
		text, results, errs := collectTurn(t, s)
		if results != 1 || len(errs) != 0 {
			t.Fatalf("[%q] results=%d errs=%v", midTurn, results, errs)
		}
		if strings.Contains(text, "UNAUTHENTICATED") {
			t.Fatalf("[%q] the 401 must not reach the platform: %q", midTurn, text)
		}
		if !strings.Contains(text, "done: "+defaultAuthRetryPrompt) {
			t.Fatalf("[%q] retry output missing: %q", midTurn, text)
		}
		got := promptLog(t, logFile)
		if len(got) != 2 || got[0] != "the task" || got[1] != defaultAuthRetryPrompt {
			t.Fatalf("[%q] prompts = %q", midTurn, got)
		}
	}
}

func TestAuthRetryLimitIsOnePerUserTurn(t *testing.T) {
	s, logFile := startFakeAuthSession(t, "always", fastRetry(), midTurnPrompt)
	go func() { _ = s.Send("the task", "", nil, nil) }()
	text, results, errs := collectTurn(t, s)
	if results != 1 || len(errs) != 0 {
		t.Fatalf("results=%d errs=%v", results, errs)
	}
	if n := strings.Count(text, "UNAUTHENTICATED (code 401)"); n != 1 {
		t.Fatalf("the error must be reported once after the retry also fails, got %d: %q", n, text)
	}
	if got := promptLog(t, logFile); len(got) != 2 {
		t.Fatalf("expected the task plus exactly one retry, got %q", got)
	}

	// A new user turn gets a fresh budget: one more retry, then the error.
	go func() { _ = s.Send("second task", "", nil, nil) }()
	text, _, _ = collectTurn(t, s)
	if !strings.Contains(text, "UNAUTHENTICATED (code 401)") {
		t.Fatalf("second turn lost the error: %q", text)
	}
	got := promptLog(t, logFile)
	if len(got) != 4 || got[2] != "second task" || got[3] != defaultAuthRetryPrompt {
		t.Fatalf("second turn prompts = %q", got)
	}
}

func TestAuthRetryDisabledLeavesErrorUntouched(t *testing.T) {
	s, logFile := startFakeAuthSession(t, "once", authRetryConfig{}, midTurnPrompt)
	go func() { _ = s.Send("the task", "", nil, nil) }()
	text, results, errs := collectTurn(t, s)
	if results != 1 || len(errs) != 0 || !strings.Contains(text, "UNAUTHENTICATED (code 401)") {
		t.Fatalf("results=%d errs=%v text=%q", results, errs, text)
	}
	if got := promptLog(t, logFile); len(got) != 1 {
		t.Fatalf("prompts = %q", got)
	}
}

func TestAuthRetryFailureReportsOriginalError(t *testing.T) {
	s, logFile := startFakeAuthSession(t, "rpcerror", fastRetry(), midTurnPrompt)
	go func() { _ = s.Send("the task", "", nil, nil) }()
	var text string
	var gotErr bool
	deadline := time.After(10 * time.Second)
loop:
	for {
		select {
		case ev := <-s.Events():
			switch ev.Type {
			case core.EventText:
				text += ev.Content
			case core.EventError:
				gotErr = true
				break loop
			case core.EventResult:
				break loop
			}
		case <-deadline:
			t.Fatal("timeout")
		}
	}
	if !gotErr || !strings.Contains(text, "UNAUTHENTICATED (code 401)") {
		t.Fatalf("a failed retry must surface the original 401 and the error: err=%v text=%q", gotErr, text)
	}
	if got := promptLog(t, logFile); len(got) != 2 {
		t.Fatalf("prompts = %q", got)
	}
}

func TestAuthRetryHandlesChunkedErrorMessage(t *testing.T) {
	s, _ := startFakeAuthSession(t, "chunked", fastRetry(), midTurnQueue)
	go func() { _ = s.Send("the task", "", nil, nil) }()
	text, _, _ := collectTurn(t, s)
	if strings.Contains(text, "UNAUTHENTICATED") || strings.Contains(text, "authentication credentials") {
		t.Fatalf("a chunked 401 leaked: %q", text)
	}
}

func TestAuthRetrySkippedWhenTurnCancelled(t *testing.T) {
	cfg := authRetryConfig{enabled: true, delay: 400 * time.Millisecond}
	s, logFile := startFakeAuthSession(t, "once", cfg, midTurnPrompt)
	go func() { _ = s.Send("the task", "", nil, nil) }()
	time.Sleep(150 * time.Millisecond)
	_ = s.CancelTurn()
	text, results, _ := collectTurn(t, s)
	if results != 1 || strings.Contains(text, "UNAUTHENTICATED") {
		t.Fatalf("results=%d text=%q", results, text)
	}
	if got := promptLog(t, logFile); len(got) != 1 {
		t.Fatalf("a stopped turn must not be retried, prompts = %q", got)
	}
}

func TestOrdinaryTextIsNeverHeld(t *testing.T) {
	s, logFile := startFakeAuthSession(t, "never", fastRetry(), midTurnPrompt)
	go func() { _ = s.Send("the task", "", nil, nil) }()
	text, results, _ := collectTurn(t, s)
	if results != 1 || text != "done: the task" {
		t.Fatalf("results=%d text=%q", results, text)
	}
	if got := promptLog(t, logFile); len(got) != 1 {
		t.Fatalf("prompts = %q", got)
	}
}
