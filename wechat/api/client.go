// Package api provides the WeChat API client.
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// DefaultLongPollTimeout is the default timeout for long-polling requests.
	DefaultLongPollTimeout = 35 * time.Second
	// DefaultAPITimeout is the default timeout for regular API requests.
	DefaultAPITimeout = 15 * time.Second
	// DefaultConfigTimeout is the default timeout for config requests.
	DefaultConfigTimeout = 10 * time.Second
	// SDKVersion is the version reported in iLink-App-ClientVersion header
	// and in BaseInfo.channel_version. Encoded as 0x00MMNNPP uint32.
	SDKVersion = "2.4.10"
	// DefaultBotAgent is the BaseInfo.bot_agent fallback when none is set.
	// Mirrors the implicit "no UA" fallback for HTTP User-Agent.
	DefaultBotAgent = "OpenClaw"
	// ilinkAppID is the app ID sent in iLink-App-Id header.
	ilinkAppID = "bot"
)

// Client is the WeChat API client.
type Client struct {
	baseURL  string
	botToken string
	botAgent string

	mu sync.RWMutex
	// transport carries every request; nil means the SDK's shared
	// transport (see NewTransport, SetDefaultTransport).
	transport http.RoundTripper
}

// NewClient creates a new WeChat API client on the SDK's shared transport.
func NewClient(baseURL, botToken string) *Client {
	return &Client{
		baseURL:  baseURL,
		botToken: botToken,
	}
}

// SetTransport gives the client its own transport (nil returns it to the
// shared one). The long-poll, API calls and QR requests all use it.
func (c *Client) SetTransport(rt http.RoundTripper) {
	c.mu.Lock()
	c.transport = rt
	c.mu.Unlock()
}

// Transport returns the transport the client sends through.
func (c *Client) Transport() http.RoundTripper {
	c.mu.RLock()
	rt := c.transport
	c.mu.RUnlock()
	if rt == nil {
		return defaultTransport()
	}
	return rt
}

// CloseIdleConnections closes the idle keep-alive connections of the
// client's transport, so the next request dials afresh. The client does this
// on its own after a transport error; call it after a known network change.
func (c *Client) CloseIdleConnections() { closeIdle(c.Transport()) }

// httpClient returns an http.Client on the client's transport with the given
// overall timeout (zero: none, rely on the request context).
func (c *Client) httpClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: c.Transport(), Timeout: timeout}
}

// transportFailed reacts to a request that failed on the connection (reset,
// EOF, dial or TLS error): the other idle connections to the server most
// likely went over the same broken path (a network change, a middlebox that
// dropped its state), and net/http does not retry a POST that fails on a
// reused one. Close them so the next request, often a reply, dials afresh.
// A timeout (a long-poll reaching its deadline, a slow server) or a
// caller's cancel is not a broken path: the timed-out connection is closed
// anyway, and the shared pool serves other accounts too.
func (c *Client) transportFailed(ctx context.Context, err error) {
	var ne net.Error
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) || (errors.As(err, &ne) && ne.Timeout()) {
		return
	}
	c.CloseIdleConnections()
}

// buildHeaders creates the required headers for WeChat API.
func (c *Client) buildHeaders(body []byte) map[string]string {
	// Generate random X-WECHAT-UIN (uint32 -> decimal string -> base64)
	uinBytes := make([]byte, 4)
	if _, err := rand.Read(uinBytes); err != nil {
		uinBytes = []byte{0, 0, 0, 0}
	}
	// Encode as: random uint32 -> decimal string -> base64 (matches reference implementation)
	uint32Val := uint32(uinBytes[0])<<24 | uint32(uinBytes[1])<<16 | uint32(uinBytes[2])<<8 | uint32(uinBytes[3])
	uin := base64.StdEncoding.EncodeToString([]byte(strconv.FormatUint(uint64(uint32Val), 10)))

	headers := c.buildCommonHeaders()
	headers["Content-Type"] = "application/json"
	headers["AuthorizationType"] = "ilink_bot_token"
	headers["X-WECHAT-UIN"] = uin

	if c.botToken != "" {
		headers["Authorization"] = "Bearer " + c.botToken
	}

	return headers
}

