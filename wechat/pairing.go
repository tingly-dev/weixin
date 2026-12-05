// Package wechat provides WeChat ilink bot implementation.
package wechat

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tingly-dev/weixin/v2/types"
	"github.com/tingly-dev/weixin/v2/wechat/api"
)

// activeLogin represents an active QR code login session.
type activeLogin struct {
	sessionKey string
	qrID       string
	qrURL      string
	startedAt  time.Time
	// pollBaseURL is where get_qrcode_status is polled; it moves on an IDC
	// redirect (scaned_but_redirect).
	pollBaseURL string
	// pendingVerifyCode is the phone PIN to send with the next status poll.
	pendingVerifyCode string
	// refreshCount counts QR codes issued for this session, the first included.
	refreshCount int
}

var (
	activeLogins = make(map[string]*activeLogin)
	loginMutex   sync.RWMutex
)

// Variables rather than constants so tests can shorten / redirect them.
var (
	// qrPollInterval is the pause between status polls (upstream: 1s).
	qrPollInterval = 1 * time.Second
	// redirectScheme prefixes redirect_host on scaned_but_redirect.
	redirectScheme = "https://"
)

const (
	activeLoginTTL    = 5 * time.Minute
	defaultBotType    = "3"
	qrPollTimeout     = 35 * time.Second
	maxQRRefreshCount = 3
	// loginWaitTimeout bounds one LoginWithQrWait call (upstream: 480s).
	loginWaitTimeout = 8 * time.Minute
	// maxLocalTokens caps local_token_list sent with get_bot_qrcode.
	maxLocalTokens = 10
)

// localBotTokens returns up to maxLocalTokens bot tokens of locally known
// accounts, most recent login first, so the server can answer
// binded_redirect for a bot that is already bound here.
func (b *WechatBot) localBotTokens() []string {
	var accounts []*types.WeChatAccount
	if b.account != nil {
		accounts = append(accounts, b.account.WeChatAccount())
	}
	if b.store != nil {
		if ids, err := b.store.ListIDs(); err == nil {
			for _, id := range ids {
				if acct, err := b.store.Get(id); err == nil && acct != nil {
					accounts = append(accounts, acct)
				}
			}
		}
	}
	sort.SliceStable(accounts, func(i, j int) bool {
		return accounts[i].LastLoginAt.After(accounts[j].LastLoginAt)
	})

	seen := make(map[string]bool)
	tokens := []string{}
	for _, acct := range accounts {
		token := strings.TrimSpace(acct.BotToken)
		if token == "" || seen[token] {
			continue
		}
		seen[token] = true
		tokens = append(tokens, token)
		if len(tokens) == maxLocalTokens {
			break
		}
	}
	return tokens
}

// fetchQRCode requests a new login QR code.
func (b *WechatBot) fetchQRCode(ctx context.Context, client *api.Client) (*api.QRCodeResponse, error) {
	return client.GetBotQRCodeWithOptions(ctx, defaultBotType, api.QRCodeOptions{
		LocalTokenList: b.localBotTokens(),
		VerifyPin:      b.verifyPin,
	})
}

// LoginWithQrStart initiates QR code login flow.
func (b *WechatBot) LoginWithQrStart(ctx context.Context, accountID string) (*types.QrCodeStartResult, error) {
	config := b.config

	// Create API client without token (for login)
	client := api.NewClient(config.BaseURL, "")

	qrResp, err := b.fetchQRCode(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("fetch QR code: %w", err)
	}

	// Store active login session
	login := &activeLogin{
		sessionKey:   accountID,
		qrID:         qrResp.Qrcode,
		qrURL:        qrResp.QrcodeImgContent,
		startedAt:    time.Now(),
		pollBaseURL:  config.BaseURL,
		refreshCount: 1,
	}

	loginMutex.Lock()
	activeLogins[accountID] = login
	loginMutex.Unlock()

	return &types.QrCodeStartResult{
		QrCodeID:   qrResp.Qrcode,
		QrCodeURL:  qrResp.QrcodeImgContent,
		QrCodeData: qrResp.QrcodeImgContent,
		ExpiresIn:  int(activeLoginTTL.Seconds()),
	}, nil
}

