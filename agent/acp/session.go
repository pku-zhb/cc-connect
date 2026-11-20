package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// toolInputCacheMaxEntries caps toolInputByID growth; beyond this we evict
// roughly half the map (iteration order is arbitrary) to bound memory.
const toolInputCacheMaxEntries = 1000

type acpSession struct {
	workDir string
	events  chan core.Event
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	alive   atomic.Bool

	cmd *exec.Cmd
	tr  *transport

	acpSessMu sync.RWMutex
	acpSessID string

	sendMu sync.Mutex

	// Mid-turn input (see mid_turn.go). outstanding counts session/prompt
	// calls belonging to the current logical turn; activeTools holds tool
	// calls still running.
	midTurnInput string
	authRetry    *authRetryState // 401 auto-retry (see auth_retry.go)
	interjectMu  sync.Mutex
	turnMu       sync.Mutex
	turnCond     *sync.Cond
	outstanding  int
	activeTools  map[string]struct{}

	permMu   sync.Mutex
	permByID map[string]permState

	toolInputMu   sync.Mutex
	toolInputByID map[string]string // toolCallId -> summarized tool input
	toolNameMu    sync.Mutex
	toolNameByID  map[toolCallKey]string

	// modesMu guards availableModes and currentMode. Both fields are
	// populated on handshake (session/new or session/load response) and
	// updated whenever SetLiveMode succeeds or the server announces a
	// mode change via session/update.
	modesMu        sync.RWMutex
	availableModes []acpModeInfo
	currentMode    string

	controlsMu        sync.RWMutex
	configWriteMu     sync.Mutex
	configOptions     []core.SessionConfigOption
	sessionUsage      *core.SessionUsage
	accountUsage      *core.UsageReport
	accountUsageReady chan struct{}
	accountUsageOnce  sync.Once
	usageBackend      usageBackend
	command           string
	extraEnv          []string
	displayName       string
	cliRunner         usageCommandRunner
	agyUsage          *core.UsageReport
	agyUsageAt        time.Time

	// promptInFlight tracks active session/prompt RPCs. Text chunks that
	// arrive while no prompt is in flight belong to background work (kimi
	// acp runs /compact asynchronously and reports "Compaction completed"
	// long after the /compact prompt's turn has ended) — they get a
	// synthetic EventResult so the engine's unsolicited reader relays them
	// to the platform instead of buffering them until the next turn.
	promptInFlight atomic.Int32

	// Out-of-turn (wake-up) output is closed with one synthetic EventResult
	// once the stream has been quiet for bgQuiet, so a reply that arrives as
	// many chunks becomes a single message. See background_quiet.go.
	bg bgQuietState

	// Replay updates restore cached controls but must never fill the live event queue.
	replaying atomic.Bool
	// Muse supplies an explicit boundary for multi-chunk background answers.
	explicitBackgroundCompletion atomic.Bool

	callbacks sessionCallbacks // may be nil (tests, integration harness)
}

type permState struct {
	RPCID   json.RawMessage
	Options []permissionOption
}

// acpSessionConfig bundles the inputs newACPSession needs. It's a
// struct rather than a long positional argument list because we keep
// adding optional knobs (initialMode, callbacks) and would otherwise
// break every call site each time.
type acpSessionConfig struct {
	command         string
	args            []string
	extraEnv        []string
	workDir         string
	resumeSessionID string
	authMethod      string
	initialModel    string
	initialEffort   string
	initialMode     string // if non-empty, applied via session/set_mode after session/new
	midTurnInput    string // normalized mid_turn_input mode
	authRetry       authRetryConfig
	usageBackend    usageBackend
	displayName     string
	callbacks       sessionCallbacks // may be nil
}

