package core

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"
)

// SeparatedStreamingCard keeps progress and final answer delivery independent.
// A final-delivery error must not cause the engine to resend an entire answer:
// some chunks may already have been delivered.
type SeparatedStreamingCard interface {
	StreamingCard
	UpdateProgress(context.Context, string) error
	FinalizeAnswer(context.Context, string, string) error
	StopProgress(context.Context, bool)
}

// separatedProgress routes a turn's events by kind:
//
//   - EventText (the agent's user-facing speech) is never shown in the progress
//     message. Contiguous text chunks form one run; a run ends at the next
//     thinking, tool or permission event and is then queued in outbox, to be
//     posted as its own message (see takeMessages). The run still open at turn
//     end is the final answer (see answer).
//   - EventThinking and tool events are the only things rendered in progress.
type separatedProgress struct {
	pending       strings.Builder // current open text run
	outbox        []string        // closed text runs waiting to be posted
	posted        bool            // set by the engine once a run was delivered
	entries       []string
	thinkingDelta bool
	thinkingID    string
	thinkingText  string
}

func (s *separatedProgress) append(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	s.entries = append(s.entries, truncateIf(text, 4000))
	for len(s.entries) > 1 && utf8.RuneCountInString(s.render()) > 8000 {
		s.entries = s.entries[1:]
	}
}

func (s *separatedProgress) render() string {
	return normalizeProgress(strings.Join(s.entries, "\n"))
}

// closeRun ends the open text run, queueing it for delivery as its own
// message. Blank runs are dropped.
func (s *separatedProgress) closeRun() {
	text := s.pending.String()
	s.pending.Reset()
	if strings.TrimSpace(text) == "" {
		return
	}
	s.outbox = append(s.outbox, text)
}

// takeMessages returns the text runs closed since the last call, oldest first.
func (s *separatedProgress) takeMessages() []string {
	out := s.outbox
	s.outbox = nil
	return out
}

// Summary parts arrive separated by blank lines, sometimes across ACP chunks.
// Render markers from the accumulated raw text so chunk boundaries cannot add
// duplicate markers or leave a later summary without its thinking marker.
func renderThoughtParagraphs(text string) string {
	parts := strings.Split(text, "\n\n")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, "💭 "+part)
	}
	return strings.Join(out, "\n")
}

// progressMarkers are the prefixes used for interim progress stages.
// Final answer text is not passed through normalizeProgress.
var progressMarkers = []string{"💭", "🔧", "🧾", "❌"}

func progressMarker(line string) string {
	line = strings.TrimSpace(line)
	for _, marker := range progressMarkers {
		if line == marker || strings.HasPrefix(line, marker) {
			return marker
		}
	}
	return ""
}

func isFenceLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "```")
}

// normalizeProgress makes each thinking/tool stage one compact line: the
// emoji sits on the same line as its content, leading indentation is
// stripped, and blank lines around stages are removed. Fenced code is
// left intact so tool output is not flattened.
func normalizeProgress(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if inFence {
			out = append(out, line)
			if isFenceLine(line) {
				inFence = false
			}
			continue
		}
		if isFenceLine(line) {
			inFence = true
			out = append(out, strings.TrimRight(line, " \t"))
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		marker := progressMarker(trimmed)
		if marker == "" {
			out = append(out, trimmed)
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, marker))
		if marker == "💭" {
			parts := make([]string, 0, 4)
			if rest != "" {
				parts = append(parts, rest)
			}
			for i+1 < len(lines) && !isFenceLine(lines[i+1]) && progressMarker(strings.TrimSpace(lines[i+1])) == "" {
				i++
				if next := strings.TrimSpace(lines[i]); next != "" {
					parts = append(parts, next)
				}
			}
			if len(parts) == 0 {
				out = append(out, marker)
			} else {
				out = append(out, marker+" "+strings.Join(parts, " "))
			}
			continue
		}
		if rest == "" {
			for i+1 < len(lines) && !isFenceLine(lines[i+1]) && progressMarker(strings.TrimSpace(lines[i+1])) == "" {
				i++
				if next := strings.TrimSpace(lines[i]); next != "" {
					rest = next
					break
				}
			}
		}
		if rest == "" {
			out = append(out, marker)
		} else {
			out = append(out, marker+" "+rest)
		}
		for i+1 < len(lines) {
			if isFenceLine(lines[i+1]) || progressMarker(strings.TrimSpace(lines[i+1])) != "" {
				break
			}
			i++
			if next := strings.TrimSpace(lines[i]); next != "" {
				out = append(out, next)
			}
		}
	}
	return strings.Join(out, "\n")
}

func (s *separatedProgress) observe(event Event, display DisplayCfg) bool {
	if event.Type != EventThinking {
		s.thinkingDelta = false
	}
	// Process mode keeps thinking and tool entries out of progress; text is
	// always delivered as messages.
	showThinking := display.ThinkingMessages && !display.ProcessMessages
	showTools := display.ToolMessages && !display.ProcessMessages
	switch event.Type {
	case EventHookRejected:
		s.pending.Reset()
	case EventText:
		s.pending.WriteString(event.Content)
	case EventThinking:
		delta, _ := event.Metadata["thinking_delta"].(bool)
		id, _ := event.Metadata["thinking_id"].(string)
		continuation := delta && s.thinkingDelta && id == s.thinkingID && len(s.entries) > 0
		// Whitespace can separate words or paragraphs in a thought delta.
		if (!continuation && strings.TrimSpace(event.Content) == "") || event.Content == "" || (!delta && isEllipsisOnly(event.Content)) {
			return true
		}
		s.closeRun()
		if showThinking {
			limit := 3500
			if display.ThinkingMaxLen > 0 && display.ThinkingMaxLen < limit {
				limit = display.ThinkingMaxLen
			}
			text := truncateIf(event.Content, limit)
			if delta {
				if continuation {
					text = s.thinkingText + text
				}
				s.thinkingText = truncateIf(text, 4000)
				text = renderThoughtParagraphs(s.thinkingText)
			} else {
				text = renderThoughtParagraphs(text)
			}
			if continuation {
				last := len(s.entries) - 1
				s.entries[last] = truncateIf(text, 4000)
				for len(s.entries) > 1 && utf8.RuneCountInString(s.render()) > 8000 {
					s.entries = s.entries[1:]
				}
			} else {
				s.append(text)
			}
		}
		s.thinkingDelta = delta && showThinking
		s.thinkingID = id
		return true
	case EventToolUse:
		s.closeRun()
		if showTools {
			s.append(fmt.Sprintf("🔧 **%s**\n%s", event.ToolName, truncateIf(event.ToolInput, display.ToolMaxLen)))
		}
		return true
	case EventToolResult:
		s.closeRun()
		if showTools {
			text := event.ToolResult
			if text == "" {
				text = event.Content
			}
			if text != "" {
				s.append(fmt.Sprintf("🔧 **%s**\n%s", event.ToolName, truncateIf(text, display.ToolMaxLen)))
			}
		}
		return true
	case EventPermissionRequest:
		s.closeRun()
	}
	return false
}

// answer returns the final reply for the turn: an explicit non-blank result
// when the agent provides one, otherwise the text run still open at turn end.
// Runs closed earlier were already posted via takeMessages and are never
// returned again, so nothing is delivered twice.
func (s *separatedProgress) answer(result string) string {
	if strings.TrimSpace(result) != "" {
		return result
	}
	return s.pending.String()
}
