package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProgressTranslator_BatchesNewThoughtLinesAndCaches(t *testing.T) {
	var calls atomic.Int32
	var lastBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("missing authorization")
		}
		raw, _ := io.ReadAll(r.Body)
		lastBody = string(raw)
		calls.Add(1)
		var req map[string]any
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("bad request: %v", err)
		}
		if req["model"] != defaultTranslateModel {
			t.Errorf("model=%v", req["model"])
		}
		if req["enable_thinking"] != false {
			t.Errorf("thinking not disabled: %v", req["enable_thinking"])
		}
		w.Header().Set("Content-Type", "application/json")
		var b strings.Builder
		b.WriteString(`{"choices":[{"message":{"content":"`)
		switch {
		case strings.Contains(lastBody, "bounding rectangle"):
			b.WriteString(`[1] 边界框计算有问题。`)
		case strings.Contains(lastBody, "Checking the vault."):
			b.WriteString(`[1] 正在检查仓库。\n[2] 正在打开放大镜。`)
		default:
			t.Errorf("unexpected request body: %s", lastBody)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.WriteString(`"}}]}`)
		_, _ = w.Write([]byte(b.String()))
	}))
	defer server.Close()

	tr := NewProgressTranslator(ProgressTranslateCfg{
		Enabled:    true,
		BaseURL:    server.URL,
		APIKey:     "test-key",
		HTTPClient: server.Client(),
		Timeout:    5 * time.Second,
		MaxRetries: 1,
	})
	input := "💭 Checking the vault.\n💭 Opening the magnifier.\n🔧 **Bash**\nls -la"
	got := tr.Apply(context.Background(), input)
	want := "💭 正在检查仓库。\n💭 正在打开放大镜。\n🔧 **Bash**\nls -la"
	if got != want {
		t.Fatalf("first apply:\n got %q\nwant %q", got, want)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d want 1", calls.Load())
	}
	if !strings.Contains(lastBody, "Checking the vault.") || strings.Contains(lastBody, "ls -la") {
		t.Fatalf("request should batch only new thought lines: %s", lastBody)
	}

	// One cached line plus one new thought: only the new line is sent.
	got = tr.Apply(context.Background(), input+"\n💭 The bounding rectangle calculation is suspect.")
	want = "💭 正在检查仓库。\n💭 正在打开放大镜。\n🔧 **Bash**\nls -la\n💭 边界框计算有问题。"
	if got != want {
		t.Fatalf("second apply:\n got %q\nwant %q", got, want)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d want 2", calls.Load())
	}
	if strings.Contains(lastBody, "Checking the vault.") || !strings.Contains(lastBody, "bounding rectangle") {
		t.Fatalf("second request should only include the new line: %s", lastBody)
	}
}

func TestProgressTranslator_RetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"busy"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"[1] 已确认保险库。"}}]}`))
	}))
	defer server.Close()

	tr := NewProgressTranslator(ProgressTranslateCfg{
		Enabled:    true,
		BaseURL:    server.URL,
		APIKey:     "test-key",
		HTTPClient: server.Client(),
		Timeout:    5 * time.Second,
		MaxRetries: 3,
		RetryBase:  10 * time.Millisecond,
		RetryMax:   20 * time.Millisecond,
	})
	got := tr.Apply(context.Background(), "💭 The vault is confirmed.")
	if got != "💭 已确认保险库。" {
		t.Fatalf("got %q", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d want 2", calls.Load())
	}
}

func TestProgressTranslator_UltimateFailureKeepsOriginal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"down"}`))
	}))
	defer server.Close()

	tr := NewProgressTranslator(ProgressTranslateCfg{
		Enabled:    true,
		BaseURL:    server.URL,
		APIKey:     "test-key",
		HTTPClient: server.Client(),
		Timeout:    time.Second,
		MaxRetries: 1,
		RetryBase:  10 * time.Millisecond,
		RetryMax:   20 * time.Millisecond,
	})
	input := "💭 Checking the vault."
	if got := tr.Apply(context.Background(), input); got != input {
		t.Fatalf("got %q want original", got)
	}
}

func TestProgressTranslator_SkipsChineseAndJoinsEmojiOnlyLines(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not call API for already-Chinese thoughts")
	}))
	defer server.Close()
	tr := NewProgressTranslator(ProgressTranslateCfg{
		Enabled:    true,
		BaseURL:    server.URL,
		APIKey:     "test-key",
		HTTPClient: server.Client(),
	})
	input := "💭 已经在检查仓库了。"
	if got := tr.Apply(context.Background(), input); got != input {
		t.Fatalf("got %q", got)
	}
}

func TestParseMarkedTranslations(t *testing.T) {
	got, err := parseMarkedTranslations("[1] 第一行。\n[2] 第二行。", 2)
	if err != nil || got[0] != "第一行。" || got[1] != "第二行。" {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if _, err := parseMarkedTranslations("[1] only one", 2); err == nil {
		t.Fatal("expected mismatch error")
	}
}
