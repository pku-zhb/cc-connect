package acp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/chenhg5/cc-connect/core"
	_ "modernc.org/sqlite"
)

// Passive forwarding of agent-initiated ("wakeup") turns.
//
// agy's invoke_subagent is asynchronous: the parent ends its turn and the
// agy backend later runs a new parent turn when a subagent reports back.
// agy acp only streams session/update while a client session/prompt is
// open, so that turn never reaches the chat. This watcher never prompts the
// agent. While the session is idle it polls session/list for the session's
// updatedAt; when it moved and has settled, it replays the conversation
// with session/load on the same process, diffs the replayed agent text
// against what the chat already received and relays only the new text as
// an out-of-turn reply.

type passiveWakeupConfig struct {
	enabled bool
	poll    time.Duration // session/list interval while armed
	settle  time.Duration // updatedAt must stay unchanged this long
	window  time.Duration // stop watching this long after the last turn
	dbDir   string        // agy conversations dir for a read-only running check; "" disables
	dbCap   time.Duration // stop trusting a "running" DB answer after this long
}

const (
	defaultPassivePoll   = 30 * time.Second
	defaultPassiveSettle = 75 * time.Second
	defaultPassiveWindow = 6 * time.Hour
	defaultPassiveDBCap  = 15 * time.Minute
	passiveMaxFailures   = 5
	passiveMaxReplays    = 8 // replays per wakeup when no text shows up
	passiveLoadTimeout   = 2 * time.Minute
)

func parsePassiveWakeupConfig(opts map[string]any) (passiveWakeupConfig, error) {
	cfg := passiveWakeupConfig{poll: defaultPassivePoll, settle: defaultPassiveSettle, window: defaultPassiveWindow, dbCap: defaultPassiveDBCap}
	on, err := optBool(opts["passive_wakeup_forward"])
	if err != nil {
		return cfg, fmt.Errorf("acp: passive_wakeup_forward: %w", err)
	}
	cfg.enabled = on
	for key, dst := range map[string]*time.Duration{
		"passive_wakeup_poll_secs":   &cfg.poll,
		"passive_wakeup_settle_secs": &cfg.settle,
		"passive_wakeup_window_mins": &cfg.window,
	} {
		v, ok, err := optNumber(opts[key])
		if err != nil {
			return cfg, fmt.Errorf("acp: %s: %w", key, err)
		}
		if !ok {
			continue
		}
		unit := time.Second
		if strings.HasSuffix(key, "_mins") {
			unit = time.Minute
		}
		if v <= 0 {
			return cfg, fmt.Errorf("acp: %s must be > 0", key)
		}
		*dst = time.Duration(v * float64(unit))
	}
	dbDir, _ := opts["passive_wakeup_db_dir"].(string)
	switch dbDir = strings.TrimSpace(dbDir); strings.ToLower(dbDir) {
	case "off", "none", "false":
		dbDir = ""
	case "":
		if cfg.enabled {
			if home, err := os.UserHomeDir(); err == nil {
				dbDir = filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
			}
		}
	}
	cfg.dbDir = dbDir
	return cfg, nil
}

func optBool(v any) (bool, error) {
	switch t := v.(type) {
	case nil:
		return false, nil
	case bool:
		return t, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "", "off", "false", "no":
			return false, nil
		case "on", "true", "yes":
			return true, nil
		}
	}
	return false, fmt.Errorf("want true or false, got %v", v)
}

func optNumber(v any) (float64, bool, error) {
	switch t := v.(type) {
	case nil:
		return 0, false, nil
	case int:
		return float64(t), true, nil
	case int64:
		return float64(t), true, nil
	case float64:
		return t, true, nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0, false, err
		}
		return f, true, nil
	}
	return 0, false, fmt.Errorf("want a number, got %T", v)
}

// passiveState is the session's view of what the chat already received
// since the last user message, plus the replay capture buffer.
type passiveState struct {
	cfg passiveWakeupConfig

	// loadMu serialises a passive session/load with prompt sends: a prompt
	// is never sent while replay updates are being captured.
	loadMu      sync.Mutex
	activeSends int // guarded by loadMu

	mu        sync.Mutex
	knownNorm string // normalised agent text delivered after the last user message
	capturing bool
	capture   []replayItem

	arm chan struct{}
}

type replayItem struct {
	kind string // "user", "agent", "other"
	text string
}

func newPassiveState(cfg passiveWakeupConfig) *passiveState {
	if !cfg.enabled {
		return nil
	}
	return &passiveState{cfg: cfg, arm: make(chan struct{}, 1)}
}

func normalizeReplayText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

func updateChunkText(update json.RawMessage) string {
	var u struct {
		Content json.RawMessage `json:"content"`
		Text    string          `json:"text"`
	}
	if json.Unmarshal(update, &u) != nil {
		return ""
	}
	if u.Text != "" {
		return u.Text
	}
	var c struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(u.Content, &c) == nil && c.Text != "" {
		return c.Text
	}
	var str string
	if json.Unmarshal(u.Content, &str) == nil {
		return str
	}
	return ""
}

