package wechat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tingly-dev/weixin/v2/message"
	"github.com/tingly-dev/weixin/v2/types"
)

// A message received through Monitor must leave its context_token where a
// reply finds it, or iLink refuses the reply (ret=-2).
func TestMonitorCachesContextToken(t *testing.T) {
	t.Setenv("WEIXIN_STATE_DIR", t.TempDir())
	first := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if first {
			first = false
			_, _ = w.Write([]byte(`{"ret":0,"get_updates_buf":"b1","msgs":[{"message_type":1,"from_user_id":"mu","context_token":"ctx-m","item_list":[{"type":1,"text_item":{"text":"hi"}}]}]}`))
			return
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	acct := newConfiguredAccount(srv.URL)
	acct.ID = "monitor-ctx-account"
	bot, err := NewWechatBot(WithAccount(acct))
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *types.Message, 1)
	m := bot.NewMonitor()
	m.SetHandler(func(_ context.Context, msg *types.Message) error { got <- msg; return nil })
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Stop)
	select {
	case msg := <-got:
		if ct, _ := msg.Metadata["context_token"].(string); ct != "ctx-m" {
			t.Errorf("metadata context_token = %q", ct)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no message")
	}
	if ct := message.GetContextToken("monitor-ctx-account", "mu"); ct != "ctx-m" {
		t.Fatalf("cached context token = %q, want ctx-m", ct)
	}
}
