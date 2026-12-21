package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func assertNoSecretLeak(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	msg := err.Error()
	for _, s := range secrets {
		if s != "" && strings.Contains(msg, s) {
			t.Fatalf("error leaked secret %q: %s", s, msg)
		}
	}
}

func readJSONBody(t *testing.T, req *http.Request) map[string]any {
	t.Helper()
	defer req.Body.Close()
	data, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal request body %q: %v", string(data), err)
	}
	return out
}

func TestIMProvidersRegisteredAndNormalize(t *testing.T) {
	types := []string{"dingtalk", "feishu", "wecom", "wecom_app", "serverchan", "pushplus"}
	for _, typ := range types {
		p, ok := Get(typ)
		if !ok {
			t.Fatalf("provider %q not registered", typ)
		}
		meta := p.Meta()
		if meta.Type != typ {
			t.Fatalf("expected type %q, got %q", typ, meta.Type)
		}
		if meta.Category != "im" {
			t.Fatalf("%s: expected category im, got %q", typ, meta.Category)
		}
		if !meta.SupportsProxy {
			t.Fatalf("%s: expected SupportsProxy true", typ)
		}
		if meta.DefaultProxyMode != "direct" {
			t.Fatalf("%s: expected DefaultProxyMode direct, got %q", typ, meta.DefaultProxyMode)
		}
		nc, ns := p.Normalize(nil, nil)
		if nc == nil || ns == nil {
			t.Fatalf("%s: Normalize(nil, nil) must return non-nil maps", typ)
		}

		origCfg := map[string]string{"msg_type": " text "}
		origSec := map[string]string{"secret": "  abc  "}
		nc2, ns2 := p.Normalize(origCfg, origSec)
		nc2["extra"] = "mutated"
		ns2["extra"] = "mutated"
		if origCfg["msg_type"] != " text " || origSec["secret"] != "  abc  " {
			t.Fatalf("%s: Normalize mutated caller maps", typ)
		}
		if _, exists := origCfg["extra"]; exists {
			t.Fatalf("%s: Normalize returned alias to caller cfg map", typ)
		}
		if _, exists := origSec["extra"]; exists {
			t.Fatalf("%s: Normalize returned alias to caller secrets map", typ)
		}
	}
}

