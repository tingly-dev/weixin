package api

import (
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	// DefaultIdleConnTimeout is how long an idle keep-alive connection stays
	// in the pool. NATs, carrier gateways and load balancers often forget an
	// idle TCP flow after 30-60s without telling either end; a connection
	// reused after that is reset on its first request. Reclaiming earlier
	// costs a handshake now and then and avoids that.
	DefaultIdleConnTimeout = 30 * time.Second
	// DefaultDialTimeout bounds a TCP connect.
	DefaultDialTimeout = 10 * time.Second
	// DefaultTCPKeepAlive is the TCP keep-alive probe interval. Probes keep
	// NAT state alive during a long-poll and find a dead peer.
	DefaultTCPKeepAlive = 15 * time.Second
	// DefaultTLSHandshakeTimeout bounds a TLS handshake.
	DefaultTLSHandshakeTimeout = 10 * time.Second
)

// NewTransport returns the transport the SDK uses for iLink and the CDN: a
// pool of its own (not http.DefaultTransport) with the timeouts above, the
// environment's proxy settings and HTTP/2 when the server offers it.
//
// There is no ResponseHeaderTimeout here on purpose: getupdates is a
// long-poll whose header comes only when the server's hold ends. Every call
// has its own deadline instead (DefaultAPITimeout, or the poll timeout).
func NewTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   DefaultDialTimeout,
		KeepAlive: DefaultTCPKeepAlive,
		// FallbackDelay zero keeps Go's Happy Eyeballs (RFC 6555) default:
		// try the other address family after 300ms.
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       DefaultIdleConnTimeout,
		TLSHandshakeTimeout:   DefaultTLSHandshakeTimeout,
		ExpectContinueTimeout: time.Second,
	}
}

var (
	sharedMu        sync.RWMutex
	sharedTransport http.RoundTripper = NewTransport()
)

// defaultTransport is the transport of clients that were not given their own.
func defaultTransport() http.RoundTripper {
	sharedMu.RLock()
	defer sharedMu.RUnlock()
	return sharedTransport
}

// SetDefaultTransport replaces the transport shared by every Client without
// one of its own and by the CDN helpers. nil restores a fresh NewTransport.
func SetDefaultTransport(rt http.RoundTripper) {
	if rt == nil {
		rt = NewTransport()
	}
	sharedMu.Lock()
	old := sharedTransport
	sharedTransport = rt
	sharedMu.Unlock()
	closeIdle(old)
}

// HTTPClient returns an http.Client on the shared SDK transport, with no
// overall timeout: give each request a context deadline.
func HTTPClient() *http.Client {
	return &http.Client{Transport: defaultTransport()}
}

// CloseIdleConnections closes the idle connections of the shared transport.
func CloseIdleConnections() { closeIdle(defaultTransport()) }

func closeIdle(rt http.RoundTripper) {
	if c, ok := rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}
