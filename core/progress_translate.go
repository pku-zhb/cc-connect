package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultTranslateBaseURL      = "https://api.siliconflow.cn/v1"
	defaultTranslateModel        = "deepseek-ai/DeepSeek-V4.1-Flash"
	defaultTranslateAPIKeyEnv    = "SILICONFLOW_API_KEY"
	defaultTranslateTimeout      = 120 * time.Second
	defaultTranslateMaxRetries   = 5
	defaultTranslateRetryBase    = 1500 * time.Millisecond
	defaultTranslateRetryMax     = 30 * time.Second
	defaultTranslateTemperature  = 0.3
	defaultTranslateCJKSkipRatio = 0.1
)

var cjkWideRe = regexp.MustCompile(`[\x{3000}-\x{303f}\x{3400}-\x{4dbf}\x{4e00}-\x{9fff}\x{f900}-\x{faff}\x{ff00}-\x{ffef}]`)

// ProgressTranslator translates interim thinking/progress snapshots.
// Implementations must not log credentials or response payloads that
// could contain them.
type ProgressTranslator interface {
	Apply(ctx context.Context, progress string) string
}

// ProgressTranslateCfg configures an OpenAI-compatible SiliconFlow translator.
type ProgressTranslateCfg struct {
	Enabled     bool
	BaseURL     string
	Model       string
	APIKeyEnv   string
	Timeout     time.Duration
	MaxRetries  int
	RetryBase   time.Duration
	RetryMax    time.Duration
	Temperature float64
	HTTPClient  *http.Client
	APIKey      string // optional override for tests; never log
}

type siliconFlowTranslator struct {
	cfg   ProgressTranslateCfg
	http  *http.Client
	mu    sync.Mutex
	cache map[string]string
}

// NewProgressTranslator returns a translator when enabled. It does not
// fail construction if the API key is missing; Apply then leaves text as-is
// and logs the error.
func NewProgressTranslator(cfg ProgressTranslateCfg) ProgressTranslator {
	if !cfg.Enabled {
		return nil
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultTranslateBaseURL
	}
	if cfg.Model == "" {
		cfg.Model = defaultTranslateModel
	}
	if cfg.APIKeyEnv == "" {
		cfg.APIKeyEnv = defaultTranslateAPIKeyEnv
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTranslateTimeout
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = defaultTranslateMaxRetries
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = defaultTranslateRetryBase
	}
	if cfg.RetryMax <= 0 {
		cfg.RetryMax = defaultTranslateRetryMax
	}
	if cfg.Temperature == 0 {
		cfg.Temperature = defaultTranslateTemperature
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}
	return &siliconFlowTranslator{cfg: cfg, http: client, cache: make(map[string]string)}
}

func (t *siliconFlowTranslator) Apply(ctx context.Context, progress string) string {
	if t == nil || strings.TrimSpace(progress) == "" {
		return progress
	}
	stages := splitProgressStages(progress)
	pendingIdx := make([]int, 0, len(stages))
	pending := make([]string, 0, len(stages))
	out := make([]string, len(stages))

	t.mu.Lock()
	for i, stage := range stages {
		if stage.marker != "💭" {
			out[i] = stage.raw
			continue
		}
		content := thoughtContent(stage.raw)
		if content == "" {
			out[i] = stage.raw
			continue
		}
		if alreadyTargetLanguage(content) {
			out[i] = stage.raw
			continue
		}
		if translated, ok := t.cache[content]; ok {
			out[i] = "💭 " + translated
			continue
		}
		pendingIdx = append(pendingIdx, i)
		pending = append(pending, content)
	}
	t.mu.Unlock()

	if len(pending) == 0 {
		return strings.Join(out, "\n")
	}

	translated, err := t.translateLines(ctx, pending)
	if err != nil || len(translated) != len(pending) {
		slog.Warn("progress translate failed; posting original English",
			"model", t.cfg.Model, "lines", len(pending), "error", errString(err))
		for j, idx := range pendingIdx {
			out[idx] = stages[idx].raw
			_ = j
		}
		return strings.Join(out, "\n")
	}

	t.mu.Lock()
	for j, idx := range pendingIdx {
		text := strings.TrimSpace(translated[j])
		if text == "" {
			out[idx] = stages[idx].raw
			continue
		}
		t.cache[pending[j]] = text
		out[idx] = "💭 " + text
	}
	t.mu.Unlock()
	return strings.Join(out, "\n")
}

type progressStage struct {
	marker string
	raw    string
}

func thoughtContent(raw string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "💭"))
}

func alreadyTargetLanguage(text string) bool {
	if text == "" {
		return false
	}
	matches := cjkWideRe.FindAllString(text, -1)
	return float64(len(matches))/float64(utf8.RuneCountInString(text)) >= defaultTranslateCJKSkipRatio
}

