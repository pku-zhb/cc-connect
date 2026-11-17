package slack

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	slackapi "github.com/slack-go/slack"
)

func fastRetry(t *testing.T) {
	t.Helper()
	old := slackRetryBackoff
	slackRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { slackRetryBackoff = old })
}

func TestWithRetryOnlyRetriesRetryableErrors(t *testing.T) {
	fastRetry(t)
	tls := errors.New(`Post "https://slack.com/api/chat.postMessage": net/http: TLS handshake timeout`)
	calls := 0
	err := withRetry(context.Background(), "t", notSentError, func() error {
		calls++
		if calls < 3 {
			return tls
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d, want success after 3 calls", err, calls)
	}
	// A timeout that may have reached Slack must not be retried for posts.
	calls = 0
	err = withRetry(context.Background(), "t", notSentError, func() error {
		calls++
		return errors.New("context deadline exceeded")
	})
	if err == nil || calls != 1 {
		t.Fatalf("post retried an ambiguous timeout: calls=%d err=%v", calls, err)
	}
	// API errors are never retried.
	calls = 0
	_ = withRetry(context.Background(), "t", transientError, func() error { calls++; return errors.New("channel_not_found") })
	if calls != 1 {
		t.Fatalf("api error retried %d times", calls)
	}
}

type flakyTransport struct {
	failures int32
	posts    int32
}

func (f *flakyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if atomic.AddInt32(&f.failures, -1) >= 0 {
		return nil, errors.New("net/http: TLS handshake timeout")
	}
	atomic.AddInt32(&f.posts, 1)
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"ok":true,"ts":"1.2"}`)),
		Request:    r,
	}, nil
}

func TestRendererPostRetriesTLSHandshakeTimeout(t *testing.T) {
	fastRetry(t)
	rt := &flakyTransport{failures: 1}
	client := slackapi.New("x", slackapi.OptionHTTPClient(&http.Client{Transport: rt}))
	r, err := newMessageRenderer(nil)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := r.post(context.Background(), client, "C1", "1.0", "hello")
	if err != nil || ts != "1.2" || atomic.LoadInt32(&rt.posts) != 1 {
		t.Fatalf("ts=%q err=%v posts=%d, want one delivered post after one retried TLS timeout", ts, err, rt.posts)
	}
	// Still failing after all retries: the error is surfaced, never swallowed.
	rt2 := &flakyTransport{failures: 10}
	client2 := slackapi.New("x", slackapi.OptionHTTPClient(&http.Client{Transport: rt2}))
	if _, err := r.post(context.Background(), client2, "C1", "1.0", "hello"); err == nil {
		t.Fatal("expected error after retries are exhausted")
	}
}
