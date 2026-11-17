package slack

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"time"
)

// slackRetryBackoff is the wait before each retry; its length is the number of
// retries. A variable so tests can run without sleeping.
var slackRetryBackoff = []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}

// notSentError reports a transport failure that happens before the request
// reaches Slack (dial, DNS, TLS handshake). Retrying a chat.postMessage after
// one of these cannot duplicate the message.
func notSentError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, s := range []string{"TLS handshake timeout", "connection refused", "no such host", "dial tcp", "network is unreachable"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// transientError reports any network-level failure, including ones where the
// request may already have reached Slack. Only use it for idempotent calls
// (chat.update, reactions).
func transientError(err error) bool {
	if notSentError(err) {
		return true
	}
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, s := range []string{"context deadline exceeded", "connection reset", "i/o timeout", "unexpected EOF", "Client.Timeout"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// withRetry runs fn, retrying with backoff while retryable(err) holds. It stops
// early when the caller's ctx is done.
func withRetry(ctx context.Context, what string, retryable func(error) bool, fn func() error) error {
	err := fn()
	for i := 0; err != nil && retryable(err) && i < len(slackRetryBackoff); i++ {
		if ctx.Err() != nil {
			return err
		}
		slog.Warn("slack: transient error, retrying", "op", what, "attempt", i+1, "error", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(slackRetryBackoff[i]):
		}
		err = fn()
	}
	return err
}
