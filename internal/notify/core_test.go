package notify

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type fakeProvider struct {
	meta     ProviderMeta
	bindings map[string][]string
}

func (f *fakeProvider) Meta() ProviderMeta { return f.meta }

func (f *fakeProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	nc := cloneStringMap(cfg)
	ns := cloneStringMap(secrets)
	if nc["endpoint"] == "" {
		nc["endpoint"] = "https://api.example.com"
	}
	return nc, ns
}

func (f *fakeProvider) Validate(cfg, secrets map[string]string) error { return nil }

func (f *fakeProvider) SecretBindings() map[string][]string { return f.bindings }

func (f *fakeProvider) Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error {
	return nil
}

func newFakeProvider(typ string) *fakeProvider {
	return &fakeProvider{
		meta: ProviderMeta{
			Type:             typ,
			Name:             "Fake " + typ,
			Category:         "webhook",
			Description:      "test provider",
			SupportsProxy:    true,
			DefaultProxyMode: "direct",
			Fields: []FieldSchema{
				{Key: "endpoint", Label: "接口地址", InputType: InputURL, Required: true, DefaultValue: "https://api.example.com", Group: "basic"},
				{Key: "mode", Label: "模式", InputType: InputSelect, Options: []FieldOption{{Label: "A", Value: "a"}}, Group: "basic"},
				{Key: "token", Label: "访问令牌", InputType: InputPassword, Secret: true, Required: true, Group: "security"},
				{Key: "sign_secret", Label: "签名密钥", InputType: InputPassword, Secret: true, Group: "security"},
			},
		},
		bindings: map[string][]string{
			"token": {"endpoint"},
		},
	}
}

func TestRegistryOrderAndDeepCopy(t *testing.T) {
	const (
		extraA = "zz_test_alpha"
		extraB = "zz_test_beta"
		canon  = "bark"
	)
	prevCanon, hadCanon := Get(canon)
	Register(newFakeProvider(extraB))
	Register(newFakeProvider(canon))
	Register(newFakeProvider(extraA))
	t.Cleanup(func() {
		unregisterForTest(extraA)
		unregisterForTest(extraB)
		if hadCanon {
			Register(prevCanon)
		} else {
			unregisterForTest(canon)
		}
	})

	p, ok := Get(canon)
	if !ok || p.Meta().Type != canon {
		t.Fatalf("Get(%q) = (%v, %v), want provider", canon, p, ok)
	}

	metas := ListMeta()
	idx := make(map[string]int, len(metas))
	for i, m := range metas {
		idx[m.Type] = i
	}
	if !(idx[canon] < idx[extraA] && idx[extraA] < idx[extraB]) {
		t.Fatalf("unexpected ordering: bark=%d alpha=%d beta=%d", idx[canon], idx[extraA], idx[extraB])
	}

	// Mutating returned metadata must not affect registry state.
	metas[idx[canon]].Fields[0].Label = "MUTATED"
	metas[idx[canon]].Fields[1].Options[0].Label = "MUTATED"

	fresh := ListMeta()
	for _, m := range fresh {
		if m.Type == canon {
			if m.Fields[0].Label != "接口地址" {
				t.Fatalf("registry field mutated: %q", m.Fields[0].Label)
			}
			if m.Fields[1].Options[0].Label != "A" {
				t.Fatalf("registry option mutated: %q", m.Fields[1].Options[0].Label)
			}
		}
	}
}