func TestDingTalkValidationAndSend(t *testing.T) {
	p, ok := Get("dingtalk")
	if !ok {
		t.Fatal("dingtalk provider not registered")
	}

	validURL := "https://oapi.dingtalk.com/robot/send?access_token=tok_secret_123"
	invalidCases := []struct {
		name string
		cfg  map[string]string
		sec  map[string]string
	}{
		{"empty", nil, nil},
		{"http scheme", nil, map[string]string{"webhook_url": "http://oapi.dingtalk.com/robot/send?access_token=abc"}},
		{"evil host", nil, map[string]string{"webhook_url": "https://evil.example.com/robot/send?access_token=abc"}},
		{"custom port", nil, map[string]string{"webhook_url": "https://oapi.dingtalk.com:8443/robot/send?access_token=abc"}},
		{"wrong path", nil, map[string]string{"webhook_url": "https://oapi.dingtalk.com/other?access_token=abc"}},
		{"missing token", nil, map[string]string{"webhook_url": "https://oapi.dingtalk.com/robot/send"}},
		{"blank token", nil, map[string]string{"webhook_url": "https://oapi.dingtalk.com/robot/send?access_token=%20%20"}},
		{"userinfo", nil, map[string]string{"webhook_url": "https://u:p@oapi.dingtalk.com/robot/send?access_token=abc"}},
		{"fragment", nil, map[string]string{"webhook_url": "https://oapi.dingtalk.com/robot/send?access_token=abc#frag"}},
		{"bad msg_type", map[string]string{"msg_type": "html"}, map[string]string{"webhook_url": validURL}},
		{"crlf secret", nil, map[string]string{"webhook_url": validURL, "secret": "SEC\nabc"}},
		{"crlf keyword", map[string]string{"keyword": "foo\rbar"}, map[string]string{"webhook_url": validURL}},
	}
	for _, tc := range invalidCases {
		if err := p.Validate(tc.cfg, tc.sec); err == nil {
			t.Errorf("case %q: expected validation error", tc.name)
		} else {
			assertNoSecretLeak(t, err, "tok_secret_123", "SEC\nabc")
		}
	}

	ts := time.UnixMilli(1700000123456)
	secret := "SEC_dingtalk_secret_xyz"
	msg := BuildMessage("m1", "task_error", string(PhaseOpen), "同步任务异常", "目录无法访问", ts)

	var gotReq *http.Request
	var gotBody map[string]any
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotReq = req
		gotBody = readJSONBody(t, req)
		return jsonHTTPResponse(http.StatusOK, `{"errcode":0,"errmsg":"ok"}`), nil
	})}

	err := p.Send(context.Background(), Runtime{HTTPClient: client},
		map[string]string{"keyword": "OpenSync", "msg_type": "markdown"},
		map[string]string{"webhook_url": validURL, "secret": secret},
		msg,
	)
	if err != nil {
		t.Fatalf("unexpected send error: %v", err)
	}

	q := gotReq.URL.Query()
	if q.Get("access_token") != "tok_secret_123" {
		t.Fatalf("access_token lost: %v", q)
	}
	wantTS := strconv.FormatInt(ts.UnixMilli(), 10)
	if q.Get("timestamp") != wantTS {
		t.Fatalf("expected timestamp %s, got %s", wantTS, q.Get("timestamp"))
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(wantTS + "\n" + secret))
	wantSign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if q.Get("sign") != wantSign {
		t.Fatalf("expected sign %s, got %s", wantSign, q.Get("sign"))
	}

	md := gotBody["markdown"].(map[string]any)
	title := md["title"].(string)
	text := md["text"].(string)
	if !strings.HasPrefix(title, "[OpenSync] ") {
		t.Fatalf("expected keyword prefix in title, got %q", title)
	}
	if !strings.Contains(text, "[OpenSync] ") {
		t.Fatalf("expected keyword prefix in markdown text, got %q", text)
	}

	// Text mode
	clientText := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotBody = readJSONBody(t, req)
		return jsonHTTPResponse(http.StatusOK, `{"errcode":0}`), nil
	})}
	if err := p.Send(context.Background(), Runtime{HTTPClient: clientText},
		map[string]string{"keyword": "OpenSync", "msg_type": "text"},
		map[string]string{"webhook_url": validURL},
		msg,
	); err != nil {
		t.Fatalf("text send error: %v", err)
	}
	if gotBody["msgtype"] != "text" {
		t.Fatalf("expected msgtype text, got %v", gotBody["msgtype"])
	}
	if !strings.Contains(gotBody["text"].(map[string]any)["content"].(string), "[OpenSync] ") {
		t.Fatalf("expected keyword in text content: %v", gotBody["text"])
	}

	// errcode != 0 and secret leak check
	errClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonHTTPResponse(http.StatusOK, `{"errcode":310000,"errmsg":"bad token tok_secret_123 SEC_dingtalk_secret_xyz"}`), nil
	})}
	err = p.Send(context.Background(), Runtime{HTTPClient: errClient},
		nil,
		map[string]string{"webhook_url": validURL, "secret": secret},
		msg,
	)
	assertNoSecretLeak(t, err, validURL, "tok_secret_123", secret)
	if !strings.Contains(err.Error(), "310000") {
		t.Fatalf("expected errcode 310000 in error, got %v", err)
	}
}