func newACPSession(ctx context.Context, cfg acpSessionConfig) (*acpSession, error) {
	absWorkDir, err := filepath.Abs(cfg.workDir)
	if err != nil {
		absWorkDir = cfg.workDir
	}

	sessionCtx, cancel := context.WithCancel(ctx)
	s := &acpSession{
		workDir:           absWorkDir,
		events:            make(chan core.Event, 128),
		ctx:               sessionCtx,
		cancel:            cancel,
		permByID:          make(map[string]permState),
		toolInputByID:     make(map[string]string),
		acpSessID:         cfg.resumeSessionID,
		accountUsageReady: make(chan struct{}),
		callbacks:         cfg.callbacks,
		midTurnInput:      cfg.midTurnInput,
		authRetry:         &authRetryState{cfg: cfg.authRetry},
		usageBackend:      cfg.usageBackend,
		command:           cfg.command,
		extraEnv:          append([]string(nil), cfg.extraEnv...),
		displayName:       cfg.displayName,
		activeTools:       make(map[string]struct{}),
	}
	s.turnCond = sync.NewCond(&s.turnMu)
	s.alive.Store(true)

	cmd := exec.CommandContext(sessionCtx, cfg.command, cfg.args...)
	cmd.Dir = absWorkDir
	cmd.Env = core.MergeEnv(os.Environ(), cfg.extraEnv)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("acp: stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(&stderrBuf, os.Stderr)

	s.cmd = cmd
	s.tr = newTransport(stdout, stdin, s.onNotification, s.onServerRequest)

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("acp: start %s: %w", cfg.command, err)
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.tr.readLoop(sessionCtx)
		waitErr := cmd.Wait()
		if waitErr != nil {
			msg := stderrBuf.String()
			if msg != "" {
				slog.Error("acp: process exited", "error", waitErr, "stderr", msg)
				s.emit(core.Event{Type: core.EventError, Error: fmt.Errorf("%s", strings.TrimSpace(msg))})
			} else {
				slog.Debug("acp: process exited", "error", waitErr)
			}
		}
		s.alive.Store(false)
	}()

	if err := s.handshake(cfg.resumeSessionID, cfg.authMethod); err != nil {
		_ = s.Close()
		return nil, err
	}

	if err := s.applyInitialConfig(cfg.initialModel, cfg.initialEffort); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("acp: apply workspace configuration: %w", err)
	}

	// Apply the agent-level mode preference now that we have a session
	// id. A rejected requested policy must fail startup instead of silently
	// running under a different approval policy.
	if strings.TrimSpace(cfg.initialMode) != "" {
		if ok := s.SetLiveMode(cfg.initialMode); !ok {
			_ = s.Close()
			return nil, fmt.Errorf("acp: requested permission mode %q could not be applied", cfg.initialMode)
		}
	}

	return s, nil
}

