package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildClientVersion_2_4_10(t *testing.T) {
	// 0x0002040A, the value openclaw-weixin 2.4.10 sends.
	if got := buildClientVersion("2.4.10"); got != 132106 {
		t.Fatalf("buildClientVersion(2.4.10) = %d, want 132106", got)
	}
}

func TestGetBotQRCode_PostsLocalTokenListAndVerifyPin(t *testing.T) {
	var (
		gotMethod, gotBotType, gotAuth, gotVersion string
		gotBody                                    map[string]interface{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ilink/bot/get_bot_qrcode" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		gotMethod = r.Method
		gotBotType = r.URL.Query().Get("bot_type")
		gotAuth = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("iLink-App-ClientVersion")
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("body is not JSON: %q", data)
		}
		_, _ = w.Write([]byte(`{"qrcode":"qr-1","qrcode_img_content":"https://example/qr-1"}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "must-not-be-sent")
	resp, err := c.GetBotQRCodeWithOptions(context.Background(), "", QRCodeOptions{
		LocalTokenList: []string{"tok-a", "tok-b"},
		VerifyPin:      true,
	})
	if err != nil {
		t.Fatalf("GetBotQRCodeWithOptions: %v", err)
	}
	if resp.Qrcode != "qr-1" || resp.QrcodeImgContent != "https://example/qr-1" {
		t.Fatalf("unexpected response %+v", resp)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if gotBotType != "3" {
		t.Errorf("bot_type = %q, want 3", gotBotType)
	}
	if gotAuth != "" {
		t.Errorf("Authorization header sent on QR fetch: %q", gotAuth)
	}
	if gotVersion != "132106" {
		t.Errorf("iLink-App-ClientVersion = %q, want 132106", gotVersion)
	}
	tokens, _ := gotBody["local_token_list"].([]interface{})
	if len(tokens) != 2 || tokens[0] != "tok-a" || tokens[1] != "tok-b" {
		t.Errorf("local_token_list = %v", gotBody["local_token_list"])
	}
	// Upstream sends exactly this string (3.0.0-beta encodeBotSpamBusinessData).
	if gotBody["bot_spam_business_data"] != "eyJ2ZXJpZnlfcGluIjoxfQ==" {
		t.Errorf("bot_spam_business_data = %v", gotBody["bot_spam_business_data"])
	}
	raw, _ := base64.StdEncoding.DecodeString(gotBody["bot_spam_business_data"].(string))
	if string(raw) != `{"verify_pin":1}` {
		t.Errorf("decoded business data = %s", raw)
	}
}

func TestGetBotQRCode_DefaultsToEmptyTokenListWithoutBusinessData(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		_, _ = w.Write([]byte(`{"qrcode":"q","qrcode_img_content":"u"}`))
	}))
	defer srv.Close()

	if _, err := NewClient(srv.URL, "").GetBotQRCode(context.Background(), "3"); err != nil {
		t.Fatalf("GetBotQRCode: %v", err)
	}
	if body != `{"local_token_list":[]}` {
		t.Fatalf("body = %s, want {\"local_token_list\":[]}", body)
	}
}

func TestGetQRStatus_SendsVerifyCodeAndCommonHeadersOnly(t *testing.T) {
	var q, ct, auth, version, appID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.RawQuery
		ct = r.Header.Get("Content-Type")
		auth = r.Header.Get("Authorization")
		version = r.Header.Get("iLink-App-ClientVersion")
		appID = r.Header.Get("iLink-App-Id")
		_, _ = w.Write([]byte(`{"status":"scaned_but_redirect","redirect_host":"idc2.example"}`))
	}))
	defer srv.Close()

	resp, err := NewClient(srv.URL, "tok").GetQRStatusWithVerifyCode(context.Background(), "qr 1", "123456")
	if err != nil {
		t.Fatalf("GetQRStatusWithVerifyCode: %v", err)
	}
	if resp.Status != QRStatusScannedButRedirect || resp.RedirectHost != "idc2.example" {
		t.Fatalf("unexpected response %+v", resp)
	}
	if !strings.Contains(q, "qrcode=qr+1") || !strings.Contains(q, "verify_code=123456") {
		t.Errorf("query = %q", q)
	}
	if ct != "" || auth != "" {
		t.Errorf("GET should send common headers only, got Content-Type=%q Authorization=%q", ct, auth)
	}
	if version != "132106" || appID != "bot" {
		t.Errorf("common headers: version=%q appID=%q", version, appID)
	}
}

func TestGetQRStatus_GatewayErrorIsWait(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"524": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(524)
			_, _ = w.Write([]byte("origin timeout"))
		},
		"bad json": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			resp, err := NewClient(srv.URL, "").GetQRStatus(context.Background(), "qr")
			if err != nil {
				t.Fatalf("expected wait, got error %v", err)
			}
			if resp.Status != QRStatusWait {
				t.Fatalf("status = %q, want wait", resp.Status)
			}
		})
	}
}

func TestGetQRStatus_CancelledContextIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"wait"}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewClient(srv.URL, "").GetQRStatus(ctx, "qr"); err == nil {
		t.Fatal("expected error for cancelled context")
	}
}

func TestQRStatusNeedsVerifyCode(t *testing.T) {
	cases := map[string]bool{
		QRStatusNeedVerifyCode:             true,
		QRStatusConfirmedButNeedVerifyCode: true,
		"scaned_need_verifycode_v2":        true,
		QRStatusConfirmed:                  false,
		QRStatusVerifyCodeBlocked:          false,
		QRStatusWait:                       false,
	}
	for status, want := range cases {
		if got := QRStatusNeedsVerifyCode(status); got != want {
			t.Errorf("QRStatusNeedsVerifyCode(%q) = %v, want %v", status, got, want)
		}
	}
}

func TestSendMessage_EmptyBodyIsDescriptiveError(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	err := c.SendMessage(context.Background(), "user-1", SendOptions{},
		[]MessageItem{{Type: MessageItemTypeToolCallStart, ToolCallStartItem: &ToolCallStartItem{ToolName: "x"}}})
	if err == nil {
		t.Fatal("expected error for empty response body")
	}
	if !strings.Contains(err.Error(), "empty response body") {
		t.Fatalf("error %q should mention the empty body", err)
	}
}
