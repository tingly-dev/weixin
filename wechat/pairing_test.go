package wechat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tingly-dev/weixin/v2/types"
)

// qrScript is a fake iLink QR login server. Each get_qrcode_status call pops
// the next scripted response; the last one repeats.
type qrScript struct {
	mu          sync.Mutex
	statuses    []string // raw JSON bodies
	qrIssued    int
	qrBodies    []map[string]interface{}
	statusPolls []string // "qrcode|verify_code" per poll
}

func (s *qrScript) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ilink/bot/get_bot_qrcode", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("get_bot_qrcode method = %s, want POST", r.Method)
		}
		var body map[string]interface{}
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		s.mu.Lock()
		s.qrIssued++
		n := s.qrIssued
		s.qrBodies = append(s.qrBodies, body)
		s.mu.Unlock()
		fmt.Fprintf(w, `{"qrcode":"qr-%d","qrcode_img_content":"https://qr.example/%d"}`, n, n)
	})
	mux.HandleFunc("/ilink/bot/get_qrcode_status", s.statusHandler)
	return mux
}

func (s *qrScript) statusHandler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusPolls = append(s.statusPolls, r.URL.Query().Get("qrcode")+"|"+r.URL.Query().Get("verify_code"))
	body := s.statuses[0]
	if len(s.statuses) > 1 {
		s.statuses = s.statuses[1:]
	}
	_, _ = w.Write([]byte(body))
}

func (s *qrScript) polls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.statusPolls...)
}

const confirmedBody = `{"status":"confirmed","bot_token":"new-token","ilink_bot_id":"bot-1","ilink_user_id":"user-1","baseurl":"https://ilinkai.weixin.qq.com"}`

func newQRTestBot(t *testing.T, script *qrScript, opts ...Option) (*WechatBot, *httptest.Server) {
	t.Helper()
	old := qrPollInterval
	qrPollInterval = time.Millisecond
	t.Cleanup(func() { qrPollInterval = old })

	srv := httptest.NewServer(script.handler(t))
	t.Cleanup(srv.Close)
	opts = append([]Option{WithBaseURL(srv.URL), WithStore(NewNoopStore())}, opts...)
	bot, err := NewWechatBot(opts...)
	if err != nil {
		t.Fatalf("NewWechatBot: %v", err)
	}
	return bot, srv
}

func waitCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestLoginWithQr_VerifyCodeWithoutProvider(t *testing.T) {
	script := &qrScript{statuses: []string{
		`{"status":"scaned"}`,
		`{"status":"need_verifycode"}`,
		`{"status":"need_verifycode"}`, // first submitted code rejected
		`{"status":"scaned"}`,
		confirmedBody,
	}}
	bot, _ := newQRTestBot(t, script)
	ctx := waitCtx(t)

	start, err := bot.LoginWithQrStart(ctx, "acct")
	if err != nil {
		t.Fatalf("LoginWithQrStart: %v", err)
	}

	res, err := bot.LoginWithQrWait(ctx, "acct", start.QrCodeID)
	if err != nil {
		t.Fatalf("wait 1: %v", err)
	}
	if !res.NeedVerifyCode || res.VerifyCodeRetry || res.Success {
		t.Fatalf("wait 1: want NeedVerifyCode without retry, got %+v", res)
	}

	if err := bot.SubmitVerifyCode("acct", " 1111 "); err != nil {
		t.Fatalf("SubmitVerifyCode: %v", err)
	}
	res, err = bot.LoginWithQrWait(ctx, "acct", start.QrCodeID)
	if err != nil {
		t.Fatalf("wait 2: %v", err)
	}
	if !res.NeedVerifyCode || !res.VerifyCodeRetry {
		t.Fatalf("wait 2: want NeedVerifyCode retry, got %+v", res)
	}

	if err := bot.SubmitVerifyCode("acct", "2222"); err != nil {
		t.Fatalf("SubmitVerifyCode: %v", err)
	}
	res, err = bot.LoginWithQrWait(ctx, "acct", start.QrCodeID)
	if err != nil {
		t.Fatalf("wait 3: %v", err)
	}
	if !res.Success || res.AccountID != "bot-1" || res.BotToken != "new-token" {
		t.Fatalf("wait 3: want success, got %+v", res)
	}

	want := []string{"qr-1|", "qr-1|", "qr-1|1111", "qr-1|2222", "qr-1|"}
	if got := script.polls(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("polls = %v, want %v", got, want)
	}
	if bot.Account() == nil || bot.Account().BotToken() != "new-token" {
		t.Fatalf("bot account not updated after login")
	}
}

func TestLoginWithQr_VerifyCodeProvider(t *testing.T) {
	script := &qrScript{statuses: []string{
		`{"status":"confirmed_but_need_verifycode"}`,
		confirmedBody,
	}}
	var retries []bool
	provider := func(_ context.Context, retry bool) (string, error) {
		retries = append(retries, retry)
		return "4321", nil
	}
	bot, _ := newQRTestBot(t, script, WithVerifyCodeProvider(provider))
	ctx := waitCtx(t)

	start, err := bot.LoginWithQrStart(ctx, "acct")
	if err != nil {
		t.Fatalf("LoginWithQrStart: %v", err)
	}
	res, err := bot.LoginWithQrWait(ctx, "acct", start.QrCodeID)
	if err != nil || !res.Success {
		t.Fatalf("want success, got %+v err=%v", res, err)
	}
	if len(retries) != 1 || retries[0] {
		t.Fatalf("provider calls = %v, want [false]", retries)
	}
	if got := script.polls(); len(got) != 2 || got[1] != "qr-1|4321" {
		t.Fatalf("polls = %v", got)
	}
}

