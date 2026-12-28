// Package wechat provides WeChat ilink bot implementation.
package wechat

import (
	"context"
	"fmt"
	"log"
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

// Monitor runs Run in the background and hands each message to a single
// handler function. Use Run directly to also see reconnect and session
// events.
type Monitor struct {
	bot     *WechatBot
	handler func(ctx context.Context, msg *types.Message) error
	mu      sync.RWMutex
	cancel  context.CancelFunc
	done    chan struct{}
}

// NewMonitor creates a new monitor for receiving messages continuously.
func (b *WechatBot) NewMonitor() *Monitor {
	return &Monitor{
		bot: b,
	}
}

// SetHandler sets the message handler for the monitor. Messages carry
// "context_token" in their Metadata.
func (m *Monitor) SetHandler(handler func(ctx context.Context, msg *types.Message) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handler = handler
}

// Start starts polling in the background until ctx ends or Stop is called.
func (m *Monitor) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.cancel != nil {
		return fmt.Errorf("monitor already running")
	}
	if m.bot.account == nil {
		return fmt.Errorf("bot has no account configured")
	}

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	m.cancel, m.done = cancel, done
	go func() {
		defer close(done)
		if err := m.bot.Run(ctx, monitorHandler{m}); err != nil {
			log.Printf("[weixin] monitor: %v", err)
		}
		// The run ended on its own (ctx cancelled): the monitor is stopped
		// and may be started again. Stop may already have cleared it.
		m.mu.Lock()
		if m.done == done {
			m.cancel, m.done = nil, nil
		}
		m.mu.Unlock()
		cancel()
	}()
	return nil
}

// Stop stops the monitor and waits for the poll in flight to end. Don't call
// it from the message handler: the poll waits on the handler, so Stop would
// wait forever. Cancel the context given to Start there instead.
func (m *Monitor) Stop() {
	m.mu.Lock()
	cancel, done := m.cancel, m.done
	m.cancel, m.done = nil, nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
		<-done
	}
}

// IsRunning returns whether the monitor is running.
func (m *Monitor) IsRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cancel != nil
}

// monitorHandler adapts Monitor's handler function to types.EventHandler.
type monitorHandler struct{ m *Monitor }

func (h monitorHandler) OnMessage(ctx context.Context, msg *types.Message) error {
	h.m.mu.RLock()
	handler := h.m.handler
	h.m.mu.RUnlock()
	if handler == nil {
		return nil
	}
	return handler(ctx, msg)
}

func (monitorHandler) OnReaction(context.Context, *types.Reaction) error { return nil }
func (monitorHandler) OnEdit(context.Context, *types.Message) error      { return nil }

func (monitorHandler) OnEvent(_ context.Context, e *types.Event) {
	log.Printf("[weixin] monitor %s: %v", e.EventType, e.Payload)
}

func (monitorHandler) OnError(_ context.Context, err error) {
	log.Printf("[weixin] monitor error: %v", err)
}
