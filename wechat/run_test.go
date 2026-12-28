package wechat

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tingly-dev/weixin/v2/message"
	"github.com/tingly-dev/weixin/v2/types"
)

// scriptedILink serves ilink/bot/getupdates from a script: the n-th poll gets
// script[n]; polls past the end hang until the client gives up.
type scriptedILink struct {
	t      *testing.T
	mu     sync.Mutex
	script []http.HandlerFunc
	polls  chan time.Time
}

func newScriptedBot(t *testing.T, accountID string, script ...http.HandlerFunc) (*WechatBot, *scriptedILink) {
	t.Helper()
	t.Setenv("WEIXIN_STATE_DIR", t.TempDir())
	s := &scriptedILink{t: t, script: script, polls: make(chan time.Time, 64)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/ilink/bot/getupdates") {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		s.polls <- time.Now()
		s.mu.Lock()
		var step http.HandlerFunc
		if len(s.script) > 0 {
			step, s.script = s.script[0], s.script[1:]
		}
		s.mu.Unlock()
		if step == nil {
			<-r.Context().Done()
			return
		}
		step(w, r)
	}))
	t.Cleanup(srv.Close)
	acct := newConfiguredAccount(srv.URL)
	acct.ID = accountID
	bot, err := NewWechatBot(WithAccount(acct), WithLifecycleNotify(false))
	if err != nil {
		t.Fatalf("NewWechatBot: %v", err)
	}
	t.Cleanup(func() { message.ResumeSession(accountID) })
	return bot, s
}

func (s *scriptedILink) nextPoll(within time.Duration) time.Time {
	s.t.Helper()
	select {
	case at := <-s.polls:
		return at
	case <-time.After(within):
		s.t.Fatalf("no poll within %v", within)
		return time.Time{}
	}
}

func body(b string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(b)) }
}

func hangPoll(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

// resetPoll answers with a TCP RST, as iLink or a middlebox did in the field.
func resetPoll(w http.ResponseWriter, _ *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "cannot hijack", http.StatusInternalServerError)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = conn.Close()
}

const helloUpdate = `{"ret":0,"get_updates_buf":"buf-2","msgs":[{"message_type":1,"from_user_id":"u1","to_user_id":"bot","context_token":"ctx-1","item_list":[{"type":1,"text_item":{"text":"hello"}}]}]}`

// recorder is a types.EventHandler that records what Run reports.
type recorder struct {
	msgs   chan *types.Message
	events chan *types.Event
	errs   chan error
	msgErr error
}

func newRecorder() *recorder {
	return &recorder{msgs: make(chan *types.Message, 16), events: make(chan *types.Event, 64), errs: make(chan error, 16)}
}

func (r *recorder) OnMessage(_ context.Context, m *types.Message) error {
	r.msgs <- m
	return r.msgErr
}
func (r *recorder) OnReaction(context.Context, *types.Reaction) error { return nil }
func (r *recorder) OnEdit(context.Context, *types.Message) error      { return nil }
func (r *recorder) OnEvent(_ context.Context, e *types.Event)         { r.events <- e }
func (r *recorder) OnError(_ context.Context, err error)              { r.errs <- err }

func (r *recorder) nextEvent(t *testing.T) *types.Event {
	t.Helper()
	select {
	case e := <-r.events:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
		return nil
	}
}

func (r *recorder) nextMsg(t *testing.T) *types.Message {
	t.Helper()
	select {
	case m := <-r.msgs:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no message")
		return nil
	}
}

func startRun(t *testing.T, bot *WechatBot, h types.EventHandler, opts ...RunOption) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bot.Run(ctx, h, opts...) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v after cancel, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
}

func TestRunRetriesResetsWithBackoffAndReportsEvents(t *testing.T) {
	bot, ilink := newScriptedBot(t, "run-reset", resetPoll, resetPoll, resetPoll, body(helloUpdate))
	rec := newRecorder()
	startRun(t, bot, rec, WithRetryBackoff(40*time.Millisecond, 200*time.Millisecond))

	start := ilink.nextPoll(5 * time.Second)
	for attempt := 1; attempt <= 3; attempt++ {
		e := rec.nextEvent(t)
		if e.EventType != EventReconnecting || e.Payload["attempt"] != attempt || e.AccountID != "run-reset" {
			t.Fatalf("event %d = %+v", attempt, e)
		}
		if !strings.Contains(e.Payload["error"].(string), "reset") {
			t.Fatalf("event %d error = %v", attempt, e.Payload["error"])
		}
	}
	if e := rec.nextEvent(t); e.EventType != EventReconnected || e.Payload["attempts"] != 3 {
		t.Fatalf("recovery event = %+v", e)
	}
	m := rec.nextMsg(t)
	if m.Text != "hello" {
		t.Fatalf("message text = %q", m.Text)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("recovery took %v, want the short backoff", took)
	}
}

func TestRunDeliversContextToken(t *testing.T) {
	bot, _ := newScriptedBot(t, "run-ctx", body(helloUpdate))
	rec := newRecorder()
	startRun(t, bot, rec)
	m := rec.nextMsg(t)
	if ct, _ := m.Metadata["context_token"].(string); ct != "ctx-1" {
		t.Fatalf("metadata context_token = %q", ct)
	}
	if ct := message.GetContextToken("run-ctx", "u1"); ct != "ctx-1" {
		t.Fatalf("cached context token = %q", ct)
	}
}