// buildCommonHeaders returns the headers shared by GET and POST requests.
// GET requests (QR status polling) send only these.
func (c *Client) buildCommonHeaders() map[string]string {
	return map[string]string{
		"iLink-App-Id":            ilinkAppID,
		"iLink-App-ClientVersion": strconv.FormatUint(uint64(buildClientVersion(SDKVersion)), 10),
	}
}

// buildClientVersion encodes a version string "M.N.P" as uint32 0x00MMNNPP.
func buildClientVersion(version string) uint32 {
	major, minor, patch := uint32(0), uint32(0), uint32(0)
	n, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch)
	if err != nil || n < 3 {
		fmt.Printf("[weixin] WARNING: invalid SDK version %q (parsed %d/3 components): %v\n", version, n, err)
	}
	if n < 1 {
		return 0
	}
	return (major << 16) | (minor << 8) | patch
}

// doRequest performs an HTTP POST request.
func (c *Client) doRequest(ctx context.Context, endpoint string, reqBody, respBody interface{}) error {
	return c.doRequestWithClient(ctx, endpoint, c.httpClient(DefaultAPITimeout), reqBody, respBody)
}

// doRequestWithTimeout performs an HTTP POST request with a custom timeout.
// If the context deadline is exceeded, returns nil (normal for long-poll).
func (c *Client) doRequestWithTimeout(ctx context.Context, endpoint string, timeout time.Duration, reqBody, respBody interface{}) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := c.httpClient(timeout)

	err := c.doRequestWithClient(ctx, endpoint, client, reqBody, respBody)
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		return nil // Timeout is normal for long-poll
	}
	return err
}

// doRequestWithClient performs an HTTP POST request using the given HTTP client.
func (c *Client) doRequestWithClient(ctx context.Context, endpoint string, client *http.Client, reqBody, respBody interface{}) error {
	reqData, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	url := c.baseURL + "/" + endpoint
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqData))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	headers := c.buildHeaders(reqData)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		// Structured network-error classification for observability
		// (mirrors openclaw-weixin classifyFetchError, v2.4.5). Host-only
		// logging avoids leaking tokens/sensitive query params.
		if fe := ClassifyFetchError(err); fe != nil {
			fmt.Printf("[weixin] %s network error: type=%s description=%s code=%s\n",
				endpoint, fe.Type, fe.Description, fe.Code)
		}
		c.transportFailed(ctx, err)
		return fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	respData, err := io.ReadAll(resp.Body)
	if err != nil {
		c.transportFailed(ctx, err)
		return fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("API error: %d %s: %s", resp.StatusCode, resp.Status, string(respData))
	}

	if respBody != nil {
		if len(bytes.TrimSpace(respData)) == 0 {
			// e.g. sendmessage answering HTTP 200 with no body for an item
			// type the server does not support (openclaw-weixin #392).
			return fmt.Errorf("%s: empty response body (HTTP 200); the endpoint or message item type may not be supported by the server", endpoint)
		}
		if err := json.Unmarshal(respData, respBody); err != nil {
			return fmt.Errorf("unmarshal response: %w", err)
		}
	}

	return nil
}

// SetBotToken updates the bot token for the client.
func (c *Client) SetBotToken(token string) {
	c.botToken = token
}

// GetBotToken returns the current bot token.
func (c *Client) GetBotToken() string {
	return c.botToken
}

// SetBotAgent sets the BaseInfo.bot_agent value sent with every request.
// The value is sanitized at send time; pass an empty string to fall back to
// DefaultBotAgent.
func (c *Client) SetBotAgent(agent string) {
	c.botAgent = agent
}

// BuildBaseInfo returns the BaseInfo payload to attach to every API request.
func (c *Client) BuildBaseInfo() *BaseInfo {
	return &BaseInfo{
		ChannelVersion: SDKVersion,
		BotAgent:       SanitizeBotAgent(c.botAgent),
	}
}