func TestFeishuValidationAndSend(t *testing.T) {
	p, ok := Get("feishu")
	if !ok {
		t.Fatal("feishu provider not registered")
	}

	feishuURL := "https://open.feishu.cn/open-apis/bot/v2/hook/hook_secret_abc"
	larkURL := "https://open.larksuite.com/open-apis/bot/v2/hook/lark_hook_xyz"

	if err := p.Validate(nil, map[string]string{"webhook_url": larkURL}); err != nil {
		t.Fatalf("expected Lark URL to be valid, got %v", err)
	}

	invalidCases := []struct {
		name string
		cfg  map[string]string
		sec  map[string]string
	}{
		{"http", nil, map[string]string{"webhook_url": "http://open.feishu.cn/open-apis/bot/v2/hook/abc"}},
		{"evil host", nil, map[string]string{"webhook_url": "https://evil.feishu.cn/open-apis/bot/v2/hook/abc"}},
		{"query string", nil, map[string]string{"webhook_url": feishuURL + "?foo=bar"}},
		{"empty hook id", nil, map[string]string{"webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/"}},
		{"extra slash", nil, map[string]string{"webhook_url": feishuURL + "/extra"}},
		{"encoded slash", nil, map[string]string{"webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/abc%2Fdef"}},
		{"wrong path", nil, map[string]string{"webhook_url": "https://open.feishu.cn/open-apis/bot/v1/hook/abc"}},
		{"bad msg_type", map[string]string{"msg_type": "markdown"}, map[string]string{"webhook_url": feishuURL}},
		{"crlf secret", nil, map[string]string{"webhook_url": feishuURL, "secret": "s\ne"}},
	}
	for _, tc := range invalidCases {
		if err := p.Validate(tc.cfg, tc.sec); err == nil {
			t.Errorf("case %q: expected validation error", tc.name)
		}
	}

	ts := time.Unix(1700000456, 0)
	secret := "feishu_sign_secret_999"

	colorCases := []struct {
		sev   Severity
		color string
	}{
		{SeverityCritical, "red"},
		{SeverityWarning, "orange"},
		{SeverityResolved, "green"},
		{SeverityInfo, "blue"},
	}
	for _, tc := range colorCases {
		var gotBody map[string]any
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotBody = readJSONBody(t, req)
			return jsonHTTPResponse(http.StatusOK, `{"StatusCode":0,"StatusMessage":"success"}`), nil
		})}
		msg := Message{
			EventType:  "task_error",
			EventLabel: "同步失败",
			Severity:   tc.sev,
			Title:      "标题",
			Body:       "内容",
			Timestamp:  ts,
		}
		err := p.Send(context.Background(), Runtime{HTTPClient: client},
			map[string]string{"keyword": "OpenSync"},
			map[string]string{"webhook_url": feishuURL, "secret": secret},
			msg,
		)
		if err != nil {
			t.Fatalf("severity %s send error: %v", tc.sev, err)
		}
		header := gotBody["card"].(map[string]any)["header"].(map[string]any)
		if header["template"] != tc.color {
			t.Fatalf("severity %s: expected color %s, got %v", tc.sev, tc.color, header["template"])
		}
		title := header["title"].(map[string]any)["content"].(string)
		if !strings.HasPrefix(title, "[OpenSync] ") {
			t.Fatalf("expected keyword prefix, got %q", title)
		}

		// Verify Feishu signature: key = ts+"\n"+secret, empty message, Unix seconds
		wantTS := strconv.FormatInt(ts.Unix(), 10)
		mac := hmac.New(sha256.New, []byte(wantTS+"\n"+secret))
		wantSign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if gotBody["timestamp"] != wantTS {
			t.Fatalf("expected timestamp %s, got %v", wantTS, gotBody["timestamp"])
		}
		if gotBody["sign"] != wantSign {
			t.Fatalf("expected sign %s, got %v", wantSign, gotBody["sign"])
		}
	}

	// Response code / StatusCode handling
	respCases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"code zero", `{"code":0}`, false},
		{"StatusCode zero", `{"StatusCode":0}`, false},
		{"both zero", `{"code":0,"StatusCode":0}`, false},
		{"empty object", `{}`, true},
		{"code nonzero", `{"code":19001,"msg":"leak hook_secret_abc"}`, true},
		{"StatusCode nonzero", `{"StatusCode":19021,"StatusMessage":"leak feishu_sign_secret_999"}`, true},
	}
	for _, tc := range respCases {
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(http.StatusOK, tc.body), nil
		})}
		err := p.Send(context.Background(), Runtime{HTTPClient: client},
			map[string]string{"msg_type": "text"},
			map[string]string{"webhook_url": feishuURL, "secret": secret},
			BuildMessage("m2", "test", string(PhaseTest), "测试", "内容", ts),
		)
		if tc.wantErr {
			assertNoSecretLeak(t, err, feishuURL, "hook_secret_abc", secret)
		} else if err != nil {
			t.Fatalf("case %q: unexpected error: %v", tc.name, err)
		}
	}
}

