package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPushMailProvidersRegistered(t *testing.T) {
	want := []struct {
		typ           string
		category      string
		supportsProxy bool
		defaultProxy  string
	}{
		{"telegram", "push", true, "inherit"},
		{"bark", "push", true, "inherit"},
		{"gotify", "push", true, "inherit"},
		{"ntfy", "push", true, "inherit"},
		{"smtp", "email", false, "direct"},
		{"webhook", "webhook", true, "inherit"},
	}

	for _, tc := range want {
		p, ok := Get(tc.typ)
		if !ok {
			t.Fatalf("provider %q is not registered", tc.typ)
		}
		meta := p.Meta()
		if meta.Type != tc.typ || meta.Category != tc.category || meta.SupportsProxy != tc.supportsProxy || meta.DefaultProxyMode != tc.defaultProxy {
			t.Fatalf("provider %q meta mismatch: %+v", tc.typ, meta)
		}
		normCfg, normSecrets := p.Normalize(nil, nil)
		if normCfg == nil || normSecrets == nil {
			t.Fatalf("provider %q Normalize(nil, nil) returned nil map", tc.typ)
		}
	}
}

func TestTelegramProvider(t *testing.T) {
	p, ok := Get("telegram")
	if !ok {
		t.Fatal("telegram provider not registered")
	}

	wantBindings := map[string][]string{"bot_token": {"api_base_url"}}
	if got := p.SecretBindings(); !reflect.DeepEqual(got, wantBindings) {
		t.Fatalf("SecretBindings = %v, want %v", got, wantBindings)
	}

	origCfg := map[string]string{"api_base_url": "https://proxy.example.com/", "chat_id": " -100123 "}
	origSec := map[string]string{"bot_token": " 123456:ABC_def-123 "}
	normCfg, normSec := p.Normalize(origCfg, origSec)
	if origCfg["api_base_url"] != "https://proxy.example.com/" || origSec["bot_token"] != " 123456:ABC_def-123 " {
		t.Fatal("Normalize mutated caller maps")
	}
	if normCfg["api_base_url"] != "https://proxy.example.com" || normCfg["chat_id"] != "-100123" || normSec["bot_token"] != "123456:ABC_def-123" {
		t.Fatalf("unexpected normalized values: cfg=%v sec=%v", normCfg, normSec)
	}

	const validToken = "123456:SECRET_Token-999"
	badCases := []struct {
		name string
		cfg  map[string]string
		sec  map[string]string
	}{
		{"missing token", map[string]string{"chat_id": "123"}, map[string]string{}},
		{"invalid token format", map[string]string{"chat_id": "123"}, map[string]string{"bot_token": "badtoken"}},
		{"token with colon no digits", map[string]string{"chat_id": "123"}, map[string]string{"bot_token": "abc:def"}},
		{"empty chat_id", map[string]string{"chat_id": ""}, map[string]string{"bot_token": validToken}},
		{"chat_id with space", map[string]string{"chat_id": "123 456"}, map[string]string{"bot_token": validToken}},
		{"chat_id with crlf", map[string]string{"chat_id": "123\r\n456"}, map[string]string{"bot_token": validToken}},
		{"bad api_base_url query", map[string]string{"chat_id": "123", "api_base_url": "https://api.telegram.org?x=1"}, map[string]string{"bot_token": validToken}},
		{"bad thread id zero", map[string]string{"chat_id": "123", "message_thread_id": "0"}, map[string]string{"bot_token": validToken}},
		{"bad thread id text", map[string]string{"chat_id": "123", "message_thread_id": "abc"}, map[string]string{"bot_token": validToken}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			err := p.Validate(tc.cfg, tc.sec)
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if strings.Contains(err.Error(), validToken) || strings.Contains(err.Error(), "badtoken") {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}

	var gotPath string
	var gotPayload map[string]any
	replyOK := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotPayload)
		w.Header().Set("Content-Type", "application/json")
		if replyOK {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
		} else {
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"bad request with ` + validToken + `"}`))
		}
	}))
	defer srv.Close()

	cfg := map[string]string{
		"api_base_url":         srv.URL + "/",
		"chat_id":              "-1001234567890",
		"message_thread_id":    "42",
		"disable_notification": "true",
	}
	sec := map[string]string{"bot_token": validToken}
	msg := BuildMessage("evt-1", "task_error", "open", "同步 <script>&\"失败\"", "详情 <tag> & 内容", time.Unix(1700000000, 0))

	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if gotPath != "/bot"+validToken+"/sendMessage" {
		t.Fatalf("unexpected path: %q", gotPath)
	}
	if gotPayload["parse_mode"] != "HTML" {
		t.Fatalf("parse_mode = %v, want HTML", gotPayload["parse_mode"])
	}
	if gotPayload["disable_web_page_preview"] != true || gotPayload["disable_notification"] != true {
		t.Fatalf("unexpected boolean flags: %+v", gotPayload)
	}
	if gotPayload["message_thread_id"] != float64(42) {
		t.Fatalf("message_thread_id = %v, want 42", gotPayload["message_thread_id"])
	}
	text, _ := gotPayload["text"].(string)
	if !strings.Contains(text, "&lt;script&gt;&amp;") || !strings.Contains(text, "&lt;tag&gt; &amp;") || strings.Contains(text, "<script>") {
		t.Fatalf("HTML escaping failed: %q", text)
	}

	replyOK = false
	err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg)
	if err == nil {
		t.Fatal("expected error when ok=false")
	}
	if strings.Contains(err.Error(), validToken) || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("error leaked secret or URL: %v", err)
	}

	// Verify unreachable endpoint does not leak bot_token or URL.
	closedURL := srv.URL
	srv.Close()
	cfg["api_base_url"] = closedURL
	err = p.Send(context.Background(), Runtime{HTTPClient: &http.Client{Timeout: 2 * time.Second}}, cfg, sec, msg)
	if err == nil {
		t.Fatal("expected error for closed server")
	}
	if strings.Contains(err.Error(), validToken) || strings.Contains(err.Error(), closedURL) {
		t.Fatalf("connection error leaked secret or URL: %v", err)
	}
}

func TestBarkProvider(t *testing.T) {
	p, ok := Get("bark")
	if !ok {
		t.Fatal("bark provider not registered")
	}

	wantBindings := map[string][]string{"device_key": {"server_url"}}
	if got := p.SecretBindings(); !reflect.DeepEqual(got, wantBindings) {
		t.Fatalf("SecretBindings = %v, want %v", got, wantBindings)
	}

	badKeys := []string{"", " , ", "key/slash", "key?q=1", "key with space", "key\r\n1"}
	for _, k := range badKeys {
		err := p.Validate(map[string]string{}, map[string]string{"device_key": k})
		if err == nil {
			t.Fatalf("expected error for device_key %q", k)
		}
		if k != "" && k != " , " && strings.Contains(err.Error(), k) {
			t.Fatalf("error leaked device_key: %v", err)
		}
	}
	if err := p.Validate(map[string]string{"level": "urgent"}, map[string]string{"device_key": "abc123"}); err == nil {
		t.Fatal("expected error for invalid bark level")
	}

	var gotMethod, gotPath string
	var gotPayload map[string]any
	replyCode := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotPayload = nil
		_ = json.Unmarshal(b, &gotPayload)
		w.Header().Set("Content-Type", "application/json")
		if replyCode == 200 {
			_, _ = w.Write([]byte(`{"code":200,"message":"success"}`))
		} else {
			_, _ = w.Write([]byte(`{"code":400,"message":"bad device key secretKey1"}`))
		}
	}))
	defer srv.Close()

	msg := BuildMessage("evt-2", "capacity", "open", "空间不足", "剩余 1GB", time.Unix(1700000000, 0))

	// Single device key
	cfg := map[string]string{
		"server_url": srv.URL + "/",
		"group":      "MyGroup",
		"level":      "timeSensitive",
		"sound":      "alarm",
		"icon":       "https://example.com/icon.png?v=1",
		"is_archive": "false",
	}
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, map[string]string{"device_key": "secretKey1"}, msg); err != nil {
		t.Fatalf("single key Send failed: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/push" {
		t.Fatalf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if gotPayload["device_key"] != "secretKey1" || gotPayload["device_keys"] != nil {
		t.Fatalf("single key payload mismatch: %+v", gotPayload)
	}
	if gotPayload["isArchive"] != float64(0) || gotPayload["sound"] != "alarm" || gotPayload["group"] != "MyGroup" || gotPayload["level"] != "timeSensitive" {
		t.Fatalf("unexpected bark fields: %+v", gotPayload)
	}

	// Multiple device keys
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, map[string]string{"device_key": " keyA , keyB, "}, msg); err != nil {
		t.Fatalf("multi key Send failed: %v", err)
	}
	if gotPayload["device_key"] != nil {
		t.Fatalf("multi key should omit device_key: %+v", gotPayload)
	}
	gotKeys, ok := gotPayload["device_keys"].([]any)
	if !ok || len(gotKeys) != 2 || gotKeys[0] != "keyA" || gotKeys[1] != "keyB" {
		t.Fatalf("device_keys = %v, want [keyA keyB]", gotPayload["device_keys"])
	}

	// Non-200 JSON code failure
	replyCode = 400
	err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, map[string]string{"device_key": "secretKey1"}, msg)
	if err == nil {
		t.Fatal("expected error when bark code != 200")
	}
	if strings.Contains(err.Error(), "secretKey1") || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("error leaked secret or URL: %v", err)
	}
}

func TestGotifyProvider(t *testing.T) {
	p, ok := Get("gotify")
	if !ok {
		t.Fatal("gotify provider not registered")
	}

	wantBindings := map[string][]string{"app_token": {"server_url"}}
	if got := p.SecretBindings(); !reflect.DeepEqual(got, wantBindings) {
		t.Fatalf("SecretBindings = %v, want %v", got, wantBindings)
	}

	const appToken = "AgotifySecretToken123"
	if err := p.Validate(map[string]string{"server_url": "https://gotify.example.com", "priority": "11"}, map[string]string{"app_token": appToken}); err == nil {
		t.Fatal("expected error for priority > 10")
	}
	if err := p.Validate(map[string]string{"server_url": "https://gotify.example.com", "priority": "-1"}, map[string]string{"app_token": appToken}); err == nil {
		t.Fatal("expected error for priority < 0")
	}
	if err := p.Validate(map[string]string{"server_url": "https://gotify.example.com"}, map[string]string{"app_token": "tok en"}); err == nil {
		t.Fatal("expected error for app_token with whitespace")
	}

	var gotKey, gotPath string
	var gotPayload map[string]any
	replyID := 7
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Gotify-Key")
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotPayload)
		w.Header().Set("Content-Type", "application/json")
		if replyID > 0 {
			_, _ = w.Write([]byte(`{"id":7}`))
		} else {
			_, _ = w.Write([]byte(`{"id":0,"error":"invalid ` + appToken + `"}`))
		}
	}))
	defer srv.Close()

	cfg := map[string]string{"server_url": srv.URL + "/", "priority": "8"}
	sec := map[string]string{"app_token": appToken}
	msg := BuildMessage("evt-3", "backup_failed", "open", "备份失败", "目标不可用", time.Unix(1700000000, 0))

	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg); err != nil {
		t.Fatalf("Gotify Send failed: %v", err)
	}
	if gotPath != "/message" || gotKey != appToken {
		t.Fatalf("unexpected path/header: path=%q key=%q", gotPath, gotKey)
	}
	if gotPayload["priority"] != float64(8) || gotPayload["message"] != FormatMarkdown(msg) {
		t.Fatalf("unexpected payload: %+v", gotPayload)
	}
	extras, _ := gotPayload["extras"].(map[string]any)
	display, _ := extras["client::display"].(map[string]any)
	if display["contentType"] != "text/markdown" {
		t.Fatalf("missing markdown extras: %+v", gotPayload)
	}

	replyID = 0
	err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg)
	if err == nil {
		t.Fatal("expected error when id == 0")
	}
	if strings.Contains(err.Error(), appToken) || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("error leaked secret or URL: %v", err)
	}
}

func TestNtfyProvider(t *testing.T) {
	p, ok := Get("ntfy")
	if !ok {
		t.Fatal("ntfy provider not registered")
	}

	wantBindings := map[string][]string{"access_token": {"server_url"}}
	if got := p.SecretBindings(); !reflect.DeepEqual(got, wantBindings) {
		t.Fatalf("SecretBindings = %v, want %v", got, wantBindings)
	}

	badTopics := []string{"", "my/topic", "my topic", "my?topic", "my#topic", "my\ntopic"}
	for _, topic := range badTopics {
		if err := p.Validate(map[string]string{"topic": topic}, map[string]string{}); err == nil {
			t.Fatalf("expected error for topic %q", topic)
		}
	}
	if err := p.Validate(map[string]string{"topic": "alerts", "priority": "6"}, map[string]string{}); err == nil {
		t.Fatal("expected error for priority 6")
	}

	const accessToken = "tk_ntfy_secret_123"
	var gotPath, gotAuth, gotTitleHeader string
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotTitleHeader = r.Header.Get("Title")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotPayload)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"ok"}`))
	}))
	defer srv.Close()

	cfg := map[string]string{
		"server_url": srv.URL + "/",
		"topic":      "opensync-alerts",
		"priority":   "4",
		"tags":       "warning, backup, ",
	}
	sec := map[string]string{"access_token": accessToken}
	msg := BuildMessage("evt-4", "remote_error", "open", "连接异常：中文标题告警", "远程存储超时", time.Unix(1700000000, 0))

	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg); err != nil {
		t.Fatalf("ntfy Send failed: %v", err)
	}
	if gotPath != "/" {
		t.Fatalf("expected JSON publish to root URL, got path %q", gotPath)
	}
	if gotAuth != "Bearer "+accessToken {
		t.Fatalf("Authorization = %q, want Bearer token", gotAuth)
	}
	if gotTitleHeader != "" {
		t.Fatalf("expected empty Title HTTP header, got %q", gotTitleHeader)
	}
	if gotPayload["topic"] != "opensync-alerts" || gotPayload["title"] != "连接异常：中文标题告警" || gotPayload["priority"] != float64(4) {
		t.Fatalf("unexpected payload: %+v", gotPayload)
	}
	gotTags, ok := gotPayload["tags"].([]any)
	if !ok || len(gotTags) != 2 || gotTags[0] != "warning" || gotTags[1] != "backup" {
		t.Fatalf("tags = %v, want [warning backup]", gotPayload["tags"])
	}

	// Without access_token, Authorization header must not be sent.
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, map[string]string{}, msg); err != nil {
		t.Fatalf("ntfy Send without token failed: %v", err)
	}
	if gotAuth != "" {
		t.Fatalf("expected empty Authorization header when no token set, got %q", gotAuth)
	}
}

