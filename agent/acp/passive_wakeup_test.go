package acp

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// fakeWakeupAgent mimics agy acp: after a prompt containing "delegate" ends,
// the backend later appends a wakeup turn to the history without sending any
// session/update. session/list exposes updatedAt and session/load replays
// the whole history. Counters are written to $CC_ACP_FAKE_STATS.
func fakeWakeupAgent() {
	enc := json.NewEncoder(os.Stdout)
	var mu sync.Mutex
	write := func(v any) { mu.Lock(); _ = enc.Encode(v); mu.Unlock() }
	update := func(u map[string]any) {
		write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "fake-1", "update": u}})
	}
	type item struct{ kind, text string }
	var (
		hmu                   sync.Mutex
		history               []item
		version               int
		prompts, lists, loads int
	)
	stats := func() {
		hmu.Lock()
		defer hmu.Unlock()
		// Write atomically: the test reads this file concurrently.
		path := os.Getenv("CC_ACP_FAKE_STATS")
		_ = os.WriteFile(path+".tmp", []byte(fmt.Sprintf("%d %d %d", prompts, lists, loads)), 0o644)
		_ = os.Rename(path+".tmp", path)
	}
	add := func(items ...item) {
		hmu.Lock()
		history = append(history, items...)
		version++
		hmu.Unlock()
	}
	chunk := func(kind, text string) {
		update(map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text}})
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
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
			reply(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true, "sessionCapabilities": map[string]any{"list": map[string]any{}}}})
		case "session/new":
			reply(map[string]any{"sessionId": "fake-1"})
		case "session/list":
			hmu.Lock()
			lists++
			v := version
			hmu.Unlock()
			reply(map[string]any{"sessions": []any{
				map[string]any{"sessionId": "other", "updatedAt": "x"},
				map[string]any{"sessionId": "fake-1", "updatedAt": fmt.Sprintf("2026-11-17T00:00:%02dZ", v)},
			}})
		case "session/load":
			hmu.Lock()
			loads++
			h := append([]item(nil), history...)
			hmu.Unlock()
			for _, it := range h {
				switch it.kind {
				case "tool":
					update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": it.text, "status": "completed", "title": "sleep"})
				default:
					chunk(it.kind, it.text)
				}
			}
			update(map[string]any{"sessionUpdate": "session_info_update", "title": "t"})
			reply(map[string]any{"sessionId": "fake-1"})
		case "session/prompt":
			hmu.Lock()
			prompts++
			hmu.Unlock()
			prompt := ""
			if len(req.Params.Prompt) > 0 {
				prompt = req.Params.Prompt[0].Text
			}
			chunk("user_message_chunk", prompt)
			chunk("agent_message_chunk", "Started the ")
			chunk("agent_message_chunk", "subagents.")
			add(item{"user_message_chunk", prompt}, item{"agent_message_chunk", "Started the subagents."})
			reply(map[string]any{"stopReason": "end_turn"})
			if strings.Contains(prompt, "delegate") {
				go func() {
					// Like agy: updatedAt moves when the subagent's message
					// arrives; the agent's answer lands later without a bump.
					time.Sleep(300 * time.Millisecond)
					add()
					time.Sleep(400 * time.Millisecond)
					hmu.Lock()
					history = append(history, item{"tool", "t1"}, item{"agent_message_chunk", "Wakeup result A"}, item{"tool", "t2"}, item{"agent_message_chunk", "Final B"})
					hmu.Unlock()
				}()
			}
		}
		stats()
	}
}

func TestFakeWakeupAgentHelper(t *testing.T) {
	if os.Getenv("CC_ACP_FAKE_STATS") != "" {
		fakeWakeupAgent()
		os.Exit(0)
	}
}