func TestWeComKeyExpansionValidationAndSend(t *testing.T) {
	p, ok := Get("wecom")
	if !ok {
		t.Fatal("wecom provider not registered")
	}

	rawKey := "12345678-abcd-ef01-2345-67890abcdef0"
	_, normSec := p.Normalize(nil, map[string]string{"webhook_url": "  " + rawKey + "  "})
	wantURL := "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=" + rawKey
	if normSec["webhook_url"] != wantURL {
		t.Fatalf("expected expanded URL %q, got %q", wantURL, normSec["webhook_url"])
	}
	if err := p.Validate(nil, normSec); err != nil {
		t.Fatalf("expanded URL should be valid, got %v", err)
	}

	// Must not expand URLs with scheme or invalid strings with spaces
	_, evilSec := p.Normalize(nil, map[string]string{"webhook_url": "http://evil.com"})
	if evilSec["webhook_url"] != "http://evil.com" {
		t.Fatalf("unexpected expansion: %q", evilSec["webhook_url"])
	}
	if err := p.Validate(nil, evilSec); err == nil {
		t.Fatal("expected evil URL to fail validation")
	}
	_, badSec := p.Normalize(nil, map[string]string{"webhook_url": "not a url"})
	if err := p.Validate(nil, badSec); err == nil {
		t.Fatal("expected invalid string to fail validation")
	}
	if err := p.Validate(nil, map[string]string{"webhook_url": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send"}); err == nil {
		t.Fatal("expected missing key to fail validation")
	}

	var gotBody map[string]any
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != wantURL {
			t.Fatalf("unexpected URL: %s", req.URL.String())
		}
		gotBody = readJSONBody(t, req)
		return jsonHTTPResponse(http.StatusOK, `{"errcode":0,"errmsg":"ok"}`), nil
	})}

	// Critical maps to warning color
	msg := BuildMessage("m1", "capacity", string(PhaseOpen), "空间不足", "剩余 2GB", time.Now())
	if err := p.Send(context.Background(), Runtime{HTTPClient: client}, nil, map[string]string{"webhook_url": rawKey}, msg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	mdContent := gotBody["markdown"].(map[string]any)["content"].(string)
	if !strings.Contains(mdContent, `<font color="warning">空间不足</font>`) {
		t.Fatalf("expected warning color tag, got %q", mdContent)
	}

	// Text mode
	if err := p.Send(context.Background(), Runtime{HTTPClient: client},
		map[string]string{"msg_type": "text"},
		map[string]string{"webhook_url": rawKey},
		BuildMessage("m2", "test", string(PhaseTest), "测试", "正文", time.Now()),
	); err != nil {
		t.Fatalf("unexpected text error: %v", err)
	}
	if gotBody["msgtype"] != "text" || gotBody["text"].(map[string]any)["content"] != "测试\n正文" {
		t.Fatalf("unexpected text payload: %v", gotBody)
	}

	// Error sanitization
	errClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonHTTPResponse(http.StatusOK, `{"errcode":93000,"errmsg":"invalid webhook `+rawKey+`"}`), nil
	})}
	err := p.Send(context.Background(), Runtime{HTTPClient: errClient}, nil, map[string]string{"webhook_url": rawKey}, msg)
	assertNoSecretLeak(t, err, rawKey, wantURL)
}

