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

type separatedProgress struct {
	pending       strings.Builder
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

func (s *separatedProgress) promote(show bool) {
	if show && strings.TrimSpace(s.pending.String()) != "" {
		s.append("💭 " + strings.TrimSpace(truncateIf(s.pending.String(), 3500)))
	}
	s.pending.Reset()
}

// processEntry renders one interim narration segment in process mode.
// Every line carries the same 💭 prefix the other agents' progress
// entries use, so all bots present process the same way.
func processEntry(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, "💭 "+line)
	}
	return strings.Join(out, "\n")
}

// promoteProcess moves buffered narration into the progress entries in
// process mode. Unlike promote it is not gated on ThinkingMessages:
// hiding thinking must not hide the user's process feed. The pending
// segment is only promoted once a later event proves it is not the
// final answer; the last segment stays pending for answer().
func (s *separatedProgress) promoteProcess() {
	if strings.TrimSpace(s.pending.String()) != "" {
		s.append(processEntry(truncateIf(s.pending.String(), 3500)))
	}
	s.pending.Reset()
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
		if display.ProcessMessages {
			// Process mode: thinking itself never reaches the progress
			// message; its arrival only confirms the pending narration
			// segment is interim, so promote that instead.
			s.promoteProcess()
			s.thinkingDelta = false
			return true
		}
		s.promote(display.ThinkingMessages)
		if display.ThinkingMessages {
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
		s.thinkingDelta = delta && display.ThinkingMessages
		s.thinkingID = id
		return true
	case EventToolUse:
		if display.ProcessMessages {
			// A tool call after a narration segment proves the segment
			// was a preface, not the final answer: promote it as process.
			s.promoteProcess()
			return true
		}
		s.promote(display.ThinkingMessages)
		if display.ToolMessages {
			s.append(fmt.Sprintf("🔧 **%s**\n%s", event.ToolName, truncateIf(event.ToolInput, display.ToolMaxLen)))
		}
		return true
	case EventToolResult:
		if display.ProcessMessages {
			s.promoteProcess()
			return true
		}
		if display.ToolMessages {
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
		if display.ProcessMessages {
			s.promoteProcess()
		} else {
			s.promote(display.ThinkingMessages)
		}
	}
	return false
}
func (s *separatedProgress) answer(result string) string {
	if strings.TrimSpace(result) != "" {
		return result
	}
	return s.pending.String()
}