// handshake runs initialize → optional authenticate → session/load or
// session/new, and caches any modes the server advertises so
// SetLiveMode / PermissionModes can answer correctly.
func (s *acpSession) handshake(resumeSessionID string, authMethod string) error {
	initParams := map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"_meta": map[string]any{"muse": map[string]any{"capabilities": []string{"backgroundTurns"}}},
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
		},
		"clientInfo": map[string]any{
			"name":    "cc-connect",
			"version": "1.0.0",
		},
	}
	res, err := s.tr.call(s.ctx, "initialize", initParams)
	if err != nil {
		return fmt.Errorf("acp: initialize: %w", err)
	}

	var initOut acpInitializeResult
	if err := json.Unmarshal(res, &initOut); err != nil {
		return fmt.Errorf("acp: parse initialize result: %w", err)
	}
	s.explicitBackgroundCompletion.Store(initOut.AgentInfo.Name == "muse-acp")
	listSupported := len(initOut.AgentCapabilities.SessionCapabilities.List) > 0
	resumeSupported := len(initOut.AgentCapabilities.SessionCapabilities.Resume) > 0
	slog.Debug("acp: initialized",
		"protocol", initOut.ProtocolVersion,
		"load_session", initOut.AgentCapabilities.LoadSession,
		"resume_session", resumeSupported,
		"list_sessions", listSupported,
	)
	if s.callbacks != nil {
		s.callbacks.reportListSupported(listSupported)
	}

	if strings.TrimSpace(authMethod) != "" {
		if _, err := s.tr.call(s.ctx, "authenticate", map[string]any{
			"methodId": authMethod,
		}); err != nil {
			return fmt.Errorf("acp: authenticate (%s): %w", authMethod, err)
		}
		slog.Debug("acp: authenticated", "method_id", authMethod)
	}

	// Resume the persisted session when the identifier is a real one and
	// the server advertises a way to do it. ACP offers two optional
	// capabilities: `session/load` (loadSession) and `session/resume`
	// (sessionCapabilities.resume). Servers are free to implement only
	// the latter, so prefer the newer `session/resume` and fall back to
	// `session/load`; a server advertising neither is simply started
	// fresh. Resuming by a new session id would silently drop the
	// conversation, so this must not degrade to `session/new` while a
	// resume capability is still on the table.
	if resumeSessionID != "" && resumeSessionID != core.ContinueSession {
		var resumeMethod string
		switch {
		case resumeSupported:
			resumeMethod = "session/resume"
		case initOut.AgentCapabilities.LoadSession:
			resumeMethod = "session/load"
		}
		// Historical messages are already persisted. Consume control updates during
		// replay without publishing old text/tool events to the bounded live queue:
		// the engine cannot drain it until this handshake has returned.
		if resumeMethod != "" {
			s.replaying.Store(true)
			resumeRes, err := s.tr.call(s.ctx, resumeMethod, map[string]any{
				"sessionId":  resumeSessionID,
				"cwd":        s.workDir,
				"mcpServers": []any{},
			})
			s.replaying.Store(false)
			if err != nil {
				if s.ctx.Err() != nil {
					return fmt.Errorf("acp: %s: %w", resumeMethod, err)
				}
				slog.Warn("acp: session resume failed, starting new session",
					"method", resumeMethod, "error", err)
			} else {
				var rr struct {
					SessionID string         `json:"sessionId"`
					Modes     *acpModesBlock `json:"modes"`
				}
				if uerr := json.Unmarshal(resumeRes, &rr); uerr != nil {
					// The body is allowed to be a configOptions-only
					// object, but a malformed one is worth a trace: we
					// adopt the requested id regardless, so this line is
					// the only evidence it happened.
					slog.Debug("acp: parse resume result failed, keeping requested session id",
						"method", resumeMethod, "error", uerr)
				}
				// A successful resume acknowledges the id we asked for.
				// Servers may echo it back, but some (e.g. servers that
				// only return configOptions) omit it - adopting the
				// requested id is the correct reading either way. Without
				// this, a server that returns no sessionId would never be
				// resumed and the conversation would be silently replaced
				// by a fresh session.
				resumedID := rr.SessionID
				if resumedID == "" {
					resumedID = resumeSessionID
				}
				s.setACPSessionID(resumedID)
				s.absorbModes(rr.Modes)
				if err := s.absorbConfigJSON(resumeRes); err != nil {
					return err
				}
				return nil
			}
		}
	}

	newParams := map[string]any{
		"cwd":        s.workDir,
		"mcpServers": []any{},
	}
	newRes, err := s.tr.call(s.ctx, "session/new", newParams)
	if err != nil {
		return fmt.Errorf("acp: session/new: %w", err)
	}
	var sn struct {
		SessionID string         `json:"sessionId"`
		Modes     *acpModesBlock `json:"modes"`
	}
	if err := json.Unmarshal(newRes, &sn); err != nil {
		return fmt.Errorf("acp: parse session/new: %w", err)
	}
	if sn.SessionID == "" {
		return fmt.Errorf("acp: session/new: empty sessionId")
	}
	s.setACPSessionID(sn.SessionID)
	s.absorbModes(sn.Modes)
	return s.absorbConfigJSON(newRes)
}

