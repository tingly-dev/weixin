// Package wechat provides WeChat ilink bot implementation.
package wechat

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/tingly-dev/weixin/v2/message"
	"github.com/tingly-dev/weixin/v2/storage"
	"github.com/tingly-dev/weixin/v2/types"
	"github.com/tingly-dev/weixin/v2/wechat/api"
)

// GetUpdatesOption configures a single GetUpdates call.
type GetUpdatesOption func(*getUpdatesOptions)

type getUpdatesOptions struct {
	timeout time.Duration
}

// WithPollTimeout sets how long this long-poll may wait for the server.
// Pass the previous result's LongPollingTimeout (the server's
// longpolling_timeout_ms) here, as openclaw-weixin does. Zero or negative
// keeps api.DefaultLongPollTimeout.
func WithPollTimeout(d time.Duration) GetUpdatesOption {
	return func(o *getUpdatesOptions) {
		if d > 0 {
			o.timeout = d
		}
	}
}

// GetUpdates fetches new messages using long-polling.
// This is a single poll request.
func (b *WechatBot) GetUpdates(ctx context.Context, syncBuf string, opts ...GetUpdatesOption) (*types.GetUpdatesResult, error) {
	o := getUpdatesOptions{timeout: api.DefaultLongPollTimeout}
	for _, opt := range opts {
		opt(&o)
	}

	if b.account == nil {
		return nil, fmt.Errorf("bot has no account configured")
	}

	account := b.account.WeChatAccount()
	if !account.Enabled || !account.Configured {
		return nil, fmt.Errorf("account not enabled or configured")
	}

	// Check session guard
	if err := message.AssertSessionActive(b.account.ID()); err != nil {
		return &types.GetUpdatesResult{
			ErrCode: message.StaleTokenErrCode,
			ErrMsg:  err.Error(),
		}, nil
	}

	// Load sync buffer if not provided
	if syncBuf == "" {
		syncBuf, _ = storage.LoadSyncBuf(b.account.ID())
	}

	// Call getUpdates with timeout
	resp, err := b.account.Client().GetUpdatesWithTimeout(ctx, syncBuf, o.timeout)
	if err != nil {
		return nil, fmt.Errorf("get updates: %w", err)
	}

	// Check for stale bot token (upstream checks both errcode and ret)
	if resp.ErrCode == message.StaleTokenErrCode || resp.Ret == message.StaleTokenErrCode {
		message.PauseSession(b.account.ID())
		return &types.GetUpdatesResult{
			ErrCode: message.StaleTokenErrCode,
			ErrMsg:  resp.ErrMsg,
		}, nil
	}

	// Any other API error: do not advance the sync buffer or deliver
	// messages (mirrors openclaw-weixin monitor isApiError).
	if resp.Ret != 0 || resp.ErrCode != 0 {
		return nil, fmt.Errorf("get updates: ret=%d errcode=%d errmsg=%s", resp.Ret, resp.ErrCode, resp.ErrMsg)
	}

	// Save sync buffer
	if resp.GetUpdatesBuf != "" {
		if err := storage.SaveSyncBuf(b.account.ID(), resp.GetUpdatesBuf); err != nil {
			// Log but don't fail the request
			fmt.Printf("[weixin] failed to save sync buffer: %v\n", err)
		}
	}

	// Convert WeixinMessage to Message
	messages := make([]*types.Message, 0, len(resp.Messages))
	for _, msg := range resp.Messages {
		// Only process USER messages (ignore BOT messages)
		if msg.MessageType == api.MessageTypeUser {
			// Save context token for replies
			if msg.ContextToken != "" && msg.FromUserID != "" {
				message.SetContextToken(b.account.ID(), msg.FromUserID, msg.ContextToken)
			}

			channelMsg := message.ConvertInboundMessage(&msg, b.account.ID(), b.account.WeChatAccount().CDNBaseURL)
			if channelMsg != nil {
				// Include context token in message metadata
				if channelMsg.Metadata == nil {
					channelMsg.Metadata = make(map[string]interface{})
				}
				channelMsg.Metadata["context_token"] = msg.ContextToken

				messages = append(messages, channelMsg)
			}
		}
	}

	return &types.GetUpdatesResult{
		Messages:           messages,
		SyncBuf:            resp.GetUpdatesBuf,
		LongPollingTimeout: resp.LongPollingTimeoutMs,
		ErrCode:            0,
	}, nil
}

// Monitor handles continuous monitoring for messages.
// The monitor internally receives api.WeixinMessage and converts them to
// types.Message before passing to the user's handler.
type Monitor struct {
	bot     *WechatBot
	monitor *message.Monitor
	handler func(ctx context.Context, msg *types.Message) error
	mu      sync.RWMutex
	running bool
}

// NewMonitor creates a new monitor for receiving messages continuously.
func (b *WechatBot) NewMonitor() *Monitor {
	return &Monitor{
		bot: b,
	}
}

// SetHandler sets the message handler for the monitor.
// The handler receives a types.Message (converted from the internal api.WeixinMessage).
func (m *Monitor) SetHandler(handler func(ctx context.Context, msg *types.Message) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handler = handler
}

// Start starts the monitor.
func (m *Monitor) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return fmt.Errorf("monitor already running")
	}

	if m.bot.account == nil {
		return fmt.Errorf("bot has no account configured")
	}

	account := m.bot.account.WeChatAccount()

	// Create monitor
	m.monitor = message.NewMonitor(m.bot.account.ID(), account.BaseURL, account.BotToken)
	m.monitor.SetOnMessage(func(ctx context.Context, msg *api.WeixinMessage) error {
		// Convert to types.Message
		channelMsg := message.ConvertInboundMessage(msg, m.bot.account.ID(), m.bot.account.WeChatAccount().CDNBaseURL)
		if channelMsg != nil && m.handler != nil {
			return m.handler(ctx, channelMsg)
		}
		return nil
	})
	m.monitor.SetOnError(func(err error) {
		fmt.Printf("[weixin] monitor error: %v\n", err)
	})
	m.monitor.SetOnSession(func(sessionID string) {
		fmt.Printf("[weixin] new session detected: %s\n", sessionID)
	})

	// Start monitor
	if err := m.monitor.Start(ctx); err != nil {
		return fmt.Errorf("start monitor: %w", err)
	}

	m.running = true
	return nil
}

// Stop stops the monitor.
func (m *Monitor) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.monitor != nil {
		m.monitor.Stop()
		m.monitor = nil
	}
	m.running = false
}

// IsRunning returns whether the monitor is running.
func (m *Monitor) IsRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.running
}
