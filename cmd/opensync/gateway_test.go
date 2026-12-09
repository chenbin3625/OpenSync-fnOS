//go:build linux || darwin

package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatewayChecksKernelPeerBeforeHTTP(t *testing.T) {
	for _, tc := range []struct {
		name string
		uid  uint32
		pass bool
	}{
		{"matching UID", uint32(os.Geteuid()), true},
		{"different UID", uint32(os.Geteuid()) + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "fncs-gw-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			path := filepath.Join(dir, "app.sock")
			ln, err := listenGateway(path, tc.uid, -1)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0o600 {
				_ = ln.Close()
				t.Fatalf("gateway socket mode: %v, %v", info, err)
			}
			var requests atomic.Int32
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			})}
			done := make(chan struct{})
			go func() { defer close(done); _ = srv.Serve(ln) }()
			defer func() { _ = srv.Close(); <-done }()
			transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", path)
			}}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
			resp, err := client.Get("http://unix/healthz")
			if resp != nil {
				_ = resp.Body.Close()
			}
			if tc.pass && (err != nil || resp.StatusCode != http.StatusNoContent || requests.Load() != 1) {
				t.Fatalf("trusted peer: response=%v error=%v requests=%d", resp, err, requests.Load())
			}
			if !tc.pass && (err == nil || requests.Load() != 0) {
				t.Fatalf("untrusted peer reached HTTP: response=%v error=%v requests=%d", resp, err, requests.Load())
			}
		})
	}
}
