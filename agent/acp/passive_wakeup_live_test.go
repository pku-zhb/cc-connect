package acp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPassiveWakeupLiveAgy runs against a real agy acp (opt-in, uses model
// quota): the parent launches a subagent and ends its turn; the watcher
// must relay the backend wakeup turn without sending another prompt.
//
//	CC_AGY_LIVE_CMD=$HOME/.local/bin/agy go test ./agent/acp -run TestPassiveWakeupLiveAgy -v -timeout 15m
func TestPassiveWakeupLiveAgy(t *testing.T) {
	cmd := os.Getenv("CC_AGY_LIVE_CMD")
	if cmd == "" {
		t.Skip("set CC_AGY_LIVE_CMD to run")
	}
	home, _ := os.UserHomeDir()
	cfg := passiveWakeupConfig{enabled: true, poll: 5 * time.Second, settle: 20 * time.Second, window: 30 * time.Minute, dbCap: 10 * time.Minute,
		dbDir: filepath.Join(home, ".gemini", "antigravity-cli", "conversations")}
	s, err := newACPSession(t.Context(), acpSessionConfig{command: cmd, args: []string{"acp"}, workDir: t.TempDir(), midTurnInput: midTurnPrompt, passiveWakeup: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	go func() {
		_ = s.Send("Test of subagents. Call invoke_subagent exactly once to start one subagent whose task is: run the shell command `sleep 30; echo SUBAGENT_DONE` "+
			"and then send_message its output back to you. After launching it, do NOT wait, poll, sleep or set timers: end your turn immediately with the single line LAUNCHED. "+
			"When you later receive the subagent's message, reply with the single line PASSIVE_OK.", "", nil, nil)
	}()
	first, ok := waitResult(s, 5*time.Minute)
	t.Logf("foreground result ok=%v %q (session %s)", ok, first, s.currentACPSessionID())
	got, ok := waitResult(s, 8*time.Minute)
	if !ok || !strings.Contains(got, "PASSIVE_OK") {
		t.Fatalf("wakeup not relayed: ok=%v %q", ok, got)
	}
	t.Logf("relayed wakeup: %q", got)
}
