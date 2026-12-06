package wechat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tingly-dev/weixin/v2/message"
)

func newGetUpdatesBot(t *testing.T, accountID, body string) *WechatBot {
	t.Helper()
	t.Setenv("WEIXIN_STATE_DIR", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	acct := newConfiguredAccount(srv.URL)
	acct.ID = accountID
	bot, err := NewWechatBot(WithAccount(acct))
	if err != nil {
		t.Fatalf("NewWechatBot: %v", err)
	}
	return bot
}

func TestGetUpdates_StaleTokenInRetPausesSession(t *testing.T) {
	bot := newGetUpdatesBot(t, "stale-ret-account", `{"ret":-14,"errmsg":"session timeout"}`)

	res, err := bot.GetUpdates(context.Background(), "buf")
	if err != nil {
		t.Fatalf("GetUpdates: %v", err)
	}
	if res.ErrCode != message.StaleTokenErrCode {
		t.Fatalf("ErrCode = %d, want %d", res.ErrCode, message.StaleTokenErrCode)
	}
	if !message.IsSessionPaused("stale-ret-account") {
		t.Fatal("session should be paused after ret=-14")
	}
}

func TestGetUpdates_APIErrorDoesNotDeliverOrAdvance(t *testing.T) {
	bot := newGetUpdatesBot(t, "api-error-account",
		`{"ret":-1,"errmsg":"busy","get_updates_buf":"next","msgs":[{"message_type":1,"from_user_id":"u","item_list":[{"type":1,"text_item":{"text":"hi"}}]}]}`)

	res, err := bot.GetUpdates(context.Background(), "buf")
	if err == nil {
		t.Fatalf("want error for ret=-1, got %+v", res)
	}
	if !strings.Contains(err.Error(), "ret=-1") || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("error %q should carry ret and errmsg", err)
	}
	if message.IsSessionPaused("api-error-account") {
		t.Fatal("non-stale error must not pause the session")
	}
}

func TestGetUpdates_WithPollTimeoutBoundsTheLongPoll(t *testing.T) {
	t.Setenv("WEIXIN_STATE_DIR", t.TempDir())
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	acct := newConfiguredAccount(srv.URL)
	acct.ID = "poll-timeout-account"
	bot, err := NewWechatBot(WithAccount(acct))
	if err != nil {
		t.Fatalf("NewWechatBot: %v", err)
	}

	start := time.Now()
	res, err := bot.GetUpdates(context.Background(), "buf", WithPollTimeout(200*time.Millisecond))
	if err != nil {
		t.Fatalf("GetUpdates: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("poll took %v, want it bounded by the 200ms timeout", elapsed)
	}
	if res.ErrCode != 0 || len(res.Messages) != 0 || res.SyncBuf != "buf" {
		t.Fatalf("timed-out poll = %+v, want an empty result echoing the sync buf", res)
	}
}

func TestGetUpdates_ResumeSessionLiftsThePause(t *testing.T) {
	bot := newGetUpdatesBot(t, "resume-account", `{"ret":0,"get_updates_buf":"next","longpolling_timeout_ms":1234}`)

	message.PauseSession("resume-account")
	res, err := bot.GetUpdates(context.Background(), "buf")
	if err != nil || res.ErrCode != message.StaleTokenErrCode {
		t.Fatalf("paused GetUpdates = %+v, %v; want the stale-token result", res, err)
	}

	message.ResumeSession("resume-account")
	res, err = bot.GetUpdates(context.Background(), "buf")
	if err != nil {
		t.Fatalf("GetUpdates after resume: %v", err)
	}
	if res.ErrCode != 0 || res.SyncBuf != "next" || res.LongPollingTimeout != 1234 {
		t.Fatalf("GetUpdates after resume = %+v", res)
	}
}
