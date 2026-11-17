package acp

import (
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Auto-retry after a transient OAuth 401.
//
// Antigravity (agy) refreshes its OAuth access token only after it has
// expired, so a turn that is running at that moment ends with an ordinary
// agent message "⚠ UNAUTHENTICATED (code 401): ..." even though the next
// prompt works without signing in again (google-antigravity/antigravity-cli
// #1091). When enabled, the session holds back that message, waits a short
// time for the token refresh to land, and sends ONE fixed follow-up
// session/prompt on the same conversation so the turn can finish. If the
// retry fails too (another 401 or an error) the original error text is
// delivered exactly as before.

const (
	// authErrorMarker is how agy's final turn text starts after a 401.
	authErrorMarker = "⚠ UNAUTHENTICATED (code 401)"

	defaultAuthRetryDelay  = 30 * time.Second
	defaultAuthRetryPrompt = "Continue the previous task from where it stopped (it was interrupted by a transient auth error)."
)

// authRetryConfig is the user-facing configuration (agent options
// retry_unauthenticated, retry_unauthenticated_delay_secs,
// retry_unauthenticated_prompt).
type authRetryConfig struct {
	enabled bool
	delay   time.Duration
	prompt  string
}

func (c authRetryConfig) withDefaults() authRetryConfig {
	if c.delay <= 0 {
		c.delay = defaultAuthRetryDelay
	}
	if strings.TrimSpace(c.prompt) == "" {
		c.prompt = defaultAuthRetryPrompt
	}
	return c
}

// authRetryConfigFromOptions reads the auto-retry options of an agent config.
func authRetryConfigFromOptions(opts map[string]any) authRetryConfig {
	var c authRetryConfig
	switch v := opts["retry_unauthenticated"].(type) {
	case bool:
		c.enabled = v
	case string:
		c.enabled = strings.EqualFold(strings.TrimSpace(v), "true")
	}
	switch v := opts["retry_unauthenticated_delay_secs"].(type) {
	case int:
		c.delay = time.Duration(v) * time.Second
	case int64:
		c.delay = time.Duration(v) * time.Second
	case float64:
		c.delay = time.Duration(v * float64(time.Second))
	}
	c.prompt, _ = opts["retry_unauthenticated_prompt"].(string)
	return c.withDefaults()
}

// isAuthErrorText reports whether an agent text chunk is the 401 turn error.
func isAuthErrorText(text string) bool {
	return strings.HasPrefix(strings.TrimLeft(text, " \t\r\n"), authErrorMarker)
}

// authRetryState tracks the per-logical-turn retry budget and the held-back
// error message.
type authRetryState struct {
	cfg authRetryConfig

	mu   sync.Mutex
	used bool     // the one retry of this logical turn was already spent
	held []string // held-back error chunks of the current attempt

	cancelGen atomic.Int64 // bumped by CancelTurn; aborts a pending retry
}

// reset starts a new logical (user) turn with a fresh retry budget.
func (a *authRetryState) reset() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.used = false
	a.held = nil
	a.mu.Unlock()
}

// hold intercepts a text chunk. It returns true when the chunk belongs to a
// 401 error message that must not be shown yet.
func (a *authRetryState) hold(text string) bool {
	if a == nil || !a.cfg.enabled {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.used {
		return false
	}
	if len(a.held) == 0 && !isAuthErrorText(text) {
		return false
	}
	// First chunk starts with the marker; later chunks of the same message
	// follow it (the turn ends with the error).
	a.held = append(a.held, text)
	return true
}

func (a *authRetryState) heldText() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.Join(a.held, "")
}

func (a *authRetryState) takeHeld() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	t := strings.Join(a.held, "")
	a.held = nil
	return t
}

// claim spends the turn's single retry. It reports false when it was spent.
func (a *authRetryState) claim() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.used {
		return false
	}
	a.used = true
	return true
}

// onlyPromptOutstanding reports whether the settling prompt is the only one
// of the logical turn, i.e. the one that ends it.
func (s *acpSession) onlyPromptOutstanding() bool {
	if s.midTurnInput == midTurnQueue {
		return true
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	return s.outstanding <= 1
}

// flushHeldAuthError delivers a held-back 401 message unchanged.
func (s *acpSession) flushHeldAuthError(sid string) {
	if text := s.authRetry.takeHeld(); text != "" {
		s.emit(core.Event{Type: core.EventText, Content: text, SessionID: sid})
	}
}

// maybeAutoRetry runs after a session/prompt settled successfully. If the
// turn ended in a held-back 401 it waits, sends one fixed follow-up prompt on
// the same conversation and returns that prompt's response in place of the
// original. The caller still holds the turn's prompt slot, so no other prompt
// can end the logical turn in the meantime.
func (s *acpSession) maybeAutoRetry(sid string, res json.RawMessage) (json.RawMessage, error) {
	if s.authRetry == nil || !s.authRetry.cfg.enabled || s.authRetry.heldText() == "" {
		return res, nil
	}
	if !s.onlyPromptOutstanding() {
		// A newer prompt is still running and will end the turn; it decides.
		return res, nil
	}
	if !s.authRetry.claim() {
		s.flushHeldAuthError(sid)
		return res, nil
	}
	cfg := s.authRetry.cfg
	gen := s.authRetry.cancelGen.Load()
	slog.Warn("acp: turn ended with UNAUTHENTICATED (code 401); auto-retrying once",
		"session_id", sid, "delay", cfg.delay.String(), "prompt", cfg.prompt)

	timer := time.NewTimer(cfg.delay)
	select {
	case <-timer.C:
	case <-s.ctx.Done():
		timer.Stop()
		s.flushHeldAuthError(sid)
		return res, nil
	}
	if s.authRetry.cancelGen.Load() != gen {
		slog.Info("acp: auto-retry skipped: the turn was cancelled while waiting", "session_id", sid)
		s.authRetry.takeHeld()
		return res, nil
	}
	if !s.onlyPromptOutstanding() {
		slog.Info("acp: auto-retry skipped: a newer prompt arrived while waiting", "session_id", sid)
		s.authRetry.takeHeld()
		return res, nil
	}

	original := s.authRetry.takeHeld()
	params := map[string]any{
		"sessionId": sid,
		"prompt":    []any{map[string]any{"type": "text", "text": cfg.prompt}},
	}
	slog.Info("acp: auto-retry: sending follow-up session/prompt", "session_id", sid, "prompt", cfg.prompt)
	res2, err := s.tr.call(s.ctx, "session/prompt", params)
	if err != nil {
		slog.Warn("acp: auto-retry failed; reporting the original 401", "session_id", sid, "error", err)
		s.emit(core.Event{Type: core.EventText, Content: original, SessionID: sid})
		return nil, err
	}
	if s.authRetry.heldText() != "" {
		// Cannot happen once the budget is spent; keep the text visible anyway.
		s.flushHeldAuthError(sid)
	}
	slog.Info("acp: auto-retry: follow-up session/prompt settled", "session_id", sid, "response_len", len(res2))
	return res2, nil
}