// absorbModes copies a modes block into the session's cache and fans
// it out to the parent agent callbacks (if any). Both the session and
// the agent need the information: the session uses it to validate
// SetLiveMode inputs; the agent uses it to render `/mode` menus in IM.
func (s *acpSession) absorbModes(block *acpModesBlock) {
	if block == nil || len(block.AvailableModes) == 0 {
		return
	}
	s.modesMu.Lock()
	s.availableModes = append(s.availableModes[:0], block.AvailableModes...)
	if block.CurrentModeID != "" {
		s.currentMode = block.CurrentModeID
	}
	s.modesMu.Unlock()
	if s.callbacks != nil {
		s.callbacks.reportModes(*block)
	}
}

func (s *acpSession) setACPSessionID(id string) {
	s.acpSessMu.Lock()
	s.acpSessID = id
	s.acpSessMu.Unlock()
}

func (s *acpSession) currentACPSessionID() string {
	s.acpSessMu.RLock()
	defer s.acpSessMu.RUnlock()
	return s.acpSessID
}

// CurrentMode returns the ACP modeId most recently applied or reported
// for this session. Empty when the server never sent a modes block.
func (s *acpSession) CurrentMode() string {
	s.modesMu.RLock()
	defer s.modesMu.RUnlock()
	return s.currentMode
}

// SetLiveMode applies a permission mode change to the running session
// via `session/set_mode`. Returns true on success, false if the mode
// is unknown / the call errors / the session is closed.
//
// This is the implementation of core.LiveModeSwitcher for ACP
// sessions; the engine invokes it when the user runs `/mode <x>`,
// `/plan`, `/bypass`, etc. while a session is active.
//
// Client-side validation is important because at least one ACP server
// (devin acp in 2026.4.9) silently accepts unknown modeIds without
// any error, so a server-only check would let typos go undetected.
func (s *acpSession) SetLiveMode(mode string) bool {
	option := s.configForCategory("approval_mode")
	if option == nil {
		option = s.configForCategory("mode")
	}
	if option != nil {
		for _, v := range option.Options {
			if strings.EqualFold(v.Value, mode) || strings.EqualFold(v.Name, mode) ||
				(strings.EqualFold(mode, "yolo") && v.Value == "allowAll") {
				return s.SetConfigOption(s.ctx, option.ID, v.Value) == nil
			}
		}
		return false
	}

	if !s.alive.Load() {
		return false
	}
	sid := s.currentACPSessionID()
	if sid == "" {
		return false
	}
	modeID := s.matchAvailableMode(mode)
	if modeID == "" {
		slog.Debug("acp: SetLiveMode rejected unknown mode",
			"mode", mode,
			"session_id", sid,
		)
		return false
	}
	if _, err := s.tr.call(s.ctx, "session/set_mode", map[string]any{
		"sessionId": sid,
		"modeId":    modeID,
	}); err != nil {
		slog.Warn("acp: session/set_mode failed",
			"mode", modeID,
			"session_id", sid,
			"error", err,
		)
		return false
	}
	s.modesMu.Lock()
	s.currentMode = modeID
	s.modesMu.Unlock()
	if s.callbacks != nil {
		// Re-publish current modeId so Agent.GetMode stays in sync.
		s.modesMu.RLock()
		available := append([]acpModeInfo(nil), s.availableModes...)
		s.modesMu.RUnlock()
		s.callbacks.reportModes(acpModesBlock{
			CurrentModeID:  modeID,
			AvailableModes: available,
		})
	}
	slog.Info("acp: live mode applied", "mode", modeID, "session_id", sid)
	return true
}

// matchAvailableMode resolves a user-typed mode string to a known ACP
// modeId from the cached availableModes list. Matching is case-
// insensitive on both id and display name to accommodate IM input.
// Returns "" if nothing matches or if modes are unknown (first session
// hasn't handshaked yet).
func (s *acpSession) matchAvailableMode(input string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	lower := strings.ToLower(input)
	s.modesMu.RLock()
	defer s.modesMu.RUnlock()
	for _, m := range s.availableModes {
		if strings.ToLower(m.ID) == lower || strings.ToLower(m.Name) == lower {
			return m.ID
		}
	}
	return ""
}

