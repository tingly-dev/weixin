package wechat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