// observe records a live or replayed session/update. It reports true when
// the update was captured for a passive replay and must not reach the
// event queue.
func (p *passiveState) observe(params json.RawMessage) bool {
	if p == nil {
		return false
	}
	var wrap struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil {
		return false
	}
	kind := sessionUpdateKind(wrap.Update)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.capturing {
		item := replayItem{kind: "other"}
		switch kind {
		case "user_message_chunk":
			item = replayItem{kind: "user", text: updateChunkText(wrap.Update)}
		case "agent_message_chunk":
			item = replayItem{kind: "agent", text: updateChunkText(wrap.Update)}
		case "agent_thought_chunk", "tool_call", "tool_call_update", "plan":
		default:
			return true // control updates carry no history position
		}
		p.capture = append(p.capture, item)
		return true
	}
	switch kind {
	case "user_message_chunk":
		p.knownNorm = ""
	case "agent_message_chunk":
		p.knownNorm += normalizeReplayText(updateChunkText(wrap.Update))
	}
	return false
}

func sessionUpdateKind(update json.RawMessage) string {
	var h struct {
		Kind string `json:"sessionUpdate"`
	}
	_ = json.Unmarshal(update, &h)
	return h.Kind
}

// diffReplay returns the agent messages after the last user message that
// the chat has not seen. ok is false when the replay does not start with
// the delivered text, so the caller cannot tell old from new.
func diffReplay(items []replayItem, knownNorm string) (fresh []string, replayNorm string, ok bool) {
	last := -1
	for i, it := range items {
		if it.kind == "user" {
			last = i
		}
	}
	// Group consecutive agent chunks into messages.
	var msgs []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			msgs = append(msgs, cur.String())
			cur.Reset()
		}
	}
	for _, it := range items[last+1:] {
		if it.kind == "agent" {
			cur.WriteString(it.text)
			continue
		}
		flush()
	}
	flush()
	acc := ""
	for _, m := range msgs {
		n := normalizeReplayText(m)
		if len(acc) >= len(knownNorm) {
			if strings.TrimSpace(m) != "" {
				fresh = append(fresh, strings.TrimSpace(m))
			}
		} else if !strings.HasPrefix(knownNorm, acc+n) && !strings.HasPrefix(acc+n, knownNorm) {
			return nil, "", false
		}
		acc += n
	}
	if !strings.HasPrefix(acc, knownNorm) {
		return nil, "", false
	}
	return fresh, acc, true
}

func (s *acpSession) passiveArm() {
	if s.passive == nil {
		return
	}
	select {
	case s.passive.arm <- struct{}{}:
	default:
	}
}

// passiveBeginSend blocks while a passive replay is running and marks a
// send as active so no new replay starts until it returns.
func (s *acpSession) passiveBeginSend() func() {
	if s.passive == nil {
		return func() {}
	}
	s.passive.loadMu.Lock()
	s.passive.activeSends++
	s.passive.loadMu.Unlock()
	return func() {
		s.passive.loadMu.Lock()
		s.passive.activeSends--
		s.passive.loadMu.Unlock()
	}
}

