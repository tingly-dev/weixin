// Package main demonstrates a WeChat markdown showcase bot.
//
// This example replies to every incoming message — regardless of its
// content — with a single text message that exercises the full set of
// markdown features WeChat renders (headings, emphasis, lists, links,
// code, blockquotes, tables, dividers, etc.).
//
// Markdown is sent as ordinary text; the WeChat client renders it, so no
// special content type or parse mode is required.
//
// Usage: go run main.go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/tingly-dev/weixin/v2/types"
	"github.com/tingly-dev/weixin/v2/wechat"
	api "github.com/tingly-dev/weixin/v2/wechat/api"
)

const (
	longPollTimeoutMs = 35000
)

// markdownShowcase is a feature-complete markdown document used as the
// canned reply for every incoming message.
const markdownShowcase = `# Markdown 全特性展示 🎉

## 一、文本样式

- **粗体文本**
- *斜体文本*
- ~~删除线文本~~
- ` + "`行内代码`" + `
- [超链接](https://github.com)
- 普通、**混排**、*样式*、` + "`代码`" + ` 的句子。

## 二、引用与代码块

> 这是一段引用。
> 引用可以有多行。

` + "```go" + `
// 代码块示例
package main

import "fmt"

func main() {
    fmt.Println("Hello, WeChat!")
}
` + "```" + `

## 三、列表

有序列表：

1. 第一步：扫码登录
2. 第二步：建立连接
3. 第三步：接收消息

无序列表：

- 文本消息
- 图片 / 语音 / 视频 / 文件
- 群聊与单聊

任务列表：

- [x] 已完成项
- [ ] 待办项

## 四、表格

| 平台 | 语言 | 协议 |
| :--- | :---: | ---: |
| 微信 | Go | ilink |
| 企微 | Go | 网关 |

## 五、分割线与嵌套

---

> 引用中的列表：
> 1. 第一项
> 2. 第二项

---

*以上内容为 Markdown 特性展示，由机器人自动回复。*`

func main() {
	log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)

	log.Println(strings.Repeat("=", 60))
	log.Println("WeChat Markdown Showcase Bot")
	log.Println(strings.Repeat("=", 60))

	// Create bot with pwd as data directory (BaseURL and BotType use defaults)
	bot, err := wechat.NewWechatBot(wechat.WithDataDir("."))
	if err != nil {
		log.Fatalf("Failed to create bot: %v", err)
	}

	// Resolve or create account
	accountID, err := ensureAccount(bot)
	if err != nil {
		log.Fatalf("Failed to get account: %v", err)
	}

	log.Printf("Using account: %s\n", accountID)

	// Start markdown bot
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Connect activates the bot and notifies upstream that this client is
	// online (best-effort). Disconnect symmetrically sends NotifyStop on a
	// detached context so it survives the Ctrl+C path below.
	if err := bot.Connect(ctx); err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	defer bot.Disconnect()

	go pollLoop(ctx, bot)

	log.Println(strings.Repeat("=", 60))
	log.Println("Markdown bot is running. Send any message to get the showcase.")
	log.Println("Press Ctrl+C to stop.")
	log.Println(strings.Repeat("=", 60))

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down...")
	cancel()
	log.Println("Goodbye!")
}

// ensureAccount returns an existing account ID or runs QR login to create one.
func ensureAccount(bot *wechat.WechatBot) (string, error) {
	ids, err := bot.Store().ListIDs()
	if err != nil {
		return "", err
	}
	if len(ids) > 0 {
		// Load the first account
		if err := bot.LoadAccount(ids[0]); err != nil {
			return "", err
		}
		return ids[0], nil
	}

	return qrLogin(bot)
}

// qrLogin performs QR code login.
func qrLogin(bot *wechat.WechatBot) (string, error) {
	ctx := context.Background()
	accountID := "default"

	log.Println("No account found. Starting QR code login...")

	// Step 1: Get QR code
	qrResult, err := bot.LoginWithQrStart(ctx, accountID)
	if err != nil {
		return "", fmt.Errorf("get QR code: %w", err)
	}

	log.Println("Scan this QR code with WeChat:")
	if err := api.DisplayQRCodeInTerminal(qrResult.QrCodeData, false); err != nil {
		log.Printf("Failed to render QR code: %v\n", err)
		log.Printf("QR data: %s\n", qrResult.QrCodeData)
	} else {
		log.Println("")
	}

	// Step 2: Wait for confirmation
	log.Println("Waiting for scan and confirmation...")
	waitResult, err := bot.LoginWithQrWait(ctx, accountID, qrResult.QrCodeID)
	if err != nil {
		return "", fmt.Errorf("QR login: %w", err)
	}
	if !waitResult.Success {
		return "", fmt.Errorf("QR login failed: %s", waitResult.Error)
	}

	log.Printf("Login successful! Account: %s\n", accountID)
	return accountID, nil
}

// pollLoop continuously polls for messages and replies with the markdown showcase.
func pollLoop(ctx context.Context, bot *wechat.WechatBot) {
	syncBuf := ""
	backoff := 2 * time.Second
	const maxBackoff = 30 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		result, err := bot.GetUpdates(ctx, syncBuf)
		if err != nil {
			log.Printf("GetUpdates error: %v\n", err)
			time.Sleep(backoff)
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		}

		// Reset backoff on success
		backoff = 2 * time.Second

		// Check for session errors
		if result.ErrCode != 0 {
			log.Printf("Session error (code=%d): %s\n", result.ErrCode, result.ErrMsg)
			time.Sleep(30 * time.Second)
			continue
		}

		// Advance sync buffer
		if result.SyncBuf != "" {
			syncBuf = result.SyncBuf
		}

		// Process each message
		for i, msg := range result.Messages {
			msg := msg // capture loop variable
			go handleMessage(ctx, bot, msg, i)
		}
	}
}

// handleMessage processes a single message and replies with the markdown showcase.
func handleMessage(ctx context.Context, bot *wechat.WechatBot, msg *types.Message, idx int) {
	if msg == nil {
		return
	}

	log.Printf("Message #%d from %s: %q (attachments: %d)\n",
		idx, msg.SenderID, msg.Text, len(msg.Attachments))

	// Get context token
	contextToken := msg.ContextToken
	if contextToken == "" {
		if ct, ok := msg.Metadata["context_token"]; ok {
			if s, ok := ct.(string); ok {
				contextToken = s
			}
		}
	}

	result, err := bot.Send(ctx, &types.OutboundMessage{
		To:           msg.To,
		Text:         markdownShowcase,
		ContextToken: contextToken,
	})
	if err != nil {
		log.Printf("Send error: %v\n", err)
		return
	}
	if !result.OK {
		log.Printf("Send failed: %s\n", result.Error)
		return
	}
	log.Printf("Markdown showcase sent to %s\n", msg.SenderID)
}