func TestWeComAppTokenCacheRetryAndBindings(t *testing.T) {
	p := &wecomAppProvider{}
	bindings := p.SecretBindings()
	if len(bindings) != 1 || len(bindings["corp_secret"]) != 1 || bindings["corp_secret"][0] != "corp_id" {
		t.Fatalf("unexpected SecretBindings: %v", bindings)
	}

	// Validation checks
	if err := p.Validate(map[string]string{"corp_id": "ww123", "agent_id": "0"}, map[string]string{"corp_secret": "sec"}); err == nil {
		t.Fatal("expected agent_id=0 to fail")
	}
	if err := p.Validate(map[string]string{"corp_id": "ww123", "agent_id": ""}, map[string]string{"corp_secret": "sec"}); err == nil {
		t.Fatal("expected empty agent_id to fail")
	}
	if err := p.Validate(map[string]string{"corp_id": "ww 123", "agent_id": "1000002"}, map[string]string{"corp_secret": "sec"}); err == nil {
		t.Fatal("expected whitespace corp_id to fail")
	}
	if err := p.Validate(map[string]string{"corp_id": "ww123", "agent_id": "1000002"}, map[string]string{"corp_secret": "sec\tret"}); err == nil {
		t.Fatal("expected whitespace corp_secret to fail")
	}

	var tokenCalls atomic.Int32
	var sendCalls atomic.Int32
	var mu sync.Mutex
	var expireOnce atomic.Bool
	var lastPayload map[string]any
	var lastSendToken string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			n := tokenCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"tok_` + strconv.Itoa(int(n)) + `","expires_in":7200}`))
		case "/cgi-bin/message/send":
			sendCalls.Add(1)
			body := readJSONBody(t, r)
			tok := r.URL.Query().Get("access_token")
			mu.Lock()
			lastPayload = body
			lastSendToken = tok
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if expireOnce.CompareAndSwap(true, false) {
				_, _ = w.Write([]byte(`{"errcode":42001,"errmsg":"access_token expired tok_1"}`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p.baseURL = srv.URL
	cfg := map[string]string{"corp_id": "wwtest001", "agent_id": "1000002"}
	sec := map[string]string{"corp_secret": "corp_secret_super_value"}
	msg := BuildMessage("m1", "daily_summary", string(PhaseSummary), "每日摘要", "一切正常", time.Now())

	// 2 consecutive sends should reuse cached token (1 gettoken call)
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg); err != nil {
		t.Fatalf("first send failed: %v", err)
	}
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg); err != nil {
		t.Fatalf("second send failed: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected 1 gettoken call, got %d", tokenCalls.Load())
	}
	if lastPayload["touser"] != "@all" {
		t.Fatalf("expected default touser @all, got %v", lastPayload["touser"])
	}

	// Simulate expired token (42001) -> evicts cache, fetches tok_2, retries once and succeeds
	expireOnce.Store(true)
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg); err != nil {
		t.Fatalf("retry send after 42001 failed: %v", err)
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("expected 2 gettoken calls after refresh, got %d", tokenCalls.Load())
	}
	if lastSendToken != "tok_2" {
		t.Fatalf("expected retry to use tok_2, got %q", lastSendToken)
	}

	// to_party only should not inject touser: "@all"
	partyCfg := map[string]string{"corp_id": "wwtest001", "agent_id": "1000002", "to_party": "2|3", "msg_type": "text"}
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, partyCfg, sec, msg); err != nil {
		t.Fatalf("party send failed: %v", err)
	}
	if _, hasToUser := lastPayload["touser"]; hasToUser {
		t.Fatalf("did not expect touser when to_party is set: %v", lastPayload)
	}
	if lastPayload["toparty"] != "2|3" {
		t.Fatalf("expected toparty 2|3, got %v", lastPayload["toparty"])
	}
	if lastPayload["msgtype"] != "text" {
		t.Fatalf("expected msgtype text, got %v", lastPayload["msgtype"])
	}

	// Concurrent sends under -race
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, cfg, sec, msg); err != nil {
				t.Errorf("concurrent send failed: %v", err)
			}
		}()
	}
	wg.Wait()

	// Persistent 40014 stops after 1 retry and never leaks secret/token
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/cgi-bin/gettoken" {
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"bad_tok_secret","expires_in":7200}`))
			return
		}
		_, _ = w.Write([]byte(`{"errcode":40014,"errmsg":"invalid bad_tok_secret corp_secret_super_value"}`))
	}))
	defer failSrv.Close()

	failProvider := &wecomAppProvider{baseURL: failSrv.URL}
	err := failProvider.Send(context.Background(), Runtime{HTTPClient: failSrv.Client()}, cfg, sec, msg)
	assertNoSecretLeak(t, err, "bad_tok_secret", "corp_secret_super_value")
	if !strings.Contains(err.Error(), "40014") {
		t.Fatalf("expected errcode 40014, got %v", err)
	}

	// gettoken failure must not leak corp_secret
	tokFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":40001,"errmsg":"wrong corp_secret_super_value"}`))
	}))
	defer tokFailSrv.Close()
	tokFailProvider := &wecomAppProvider{baseURL: tokFailSrv.URL}
	err = tokFailProvider.Send(context.Background(), Runtime{HTTPClient: tokFailSrv.Client()}, cfg, sec, msg)
	assertNoSecretLeak(t, err, "corp_secret_super_value")
}