func (s *acpSession) onNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		slog.Debug("acp: notification", "method", method)
		return
	}
	var usageWrap struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &usageWrap) == nil && (usageWrap.SessionID == "" || s.currentACPSessionID() == "" || usageWrap.SessionID == s.currentACPSessionID()) {
		s.absorbAccountUsage(usageWrap.Update)
	}
	if s.absorbControlUpdate(params) {
		return
	}
	s.maybeAbsorbCurrentModeUpdate(params)
	if s.replaying.Load() {
		return
	}
	if events, handled := backgroundTurnCompletion(s.currentACPSessionID(), params); handled {
		for _, event := range events {
			s.emit(event)
		}
		return
	}
	s.cacheToolCallInput(params)
	s.trackToolActivity(params)
	toolName := s.resolveToolCallName(params)
	sid := s.currentACPSessionID()
	// Debug log to capture raw session/update JSON for troubleshooting vendor compatibility
	slog.Debug("acp: session/update", "session_id", sid, "params", string(params))
	hasVisible := false
	for _, ev := range mapSessionUpdate(sid, params) {
		if ev.Type == core.EventToolResult && toolName != "" {
			ev.ToolName = toolName
		}
		if ev.Type == core.EventText && ev.Content != "" {
			if s.promptInFlight.Load() > 0 && s.authRetry.hold(ev.Content) {
				// 401 turn error: held back so runPrompt can retry once.
				continue
			}
			hasVisible = true
		}
		s.emit(ev)
	}
	// Out-of-turn output (background work reporting after its turn ended —
	// e.g. kimi acp's "Compaction completed" chunk, or an agy wake-up reply
	// streamed as dozens of small chunks) would otherwise sit in the events
	// buffer until the next foreground turn drains and drops it as stale.
	// Close it with ONE synthetic result after the stream goes quiet so the
	// unsolicited reader relays the whole reply as a single message.
	if s.promptInFlight.Load() == 0 && !s.explicitBackgroundCompletion.Load() {
		s.bgNoteUpdate(sid, hasVisible)
	}
}

// maybeAbsorbCurrentModeUpdate watches session/update notifications
// for `current_mode_update` (server-driven mode switch, e.g. when the
// user toggles modes via the Windsurf/IDE UI while cc-connect is
// connected). Keeping currentMode in sync here means the IM `/mode`
// indicator reflects the true server state rather than the last
// client-initiated value.
func (s *acpSession) maybeAbsorbCurrentModeUpdate(params json.RawMessage) {
	var wrap struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil || len(wrap.Update) == 0 {
		return
	}
	var head struct {
		Kind          string `json:"sessionUpdate"`
		CurrentModeID string `json:"currentModeId"`
	}
	if json.Unmarshal(wrap.Update, &head) != nil {
		return
	}
	if head.Kind != "current_mode_update" || head.CurrentModeID == "" {
		return
	}
	s.modesMu.Lock()
	s.currentMode = head.CurrentModeID
	available := append([]acpModeInfo(nil), s.availableModes...)
	s.modesMu.Unlock()
	if s.callbacks != nil {
		s.callbacks.reportModes(acpModesBlock{
			CurrentModeID:  head.CurrentModeID,
			AvailableModes: available,
		})
	}
}

// cacheToolCallInput extracts and caches rawInput from tool_call and tool_call_update
// session updates so that handlePermissionRequest can look it up by toolCallId.
// OpenCode ACP bug (#7370): rawInput is empty in tool_call and request_permission,
// but populated in tool_call_update. We cache from both sources.
func (s *acpSession) evictToolInputCacheIfNeededLocked() {
	if len(s.toolInputByID) < toolInputCacheMaxEntries {
		return
	}
	target := toolInputCacheMaxEntries / 2
	for k := range s.toolInputByID {
		if len(s.toolInputByID) <= target {
			break
		}
		delete(s.toolInputByID, k)
	}
}

