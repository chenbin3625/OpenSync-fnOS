package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fshttp"
)

func TestValidateDropboxChunkSizeBoundaries(t *testing.T) {
	cases := []struct {
		raw     string
		wantErr bool
	}{
		{"", false},
		{"48", false},
		{"48Mi", false},
		{"48MiB", false},
		{"150Mi", false},
		{"153600Ki", false},
		{"151Mi", true},
		{"150.1Mi", true},
		{"0", true},
		{"-1Mi", true},
		{"off", true},
		{"bogus", true},
	}
	for _, tc := range cases {
		err := validateDropboxChunkSize(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Fatalf("chunk_size %q: got %v, wantErr=%t", tc.raw, err, tc.wantErr)
		}
	}
}

func TestDropboxSharedModeCapabilities(t *testing.T) {
	base := DefaultCapabilities(DriverDropbox)
	if !base.SupportsServerMove || !base.SupportsSetModTime {
		t.Fatalf("unexpected dropbox baseline capabilities: %+v", base)
	}
	cases := []struct {
		name string
		cfg  map[string]string
		root string
		want bool
	}{
		{name: "normal", cfg: map[string]string{}, root: "/Photos", want: true},
		{name: "shared_files", cfg: map[string]string{"shared_files": "true"}, root: "/Photos", want: false},
		{name: "shared_folders_empty_root", cfg: map[string]string{"shared_folders": "true"}, root: "", want: false},
		{name: "shared_folders_named_root", cfg: map[string]string{"shared_folders": "true"}, root: "/Team", want: true},
	}
	for _, tc := range cases {
		got := applyDropboxSharedModeCapabilities(base, tc.cfg, tc.root)
		if got.SupportsServerMove != tc.want || got.SupportsSetModTime != tc.want {
			t.Fatalf("%s: got move=%t modtime=%t, want %t", tc.name, got.SupportsServerMove, got.SupportsSetModTime, tc.want)
		}
	}
}

func TestClassifyDropboxAuditErrors(t *testing.T) {
	cases := []struct {
		name   string
		msg    string
		target error
	}{
		{name: "invalid_access_token", msg: "api error: invalid_access_token/", target: ErrAuthExpired},
		{name: "expired_access_token", msg: "api error: expired_access_token/", target: ErrAuthExpired},
		{name: "user_suspended", msg: "api error: user_suspended/", target: ErrAuthExpired},
		{name: "missing_scope", msg: "api error: missing_scope/", target: ErrAuthExpired},
		{name: "too_many_requests", msg: "api error: too_many_requests/", target: ErrRateLimited},
		{name: "too_many_write_operations", msg: "api error: too_many_write_operations/", target: ErrRateLimited},
		{name: "shared_mode_unsupported", msg: "not supported in shared files mode", target: ErrUnsupported},
	}
	for _, tc := range cases {
		err := ClassifyError(errors.New(tc.msg))
		if !errors.Is(err, tc.target) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.target)
		}
	}
}

func TestPacedRcloneTransportUsesActualRcloneHTTPClient(t *testing.T) {
	var (
		mu    sync.Mutex
		calls []time.Time
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls = append(calls, time.Now())
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()

	pacer := NewAdaptivePacer(1, 0)
	ctx := buildRcloneContext(context.Background(), "direct", false)
	client := fshttp.NewClient(withRcloneHTTPPacer(ctx, DriverDropbox, pacer))
	for i := 0; i < 2; i++ {
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(calls))
	}
	if gap := calls[1].Sub(calls[0]); gap < 800*time.Millisecond {
		t.Fatalf("second request was not paced: gap=%s", gap)
	}
}

func TestDropboxHTTPPacerKeepsProxySettings(t *testing.T) {
	ctx := buildRcloneContext(context.Background(), "http://127.0.0.1:7890", true)
	ctx = withRcloneHTTPPacer(ctx, DriverDropbox, NewAdaptivePacer(2, 0))
	ci := fs.GetConfig(ctx)
	if ci.HTTPProxy != "http://127.0.0.1:7890" || !ci.InsecureSkipVerify || ci.HTTPTransportWrapper == nil {
		t.Fatalf("proxy/TLS/wrapper settings were not preserved: proxy=%q insecure=%t wrapper=%v", ci.HTTPProxy, ci.InsecureSkipVerify, ci.HTTPTransportWrapper != nil)
	}
}

func TestPacedRcloneTransportRateLimitFeedback(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		wantDelay  time.Duration
	}{
		{name: "429_header", status: http.StatusTooManyRequests, retryAfter: "3", body: `{}`, wantDelay: 3 * time.Second},
		{name: "429_body", status: http.StatusTooManyRequests, body: `{"error":{"retry_after":7}}`, wantDelay: 7 * time.Second},
		{name: "409_write_conflict", status: http.StatusConflict, body: `{"error_summary":"too_many_write_operations/.."}`, wantDelay: 0},
		{name: "503_retry_after", status: http.StatusServiceUnavailable, retryAfter: "4", body: `{}`, wantDelay: 4 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			pacer := NewAdaptivePacer(10, 0)
			client := &http.Client{Transport: pacedRcloneTransport{
				base:   &http.Transport{Proxy: nil},
				driver: DriverDropbox,
				pacer:  pacer,
			}}
			resp, err := client.Get(server.URL)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil || !errors.Is(err, ErrRateLimited) {
				t.Fatalf("expected rate limit error, got resp=%v err=%v", resp, err)
			}
			var limited *RateLimitError
			if !errors.As(err, &limited) {
				t.Fatalf("expected *RateLimitError, got %T", err)
			}
			if limited.RetryAfter < tc.wantDelay {
				t.Fatalf("retry after = %s, want at least %s", limited.RetryAfter, tc.wantDelay)
			}
			if pacer.ConsecutiveRateLimits() != 1 {
				t.Fatalf("pacer did not record exactly one rate limit: %d", pacer.ConsecutiveRateLimits())
			}
		})
	}
}

func TestSharedPacerRateLimitFeedbackIsCountedOnce(t *testing.T) {
	pacer := NewAdaptivePacer(4, 0)
	first := pacer.RecordRateLimit(&RateLimitError{RetryAfter: 2 * time.Second})
	if pacer.ConsecutiveRateLimits() != 1 || pacer.CurrentQPS() != 2 {
		t.Fatalf("first feedback: consecutive=%d qps=%g", pacer.ConsecutiveRateLimits(), pacer.CurrentQPS())
	}
	_ = pacer.RecordRateLimit(fmt.Errorf("wrapped: %w", first))
	if pacer.ConsecutiveRateLimits() != 1 {
		t.Fatalf("feedback was counted twice: %d", pacer.ConsecutiveRateLimits())
	}

	long := NewAdaptivePacer(4, 0)
	long.RecordRateLimit(&RateLimitError{RetryAfter: time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := long.Wait(ctx); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected long cooldown to surface ErrRateLimited, got %v", err)
	}
}