func TestServerChanValidationAndRouting(t *testing.T) {
	p := &serverchanProvider{}
	turboKey := "SCT123456AbCdEf"
	sc3Key := "sctp42t9988AbCdEf"

	if err := p.Validate(nil, map[string]string{"send_key": turboKey}); err != nil {
		t.Fatalf("turbo key should be valid: %v", err)
	}
	if err := p.Validate(nil, map[string]string{"send_key": sc3Key}); err != nil {
		t.Fatalf("sc3 key should be valid: %v", err)
	}
	for _, bad := range []string{"", "SCU123456", "sctpABt123", "SCT123-abc", "sctp42"} {
		if err := p.Validate(nil, map[string]string{"send_key": bad}); err == nil {
			t.Errorf("expected key %q to fail validation", bad)
		}
	}
	if err := p.Validate(map[string]string{"channel": "9\n66"}, map[string]string{"send_key": turboKey}); err == nil {
		t.Fatal("expected CRLF channel to fail validation")
	}
	if err := p.Validate(map[string]string{"tags": "a\rb"}, map[string]string{"send_key": sc3Key}); err == nil {
		t.Fatal("expected CRLF tags to fail validation")
	}

	msg := BuildMessage("m1", "remote_error", string(PhaseOpen), "连接异常", "超时", time.Now())

	// Turbo routing via default host (intercepted via RoundTripper)
	var gotURL string
	var gotBody map[string]any
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotURL = req.URL.String()
		gotBody = readJSONBody(t, req)
		return jsonHTTPResponse(http.StatusOK, `{"code":0}`), nil
	})}
	if err := p.Send(context.Background(), Runtime{HTTPClient: client},
		map[string]string{"channel": "9|66"},
		map[string]string{"send_key": turboKey},
		msg,
	); err != nil {
		t.Fatalf("turbo send failed: %v", err)
	}
	if gotURL != "https://sctapi.ftqq.com/"+turboKey+".send" {
		t.Fatalf("unexpected turbo URL: %s", gotURL)
	}
	if gotBody["channel"] != "9|66" {
		t.Fatalf("expected channel 9|66, got %v", gotBody["channel"])
	}

	// SC3 routing via default suffix (intercepted via RoundTripper)
	if err := p.Send(context.Background(), Runtime{HTTPClient: client},
		map[string]string{"tags": "nas|ops"},
		map[string]string{"send_key": sc3Key},
		msg,
	); err != nil {
		t.Fatalf("sc3 send failed: %v", err)
	}
	if gotURL != "https://42.push.ft07.com/send/"+sc3Key+".send" {
		t.Fatalf("unexpected sc3 URL: %s", gotURL)
	}
	if gotBody["tags"] != "nas|ops" {
		t.Fatalf("expected tags nas|ops, got %v", gotBody["tags"])
	}
	if _, hasChannel := gotBody["channel"]; hasChannel {
		t.Fatalf("did not expect channel on sc3 payload: %v", gotBody)
	}

	// turboBaseURL override + code != 0 leak check
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":40001,"message":"bad key ` + turboKey + `"}`))
	}))
	defer failSrv.Close()
	pOverride := &serverchanProvider{turboBaseURL: failSrv.URL}
	err := pOverride.Send(context.Background(), Runtime{HTTPClient: failSrv.Client()}, nil, map[string]string{"send_key": turboKey}, msg)
	assertNoSecretLeak(t, err, turboKey)
	if !strings.Contains(err.Error(), "40001") {
		t.Fatalf("expected code 40001, got %v", err)
	}
}

