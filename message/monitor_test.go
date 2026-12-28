package message

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tingly-dev/weixin/v2/wechat/api"
)

func TestMonitor_StaleTokenInRetPausesSession(t *testing.T) {
	t.Setenv("WEIXIN_STATE_DIR", t.TempDir())
	var polls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&polls, 1)
		_, _ = w.Write([]byte(`{"ret":-14,"errmsg":"session timeout","msgs":[{"message_type":1,"from_user_id":"u"}]}`))
	}))
	defer srv.Close()

	const accountID = "monitor-stale-account"
	t.Cleanup(func() { ResumeSession(accountID) })
	m := NewMonitor(accountID, srv.URL, "tok")
	var delivered int32
	m.SetOnMessage(func(context.Context, *api.WeixinMessage) error {
		atomic.AddInt32(&delivered, 1)
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for !IsSessionPaused(accountID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !IsSessionPaused(accountID) {
		t.Fatal("session should be paused after ret=-14")
	}
	time.Sleep(50 * time.Millisecond)
	if n := atomic.LoadInt32(&polls); n != 1 {
		t.Fatalf("polled %d times while paused, want 1", n)
	}
	if n := atomic.LoadInt32(&delivered); n != 0 {
		t.Fatalf("delivered %d messages from an error response, want 0", n)
	}
}

func TestMonitor_CachesContextToken(t *testing.T) {
	t.Setenv("WEIXIN_STATE_DIR", t.TempDir())
	var polls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&polls, 1) > 1 {
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"ret":0,"get_updates_buf":"b","msgs":[{"message_type":1,"from_user_id":"lu","context_token":"ctx-low"}]}`))
	}))
	defer srv.Close()

	const accountID = "monitor-ctx-low"
	m := NewMonitor(accountID, srv.URL, "tok")
	got := make(chan struct{}, 1)
	m.SetOnMessage(func(context.Context, *api.WeixinMessage) error { got <- struct{}{}; return nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Stop()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("no message")
	}
	if ct := GetContextToken(accountID, "lu"); ct != "ctx-low" {
		t.Fatalf("cached context token = %q, want ctx-low", ct)
	}
}