func (s *acpSession) cacheToolCallInput(params json.RawMessage) {
	var wrap struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil || len(wrap.Update) == 0 {
		return
	}
	var head struct {
		SessionUpdate string `json:"sessionUpdate"`
	}
	if json.Unmarshal(wrap.Update, &head) != nil {
		return
	}
	switch head.SessionUpdate {
	case "tool_call":
		var tc struct {
			ToolCallID string          `json:"toolCallId"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		}
		if json.Unmarshal(wrap.Update, &tc) != nil || tc.ToolCallID == "" || len(tc.RawInput) == 0 {
			return
		}
		s.toolInputMu.Lock()
		s.evictToolInputCacheIfNeededLocked()
		input := summarizeACPToolInput(tc.Kind, tc.RawInput)
		s.toolInputByID[tc.ToolCallID] = input
		s.toolInputMu.Unlock()
		slog.Info("acp: cached tool_call input", "toolCallId", tc.ToolCallID, "kind", tc.Kind, "input", input)
	case "tool_call_update":
		var tc struct {
			ToolCallID string          `json:"toolCallId"`
			RawInput   json.RawMessage `json:"rawInput"`
		}
		if json.Unmarshal(wrap.Update, &tc) != nil || tc.ToolCallID == "" || len(tc.RawInput) == 0 {
			return
		}
		input := summarizeACPToolInput("", tc.RawInput)
		if input == "" {
			return
		}
		s.toolInputMu.Lock()
		s.evictToolInputCacheIfNeededLocked()
		s.toolInputByID[tc.ToolCallID] = input
		s.toolInputMu.Unlock()
		slog.Info("acp: cached tool_call_update input", "toolCallId", tc.ToolCallID, "input", input)
	}
}

func (s *acpSession) onServerRequest(method string, id json.RawMessage, params json.RawMessage) {
	switch method {
	case "session/request_permission":
		s.handlePermissionRequest(id, params)
	case "cursor/ask_question", "cursor/create_plan", "cursor/update_todos", "cursor/task", "cursor/generate_image":
		// Cursor CLI extensions — acknowledge so tool flows do not block; IM UX is limited for these.
		slog.Debug("acp: cursor extension request (no-op ack)", "method", method)
		_ = s.tr.respondSuccess(id, map[string]any{})
	default:
		if strings.HasPrefix(method, "cursor/") {
			slog.Debug("acp: unknown cursor extension, ack empty", "method", method)
			_ = s.tr.respondSuccess(id, map[string]any{})
			return
		}
		slog.Info("acp: unhandled server request", "method", method)
		_ = s.tr.respondError(id, -32601, "method not implemented")
	}
}

func (s *acpSession) handlePermissionRequest(id json.RawMessage, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []permissionOption `json:"options"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		_ = s.tr.respondError(id, -32602, "invalid params")
		return
	}
	slog.Debug("acp: permission request raw params", "params", string(params))
	reqKey := jsonIDKey(id)
	toolName := p.ToolCall.Title
	if toolName == "" {
		toolName = p.ToolCall.Kind
	}
	if toolName == "" {
		toolName = "permission"
	}

	s.permMu.Lock()
	s.permByID[reqKey] = permState{RPCID: id, Options: p.Options}
	s.permMu.Unlock()

	rawTool := map[string]any{}
	_ = json.Unmarshal(params, &rawTool)

	// OpenCode ACP bug (#7370): rawInput in request_permission is always {},
	// but tool_call_update (which arrives right after) has the real input.
	// Emit in a goroutine so we don't block the read loop, and wait briefly
	// for tool_call_update to populate the cache.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for i := 0; i < 10; i++ {
			s.toolInputMu.Lock()
			toolInput := s.toolInputByID[p.ToolCall.ToolCallID]
			s.toolInputMu.Unlock()
			if toolInput != "" {
				break
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		s.toolInputMu.Lock()
		toolInput := s.toolInputByID[p.ToolCall.ToolCallID]
		s.toolInputMu.Unlock()
		if toolInput == "" {
			toolInput = summarizeACPToolInput(p.ToolCall.Kind, p.ToolCall.RawInput)
		}
		if toolInput == "" {
			toolInput = p.ToolCall.Title
		}
		if toolInput == "" {
			toolInput = p.ToolCall.ToolCallID
		}

		slog.Info("acp: permission request", "request_id", reqKey, "tool", toolName, "input", toolInput)
		s.emit(core.Event{
			Type:         core.EventPermissionRequest,
			RequestID:    reqKey,
			ToolName:     toolName,
			ToolInput:    toolInput,
			ToolInputRaw: rawTool,
			SessionID:    s.currentACPSessionID(),
		})
	}()
}

func (s *acpSession) emit(ev core.Event) {
	if ev.SessionID == "" {
		ev.SessionID = s.currentACPSessionID()
	}
	select {
	case s.events <- ev:
	case <-s.ctx.Done():
	}
}

func (s *acpSession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !s.alive.Load() {
		return fmt.Errorf("acp: session closed")
	}

	filePaths := core.SaveFilesToDisk(s.workDir, messageID, files)
	prompt = core.AppendFileRefs(prompt, filePaths)
	if len(images) > 0 {
		prompt = s.appendImageRefs(prompt, images)
	}
	if s.currentACPSessionID() == "" {
		return fmt.Errorf("acp: no agent session id")
	}

	if s.midTurnInput != midTurnQueue && s.beginPrompt() {
		// A turn is running: deliver this as mid-turn input without
		// blocking the caller (/ps replies right away).
		go s.interject(prompt)
		return nil
	}

	s.authRetry.reset() // a new user turn gets a fresh retry budget
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.runPrompt(prompt)
}

// runPrompt sends one session/prompt and settles it. The turn's result (or
// error) is emitted only by the prompt that ends the logical turn.
func (s *acpSession) runPrompt(prompt string) error {
	sid := s.currentACPSessionID()
	params := map[string]any{
		"sessionId": sid,
		"prompt":    []any{map[string]any{"type": "text", "text": prompt}},
	}

	slog.Debug("acp: sending session/prompt", "session_id", sid, "prompt_len", len(prompt))
	// A foreground prompt takes over the event stream: drop any pending
	// wake-up flush (the engine's flushPartial already relayed its text).
	s.bgCancel()
	s.promptInFlight.Add(1)
	res, err := s.tr.call(s.ctx, "session/prompt", params)
	if err == nil {
		res, err = s.maybeAutoRetry(sid, res)
	}
	last := s.finishPrompt()
	if err != nil {
		s.promptInFlight.Add(-1)
		if !last {
			slog.Info("acp: superseded session/prompt ended with error", "session_id", sid, "error", err)
			return nil
		}
		s.emit(core.Event{Type: core.EventError, Error: err})
		return fmt.Errorf("acp: session/prompt: %w", err)
	}
	slog.Debug("acp: session/prompt response", "session_id", sid, "response_len", len(res), "response", string(res), "ends_turn", last)

	// Text was streamed via session/update; engine aggregates EventText.
	// Keep the in-flight mark until after EventResult is queued so a text
	// chunk racing in from the read loop is not mistaken for out-of-turn
	// background output.
	if last {
		s.emit(core.Event{
			Type:      core.EventResult,
			SessionID: sid,
			Done:      true,
		})
	}
	s.promptInFlight.Add(-1)
	return nil
}

func (s *acpSession) appendImageRefs(prompt string, images []core.ImageAttachment) string {
	attachDir := filepath.Join(s.workDir, ".cc-connect", "attachments")
	if err := os.MkdirAll(attachDir, 0o755); err != nil {
		slog.Warn("acp: mkdir attachments failed", "error", err)
		return prompt
	}
	var paths []string
	for i, img := range images {
		ext := ".bin"
		switch img.MimeType {
		case "image/jpeg":
			ext = ".jpg"
		case "image/gif":
			ext = ".gif"
		case "image/webp":
			ext = ".webp"
		case "image/png", "":
			ext = ".png"
		}
		fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixMilli(), i, ext)
		fpath := filepath.Join(attachDir, fname)
		if err := os.WriteFile(fpath, img.Data, 0o644); err != nil {
			slog.Error("acp: save image failed", "error", err)
			continue
		}
		paths = append(paths, fpath)
	}
	if len(paths) == 0 {
		return prompt
	}
	if prompt == "" {
		prompt = "User sent image(s)."
	}
	return prompt + "\n\n(Image files saved locally: " + strings.Join(paths, ", ") + ")"
}