func TestFilterMapsAndSecretStatus(t *testing.T) {
	p := newFakeProvider("zz_filter_test")
	meta := p.Meta()

	cfgKeys := ConfigKeys(meta)
	secKeys := SecretKeys(meta)
	if !cfgKeys["endpoint"] || cfgKeys["token"] {
		t.Fatalf("unexpected ConfigKeys: %+v", cfgKeys)
	}
	if !secKeys["token"] || !secKeys["sign_secret"] || secKeys["endpoint"] {
		t.Fatalf("unexpected SecretKeys: %+v", secKeys)
	}

	cfg, sec, err := FilterMaps(meta,
		map[string]string{"endpoint": "https://x.test", "unknown": "drop", "token": "misplaced"},
		map[string]string{"token": "s3cr3t", "unknown": "drop", "endpoint": "misplaced"},
	)
	if err != nil {
		t.Fatalf("FilterMaps unexpected error: %v", err)
	}
	if len(cfg) != 1 || cfg["endpoint"] != "https://x.test" {
		t.Fatalf("unexpected filtered cfg: %+v", cfg)
	}
	if len(sec) != 1 || sec["token"] != "s3cr3t" {
		t.Fatalf("unexpected filtered secrets: %+v", sec)
	}

	oversized := strings.Repeat("a", MaxFieldValueLen+1)
	if _, _, err := FilterMaps(meta, map[string]string{"endpoint": oversized}, nil); err == nil {
		t.Fatalf("expected error for oversized config value")
	}
	if _, _, err := FilterMaps(meta, nil, map[string]string{"token": oversized}); err == nil {
		t.Fatalf("expected error for oversized secret value")
	}

	status := SecretStatus(meta, sec)
	if !status["token"] || status["sign_secret"] || len(status) != 2 {
		t.Fatalf("unexpected SecretStatus: %+v", status)
	}
}

func TestMergeSecrets(t *testing.T) {
	p := newFakeProvider("zz_merge_test")
	oldCfg := map[string]string{"endpoint": "https://api.example.com"}
	oldSecrets := map[string]string{"token": "old-token", "sign_secret": "old-sign"}

	// Empty endpoint normalizes to default "https://api.example.com"; must NOT trigger reentry error.
	merged, err := MergeSecrets(p, oldCfg, map[string]string{"endpoint": ""}, oldSecrets, nil, nil)
	if err != nil {
		t.Fatalf("default-normalized config should retain secret: %v", err)
	}
	if merged["token"] != "old-token" || merged["sign_secret"] != "old-sign" {
		t.Fatalf("unexpected merged secrets: %+v", merged)
	}

	// Changing bound endpoint without re-entering or clearing token must fail with ErrSecretReentryRequired.
	newCfg := map[string]string{"endpoint": "https://other.example.com"}
	_, err = MergeSecrets(p, oldCfg, newCfg, oldSecrets, nil, nil)
	if !errors.Is(err, ErrSecretReentryRequired) {
		t.Fatalf("expected ErrSecretReentryRequired, got %v", err)
	}

	// Explicitly clearing token while changing endpoint succeeds and preserves unbound sign_secret.
	merged, err = MergeSecrets(p, oldCfg, newCfg, oldSecrets, nil, []string{"token"})
	if err != nil {
		t.Fatalf("explicit clear should succeed: %v", err)
	}
	if _, exists := merged["token"]; exists {
		t.Fatalf("expected token to be cleared, got %+v", merged)
	}
	if merged["sign_secret"] != "old-sign" {
		t.Fatalf("expected unbound sign_secret to be retained, got %+v", merged)
	}

	// Providing a new incoming token replaces old value even when bound config changed.
	merged, err = MergeSecrets(p, oldCfg, newCfg, oldSecrets, map[string]string{"token": "new-token"}, nil)
	if err != nil {
		t.Fatalf("incoming replacement should succeed: %v", err)
	}
	if merged["token"] != "new-token" {
		t.Fatalf("expected token replacement, got %+v", merged)
	}
}

