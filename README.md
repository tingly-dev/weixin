# Weixin Chat Bot SDK

A comprehensive Go SDK for building WeChat and WeCom (Enterprise WeChat) bots via official channels.

## Features

### WeChat Bot
- **QR Code Login** - Easy account authorization via QR code scanning
- **Long-Polling** - `bot.Run` keeps the long-poll going: backoff with jitter, session pause, reconnect events
- **Rich Message Types** - Support for text, image, voice, file, and video messages
- **CDN Media Uploads** - AES-128-ECB encrypted media uploads/downloads
- **Account Management** - Persistent account storage and management
- **Block Streaming** - Simulated streaming via multiple message sends

### WeCom Bot
- **WebSocket Real-time** - Push-based message delivery via WebSocket
- **True Streaming** - Native streaming text response support
- **Interactive Cards** - Template cards with buttons and interactive elements
- **Rich Media** - Image, file, and video with AES-256-CBC encryption
- **Event Handling** - Support for chat events, card clicks, and feedback
- **Auto Reconnection** - A drop (network error, missed heartbeats) is reported once (`disconnected`). Reconnect attempts use backoff with jitter, 1s doubling to 30s, and are reported as `reconnecting` (`attempt`, `delay_ms`, `error`). Network drops retry until `Disconnect`; auth rejections stop after `MaxAuthFailures` with `reconnect_failed`. Success is reported as `reconnected`. Only one reconnect runs at a time, and `WecomBot.Connect` stops the old client first, so a bot never holds two connections.

## Installation

```bash
go get github.com/tingly-dev/weixin/v2
```

Release tags `v2.X.Y` follow the `@tencent-weixin/openclaw-weixin` version the
SDK is aligned with (e.g. `v2.4.10`). Releases before the module moved to `/v2`
are the `v0.x` tags of `github.com/tingly-dev/weixin`.

## Quick Start

### WeChat Bot Example

```go
package main

import (
    "context"
    "log"

    "github.com/tingly-dev/weixin/v2/wechat"
    "github.com/tingly-dev/weixin/v2/types"
)

func main() {
    // Initialize WeChat bot
    config := &wechat.WeChatConfig{
        BaseURL: "https://ilinkai.weixin.qq.com",
        BotType: "3",
    }
    bot := wechat.NewBot(config)

    // QR code login
    account, err := bot.Pair().Login(context.Background())
    if err != nil {
        log.Fatal(err)
    }

    // Start message polling
    if err := bot.Gateway().Start(account); err != nil {
        log.Fatal(err)
    }

    // Send message
    msg := &types.OutboundMessage{
        ToUser: "userid",
        Items: []types.MessageItem{
            types.BuildTextItem("Hello from WeChat!"),
        },
    }
    bot.Actions().Send(context.Background(), account, msg)
}
```

### WeCom Bot Example

```go
package main

import (
    "context"
    "log"

    "github.com/tingly-dev/weixin/v2/wecom"
    "github.com/tingly-dev/weixin/v2/types"
)

func main() {
    // Initialize WeCom bot
    config := &wecom.WecomConfig{
        BotID:     "your_bot_id",
        BotSecret: "your_bot_secret",
    }
    bot := wecom.NewBot(config)

    // Start WebSocket connection
    account := &types.Account{
        ID:     config.BotID,
        Token:  config.BotSecret,
        Enabled: true,
    }
    if err := bot.Gateway().Start(account); err != nil {
        log.Fatal(err)
    }

    // Send message
    msg := &types.OutboundMessage{
        ToUser: "user_id",
        Items: []types.MessageItem{
            types.BuildTextItem("Hello from WeCom!"),
        },
    }
    bot.Actions().Send(context.Background(), account, msg)
}
```

### WeChat QR login and the phone PIN

The WeChat side follows `@tencent-weixin/openclaw-weixin` 2.4.10 (reported as
`channel_version`), plus the wire-compatible login parts of 3.0.0-beta-1.
WeChat is starting to require the digits shown on the scanner's phone before a
bind completes, so a login UI must be able to collect them:

```go
bot, _ := wechat.NewWechatBot(
    // Optional: ask for the PIN inline. Without it, LoginWithQrWait returns
    // NeedVerifyCode and you call bot.SubmitVerifyCode, then wait again.
    wechat.WithVerifyCodeProvider(func(ctx context.Context, retry bool) (string, error) {
        return askUser(retry)
    }),
    // Optional: force the PIN check to test the UI (verify_pin=1).
    wechat.WithVerifyPin(true),
)

start, _ := bot.LoginWithQrStart(ctx, "default")
qrID := start.QrCodeID
for {
    res, err := bot.LoginWithQrWait(ctx, "default", qrID)
    if err != nil || res.Success {
        break // res.AlreadyConnected: bot already bound here
    }
    if res.QrCodeID == "" {
        break // failed: res.Error
    }
    qrID = res.QrCodeID // expired: show res.QrCodeURL and keep waiting
}
```

`LoginWithQrStart` sends the ten most recent local bot tokens so the server can
answer `binded_redirect`; `LoginWithQrWait` follows `scaned_but_redirect`
(IDC redirect) and treats network or gateway errors while polling as `wait`.
The real-name ("bind someone else's bot") flow of 3.0.0-beta is not ported.

## Architecture

The SDK uses an adapter pattern to provide a unified interface across different WeChat protocols:

```
types/          - Shared type definitions and interfaces
  ├── adapter.go - Core adapter interfaces
  └── types.go  - Message types and account models

wechat/         - WeChat ilink protocol (HTTP long-polling)
  ├── bot.go    - WeChat bot implementation
  └── pairing/  - QR code login flow

wecom/          - WeCom AI Bot (WebSocket)
  └── bot.go    - WeCom bot implementation

api/            - Low-level WeChat HTTP client
message/        - Message conversion and processing
storage/        - File system persistence
```