func TestSMTPProvider(t *testing.T) {
	p, ok := Get("smtp")
	if !ok {
		t.Fatal("smtp provider not registered")
	}

	wantBindings := map[string][]string{"password": {"address", "username"}}
	if got := p.SecretBindings(); !reflect.DeepEqual(got, wantBindings) {
		t.Fatalf("SecretBindings = %v, want %v", got, wantBindings)
	}

	validBase := map[string]string{
		"address":   "smtp.example.com:465",
		"tls_mode":  "auto",
		"username":  "user@example.com",
		"sender":    "sender@example.com",
		"recipient": "a@example.com, b@example.com",
	}
	const smtpPassword = "SuperSecretSMTPPassword!"
	if err := p.Validate(validBase, map[string]string{"password": smtpPassword}); err != nil {
		t.Fatalf("valid SMTP config failed: %v", err)
	}

	badCases := []struct {
		name string
		cfg  map[string]string
		sec  map[string]string
	}{
		{
			name: "missing port",
			cfg:  map[string]string{"address": "smtp.example.com", "sender": "s@example.com", "recipient": "r@example.com"},
			sec:  map[string]string{},
		},
		{
			name: "crlf in recipient",
			cfg:  map[string]string{"address": "smtp.example.com:465", "sender": "s@example.com", "recipient": "r@example.com\r\nBcc: x@example.com"},
			sec:  map[string]string{},
		},
		{
			name: "crlf in username",
			cfg:  map[string]string{"address": "smtp.example.com:465", "username": "u\r\nx", "sender": "s@example.com", "recipient": "r@example.com"},
			sec:  map[string]string{"password": smtpPassword},
		},
		{
			name: "username without password",
			cfg:  map[string]string{"address": "smtp.example.com:465", "username": "u", "sender": "s@example.com", "recipient": "r@example.com"},
			sec:  map[string]string{},
		},
		{
			name: "password without username",
			cfg:  map[string]string{"address": "smtp.example.com:465", "sender": "s@example.com", "recipient": "r@example.com"},
			sec:  map[string]string{"password": smtpPassword},
		},
		{
			name: "sender with display name",
			cfg:  map[string]string{"address": "smtp.example.com:465", "sender": "OpenSync <s@example.com>", "recipient": "r@example.com"},
			sec:  map[string]string{},
		},
		{
			name: "empty recipients",
			cfg:  map[string]string{"address": "smtp.example.com:465", "sender": "s@example.com", "recipient": " , , "},
			sec:  map[string]string{},
		},
		{
			name: "invalid second recipient",
			cfg:  map[string]string{"address": "smtp.example.com:465", "sender": "s@example.com", "recipient": "a@example.com, not-an-email"},
			sec:  map[string]string{},
		},
		{
			name: "invalid tls_mode",
			cfg:  map[string]string{"address": "smtp.example.com:465", "tls_mode": "plain", "sender": "s@example.com", "recipient": "r@example.com"},
			sec:  map[string]string{},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			err := p.Validate(tc.cfg, tc.sec)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if strings.Contains(err.Error(), smtpPassword) {
				t.Fatalf("error leaked password: %v", err)
			}
		})
	}

	// Verify delivery error is sanitized and never leaks password or address.
	cfg := map[string]string{
		"address":   "127.0.0.1:1",
		"tls_mode":  "tls",
		"username":  "user@example.com",
		"sender":    "sender@example.com",
		"recipient": "a@example.com, b@example.com",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := p.Send(ctx, Runtime{}, cfg, map[string]string{"password": smtpPassword}, BuildMessage("evt-5", "test", "test", "测试", "内容", time.Now()))
	if err == nil {
		t.Fatal("expected SMTP delivery error")
	}
	if strings.Contains(err.Error(), smtpPassword) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("SMTP error leaked secret or address: %v", err)
	}
}

