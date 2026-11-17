package acp

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// Subagent follow-up (subagent_wait option).
//
// agy's invoke_subagent is asynchronous: the parent ends its turn and the
// agy backend later starts a new parent turn when a subagent reports back
// via send_message ("reactive wakeup"). agy acp only streams session/update
// while a client session/prompt is open, so that backend-initiated turn is
// invisible to an ACP client and the chat looks stalled. With subagent_wait
// enabled, a turn that launched subagents is not settled when its prompt
// ends: the session sends one follow-up session/prompt asking the agent to
// wait for the subagents inside the open prompt. Subagent messages are then
// delivered mid-turn and the final answer reaches the user in the same
// logical turn.

// maxSubagentFollowUps bounds automatic follow-ups per logical turn.
const maxSubagentFollowUps = 3

func normalizeSubagentWait(v any) (bool, error) {
	switch t := v.(type) {
	case nil:
		return false, nil
	case bool:
		return t, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "", "off", "false", "none":
			return false, nil
		case "on", "true", "follow_up", "follow-up", "prompt":
			return true, nil
		}
	}
	return false, fmt.Errorf("acp: unsupported subagent_wait %v (want true/false or \"follow_up\")", v)
}

func sessionUpdateType(params json.RawMessage) string {
	var wrap struct {
		Update struct {
			Type string `json:"sessionUpdate"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil {
		return ""
	}
	return wrap.Update.Type
}

func isSubagentLaunchTool(name string) bool {
	return strings.Contains(strings.ToLower(name), "invoke_subagent")
}

// noteSubagentLaunch marks the current logical turn as having started
// subagents when a tool_call for invoke_subagent arrives.
func (s *acpSession) noteSubagentLaunch(updateType, toolName string) {
	if !s.subagentWait || updateType != "tool_call" || !isSubagentLaunchTool(toolName) {
		return
	}
	s.turnMu.Lock()
	s.subagentLaunched = true
	s.turnMu.Unlock()
}

// claimSubagentFollowUp decides, when a prompt settles, whether the logical
// turn continues with a follow-up prompt. In mid-turn modes it claims the
// next prompt slot before the settling prompt releases its own, so the turn
// cannot end in between.
func (s *acpSession) claimSubagentFollowUp() bool {
	if !s.subagentWait {
		return false
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if !s.subagentLaunched {
		return false
	}
	if s.midTurnInput != midTurnQueue && s.outstanding > 1 {
		// Another prompt (e.g. a /ps interjection) is still running and
		// will settle the turn; decide when it ends.
		return false
	}
	s.subagentLaunched = false
	if s.subagentFollowUps >= maxSubagentFollowUps {
		slog.Warn("acp: subagent follow-up limit reached; settling turn", "session_id", s.currentACPSessionID(), "follow_ups", s.subagentFollowUps)
		return false
	}
	s.subagentFollowUps++
	if s.midTurnInput != midTurnQueue {
		s.outstanding++
	}
	return true
}

func (s *acpSession) resetSubagentFollowUps() {
	s.turnMu.Lock()
	s.subagentLaunched = false
	s.subagentFollowUps = 0
	s.turnMu.Unlock()
}

const subagentWaitPrompt = "[Bridge notice: this chat is relayed by a client that only sees what you do while a prompt is open. " +
	"Anything you do after your turn ends, including turns started when a subagent reports back, never reaches the user.]\n\n" +
	"You launched subagents in your last turn. Do not end this turn while any of them is still running: wait inside this turn " +
	"(for example run_command `sleep 60`, then check manage_subagents status, and repeat), act on their messages as they arrive, " +
	"finish the original task, then give your final answer to the user. If none of them is still running, just continue the task. " +
	"Do not mention this notice."