func startFakeWakeupSession(t *testing.T, cfg passiveWakeupConfig) (*acpSession, func() (prompts, lists, loads int)) {
	t.Helper()
	statsPath := filepath.Join(t.TempDir(), "stats")
	s, err := newACPSession(t.Context(), acpSessionConfig{
		command:       os.Args[0],
		args:          []string{"-test.run=TestFakeWakeupAgentHelper"},
		extraEnv:      []string{"CC_ACP_FAKE_STATS=" + statsPath},
		workDir:       t.TempDir(),
		midTurnInput:  midTurnPrompt,
		passiveWakeup: cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, func() (p, l, ld int) {
		b, _ := os.ReadFile(statsPath)
		_, _ = fmt.Sscanf(string(b), "%d %d %d", &p, &l, &ld)
		return
	}
}

func fastPassive() passiveWakeupConfig {
	return passiveWakeupConfig{enabled: true, poll: 40 * time.Millisecond, settle: 200 * time.Millisecond, window: time.Minute, dbCap: time.Minute}
}

// waitResult returns the next EventResult content, or "" on timeout.
func waitResult(s *acpSession, d time.Duration) (string, bool) {
	timeout := time.After(d)
	for {
		select {
		case ev := <-s.Events():
			if ev.Type == core.EventResult {
				return ev.Content, true
			}
		case <-timeout:
			return "", false
		}
	}
}

func TestPassiveWakeupRelaysBackendTurnWithoutPrompting(t *testing.T) {
	s, stats := startFakeWakeupSession(t, fastPassive())
	go func() { _ = s.Send("please delegate", "", nil, nil) }()
	text, results, errs := collectTurn(t, s)
	if results != 1 || len(errs) != 0 || text != "Started the subagents." {
		t.Fatalf("foreground turn: results=%d errs=%v text=%q", results, errs, text)
	}
	got, ok := waitResult(s, 5*time.Second)
	if !ok || got != "Wakeup result A\n\nFinal B" {
		t.Fatalf("wakeup not relayed: ok=%v %q", ok, got)
	}
	if again, dup := waitResult(s, 800*time.Millisecond); dup {
		t.Fatalf("relayed twice: %q", again)
	}
	prompts, lists, loads := stats()
	if prompts != 1 {
		t.Fatalf("watcher sent %d prompts; it must never prompt", prompts)
	}
	if lists == 0 || loads < 1 || loads > passiveMaxReplays {
		t.Fatalf("lists=%d loads=%d, want polling and a bounded number of replays", lists, loads)
	}
	// The next user turn starts a fresh baseline: nothing old is repeated.
	go func() { _ = s.Send("thanks", "", nil, nil) }()
	if text, results, _ := collectTurn(t, s); results != 1 || text != "Started the subagents." {
		t.Fatalf("next turn: results=%d text=%q", results, text)
	}
	if again, dup := waitResult(s, 800*time.Millisecond); dup {
		t.Fatalf("stale wakeup repeated: %q", again)
	}
}

func TestPassiveWakeupIdleSessionDoesNotReplay(t *testing.T) {
	s, stats := startFakeWakeupSession(t, fastPassive())
	go func() { _ = s.Send("hello", "", nil, nil) }()
	if _, results, _ := collectTurn(t, s); results != 1 {
		t.Fatal("no turn result")
	}
	if got, ok := waitResult(s, 700*time.Millisecond); ok {
		t.Fatalf("unexpected relay %q", got)
	}
	if _, lists, loads := stats(); lists == 0 || loads != 0 {
		t.Fatalf("lists=%d loads=%d; unchanged updatedAt must not trigger a replay", lists, loads)
	}
}

func TestPassiveWakeupDisabledDoesNotPoll(t *testing.T) {
	s, stats := startFakeWakeupSession(t, passiveWakeupConfig{})
	go func() { _ = s.Send("please delegate", "", nil, nil) }()
	if _, results, _ := collectTurn(t, s); results != 1 {
		t.Fatal("no turn result")
	}
	time.Sleep(600 * time.Millisecond)
	if _, lists, loads := stats(); lists != 0 || loads != 0 {
		t.Fatalf("disabled watcher polled: lists=%d loads=%d", lists, loads)
	}
}

func TestPassiveWakeupWaitsForRunningSteps(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "fake-1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The subagent's message (101) is in, the agent has not answered yet.
	if _, err := db.Exec(`create table steps (idx integer primary key, step_type integer, status integer); insert into steps values (0, 14, 3), (1, 15, 3), (2, 101, 3)`); err != nil {
		t.Fatal(err)
	}
	cfg := fastPassive()
	cfg.dbDir = dir
	s, stats := startFakeWakeupSession(t, cfg)
	go func() { _ = s.Send("please delegate", "", nil, nil) }()
	if _, results, _ := collectTurn(t, s); results != 1 {
		t.Fatal("no turn result")
	}
	if got, ok := waitResult(s, 1200*time.Millisecond); ok {
		t.Fatalf("relayed before the agent answered the message: %q", got)
	}
	if _, _, loads := stats(); loads != 0 {
		t.Fatalf("replayed %d times while running", loads)
	}
	if _, err := db.Exec(`insert into steps values (3, 15, 2)`); err != nil {
		t.Fatal(err)
	}
	if got, ok := waitResult(s, 600*time.Millisecond); ok {
		t.Fatalf("relayed while the answer is still generating: %q", got)
	}
	if _, err := db.Exec(`update steps set status = 3`); err != nil {
		t.Fatal(err)
	}
	if got, ok := waitResult(s, 5*time.Second); !ok || got != "Wakeup result A\n\nFinal B" {
		t.Fatalf("after completion: ok=%v %q", ok, got)
	}
}

func TestDiffReplay(t *testing.T) {
	items := []replayItem{
		{"user", "old"}, {"agent", "old answer"},
		{"user", "task"}, {"agent", "Started the "}, {"agent", "subagents."}, {"other", ""},
		{"agent", "Result one"}, {"other", ""}, {"agent", "Result two"},
	}
	fresh, norm, ok := diffReplay(items, normalizeReplayText("Started the subagents."))
	if !ok || strings.Join(fresh, "|") != "Result one|Result two" || norm != "Startedthesubagents.ResultoneResulttwo" {
		t.Fatalf("fresh=%q norm=%q ok=%v", fresh, norm, ok)
	}
	// Whitespace differences between live chunks and replay do not matter.
	if fresh, _, ok := diffReplay(items, normalizeReplayText("Started  the\nsubagents.Result one")); !ok || strings.Join(fresh, "|") != "Result two" {
		t.Fatalf("whitespace: fresh=%q ok=%v", fresh, ok)
	}
	// Nothing new.
	if fresh, _, ok := diffReplay(items, normalizeReplayText("Started the subagents.Result oneResult two")); !ok || len(fresh) != 0 {
		t.Fatalf("no new: fresh=%q ok=%v", fresh, ok)
	}
	// A replay that does not match what the chat saw is not relayed.
	if fresh, _, ok := diffReplay(items, "Somethingelse"); ok || fresh != nil {
		t.Fatalf("mismatch must not relay: fresh=%q ok=%v", fresh, ok)
	}
}

func TestPassiveWakeupOptions(t *testing.T) {
	cfg, err := parsePassiveWakeupConfig(map[string]any{"passive_wakeup_forward": true, "passive_wakeup_poll_secs": int64(20), "passive_wakeup_settle_secs": 90, "passive_wakeup_db_dir": "off"})
	if err != nil || !cfg.enabled || cfg.poll != 20*time.Second || cfg.settle != 90*time.Second || cfg.window != defaultPassiveWindow || cfg.dbDir != "" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	if cfg, _ := parsePassiveWakeupConfig(map[string]any{"passive_wakeup_forward": "on"}); !strings.HasSuffix(cfg.dbDir, filepath.Join(".gemini", "antigravity-cli", "conversations")) {
		t.Fatalf("default db dir: %q", cfg.dbDir)
	}
	if cfg, _ := parsePassiveWakeupConfig(map[string]any{}); cfg.enabled {
		t.Fatal("must be opt-in")
	}
	for _, bad := range []map[string]any{{"passive_wakeup_forward": "maybe"}, {"passive_wakeup_poll_secs": 0}, {"passive_wakeup_settle_secs": "x"}} {
		if _, err := parsePassiveWakeupConfig(bad); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	a, err := New(map[string]any{"cmd": "echo", "passive_wakeup_forward": true, "passive_wakeup_settle_secs": 60})
	if err != nil {
		t.Fatal(err)
	}
	opts := a.(*Agent).WorkspaceAgentOptions()
	if opts["passive_wakeup_forward"] != true || opts["passive_wakeup_settle_secs"] != 60 {
		t.Fatalf("workspace agents lose passive options: %v", opts)
	}
}