## Receiving messages

`bot.Run(ctx, handler, opts...)` owns the getupdates long-poll and blocks
until `ctx` ends. `handler` is a `types.EventHandler`, the same interface the
WeCom client reports through.

- **Messages** go to `OnMessage`, with `Metadata["context_token"]` set. The
  token is also cached for replies (`message.GetContextToken`). An error
  returned from `OnMessage` goes to `OnError`, and polling goes on.
- **A failed poll never stops the loop.** `Run` keeps the sync buffer and
  waits a capped, jittered backoff: 1s doubling to 30s, set with
  `WithRetryBackoff`. It reports `reconnecting` (`attempt`, `delay_ms`,
  `error`, `since`), then `reconnected` (`attempts`, `downtime_ms`) on the
  first good poll.
- **Session expired (errcode -14):** `Run` pauses the account for 1h (set with
  `WithSessionPause`) and reports `session_paused` (`until`, `pause_ms`), then
  `session_resumed`. A new `Run` lifts an earlier pause.
- The long-poll uses the server's `longpolling_timeout_ms`.

`Run` calls the handler from its own goroutine and does not recover panics.
`bot.NewMonitor()` runs it in the background with a single message function.
`message.Monitor` is deprecated.

## HTTP transport

Every iLink call (the getupdates long-poll, sends, QR login) and the CDN
helpers share one SDK-owned `http.Transport` from `api.NewTransport`, not
`http.DefaultTransport`. Idle keep-alive connections are reclaimed after 30s,
because NATs and middleboxes often forget idle flows without telling either
end. TCP keep-alive probes run every 15s, and dial and TLS each time out after
10s. When a request fails on the connection (reset, EOF, dial error), the client
closes its idle connections, so the next request, often a reply, dials afresh
instead of failing on another dead one.

- `client.SetTransport(rt)` gives one client its own transport;
  `api.SetDefaultTransport(rt)` replaces the shared one.
- `client.CloseIdleConnections()` / `api.CloseIdleConnections()` drop idle
  connections after a known network change.
- A bot reaches its client through `bot.Account().Client()`.

## Adapter Interfaces

The SDK provides six core adapters for bot operations:

| Adapter | Description | WeChat | WeCom |
|---------|-------------|--------|-------|
| **ConfigAdapter** | Account configuration | ✓ | ✓ |
| **ActionsAdapter** | Message sending (Send, SendStream, SendMedia) | ✓ | ✓ |
| **GatewayAdapter** | Connection lifecycle (Start/Stop) | ✓ | ✓ |
| **LongPollAdapter** | Message synchronization | ✓ | - |
| **UploadAdapter** | Media upload to CDN | ✓ | ✓ |
| **PairingAdapter** | QR code login flow | ✓ | - |

## Message Types

- **Text** - Plain text messages
- **Image** - Images with thumbnail support
- **Voice** - Audio messages (SILK format for WeChat)
- **File** - File attachments
- **Video** - Video with thumbnail support
- **Markdown** - Rich text formatting (WeCom)
- **Template Cards** - Interactive cards with buttons (WeCom)
- **Quotes/Replies** - Inbound WeChat messages that quote/reply to an earlier
  message populate `Message.ReplyToID`. When the server sends the quoted
  content inline (older clients), `Message.ReplyToBody` is also populated.
  Newer WeChat clients may send ID-only quotes (`ReplyToID` set, `ReplyToBody`
  empty, `Metadata["reply_to_is_quote"] == true`) since this SDK does not keep
  a local message-history cache to resolve them against; see
  [`docs/quote-cache_zh_CN.md`](https://github.com/Tencent/openclaw-weixin/blob/main/docs/quote-cache_zh_CN.md)
  in the official plugin repo (below) if your application needs full resolution
  and wants to build that cache itself.

## Examples

Complete examples are available in the `example/` directory:

```bash
# WeChat echo bot
cd example/weixin-echo-bot
go run main.go

# WeChat streaming bot
cd example/weixin-stream-bot
go run main.go

# WeCom echo bot
cd example/wecom-echo-bot
go run main.go
```

## Protocol Documentation

The primary source of truth for the WeChat wire protocol is the official
`@tencent-weixin/openclaw-weixin` plugin's own GitHub source, not just its npm
tarball — it ships a maintained protocol spec and a full test suite that a
published tarball strips out:
- [Tencent/openclaw-weixin](https://github.com/Tencent/openclaw-weixin) — official channel plugin source
  - [`docs/protocol.md`](https://github.com/Tencent/openclaw-weixin/blob/main/docs/protocol.md) / [`docs/protocol_zh_CN.md`](https://github.com/Tencent/openclaw-weixin/blob/main/docs/protocol_zh_CN.md) — protocol spec
  - `src/**/*.test.ts` — ground-truth behavior fixtures (e.g. `src/messaging/inbound.test.ts` for quote/reply edge cases)

For WeCom, the equivalent official source is
[WecomTeam/wecom-openclaw-plugin](https://github.com/WecomTeam/wecom-openclaw-plugin),
which itself delegates the WebSocket wire protocol to the official
`@wecom/aibot-node-sdk` npm package — that package's shipped `.d.ts` files
(not the plugin's own source) are the canonical schema for message/template
card/upload frame shapes, since the plugin's own type re-declarations can lag
behind it.

For architecture analysis and version-to-version diffs against this Go SDK, see:
- [understand-tencent-weixin-openclaw-weixin](https://github.com/FFengIll/understand-tencent-weixin-openclaw-weixin)

## License

MIT