func (s *acpSession) RespondPermission(requestID string, result core.PermissionResult) error {
	if !s.alive.Load() {
		return fmt.Errorf("acp: session closed")
	}

	s.permMu.Lock()
	st, ok := s.permByID[requestID]
	if ok {
		delete(s.permByID, requestID)
	}
	s.permMu.Unlock()
	if !ok {
		return fmt.Errorf("acp: unknown permission request %q", requestID)
	}

	allow := strings.EqualFold(result.Behavior, "allow")
	optID := pickPermissionOptionID(allow, st.Options)
	if allow && optID == "" {
		slog.Warn("acp: allow requested but agent sent no options", "request_id", requestID)
		return s.tr.respondError(st.RPCID, -32603, "no permission options from agent")
	}
	res := buildPermissionResult(allow, optID)

	slog.Debug("acp: permission response", "request_id", requestID, "allow", allow, "option_id", optID)
	return s.tr.respondSuccess(st.RPCID, res)
}

func (s *acpSession) Events() <-chan core.Event {
	return s.events
}

func (s *acpSession) CurrentSessionID() string {
	return s.currentACPSessionID()
}

// CancelTurn sends an ACP session/cancel notification to abort the current
// turn while keeping the session alive. The agent should cancel the active
// LLM request and persist state, then wait for the next user message on the
// same connection. This is used by /stop instead of Close().
func (s *acpSession) CancelTurn() error {
	sid := s.currentACPSessionID()
	if sid == "" {
		return fmt.Errorf("acp: no active session to cancel")
	}
	if s.tr == nil {
		return fmt.Errorf("acp: transport not available")
	}
	slog.Debug("acp: cancelling current turn", "session_id", sid)
	if s.authRetry != nil {
		s.authRetry.cancelGen.Add(1) // a pending 401 auto-retry must not outlive a user stop
	}
	return s.tr.sendNotification("session/cancel", map[string]any{
		"sessionId": sid,
	})
}

