package wecom

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tingly-dev/weixin/v2/types"
)

// eventRecorder records the events a client reports.
type eventRecorder struct {
	mu     sync.Mutex
	events []*types.Event
	ch     chan *types.Event
}

func newEventRecorder() *eventRecorder { return &eventRecorder{ch: make(chan *types.Event, 256)} }

func (r *eventRecorder) OnMessage(context.Context, *types.Message) error   { return nil }
func (r *eventRecorder) OnReaction(context.Context, *types.Reaction) error { return nil }
func (r *eventRecorder) OnEdit(context.Context, *types.Message) error      { return nil }
func (r *eventRecorder) OnError(context.Context, error)                    {}
func (r *eventRecorder) OnEvent(_ context.Context, e *types.Event) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
	r.ch <- e
}

func (r *eventRecorder) count(eventType string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.events {
		if e.EventType == eventType {
			n++
		}
	}
	return n
}

func (r *eventRecorder) waitFor(t *testing.T, eventType string, within time.Duration) *types.Event {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case e := <-r.ch:
			if e.EventType == eventType {
				return e
			}
		case <-deadline:
			t.Fatalf("no %q event within %v", eventType, within)
			return nil
		}
	}
}

// liveCounter tracks authenticated server connections that are open.
type liveCounter struct{ live, max, total int32 }

func (l *liveCounter) open() {
	atomic.AddInt32(&l.total, 1)
	cur := atomic.AddInt32(&l.live, 1)
	for {
		m := atomic.LoadInt32(&l.max)
		if cur <= m || atomic.CompareAndSwapInt32(&l.max, m, cur) {
			return
		}
	}
}
func (l *liveCounter) close() { atomic.AddInt32(&l.live, -1) }

// holdOpen keeps a server connection until the client goes away, without
// answering heartbeats when silent is set.
func holdOpen(conn *websocket.Conn, silent bool) {
	for {
		var f WsFrame
		if err := conn.ReadJSON(&f); err != nil {
			return
		}
		if !silent && f.Cmd == CmdHeartbeat {
			_ = conn.WriteJSON(WsFrame{Headers: WsFrameHeaders{ReqID: f.Headers.ReqID}})
		}
	}
}

// Missed heartbeats tear the socket down; the read loop then sees the closed
// socket too. Only one of them may report the drop and reconnect, or the bot
// ends up with two connections.
func TestClient_MissedHeartbeatsReconnectOnce(t *testing.T) {
	var lc liveCounter
	wsURL, cleanup := newTestWsServer(t, func(t *testing.T, conn *websocket.Conn, n int) {
		acceptAuth(t, conn)
		lc.open()
		defer lc.close()
		holdOpen(conn, n == 1) // the first connection stops answering heartbeats
	})
	defer cleanup()

	rec := newEventRecorder()
	c := NewClient(ClientConfig{
		BotID: "b", Secret: "s", WsURL: wsURL,
		HeartbeatInterval:  50 * time.Millisecond,
		ReconnectBaseDelay: 20 * time.Millisecond, ReconnectMaxDelay: 20 * time.Millisecond,
	})
	c.SetEventHandler(rec)
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()

	rec.waitFor(t, "reconnected", 5*time.Second)
	time.Sleep(300 * time.Millisecond)
	if n := rec.count("disconnected"); n != 1 {
		t.Errorf("disconnected reported %d times, want 1", n)
	}
	if n := atomic.LoadInt32(&lc.total); n != 2 {
		t.Errorf("server saw %d connections, want 2 (the first and one reconnect)", n)
	}
	if !c.IsConnected() {
		t.Error("client not connected after the reconnect")
	}
}

// A long outage (laptop asleep, network gone for minutes) must not make the
// client give up for good: network drops retry until Disconnect.
func TestClient_KeepsReconnectingThroughALongOutage(t *testing.T) {
	var accepted int32
	var down atomic.Bool
	wsURL, cleanup := newTestWsServer(t, func(t *testing.T, conn *websocket.Conn, n int) {
		if n == 1 {
			acceptAuth(t, conn)
			atomic.AddInt32(&accepted, 1)
			down.Store(true)
			conn.Close()
			return
		}
		if n < 15 { // fourteen failed attempts: more than the old budget of 10
			conn.Close()
			return
		}
		acceptAuth(t, conn)
		atomic.AddInt32(&accepted, 1)
		holdOpen(conn, false)
	})
	defer cleanup()

	rec := newEventRecorder()
	c := NewClient(ClientConfig{
		BotID: "b", Secret: "s", WsURL: wsURL,
		ReconnectBaseDelay: 5 * time.Millisecond, ReconnectMaxDelay: 10 * time.Millisecond,
	})
	c.SetEventHandler(rec)
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()

	rec.waitFor(t, "reconnected", 10*time.Second)
	if n := rec.count("reconnect_failed"); n != 0 {
		t.Fatalf("client gave up %d times during a network outage", n)
	}
	if atomic.LoadInt32(&accepted) != 2 || !c.IsConnected() {
		t.Fatalf("accepted=%d connected=%v", atomic.LoadInt32(&accepted), c.IsConnected())
	}
}

// Calling Connect again while the client is reconnecting (tingly-box's
// manager did this) must not leave a second client running.
func TestWecomBot_ConnectWhileReconnectingKeepsOneConnection(t *testing.T) {
	var lc liveCounter
	wsURL, cleanup := newTestWsServer(t, func(t *testing.T, conn *websocket.Conn, n int) {
		acceptAuth(t, conn)
		lc.open()
		defer lc.close()
		if n == 1 {
			conn.Close()
			return
		}
		holdOpen(conn, false)
	})
	defer cleanup()

	rec := newEventRecorder()
	bot := NewWecomBot(&WecomConfig{
		WsURL:              wsURL,
		ReconnectBaseDelay: 200 * time.Millisecond, ReconnectMaxDelay: 200 * time.Millisecond,
	})
	bot.SetEventHandler(rec)
	if err := bot.Connect(context.Background(), "b", "s"); err != nil {
		t.Fatal(err)
	}
	defer bot.Disconnect()
	rec.waitFor(t, "disconnected", 5*time.Second)

	if err := bot.Connect(context.Background(), "b", "s"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	if live := atomic.LoadInt32(&lc.live); live != 1 {
		t.Fatalf("%d live connections for one bot, want 1", live)
	}
	if !bot.IsConnected() {
		t.Fatal("bot not connected")
	}
}

func TestReconnectDelayIsJitteredAndCapped(t *testing.T) {
	cfg := ClientConfig{ReconnectBaseDelay: time.Second, ReconnectMaxDelay: 30 * time.Second}
	for _, tc := range []struct {
		attempt int
		want    time.Duration
	}{{1, time.Second}, {2, 2 * time.Second}, {4, 8 * time.Second}, {6, 30 * time.Second}, {80, 30 * time.Second}} {
		for i := 0; i < 50; i++ {
			if got := reconnectDelay(tc.attempt, cfg.ReconnectBaseDelay, cfg.ReconnectMaxDelay); got < tc.want/2 || got > tc.want {
				t.Fatalf("reconnectDelay(%d) = %v, want in [%v, %v]", tc.attempt, got, tc.want/2, tc.want)
			}
		}
	}
}
