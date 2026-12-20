package fshttp

import (
	"context"
	"net/http"
	"testing"

	"github.com/rclone/rclone/fs"
)

func TestNewTransportBypassesSingletonForPerConnectionOverrides(t *testing.T) {
	baseCtx := context.Background()
	shared := NewTransport(baseCtx)
	if shared == nil {
		t.Fatal("expected non-nil default transport")
	}

	cases := []struct {
		name   string
		mutate func(*fs.ConfigInfo)
	}{
		{
			name:   "HTTPProxy",
			mutate: func(ci *fs.ConfigInfo) { ci.HTTPProxy = "http://127.0.0.1:8080" },
		},
		{
			name:   "InsecureSkipVerify",
			mutate: func(ci *fs.ConfigInfo) { ci.InsecureSkipVerify = true },
		},
		{
			name:   "DisableHTTP2",
			mutate: func(ci *fs.ConfigInfo) { ci.DisableHTTP2 = true },
		},
		{
			name: "HTTPTransportWrapper",
			mutate: func(ci *fs.ConfigInfo) {
				ci.HTTPTransportWrapper = func(base http.RoundTripper) http.RoundTripper { return base }
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, ci := fs.AddConfig(baseCtx)
			tc.mutate(ci)
			got := NewTransport(ctx)
			if got == shared {
				t.Fatalf("NewTransport returned singleton transport when %s was set", tc.name)
			}
		})
	}
}
