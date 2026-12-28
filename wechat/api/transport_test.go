package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// statefulProxy forwards TCP to a backend and can forget its existing
// connections the way a NAT or firewall does after a network change: the
// client is not told, but the next bytes it sends on one of them are answered
// with a RST ("read: connection reset by peer"). New connections work.
type statefulProxy struct {
	t       *testing.T
	ln      net.Listener
	backend string
	gen     atomic.Int64 // connections from an older generation are forgotten
	dials   atomic.Int64
}

func newStatefulProxy(t *testing.T, backend string) *statefulProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &statefulProxy{t: t, ln: ln, backend: backend}
	t.Cleanup(func() { _ = ln.Close() })
	go p.serve()
	return p
}

func (p *statefulProxy) URL() string { return "http://" + p.ln.Addr().String() }

// forget drops the state of every connection open now.
func (p *statefulProxy) forget() { p.gen.Add(1) }

func (p *statefulProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.dials.Add(1)
		go p.handle(c.(*net.TCPConn), p.gen.Load())
	}
}

func (p *statefulProxy) handle(client *net.TCPConn, gen int64) {
	backend, err := net.Dial("tcp", p.backend)
	if err != nil {
		_ = client.Close()
		return
	}
	defer backend.Close()
	go func() { _, _ = io.Copy(client, backend); _ = client.Close() }()
	buf := make([]byte, 32<<10)
	for {
		n, err := client.Read(buf)
		if n > 0 {
			if p.gen.Load() != gen {
				_ = client.SetLinger(0)
				_ = client.Close()
				return
			}
			if _, werr := backend.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			_ = client.Close()
			return
		}
	}
}

// TestTransportErrorFlushesStaleIdleConnections reproduces the field failure:
// after a network blip, every idle keep-alive connection to iLink is dead. The
// first request on one is reset, which nothing can prevent, but the next one
// (often a reply) must not be lost on another dead pooled connection: net/http
// does not retry a POST that failed on a reused connection.
func TestTransportErrorFlushesStaleIdleConnections(t *testing.T) {
	var arrived sync.WaitGroup
	arrived.Add(2)
	release := make(chan struct{})
	var holding atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/hold") && holding.Add(1) <= 2 {
			arrived.Done()
			<-release
		}
		_, _ = w.Write([]byte(`{"ret":0}`))
	}))
	t.Cleanup(backend.Close)
	proxy := newStatefulProxy(t, strings.TrimPrefix(backend.URL, "http://"))

	c := NewClient(proxy.URL(), "tok")
	c.SetTransport(NewTransport()) // a pool of its own, so other tests don't share it
	t.Cleanup(c.CloseIdleConnections)
	ctx := context.Background()

	// Two requests in flight at once leave two idle connections in the pool.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out map[string]any
			if err := c.doRequest(ctx, "hold", map[string]any{}, &out); err != nil {
				t.Errorf("warm-up request: %v", err)
			}
		}()
	}
	arrived.Wait()
	close(release)
	wg.Wait()
	if n := proxy.dials.Load(); n != 2 {
		t.Fatalf("warm-up dialed %d connections, want 2", n)
	}

	proxy.forget()

	var out map[string]any
	err := c.doRequest(ctx, "first", map[string]any{}, &out)
	if err == nil {
		t.Fatal("first request after the blip succeeded on a forgotten connection")
	}
	if err := c.doRequest(ctx, "second", map[string]any{}, &out); err != nil {
		t.Fatalf("second request after the blip reused a dead connection: %v", err)
	}
	if n := proxy.dials.Load(); n != 3 {
		t.Fatalf("dials = %d, want 3 (the second request on a fresh connection)", n)
	}
}

type countingRT struct {
	n    atomic.Int32
	next http.RoundTripper
}

func (c *countingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.next.RoundTrip(r)
}

// Every call, the long-poll included, goes through the injected transport.
func TestSetTransportCarriesEveryCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ret":0,"get_updates_buf":"b"}`))
	}))
	t.Cleanup(srv.Close)
	rt := &countingRT{next: NewTransport()}
	c := NewClient(srv.URL, "tok")
	c.SetTransport(rt)
	if _, err := c.GetUpdatesWithTimeout(context.Background(), "", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := c.SendTextMessage(context.Background(), "u", SendOptions{}, "hi"); err != nil {
		t.Fatal(err)
	}
	if got := rt.n.Load(); got != 2 {
		t.Fatalf("injected transport carried %d requests, want 2", got)
	}
}

func TestNewTransportSettings(t *testing.T) {
	tr := NewTransport()
	if tr == http.DefaultTransport {
		t.Fatal("NewTransport returned http.DefaultTransport")
	}
	if tr.IdleConnTimeout != DefaultIdleConnTimeout || tr.IdleConnTimeout > 30*time.Second {
		t.Fatalf("IdleConnTimeout = %v", tr.IdleConnTimeout)
	}
	if tr.TLSHandshakeTimeout == 0 || tr.DialContext == nil || tr.Proxy == nil {
		t.Fatalf("transport missing timeouts or proxy: %+v", tr)
	}
	if defaultTransport() == http.DefaultTransport {
		t.Fatal("the SDK's shared transport is http.DefaultTransport")
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

type closeCounter struct {
	http.RoundTripper
	closes atomic.Int32
}

func (c *closeCounter) CloseIdleConnections() { c.closes.Add(1) }

// Only a broken connection flushes the pool; a timeout or a cancel does not.
func TestTransportFailedFlushesOnlyBrokenConnections(t *testing.T) {
	cc := &closeCounter{}
	c := NewClient("http://x", "")
	c.SetTransport(cc)
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	c.transportFailed(ctx, &net.OpError{Op: "read", Err: timeoutErr{}})
	c.transportFailed(ctx, context.DeadlineExceeded)
	c.transportFailed(canceled, io.EOF)
	if n := cc.closes.Load(); n != 0 {
		t.Fatalf("flushed %d times on timeouts or cancel", n)
	}
	c.transportFailed(ctx, io.ErrUnexpectedEOF)
	c.transportFailed(ctx, &net.OpError{Op: "read", Err: errors.New("connection reset by peer")})
	if n := cc.closes.Load(); n != 2 {
		t.Fatalf("flushed %d times on broken connections, want 2", n)
	}
}