func TestLoginWithQr_IDCRedirect(t *testing.T) {
	redirected := &qrScript{statuses: []string{confirmedBody}}
	redirectSrv := httptest.NewServer(http.HandlerFunc(redirected.statusHandler))
	defer redirectSrv.Close()

	oldScheme := redirectScheme
	redirectScheme = "http://"
	defer func() { redirectScheme = oldScheme }()

	host := strings.TrimPrefix(redirectSrv.URL, "http://")
	script := &qrScript{statuses: []string{
		`{"status":"scaned_but_redirect","redirect_host":"` + host + `"}`,
		`{"status":"wait"}`, // must not be polled again
	}}
	bot, _ := newQRTestBot(t, script)
	ctx := waitCtx(t)

	start, err := bot.LoginWithQrStart(ctx, "acct")
	if err != nil {
		t.Fatalf("LoginWithQrStart: %v", err)
	}
	res, err := bot.LoginWithQrWait(ctx, "acct", start.QrCodeID)
	if err != nil || !res.Success {
		t.Fatalf("want success, got %+v err=%v", res, err)
	}
	if n := len(script.polls()); n != 1 {
		t.Fatalf("original host polled %d times, want 1", n)
	}
	if n := len(redirected.polls()); n != 1 {
		t.Fatalf("redirect host polled %d times, want 1", n)
	}
}

func TestLoginWithQr_ExpiredRefreshesAndStopsAtLimit(t *testing.T) {
	script := &qrScript{statuses: []string{`{"status":"expired"}`}}
	bot, _ := newQRTestBot(t, script)
	ctx := waitCtx(t)

	start, err := bot.LoginWithQrStart(ctx, "acct")
	if err != nil {
		t.Fatalf("LoginWithQrStart: %v", err)
	}
	qrID := start.QrCodeID
	// maxQRRefreshCount QR codes per session: the first plus two refreshes.
	for i := 2; i <= maxQRRefreshCount; i++ {
		res, err := bot.LoginWithQrWait(ctx, "acct", qrID)
		if err != nil {
			t.Fatalf("wait: %v", err)
		}
		want := fmt.Sprintf("qr-%d", i)
		if res.Success || res.QrCodeID != want || res.QrCodeURL == "" {
			t.Fatalf("refresh %d: got %+v, want new QR %s", i, res, want)
		}
		qrID = res.QrCodeID
	}
	res, err := bot.LoginWithQrWait(ctx, "acct", qrID)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if res.Success || res.QrCodeID != "" || !strings.Contains(res.Error, "too many times") {
		t.Fatalf("want stop after limit, got %+v", res)
	}
	if _, err := bot.LoginWithQrWait(ctx, "acct", qrID); err == nil {
		t.Fatal("session should be closed after the refresh limit")
	}
}

func TestLoginWithQr_ConfirmedWithoutBotIDFails(t *testing.T) {
	script := &qrScript{statuses: []string{`{"status":"confirmed","bot_token":"t"}`}}
	bot, _ := newQRTestBot(t, script)
	ctx := waitCtx(t)

	start, _ := bot.LoginWithQrStart(ctx, "acct")
	res, err := bot.LoginWithQrWait(ctx, "acct", start.QrCodeID)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if res.Success || !strings.Contains(res.Error, "ilink_bot_id") {
		t.Fatalf("want failure for missing ilink_bot_id, got %+v", res)
	}
}

func TestLoginWithQrStart_SendsLocalTokensAndVerifyPin(t *testing.T) {
	script := &qrScript{statuses: []string{`{"status":"wait"}`}}
	store := NewAccountManagerWithDir(t.TempDir())
	now := time.Now()
	for i, tok := range []string{"old", "newest", "", "mid"} {
		_ = store.Save(&types.WeChatAccount{
			ID:          fmt.Sprintf("a%d", i),
			BotToken:    tok,
			LastLoginAt: now.Add(map[string]time.Duration{"old": -3 * time.Hour, "newest": 0, "": 0, "mid": -time.Hour}[tok]),
		})
	}
	bot, _ := newQRTestBot(t, script, WithStore(store), WithVerifyPin(true))

	if _, err := bot.LoginWithQrStart(waitCtx(t), "acct"); err != nil {
		t.Fatalf("LoginWithQrStart: %v", err)
	}
	body := script.qrBodies[0]
	tokens, _ := body["local_token_list"].([]interface{})
	got := fmt.Sprint(tokens)
	if got != "[newest mid old]" {
		t.Fatalf("local_token_list = %s, want [newest mid old]", got)
	}
	if body["bot_spam_business_data"] != "eyJ2ZXJpZnlfcGluIjoxfQ==" {
		t.Fatalf("bot_spam_business_data = %v", body["bot_spam_business_data"])
	}
}