func splitProgressStages(progress string) []progressStage {
	progress = strings.ReplaceAll(progress, "\r\n", "\n")
	lines := strings.Split(progress, "\n")
	stages := make([]progressStage, 0, len(lines))
	var cur []string
	var marker string
	inFence := false
	flush := func() {
		if len(cur) == 0 {
			return
		}
		stages = append(stages, progressStage{marker: marker, raw: strings.Join(cur, "\n")})
		cur = nil
		marker = ""
	}
	for _, line := range lines {
		if inFence {
			cur = append(cur, line)
			if isFenceLine(line) {
				inFence = false
			}
			continue
		}
		if isFenceLine(line) {
			if len(cur) == 0 {
				marker = ""
			}
			inFence = true
			cur = append(cur, line)
			continue
		}
		if m := progressMarker(strings.TrimSpace(line)); m != "" {
			flush()
			marker = m
			cur = append(cur, line)
			continue
		}
		if len(cur) == 0 {
			marker = ""
			cur = append(cur, line)
			continue
		}
		cur = append(cur, line)
	}
	flush()
	return stages
}

func (t *siliconFlowTranslator) translateLines(ctx context.Context, lines []string) ([]string, error) {
	var lastErr error
	for attempt := 0; attempt <= t.cfg.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := t.cfg.RetryBase * time.Duration(1<<uint(attempt-1))
			if delay > t.cfg.RetryMax {
				delay = t.cfg.RetryMax
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		result, err := t.translateLinesOnce(ctx, lines)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !retryableTranslateError(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

type translateError struct {
	status    int
	retryable bool
	msg       string
}

func (e *translateError) Error() string { return e.msg }

func retryableTranslateError(err error) bool {
	if err == nil {
		return false
	}
	if te, ok := err.(*translateError); ok {
		return te.retryable
	}
	return true
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (t *siliconFlowTranslator) apiKey() string {
	if t.cfg.APIKey != "" {
		return t.cfg.APIKey
	}
	return os.Getenv(t.cfg.APIKeyEnv)
}

func (t *siliconFlowTranslator) translateLinesOnce(ctx context.Context, lines []string) ([]string, error) {
	key := t.apiKey()
	if key == "" {
		return nil, &translateError{msg: t.cfg.APIKeyEnv + " is not set", retryable: false}
	}
	body := map[string]any{
		"model": t.cfg.Model,
		"messages": []map[string]string{
			{"role": "system", "content": progressTranslateSystemPrompt},
			{"role": "user", "content": buildTranslateUserMessage(lines)},
		},
		"temperature":     t.cfg.Temperature,
		"stream":          false,
		"enable_thinking": false,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(t.cfg.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.http.Do(req)
	if err != nil {
		return nil, &translateError{retryable: true, msg: "request failed: " + err.Error()}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, &translateError{retryable: true, msg: "read failed: " + err.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return nil, &translateError{status: resp.StatusCode, retryable: retry, msg: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &translateError{retryable: true, msg: "invalid JSON response"}
	}
	if len(parsed.Choices) == 0 {
		return nil, &translateError{retryable: true, msg: "empty choices"}
	}
	content := strings.TrimSpace(parsed.Choices[0].Message.Content)
	if content == "" {
		return nil, &translateError{retryable: true, msg: "empty translation"}
	}
	out, err := parseMarkedTranslations(content, len(lines))
	if err != nil {
		return nil, &translateError{retryable: true, msg: err.Error()}
	}
	return out, nil
}

const progressTranslateSystemPrompt = `You are a professional translator. Translate agent thinking/progress lines from English to Simplified Chinese.

Rules:
- Output ONLY the translated lines, using the same [1], [2], ... markers, in the same order and count. No explanations.
- Do not add or remove lines, and do not merge or split them.
- Do not translate file paths, URLs, commands, code, identifiers, tickers, model names, or numbers (including units such as 8px or 1100 kcal).
- Keep inline backticks, markdown, and any emoji already in the text. Do not add new emoji.
- 中文表达自然、简洁、符合母语习惯，不要增删信息。`

func buildTranslateUserMessage(lines []string) string {
	var b strings.Builder
	b.WriteString("Translate the following marker-delimited thinking lines.\n\n")
	for i, line := range lines {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, line)
	}
	return b.String()
}

var markerLineRe = regexp.MustCompile(`^\[(\d+)\]\s*(.*)$`)

func parseMarkedTranslations(response string, expected int) ([]string, error) {
	results := make([]string, expected)
	found := 0
	for _, line := range strings.Split(response, "\n") {
		m := markerLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		var idx int
		if _, err := fmt.Sscanf(m[1], "%d", &idx); err != nil {
			continue
		}
		if idx < 1 || idx > expected {
			continue
		}
		if results[idx-1] == "" {
			found++
		}
		results[idx-1] = strings.TrimSpace(m[2])
	}
	if found != expected {
		return nil, fmt.Errorf("expected %d marked lines, got %d", expected, found)
	}
	for i, text := range results {
		if text == "" {
			return nil, fmt.Errorf("empty translation for line %d", i+1)
		}
	}
	return results, nil
}

// ProgressTranslationSetter is implemented by platforms that can attach a
// translator to interim progress messages.
type ProgressTranslationSetter interface {
	SetProgressTranslator(ProgressTranslator)
}