func TestRunHandlerErrorGoesToOnErrorAndPollingGoesOn(t *testing.T) {
	bot, ilink := newScriptedBot(t, "run-msgerr", body(helloUpdate), body(helloUpdate))
	rec := newRecorder()
	rec.msgErr = io.ErrUnexpectedEOF
	startRun(t, bot, rec)
	rec.nextMsg(t)
	select {
	case err := <-rec.errs:
		if !strings.Contains(err.Error(), "handle message") {
			t.Fatalf("OnError = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no OnError for the failed handler")
	}
	rec.nextMsg(t)
	ilink.nextPoll(5 * time.Second)
}

func TestRunSessionExpiredPausesThenResumes(t *testing.T) {
	bot, ilink := newScriptedBot(t, "run-expired",
		body(`{"ret":-14,"errcode":-14,"errmsg":"session timeout"}`),
		body(helloUpdate),
	)
	rec := newRecorder()
	startRun(t, bot, rec, WithSessionPause(500*time.Millisecond))

	expiredAt := ilink.nextPoll(5 * time.Second)
	e := rec.nextEvent(t)
	if e.EventType != EventSessionPaused || e.Payload["pause_ms"] != int64(500) {
		t.Fatalf("pause event = %+v", e)
	}
	if until, _ := e.Payload["until"].(time.Time); until.Before(expiredAt) {
		t.Fatalf("until = %v", e.Payload["until"])
	}
	if !message.IsSessionPaused("run-expired") {
		t.Fatal("SDK guard should hold the account during the pause")
	}
	if e := rec.nextEvent(t); e.EventType != EventSessionResumed {
		t.Fatalf("event after pause = %+v", e)
	}
	resumedAt := ilink.nextPoll(5 * time.Second)
	if gap := resumedAt.Sub(expiredAt); gap < 400*time.Millisecond {
		t.Fatalf("polled again after %v, want the 500ms pause", gap)
	}
	if m := rec.nextMsg(t); m.Text != "hello" {
		t.Fatalf("message after pause = %q", m.Text)
	}
}

func TestRunLiftsAnEarlierPause(t *testing.T) {
	bot, ilink := newScriptedBot(t, "run-held", body(helloUpdate))
	message.PauseSession("run-held")
	startRun(t, bot, newRecorder())
	ilink.nextPoll(5 * time.Second)
}

func TestRunServerLongPollTimeoutBoundsTheNextPoll(t *testing.T) {
	bot, ilink := newScriptedBot(t, "run-timeout",
		body(`{"ret":0,"get_updates_buf":"buf-1","longpolling_timeout_ms":300}`),
		hangPoll,
	)
	startRun(t, bot, newRecorder())
	ilink.nextPoll(5 * time.Second)
	hungAt := ilink.nextPoll(5 * time.Second)
	afterAt := ilink.nextPoll(5 * time.Second)
	if gap := afterAt.Sub(hungAt); gap < 250*time.Millisecond || gap > 3*time.Second {
		t.Fatalf("hung poll lasted %v, want about 300ms", gap)
	}
}

func TestRunNeedsHandlerAndAccount(t *testing.T) {
	bot, _ := newScriptedBot(t, "run-nil")
	if err := bot.Run(context.Background(), nil); err == nil {
		t.Fatal("Run(nil handler) = nil error")
	}
}

func TestRetryDelay(t *testing.T) {
	base, max := time.Second, 30*time.Second
	for _, tc := range []struct {
		failures int
		want     time.Duration
	}{{0, time.Second}, {1, time.Second}, {2, 2 * time.Second}, {3, 4 * time.Second}, {5, 16 * time.Second}, {6, 30 * time.Second}, {100, 30 * time.Second}} {
		for i := 0; i < 50; i++ {
			if got := retryDelay(tc.failures, base, max); got < tc.want/2 || got > tc.want {
				t.Fatalf("retryDelay(%d) = %v, want in [%v, %v]", tc.failures, got, tc.want/2, tc.want)
			}
		}
	}
}

// A pause something else set (a send answered with -14) is waited out, not
// restarted at the full session pause.
func TestRunWaitsOutAPauseSetElsewhere(t *testing.T) {
	bot, ilink := newScriptedBot(t, "run-guard",
		body(`{"ret":0,"get_updates_buf":"b1","longpolling_timeout_ms":300}`),
		hangPoll,
		body(helloUpdate),
	)
	rec := newRecorder()
	startRun(t, bot, rec, WithSessionPause(time.Hour))
	ilink.nextPoll(5 * time.Second)
	ilink.nextPoll(5 * time.Second) // hangs for 300ms
	message.PauseSessionFor("run-guard", 400*time.Millisecond)

	e := rec.nextEvent(t)
	if e.EventType != EventSessionPaused {
		t.Fatalf("event = %+v", e)
	}
	if ms, _ := e.Payload["pause_ms"].(int64); ms <= 0 || ms > 400 {
		t.Fatalf("pause_ms = %v, want what was left of the 400ms pause", e.Payload["pause_ms"])
	}
	if e := rec.nextEvent(t); e.EventType != EventSessionResumed {
		t.Fatalf("event after pause = %+v", e)
	}
	if m := rec.nextMsg(t); m.Text != "hello" {
		t.Fatalf("message = %q", m.Text)
	}
}

// A Monitor whose context ended is stopped and can be started again.
func TestMonitorRestartsAfterItsContextEnds(t *testing.T) {
	bot, ilink := newScriptedBot(t, "monitor-restart")
	m := bot.NewMonitor()
	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	ilink.nextPoll(5 * time.Second)
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for m.IsRunning() {
		if time.Now().After(deadline) {
			t.Fatal("monitor still running after its context ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("restart: %v", err)
	}
	t.Cleanup(m.Stop)
	ilink.nextPoll(5 * time.Second)
}