func TestWebhookProvider(t *testing.T) {
	p, ok := Get("webhook")
	if !ok {
		t.Fatal("webhook provider not registered")
	}

	wantBindings := map[string][]string{
		"signing_secret": {"url"},
		"auth_header":    {"url"},
	}
	if got := p.SecretBindings(); !reflect.DeepEqual(got, wantBindings) {
		t.Fatalf("SecretBindings = %v, want %v", got, wantBindings)
	}

	const signingSecret = "whsec_super_secret"
	const authHeader = "Bearer webhook-token-xyz"
	if err := p.Validate(map[string]string{"method": "DELETE"}, map[string]string{"url": "https://example.com/hook"}); err == nil {
		t.Fatal("expected error for unsupported method DELETE")
	}
	if err := p.Validate(map[string]string{}, map[string]string{"url": "https://user:pass@example.com/hook"}); err == nil {
		t.Fatal("expected error for userinfo in webhook url")
	}
	if err := p.Validate(map[string]string{}, map[string]string{"url": "https://example.com/hook", "auth_header": "Bearer a\r\nb"}); err == nil {
		t.Fatal("expected error for CRLF in auth_header")
	}

	var gotMethod, gotIdem, gotAuth, gotSig string
	var gotBody []byte
	statusCode := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotIdem = r.Header.Get("Idempotency-Key")
		gotAuth = r.Header.Get("Authorization")
		gotSig = r.Header.Get("X-OpenSync-Signature-256")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(statusCode)
	}))
	defer srv.Close()

	ts := time.Unix(1700001234, 0)
	msg := BuildMessage("evt-wh-1", "task_error", "open", "同步失败", "磁盘空间不足", ts)
	cfg := map[string]string{"method": "PUT"}
	sec := map[string]string{
		"url":            srv.URL + "/hook?token=query-secret",
		"signing_secret": signingSecret,
		"auth_header":    authHeader,
	}

	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg); err != nil {
		t.Fatalf("Webhook Send failed: %v", err)
	}
	if gotMethod != http.MethodPut {
		t.Fatalf("method = %q, want PUT", gotMethod)
	}
	if gotIdem != "evt-wh-1" {
		t.Fatalf("Idempotency-Key = %q, want evt-wh-1", gotIdem)
	}
	if gotAuth != authHeader {
		t.Fatalf("Authorization = %q, want %q", gotAuth, authHeader)
	}

	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write(gotBody)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig != wantSig {
		t.Fatalf("X-OpenSync-Signature-256 = %q, want %q", gotSig, wantSig)
	}

	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("invalid JSON body: %v", err)
	}
	if decoded["id"] != "evt-wh-1" || decoded["event_type"] != "task_error" || decoded["phase"] != "open" ||
		decoded["severity"] != "warning" || decoded["title"] != "同步失败" || decoded["message"] != "磁盘空间不足" ||
		decoded["timestamp"] != float64(ts.Unix()) {
		t.Fatalf("unexpected webhook payload: %+v", decoded)
	}

	// Non-2xx failure must not leak URL or secrets.
	statusCode = http.StatusInternalServerError
	err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg)
	if err == nil {
		t.Fatal("expected error for HTTP 500")
	}
	for _, leak := range []string{"query-secret", signingSecret, authHeader, srv.URL} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaked %q: %v", leak, err)
		}
	}
}