func TestPushPlusValidationTemplatesAndCode(t *testing.T) {
	token := "pushplus_token_12345678"
	p := &pushplusProvider{}

	for _, bad := range []string{"", "short", "bad token with space", "bad$token1234"} {
		if err := p.Validate(nil, map[string]string{"token": bad}); err == nil {
			t.Errorf("expected token %q to fail", bad)
		}
	}
	if err := p.Validate(map[string]string{"channel": "fax"}, map[string]string{"token": token}); err == nil {
		t.Fatal("expected unsupported channel to fail")
	}
	if err := p.Validate(map[string]string{"template": "xml"}, map[string]string{"token": token}); err == nil {
		t.Fatal("expected unsupported template to fail")
	}
	if err := p.Validate(map[string]string{"topic": "grp\n1"}, map[string]string{"token": token}); err == nil {
		t.Fatal("expected CRLF topic to fail")
	}

	var gotBody map[string]any
	var respBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody = readJSONBody(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()
	p.endpoint = srv.URL

	msg := BuildMessage("m1", "backup_failed", string(PhaseOpen), "备份失败 <err>", "目标盘 & 异常", time.Now())

	// markdown (default)
	respBody = `{"code":200,"msg":"ok"}`
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, nil, map[string]string{"token": token}, msg); err != nil {
		t.Fatalf("markdown send failed: %v", err)
	}
	if gotBody["template"] != "markdown" || gotBody["channel"] != "wechat" {
		t.Fatalf("unexpected defaults: %v", gotBody)
	}
	if _, hasTopic := gotBody["topic"]; hasTopic {
		t.Fatalf("did not expect empty topic: %v", gotBody)
	}

	// txt with topic
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()},
		map[string]string{"template": "txt", "channel": "mail", "topic": "ops-team"},
		map[string]string{"token": token},
		msg,
	); err != nil {
		t.Fatalf("txt send failed: %v", err)
	}
	if gotBody["topic"] != "ops-team" || gotBody["channel"] != "mail" || gotBody["content"] != FormatPlainText(msg) {
		t.Fatalf("unexpected txt payload: %v", gotBody)
	}

	// html escaping
	if err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()},
		map[string]string{"template": "html"},
		map[string]string{"token": token},
		msg,
	); err != nil {
		t.Fatalf("html send failed: %v", err)
	}
	htmlContent := gotBody["content"].(string)
	if !strings.Contains(htmlContent, "&lt;err&gt;") || !strings.Contains(htmlContent, "&amp;") {
		t.Fatalf("expected escaped HTML, got %q", htmlContent)
	}

	// code == 0 is NOT success for PushPlus (requires 200)
	respBody = `{"code":0,"msg":"bad token ` + token + `"}`
	err := p.Send(context.Background(), Runtime{HTTPClient: srv.Client()}, nil, map[string]string{"token": token}, msg)
	assertNoSecretLeak(t, err, token)
	if !strings.Contains(err.Error(), "code 0") {
		t.Fatalf("expected code 0 error, got %v", err)
	}
}
