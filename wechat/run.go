package wechat

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/tingly-dev/weixin/v2/message"
	"github.com/tingly-dev/weixin/v2/types"
)

// Event types Run reports through EventHandler.OnEvent. The reconnect names
// match the wecom client's, so a caller can treat both platforms alike.
const (
	// EventReconnecting: a getupdates failed and Run waits before the next.
	// Payload: "attempt" (int, failures in a row), "delay_ms" (int64),
	// "error" (string), "since" (time.Time, first failure of the run).
	EventReconnecting = "reconnecting"
	// EventReconnected: a getupdates succeeded after failures.
	// Payload: "attempts" (int), "downtime_ms" (int64).
	EventReconnected = "reconnected"
	// EventSessionPaused: the server said the session expired (errcode -14).
	// Run holds off the account until "until" (time.Time); "pause_ms"
	// (int64) is the length of the pause.
	EventSessionPaused = "session_paused"
	// EventSessionResumed: the pause is over and Run polls again.
	EventSessionResumed = "session_resumed"
)

const (
	// DefaultRetryBase is the wait after the first failed getupdates. Each
	// further failure in a row doubles it, up to DefaultRetryMax.
	DefaultRetryBase = time.Second
	// DefaultRetryMax caps the wait between failed getupdates.
	DefaultRetryMax = 30 * time.Second
	// DefaultSessionPause is how long Run holds off an account whose session
	// expired before polling again, as openclaw-weixin does.
	DefaultSessionPause = time.Hour
)

// RunOption configures Run.
type RunOption func(*runOptions)

type runOptions struct {
	retryBase, retryMax time.Duration
	sessionPause        time.Duration
}

// WithRetryBackoff sets the backoff between failed polls: base after the
// first failure, doubling per failure in a row up to max. Non-positive
// values keep the defaults.
func WithRetryBackoff(base, max time.Duration) RunOption {
	return func(o *runOptions) {
		if base > 0 {
			o.retryBase = base
		}
		if max > 0 {
			o.retryMax = max
		}
	}
}

// WithSessionPause sets how long Run holds off after the session expired.
// Non-positive keeps DefaultSessionPause.
func WithSessionPause(d time.Duration) RunOption {
	return func(o *runOptions) {
		if d > 0 {
			o.sessionPause = d
		}
	}
}

// Run receives messages by long-polling getupdates until ctx ends, and
// returns nil then. It returns an error only if it cannot start (no
// configured account).
//
// Run never gives up on a failed poll: it keeps the sync buffer, waits a
// capped, jittered backoff (reported as EventReconnecting) and polls again,
// so nothing the server queued meanwhile is skipped. The long-poll uses the
// server's longpolling_timeout_ms. On errcode -14 it pauses the account (see
// WithSessionPause, EventSessionPaused). Each user message goes to
// h.OnMessage with "context_token" in its Metadata, and the token is cached
// for replies (message.GetContextToken); an error from OnMessage goes to
// h.OnError and does not stop the loop.
//
// A (re)start is the way to retry an expired session early: Run lifts any
// session pause an earlier run left on the account.
//
// Run calls h from its own goroutine, one call at a time. It does not
// recover panics from h.
func (b *WechatBot) Run(ctx context.Context, h types.EventHandler, opts ...RunOption) error {
	if h == nil {
		return errors.New("wechat: Run needs an EventHandler")
	}
	if b.account == nil {
		return errors.New("wechat: bot has no account configured")
	}
	o := runOptions{retryBase: DefaultRetryBase, retryMax: DefaultRetryMax, sessionPause: DefaultSessionPause}
	for _, opt := range opts {
		opt(&o)
	}
	accountID := b.account.ID()
	message.ResumeSession(accountID)

	event := func(eventType string, payload map[string]interface{}) {
		h.OnEvent(ctx, &types.Event{EventType: eventType, AccountID: accountID, Timestamp: time.Now(), Payload: payload})
	}

	var (
		syncBuf     string
		pollTimeout time.Duration
		failures    int
		since       time.Time
	)
	// pause holds off the account until the SDK guard's pause (capped at
	// sessionPause) is over, reporting it; it returns false if ctx ended.
	pause := func(d time.Duration) bool {
		if d > o.sessionPause {
			d = o.sessionPause
		}
		// Line the guard up with our pause so sends resume with the poll.
		message.PauseSessionFor(accountID, d)
		event(EventSessionPaused, map[string]interface{}{
			"until": time.Now().Add(d), "pause_ms": d.Milliseconds(),
		})
		if !sleep(ctx, d) {
			return false
		}
		message.ResumeSession(accountID)
		event(EventSessionResumed, nil)
		return true
	}

	for ctx.Err() == nil {
		// Something else (a send answered with -14) paused the account
		// meanwhile: wait out what is left of that pause rather than
		// starting a new one.
		if message.IsSessionPaused(accountID) {
			if !pause(message.GetRemainingPauseMs(accountID)) {
				return nil
			}
			continue
		}

		res, err := b.GetUpdates(ctx, syncBuf, WithPollTimeout(pollTimeout))
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			failures++
			if failures == 1 {
				since = time.Now()
			}
			delay := retryDelay(failures, o.retryBase, o.retryMax)
			event(EventReconnecting, map[string]interface{}{
				"attempt": failures, "delay_ms": delay.Milliseconds(), "error": err.Error(), "since": since,
			})
			if !sleep(ctx, delay) {
				return nil
			}
			continue
		}
		if failures > 0 {
			event(EventReconnected, map[string]interface{}{
				"attempts": failures, "downtime_ms": time.Since(since).Milliseconds(),
			})
			failures = 0
		}

		if res.ErrCode == message.StaleTokenErrCode {
			// The server said the session expired (GetUpdates paused the
			// account for the SDK's fixed hour): pause for ours.
			if !pause(o.sessionPause) {
				return nil
			}
			continue
		}

		syncBuf = res.SyncBuf
		if res.LongPollingTimeout > 0 {
			pollTimeout = time.Duration(res.LongPollingTimeout) * time.Millisecond
		}
		for _, msg := range res.Messages {
			if err := h.OnMessage(ctx, msg); err != nil {
				h.OnError(ctx, fmt.Errorf("handle message %s: %w", msg.MessageID, err))
			}
		}
	}
	return nil
}

// retryDelay returns the wait after the failures-th failed poll in a row:
// base doubled per failure and capped at max, with "equal jitter" (a random
// point in the upper half) so bots that lost the same network don't retry
// in lockstep.
func retryDelay(failures int, base, max time.Duration) time.Duration {
	if failures < 1 {
		failures = 1
	}
	d := base
	for i := 1; i < failures && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + rand.N(half+1)
}

// sleep waits d or until ctx ends; it reports whether the wait ran out.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
