# Weixin SDK vs official upstream (2026-12-05)

## What this repo is

- `github.com/tingly-dev/weixin`: a Go module, not a fork. It is a hand port of the official
  **`@tencent-weixin/openclaw-weixin`** npm package (Tencent's OpenClaw WeChat channel plugin, TypeScript, MIT)
  plus a WeCom client. The ilink HTTP protocol is the shared part; the OpenClaw host glue is not ported.
- Upstream sources:
  - npm: `@tencent-weixin/openclaw-weixin`, dist-tags `latest` **2.4.10** (2026-10-11), `beta`
    **3.0.0-beta-1** (2026-11-20), `legacy` 1.0.3.
  - git: <https://github.com/Tencent/openclaw-weixin>, tags `v2.4.2 … v2.4.10, v3.0.0-beta-0, v3.0.0-beta-1`;
    `docs/protocol.md` is the maintained wire spec. HEAD `ffc7ae1` (2026-11-20).
  - Version-by-version study: <https://github.com/FFengIll/understand-tencent-weixin-openclaw-weixin>
    (`.sdlc/docs/*-comparison.md`; a 2.4.9 → 2.4.10 → 3.0.0-beta-1 comparison was added on branch
    `docs/openclaw-weixin-2.4.10-3.0-beta`).
- Our state before this branch: `SDKVersion = "2.4.2"` (sent as `channel_version` and
  `iLink-App-ClientVersion`), with messaging features cherry-picked from 2.4.3 – 2.4.9-beta.0
  (tool-call items, `run_id`, sendmessage validation, `classifyFetchError`, `LosslessID`, quote fields,
  `binded_redirect`). tingly-box pins tag `v0.4.10` (= commit `2daab2d`).

## Version gap

Reported version 2.4.2 → latest stable 2.4.10 (8 releases), latest beta 3.0.0-beta-1.
Messaging was already near 2.4.9; the **QR login** was not ported at the 2.4.2 level:

| Upstream behaviour (since) | Ours before | Now |
|---|---|---|
| `get_bot_qrcode` is `POST` with `{"local_token_list":[…]}` (2.3.1) | `GET`, no body | POST, 10 most recent local tokens |
| PIN: status `need_verifycode` → resend `get_qrcode_status` with `verify_code` (2.3.1) | not handled (polled forever) | handled; any status containing `need_verifycode` (3.0-beta adds `confirmed_but_need_verifycode`) |
| `verify_code_blocked` → refresh QR (2.3.1) | not handled | refresh, counted toward the limit of 3 |
| `scaned_but_redirect` + `redirect_host` → poll the new IDC host (2.3.1) | not handled | handled |
| QR status poll: network/gateway error or client timeout = `wait` (≤ 2.4.2) | HTTP client timeout (35 s) aborted the login | `wait`; only a cancelled ctx ends it |
| QR status GET sends only `iLink-App-Id` / `iLink-App-ClientVersion` (real version) (≤ 2.4.2) | full POST headers + `ClientVersion: 1` | common headers only |
| `confirmed` without `ilink_bot_id` is a failure (≤ 2.4.2) | accepted | failure |
| Refresh limit: 3 QR codes per session (≤ 2.4.2) | per call, so unbounded | per session |
| getUpdates: `ret` **or** `errcode` = -14 pauses 1 h; other non-zero = failure, cursor not advanced (2.4.x) | only `errcode` checked; `ret` errors treated as success (`WechatBot.GetUpdates` and `message.Monitor`) | fixed in both |
| Monitor backoff: 3 failures → 30 s, else 2 s (≤ 2.4.2) | logged "backing off" but always 2 s | 30 s / 2 s, ctx-aware |
| `sendmessage` 200 + empty body → explicit error (3.0-beta-1, #392) | generic "unexpected end of JSON input" | descriptive error |
| `verifyPin` → `bot_spam_business_data` = base64(`{"verify_pin":1}`) (3.0-beta-0) | — | `WithVerifyPin(true)` (off by default) |
| `channel_version` | 2.4.2 | 2.4.10 (`ClientVersion` 132106) |

2.4.3 – 2.4.10 changes that need no port: `package.json` path walk-up (we hardcode the version),
OpenClaw plugin-SDK import moves (2.4.7, 2.4.9, 2.4.10), `dispatchReplyFromConfig` runtime fix (2.4.9),
pairing-file writer removal (2.4.10), log redaction.

## Local modifications kept (not in upstream)

- Go API shape: `WechatBot` + functional options, `types.AccountStore` (`AccountManager`, `NoopStore`),
  `LoginWithQrStart` / `LoginWithQrWait` returning results instead of printing to a terminal.
- `LosslessID` (Go equivalent of `parseWeixinApiJson`), image hex `aeskey` → base64 on inbound.
- Markdown: own streaming filter plus an opt-in goldmark filter.
- `GetUpdates` propagates real errors instead of masking them as timeouts.
- `ConfigManager`, `SanitizeBotAgent`, lifecycle notify, `ClassifyFetchError` (Go error types).
- WeCom package (separate upstream, untouched here).

## API changes in this branch (all additive)

- `wechat.WithVerifyCodeProvider(func(ctx, retry bool) (string, error))`, `wechat.WithVerifyPin(bool)`,
  `(*WechatBot).SubmitVerifyCode(accountID, code)`.
- `types.QrCodeWaitResult`: `NeedVerifyCode`, `VerifyCodeRetry`, `QrCodeID`, `QrCodeURL` (new QR after
  expiry).
- `api.Client.GetBotQRCodeWithOptions`, `GetQRStatusWithVerifyCode`, `api.QRStatusNeedsVerifyCode`,
  new `QRStatus*` constants, `QRStatusResponse.RedirectHost`, `QRCodeRequestBody`, `QRCodeOptions`.
- Behaviour changes callers can see: `WechatBot.GetUpdates` returns an error for non-zero `ret`/`errcode`
  (other than -14); `GetQRStatus` no longer returns errors for network/HTTP failures.

## Not ported (left)

- 3.0.0-beta real-name bind of someone else's bot (`weixin110.qq.com/security/acct/botrealnameverifycgi`,
  `bot_spam_ticket`), off by default upstream and still beta.
- `routeTag` (`SKRouteTag` header; 3.0-beta also `_cradle_hostname=g<tag>` on every URL): Tencent test routing only.
- 3.0-beta plugin-internal features: inbound journal/replay, inbound batching, owner-only access, error
  notices, media download idle timeout, tool-progress circuit breaker (3 failed TOOL_CALL sends stop the run's
  progress messages). These are host policy; tingly-box decides.
- Unreleased upstream fix `808e099` (reload persisted context tokens on in-memory miss): our context
  tokens are in memory only.
- `channel_version`: upstream `docs/protocol.md` says the server identifies the plugin by
  `base_info.channel_version`, "this plugin generation is 3.x.x", and versions below a configured minimum are
  "treated as unsupported". We report 2.4.10 (latest stable). Moving to 3.x is a product decision.

## tingly-box

- Consumes `github.com/tingly-dev/weixin v0.4.10` in `imbot/go.mod` (indirect in root, `remote`, `gui/wails3`).
  No replace, vendoring or submodule.
- With a temporary `go.work` (`imbot` + this branch), `go build ./...` and `go test ./...` in `imbot` pass.
- tingly-box does **not** use the SDK login: `imbot/platform/weixin/qr_client.go` is its own copy of the old
  flow (GET `get_bot_qrcode`, `ClientVersion: 1`, no PIN, no redirect; unknown status = error), used by
  `internal/server/module/imbot/wechat_qr.go` (web UI) and `internal/command/bot_add.go` (CLI). It needs to
  move to the SDK (or copy this logic) and the UI needs a PIN input, otherwise binds fail once WeChat
  requires the PIN.
- `imbot/platform/weixin/weixin.go` `receiveMessages` sleeps `LongPollingTimeout` **between** polls whenever the
  server sends `longpolling_timeout_ms`. Upstream uses that value as the timeout of the next poll, not as a pause, so
  inbound messages can be delayed by that long. Not verified against the live server.
- After this branch is tagged, bump `imbot/go.mod` and run `go mod tidy` in the modules that list it.