func TestValidateHelpers(t *testing.T) {
	if u, err := ParseStrictURL("https://example.com/hook?a=1", true, true); err != nil || u.Host != "example.com" {
		t.Fatalf("expected valid https url with query, got %v, %v", u, err)
	}
	invalidURLs := []struct {
		raw          string
		requireHTTPS bool
		allowQuery   bool
	}{
		{"", false, true},
		{"http://example.com/hook", true, true},
		{"ftp://example.com/hook", false, true},
		{"https://user:pass@example.com/hook", false, true},
		{"https://example.com/hook#frag", false, true},
		{"https://example.com/hook?token=abc", false, false},
		{"https://example.com/hook?", false, false},
		{"https://example.com/hook\r\n", false, true},
		{"https:///only-path", false, true},
	}
	for _, tc := range invalidURLs {
		if _, err := ParseStrictURL(tc.raw, tc.requireHTTPS, tc.allowQuery); err == nil {
			t.Errorf("ParseStrictURL(%q, %v, %v) succeeded, want error", tc.raw, tc.requireHTTPS, tc.allowQuery)
		}
	}

	if err := ValidateNoCRLF("ok", "hello"); err != nil {
		t.Fatalf("ValidateNoCRLF unexpected error: %v", err)
	}
	for _, bad := range []string{"a\rb", "a\nb", "a\x00b"} {
		if err := ValidateNoCRLF(bad); err == nil {
			t.Errorf("ValidateNoCRLF(%q) succeeded, want error", bad)
		}
	}

	if v, err := ParseIntRange("", 465, 1, 65535); err != nil || v != 465 {
		t.Fatalf("ParseIntRange empty = (%d, %v), want (465, nil)", v, err)
	}
	if v, err := ParseIntRange("587", 465, 1, 65535); err != nil || v != 587 {
		t.Fatalf("ParseIntRange valid = (%d, %v), want (587, nil)", v, err)
	}
	if _, err := ParseIntRange("70000", 465, 1, 65535); err == nil {
		t.Fatalf("expected range error")
	}
	if _, err := ParseIntRange("abc", 465, 1, 65535); err == nil {
		t.Fatalf("expected parse error")
	}

	for _, tr := range []string{"true", "1", "YES", "on"} {
		if !ParseBoolString(tr, false) {
			t.Errorf("ParseBoolString(%q, false) = false, want true", tr)
		}
	}
	for _, fa := range []string{"false", "0", "No", "OFF"} {
		if ParseBoolString(fa, true) {
			t.Errorf("ParseBoolString(%q, true) = true, want false", fa)
		}
	}
	if !ParseBoolString("maybe", true) {
		t.Errorf("ParseBoolString fallback failed")
	}

	clamped := ClampErrorMessage("第一行\r\n第二行\n第三行", 5)
	if clamped != "第一行 第" || utf8.RuneCountInString(clamped) != 5 {
		t.Fatalf("unexpected ClampErrorMessage result: %q", clamped)
	}
	if got := ClampErrorMessage(strings.Repeat("x", 300), 0); utf8.RuneCountInString(got) != 256 {
		t.Fatalf("default ClampErrorMessage len = %d, want 256", utf8.RuneCountInString(got))
	}
}

func TestFormatHelpers(t *testing.T) {
	ts := time.Date(2026, 12, 21, 6, 50, 0, 0, time.UTC)

	open := BuildMessage("1", "credential_expired", "open", "认证失效", "请重新登录", ts)
	if open.Severity != SeverityCritical || open.EventLabel != "认证失败" || open.Phase != PhaseOpen {
		t.Fatalf("unexpected open message: %+v", open)
	}

	resolved := BuildMessage("2", "task_error", "resolved", "同步任务 A", "旧详情", ts)
	if resolved.Severity != SeverityResolved || resolved.Title != "已恢复 · 同步任务 A" || resolved.Body != "状态已恢复或不再适用" {
		t.Fatalf("unexpected resolved message: %+v", resolved)
	}
	resolvedAgain := BuildMessage("3", "task_error", "resolved", resolved.Title, "忽略", ts)
	if resolvedAgain.Title != "已恢复 · 同步任务 A" {
		t.Fatalf("resolved title double-prefixed: %q", resolvedAgain.Title)
	}

	summary := BuildMessage("4", "daily_summary", "summary", "日报", "一切正常", ts)
	if summary.Severity != SeverityInfo {
		t.Fatalf("unexpected summary severity: %s", summary.Severity)
	}
	testMsg := BuildMessage("5", "test", "test", "测试", "连通性正常", ts)
	if testMsg.Severity != SeverityInfo {
		t.Fatalf("unexpected test severity: %s", testMsg.Severity)
	}

	if got := FormatPlainText(open); got != "认证失效\n请重新登录" {
		t.Fatalf("unexpected plain text: %q", got)
	}
	md := FormatMarkdown(open)
	if !strings.Contains(md, "### 认证失效") || !strings.Contains(md, "事件：认证失败 · 级别：严重") {
		t.Fatalf("unexpected markdown: %q", md)
	}

	xss := Message{Title: "<script>alert(1)</script>", Body: "a & b > c"}
	htmlOut := FormatHTML(xss)
	if strings.Contains(htmlOut, "<script>") || !strings.Contains(htmlOut, "&lt;script&gt;") || !strings.Contains(htmlOut, "a &amp; b &gt; c") {
		t.Fatalf("HTML not properly escaped: %q", htmlOut)
	}

	t1, _ := ApplyKeyword(Message{Title: "告警", Body: "详情"}, "OpenSync")
	if t1 != "[OpenSync] 告警" {
		t.Fatalf("ApplyKeyword did not prefix title: %q", t1)
	}
	t2, _ := ApplyKeyword(Message{Title: "告警", Body: "来自 OpenSync"}, "OpenSync")
	if t2 != "告警" {
		t.Fatalf("ApplyKeyword should not prefix when body contains keyword: %q", t2)
	}
}