func (s *acpSession) Alive() bool {
	return s.alive.Load()
}

func (s *acpSession) Close() error {
	s.alive.Store(false)
	s.cancel()
	s.bgClose()
	s.turnMu.Lock()
	s.turnCond.Broadcast()
	s.turnMu.Unlock()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		close(s.events)
	case <-time.After(8 * time.Second):
		slog.Warn("acp: close timed out waiting for I/O loop")
	}
	return nil
}

// summarizeACPToolInput extracts a human-readable summary from ACP tool rawInput.
func summarizeACPToolInput(kind string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return string(raw)
	}
	if len(m) == 0 {
		return ""
	}
	switch strings.ToLower(kind) {
	case "bash", "shell", "terminal", "execute":
		if cmd, ok := m["command"].(string); ok {
			if desc, ok := m["description"].(string); ok && desc != "" {
				return "# " + desc + "\n" + cmd
			}
			return cmd
		}
	case "read", "write", "edit":
		if fp, ok := m["file_path"].(string); ok {
			return fp
		}
		if fp, ok := m["path"].(string); ok {
			return fp
		}
	}
	// Fallback: try extracting command with description before formatting JSON.
	if cmd, ok := m["command"].(string); ok {
		if desc, ok := m["description"].(string); ok && desc != "" {
			return "# " + desc + "\n" + cmd
		}
		return cmd
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return string(b)
}