// SubmitVerifyCode stores the digits shown on the scanner's phone for the
// active login of accountID. The next LoginWithQrWait sends them.
func (b *WechatBot) SubmitVerifyCode(accountID, code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("verify code is empty")
	}
	loginMutex.Lock()
	defer loginMutex.Unlock()
	login, ok := activeLogins[accountID]
	if !ok {
		return fmt.Errorf("no active login session for account: %s", accountID)
	}
	login.pendingVerifyCode = code
	return nil
}

func endLogin(accountID string) {
	loginMutex.Lock()
	delete(activeLogins, accountID)
	loginMutex.Unlock()
}

// sleepCtx waits for d or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// LoginWithQrWait waits for QR code scan confirmation.
//
// It follows openclaw-weixin waitForWeixinLogin: polls get_qrcode_status,
// follows IDC redirects, sends the phone PIN when asked (need_verifycode),
// and refreshes the QR code on expired / verify_code_blocked (at most
// maxQRRefreshCount codes per session). A refreshed code or a PIN request
// without a VerifyCodeProvider is returned to the caller with the session
// kept open; see types.QrCodeWaitResult.
func (b *WechatBot) LoginWithQrWait(ctx context.Context, accountID, qrID string) (*types.QrCodeWaitResult, error) {
	loginMutex.RLock()
	login, exists := activeLogins[accountID]
	var pollBaseURL string
	if exists {
		pollBaseURL = login.pollBaseURL
	}
	loginMutex.RUnlock()

	if !exists || login.qrID != qrID {
		return nil, fmt.Errorf("no active login session for QR code: %s", qrID)
	}

	if time.Since(login.startedAt) > activeLoginTTL {
		endLogin(accountID)
		return &types.QrCodeWaitResult{
			Success: false,
			Error:   "QR code expired",
		}, nil
	}

	if pollBaseURL == "" {
		pollBaseURL = b.config.BaseURL
	}
	client := api.NewClient(pollBaseURL, "")
	deadline := time.Now().Add(loginWaitTimeout)

	for time.Now().Before(deadline) {
		loginMutex.RLock()
		verifyCode := login.pendingVerifyCode
		loginMutex.RUnlock()

		statusResp, err := client.GetQRStatusWithVerifyCode(ctx, qrID, verifyCode)
		if err != nil {
			endLogin(accountID)
			return &types.QrCodeWaitResult{
				Success: false,
				Error:   err.Error(),
			}, nil
		}

		if api.QRStatusNeedsVerifyCode(statusResp.Status) {
			retry := verifyCode != ""
			if b.verifyCode == nil {
				loginMutex.Lock()
				login.pendingVerifyCode = ""
				loginMutex.Unlock()
				return &types.QrCodeWaitResult{
					Success:         false,
					NeedVerifyCode:  true,
					VerifyCodeRetry: retry,
					Error:           "verify code required: enter the digits shown on the phone",
				}, nil
			}
			code, err := b.verifyCode(ctx, retry)
			code = strings.TrimSpace(code)
			if err != nil || code == "" {
				endLogin(accountID)
				msg := "verify code not provided"
				if err != nil {
					msg = fmt.Sprintf("verify code: %v", err)
				}
				return &types.QrCodeWaitResult{Success: false, Error: msg}, nil
			}
			loginMutex.Lock()
			login.pendingVerifyCode = code
			loginMutex.Unlock()
			continue // poll again right away with the code
		}

		switch statusResp.Status {
		case api.QRStatusScanned:
			// A pending code followed by "scaned" means the code was accepted.
			loginMutex.Lock()
			login.pendingVerifyCode = ""
			loginMutex.Unlock()

		case api.QRStatusScannedButRedirect:
			if host := strings.TrimSpace(statusResp.RedirectHost); host != "" {
				pollBaseURL = redirectScheme + host
				client = api.NewClient(pollBaseURL, "")
				loginMutex.Lock()
				login.pollBaseURL = pollBaseURL
				loginMutex.Unlock()
				log.Printf("[weixin] QR login: IDC redirect, polling %s", host)
			} else {
				log.Printf("[weixin] QR login: scaned_but_redirect without redirect_host, keep polling current host")
			}

		case api.QRStatusExpired, api.QRStatusVerifyCodeBlocked:
			reason := "QR code expired"
			if statusResp.Status == api.QRStatusVerifyCodeBlocked {
				reason = "too many wrong verify codes"
			}

			loginMutex.Lock()
			login.pendingVerifyCode = ""
			login.refreshCount++
			tooMany := login.refreshCount > maxQRRefreshCount
			loginMutex.Unlock()
			if tooMany {
				endLogin(accountID)
				return &types.QrCodeWaitResult{
					Success: false,
					Error:   reason + " too many times, login stopped",
				}, nil
			}

			qrResp, err := b.fetchQRCode(ctx, api.NewClient(b.config.BaseURL, ""))
			if err != nil {
				endLogin(accountID)
				return &types.QrCodeWaitResult{
					Success: false,
					Error:   fmt.Sprintf("refresh QR code: %v", err),
				}, nil
			}

			loginMutex.Lock()
			login.qrID = qrResp.Qrcode
			login.qrURL = qrResp.QrcodeImgContent
			login.startedAt = time.Now()
			login.pollBaseURL = b.config.BaseURL
			loginMutex.Unlock()

			return &types.QrCodeWaitResult{
				Success:   false,
				Error:     reason + ", please scan the new QR code",
				QrCodeID:  qrResp.Qrcode,
				QrCodeURL: qrResp.QrcodeImgContent,
			}, nil

		case api.QRStatusBindedRedirect:
			// The scanned bot is already bound to this host.
			// Treat as success: no credentials to save, no error to surface.
			endLogin(accountID)
			return &types.QrCodeWaitResult{
				Success:          true,
				AlreadyConnected: true,
			}, nil

		case api.QRStatusConfirmed:
			endLogin(accountID)
			if statusResp.IlinkBotID == "" {
				return &types.QrCodeWaitResult{
					Success: false,
					Error:   "login confirmed but server returned no ilink_bot_id",
				}, nil
			}

			// Save account credentials
			account := &types.WeChatAccount{
				ID:          accountID,
				Name:        accountID,
				BotToken:    statusResp.BotToken,
				BotID:       statusResp.IlinkBotID,
				UserID:      statusResp.IlinkUserID,
				BaseURL:     statusResp.BaseURL,
				Enabled:     true,
				Configured:  true,
				CreatedAt:   time.Now(),
				LastLoginAt: time.Now(),
			}

			// Save to store (if configured)
			if b.store != nil {
				if err := b.store.Save(account); err != nil {
					return &types.QrCodeWaitResult{
						Success: false,
						Error:   fmt.Sprintf("save account: %v", err),
					}, nil
				}
			}

			// Update bot's account
			b.account = NewAccount(account)
			b.applyBotAgent()

			return &types.QrCodeWaitResult{
				Success:   true,
				BotToken:  statusResp.BotToken,
				AccountID: statusResp.IlinkBotID,
				BaseURL:   statusResp.BaseURL,
				UserID:    statusResp.IlinkUserID,
			}, nil
		}

		// wait, scaned, redirect and unknown statuses keep polling.
		if err := sleepCtx(ctx, qrPollInterval); err != nil {
			endLogin(accountID)
			return &types.QrCodeWaitResult{Success: false, Error: err.Error()}, nil
		}
	}

	endLogin(accountID)
	return &types.QrCodeWaitResult{
		Success: false,
		Error:   "Login timeout",
	}, nil
}
