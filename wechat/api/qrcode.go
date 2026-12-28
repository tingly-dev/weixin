// Package api provides WeChat API implementations.
package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
)

// verifyPinBusinessData is base64({"verify_pin":1}), the bot_spam_business_data
// value that forces the phone-PIN check (openclaw-weixin v3.0.0-beta).
var verifyPinBusinessData = base64.StdEncoding.EncodeToString([]byte(`{"verify_pin":1}`))

// GetBotQRCode fetches a QR code for login without local tokens.
func (c *Client) GetBotQRCode(ctx context.Context, botType string) (*QRCodeResponse, error) {
	return c.GetBotQRCodeWithOptions(ctx, botType, QRCodeOptions{})
}

// GetBotQRCodeWithOptions fetches a QR code for login.
//
// Mirrors openclaw-weixin fetchQRCode: POST ilink/bot/get_bot_qrcode?bot_type=
// with a JSON body carrying local_token_list (and, when VerifyPin is set,
// bot_spam_business_data). No Authorization header is sent.
func (c *Client) GetBotQRCodeWithOptions(ctx context.Context, botType string, opts QRCodeOptions) (*QRCodeResponse, error) {
	if botType == "" {
		botType = "3" // Default bot type
	}

	u, err := url.Parse(c.baseURL + "/ilink/bot/get_bot_qrcode")
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}
	query := u.Query()
	query.Set("bot_type", botType)
	u.RawQuery = query.Encode()

	body := QRCodeRequestBody{LocalTokenList: opts.LocalTokenList}
	if body.LocalTokenList == nil {
		body.LocalTokenList = []string{}
	}
	if opts.VerifyPin {
		body.BotSpamBusinessData = verifyPinBusinessData
	}
	reqData, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(reqData))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	for k, v := range c.buildHeaders(reqData) {
		if k == "Authorization" {
			continue
		}
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient(DefaultAPITimeout).Do(req)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	respData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API error: %d %s: %s", resp.StatusCode, resp.Status, string(respData))
	}

	var result QRCodeResponse
	if err := json.Unmarshal(respData, &result); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	return &result, nil
}

// GetQRStatus long-polls the QR code status.
func (c *Client) GetQRStatus(ctx context.Context, qrcode string) (*QRStatusResponse, error) {
	return c.GetQRStatusWithVerifyCode(ctx, qrcode, "")
}

// GetQRStatusWithVerifyCode long-polls the QR code status, submitting the
// phone PIN as verify_code when it is not empty.
//
// Mirrors openclaw-weixin pollQRStatus: a client-side timeout, a network
// failure or a gateway error (e.g. Cloudflare 524) is reported as "wait" so
// the caller keeps polling. Only a cancelled or expired ctx is an error.
func (c *Client) GetQRStatusWithVerifyCode(ctx context.Context, qrcode, verifyCode string) (*QRStatusResponse, error) {
	u, err := url.Parse(c.baseURL + "/ilink/bot/get_qrcode_status")
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}
	query := u.Query()
	query.Set("qrcode", qrcode)
	if verifyCode != "" {
		query.Set("verify_code", verifyCode)
	}
	u.RawQuery = query.Encode()

	pollCtx, cancel := context.WithTimeout(ctx, DefaultLongPollTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pollCtx, "GET", u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	for k, v := range c.buildCommonHeaders() {
		req.Header.Set(k, v)
	}

	wait := func(reason error) (*QRStatusResponse, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !errors.Is(reason, context.DeadlineExceeded) {
			log.Printf("[weixin] pollQRStatus: network/gateway error, will retry: %v", reason)
		}
		return &QRStatusResponse{Status: QRStatusWait}, nil
	}

	resp, err := c.httpClient(0).Do(req)
	if err != nil {
		return wait(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return wait(err)
	}
	if resp.StatusCode != http.StatusOK {
		return wait(fmt.Errorf("API error: %d %s: %s", resp.StatusCode, resp.Status, strings.TrimSpace(string(body))))
	}

	var result QRStatusResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return wait(fmt.Errorf("unmarshal response: %w", err))
	}
	return &result, nil
}
