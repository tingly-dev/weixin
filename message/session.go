// Package sessionguard provides session pause mechanism for WeChat channel.
package message

import (
	"fmt"
	"sync"
	"time"
)

const (
	// SessionPauseDuration is how long to pause after the bot token goes stale.
	SessionPauseDuration = 60 * time.Minute // 1 hour

	// StaleTokenErrCode is the error code returned when the bot token is
	// stale/expired (errcode -14). The client pauses for one hour before
	// retrying, since the token must be refreshed upstream.
	//
	// (since openclaw-weixin v2.4.5 this was renamed from
	// SessionExpiredErrCode to clarify the token-staleness semantics.)
	StaleTokenErrCode = -14

	// Deprecated: use StaleTokenErrCode. Kept as an alias so existing
	// importers keep compiling; will be removed in a future release.
	SessionExpiredErrCode = StaleTokenErrCode
)

var (
	// pauseUntilMap tracks when each account's session will be unpaused.
	pauseUntilMap sync.Map // map[string]time.Time
)

// PauseSession pauses all inbound/outbound API calls for accountId for one hour.
func PauseSession(accountID string) {
	PauseSessionFor(accountID, SessionPauseDuration)
}

// PauseSessionFor pauses all inbound/outbound API calls for accountId for d.
// Hosts that keep their own pause window use it to line the SDK's guard up
// with theirs.
func PauseSessionFor(accountID string, d time.Duration) {
	pauseUntilMap.Store(accountID, time.Now().Add(d))
}

// ResumeSession lifts a pause before it expires, for example after the host's
// own pause window ended or the account logged in again.
func ResumeSession(accountID string) {
	pauseUntilMap.Delete(accountID)
}

// IsSessionPaused returns true when the bot is still within its one-hour cooldown window.
func IsSessionPaused(accountID string) bool {
	value, ok := pauseUntilMap.Load(accountID)
	if !ok {
		return false
	}

	until, ok := value.(time.Time)
	if !ok {
		return false
	}

	if time.Now().After(until) {
		// Pause has expired, remove the entry
		pauseUntilMap.Delete(accountID)
		return false
	}

	return true
}

// GetRemainingPauseMs returns milliseconds remaining until the pause expires (0 when not paused).
func GetRemainingPauseMs(accountID string) time.Duration {
	value, ok := pauseUntilMap.Load(accountID)
	if !ok {
		return 0
	}

	until, ok := value.(time.Time)
	if !ok {
		return 0
	}

	remaining := time.Until(until)
	if remaining <= 0 {
		pauseUntilMap.Delete(accountID)
		return 0
	}

	return remaining
}

// AssertSessionActive throws an error if the session is currently paused.
// Call before any API request.
func AssertSessionActive(accountID string) error {
	if IsSessionPaused(accountID) {
		remaining := GetRemainingPauseMs(accountID)
		return &SessionPausedError{
			AccountID: accountID,
			Remaining: remaining,
			ErrCode:   StaleTokenErrCode,
		}
	}
	return nil
}

// SessionPausedError indicates a session is currently paused.
type SessionPausedError struct {
	AccountID string
	Remaining time.Duration
	ErrCode   int
}

func (e *SessionPausedError) Error() string {
	return fmt.Sprintf("session paused for accountId=%s, %d min remaining (errcode %d)",
		e.AccountID, int(e.Remaining.Minutes()), e.ErrCode)
}