// passiveIdleLocked reports whether no prompt is pending; callers hold loadMu.
func (s *acpSession) passiveIdleLocked() bool {
	if s.passive.activeSends > 0 || s.promptInFlight.Load() > 0 {
		return false
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	return s.outstanding == 0
}

func (s *acpSession) listUpdatedAt(ctx context.Context) (string, bool, error) {
	sid := s.currentACPSessionID()
	if sid == "" {
		return "", false, fmt.Errorf("no session id")
	}
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{"cwd": s.workDir}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := s.tr.call(ctx, "session/list", params)
		if err != nil {
			if rpcErr, ok := err.(*rpcErrPayload); ok && (rpcErr.Code == -32601 || rpcErr.Code == -32600) {
				return "", false, errListUnsupported
			}
			return "", false, err
		}
		var out struct {
			Sessions   []acpSessionListEntry `json:"sessions"`
			NextCursor string                `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", false, err
		}
		for _, e := range out.Sessions {
			if e.SessionID == sid {
				return e.UpdatedAt, true, nil
			}
		}
		if out.NextCursor == "" || out.NextCursor == cursor {
			break
		}
		cursor = out.NextCursor
	}
	return "", false, nil
}

var errListUnsupported = fmt.Errorf("session/list unsupported")

// conversationSettled is a best-effort, read-only look at agy's
// conversation DB. The turn is settled when no step is still in progress
// and the newest step is the agent's own response (or a final API error),
// not an incoming message it has yet to answer. known is false when the DB
// cannot be read, in which case the caller relies on timing alone.
func (s *acpSession) conversationSettled() (settled, known bool) {
	dir := s.passive.cfg.dbDir
	sid := s.currentACPSessionID()
	if dir == "" || sid == "" || strings.ContainsAny(sid, `/\`) {
		return false, false
	}
	path := filepath.Join(dir, sid+".db")
	if _, err := os.Stat(path); err != nil {
		return false, false
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return false, false
	}
	defer db.Close()
	// Observed agy step statuses: 3 done, 6/7 cancelled or failed, 2 and 8
	// while a tool or model call is in progress. Step types: 15 agent
	// response, 17 API error, 101 incoming message, 14 user input.
	var open, lastType int
	if err := db.QueryRow(`select count(*) from steps where status not in (3, 6, 7)`).Scan(&open); err != nil {
		return false, false
	}
	if err := db.QueryRow(`select step_type from steps order by idx desc limit 1`).Scan(&lastType); err != nil {
		return false, false
	}
	return open == 0 && (lastType == 15 || lastType == 17), true
}

func (s *acpSession) runPassiveWakeup() {
	defer s.wg.Done()
	p := s.passive
	ticker := time.NewTicker(p.cfg.poll)
	defer ticker.Stop()
	var (
		armedUntil time.Time
		baseline   string // updatedAt already handled
		cand       string // updatedAt seen moving, not yet handled
		candSince  time.Time
		lastTry    time.Time
		tries      int
		failures   int
	)
	poll := func() (string, bool) {
		ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
		defer cancel()
		u, found, err := s.listUpdatedAt(ctx)
		if err == errListUnsupported {
			slog.Info("acp: passive wakeup disabled, agent lacks session/list", "session_id", s.currentACPSessionID())
			armedUntil = time.Time{}
			return "", false
		}
		if err != nil || !found {
			failures++
			if failures >= passiveMaxFailures {
				slog.Warn("acp: passive wakeup watch stopped after errors", "session_id", s.currentACPSessionID(), "error", err, "found", found)
				armedUntil = time.Time{}
			}
			return "", false
		}
		failures = 0
		return u, true
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-p.arm:
			armedUntil = time.Now().Add(p.cfg.window)
			cand, tries, failures = "", 0, 0
			baseline, _ = poll()
			continue
		case <-ticker.C:
		}
		if armedUntil.IsZero() || time.Now().After(armedUntil) {
			continue
		}
		p.loadMu.Lock()
		idle := s.passiveIdleLocked()
		p.loadMu.Unlock()
		if !idle {
			cand = ""
			continue
		}
		u, ok := poll()
		if !ok {
			continue
		}
		now := time.Now()
		switch {
		case baseline == "":
			baseline = u
			continue
		case u != baseline && u != cand:
			// A new message woke the agent: (re)start waiting for it to settle.
			cand, candSince, tries = u, now, 0
			continue
		case cand == "":
			continue
		}
		if now.Sub(candSince) < p.cfg.settle || (tries > 0 && now.Sub(lastTry) < p.cfg.settle) {
			continue
		}
		settled, known := s.conversationSettled()
		if known && !settled && now.Sub(candSince) < p.cfg.dbCap {
			continue
		}
		relayed, looked := s.forwardWakeup()
		if !looked {
			continue
		}
		tries++
		lastTry = now
		// agy bumps updatedAt when the message arrives, not when the agent
		// answers, and a replay can lag the DB even once it says the turn is
		// over, so an empty replay is retried (spaced by settle) up to
		// passiveMaxReplays times.
		if relayed || tries >= passiveMaxReplays {
			baseline, cand = cand, ""
		}
	}
}

// forwardWakeup replays the conversation and relays new agent text.
// looked is false when it did not get to replay (a prompt started, load
// failed) so the watcher retries on the next poll.
func (s *acpSession) forwardWakeup() (relayed, looked bool) {
	text, looked := s.replayNewText()
	if text != "" {
		// Emit outside loadMu: a blocked event queue must not stall Send.
		s.emit(core.Event{Type: core.EventResult, SessionID: s.currentACPSessionID(), Content: text, Done: true})
	}
	return text != "", looked
}

func (s *acpSession) replayNewText() (string, bool) {
	p := s.passive
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	if !s.passiveIdleLocked() {
		return "", false
	}
	sid := s.currentACPSessionID()
	p.mu.Lock()
	p.capturing, p.capture = true, nil
	known := p.knownNorm
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, passiveLoadTimeout)
	start := time.Now()
	_, err := s.tr.call(ctx, "session/load", map[string]any{"sessionId": sid, "cwd": s.workDir, "mcpServers": []any{}})
	cancel()
	p.mu.Lock()
	items := p.capture
	p.capturing, p.capture = false, nil
	p.mu.Unlock()
	if err != nil {
		slog.Warn("acp: passive wakeup replay failed", "session_id", sid, "error", err)
		return "", false
	}
	fresh, replayNorm, ok := diffReplay(items, known)
	p.mu.Lock()
	if ok {
		p.knownNorm = replayNorm
	} else {
		// Re-baseline so a later wakeup can still be relayed; skip this one
		// rather than risk repeating text the chat already has.
		_, p.knownNorm, _ = diffReplay(items, "")
	}
	p.mu.Unlock()
	slog.Info("acp: passive wakeup replay", "session_id", sid, "items", len(items), "new_messages", len(fresh), "matched", ok, "elapsed", time.Since(start))
	return strings.Join(fresh, "\n\n"), true
}