func TestClientPoolAndPostJSON(t *testing.T) {
	pool := NewClientPool(nil)
	defer pool.Close()

	base, err := pool.ClientForProxy("")
	if err != nil || base == nil {
		t.Fatalf("ClientForProxy(\"\") = (%v, %v)", base, err)
	}
	direct, err := pool.ClientForProxy("DIRECT")
	if err != nil || direct == nil {
		t.Fatalf("ClientForProxy(DIRECT) = (%v, %v)", direct, err)
	}
	direct2, err := pool.ClientForProxy("direct")
	if err != nil || direct != direct2 {
		t.Fatalf("expected direct client reuse")
	}
	proxied, err := pool.ClientForProxy("http://127.0.0.1:18080")
	if err != nil || proxied == nil {
		t.Fatalf("ClientForProxy(http) = (%v, %v)", proxied, err)
	}
	tr, ok := proxied.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("expected TLS >= 1.2 on pooled client transport")
	}
	if _, err := pool.ClientForProxy("ftp://127.0.0.1:21"); err == nil {
		t.Fatalf("expected invalid proxy scheme error")
	}
	if _, err := pool.ClientForProxy("http://user:supersecret@:8080"); err == nil || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("expected proxy error without credential leak, got %v", err)
	}

	// Verify redirects are blocked.
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/should-not-follow", http.StatusFound)
	}))
	defer redirectSrv.Close()
	code, _, err := PostJSON(context.Background(), direct, http.MethodPost, redirectSrv.URL, nil, map[string]string{"a": "b"}, 0)
	if err != nil {
		t.Fatalf("redirect response should return 302 without following, got err: %v", err)
	}
	if code != http.StatusFound {
		t.Fatalf("status = %d, want 302", code)
	}

	// Verify JSON encoding, raw []byte passthrough, and response cap.
	var gotBody string
	var gotCT string
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotCT = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat("R", 100)))
	}))
	defer echoSrv.Close()

	code, respBody, err := PostJSON(context.Background(), echoSrv.Client(), "", echoSrv.URL, nil, map[string]string{"k": "v"}, 16)
	if err != nil || code != http.StatusOK || len(respBody) != 16 {
		t.Fatalf("PostJSON JSON = (%d, len=%d, %v), want (200, 16, nil)", code, len(respBody), err)
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(gotBody), &decoded); err != nil || decoded["k"] != "v" {
		t.Fatalf("unexpected encoded body: %q (%v)", gotBody, err)
	}
	if !strings.HasPrefix(gotCT, "application/json") {
		t.Fatalf("unexpected Content-Type: %q", gotCT)
	}

	raw := []byte(`{"exact": true}`)
	_, _, err = PostJSON(context.Background(), echoSrv.Client(), http.MethodPut, echoSrv.URL, map[string]string{"Content-Type": "application/custom"}, raw, 16)
	if err != nil {
		t.Fatalf("PostJSON raw unexpected error: %v", err)
	}
	if gotBody != string(raw) || gotCT != "application/custom" {
		t.Fatalf("raw passthrough mismatch: body=%q ct=%q", gotBody, gotCT)
	}

	// Verify transport errors do not leak secret query tokens.
	secretToken := "TOP_SECRET_QUERY_TOKEN_98765"
	_, _, err = PostJSON(context.Background(), direct, http.MethodPost, "http://127.0.0.1:1/hook?access_token="+secretToken, nil, nil, 0)
	if err == nil {
		t.Fatalf("expected connection error")
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("error leaked endpoint or secret token: %v", err)
	}
}
