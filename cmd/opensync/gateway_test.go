//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

func TestListenGatewayRejectsInvalidGID(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "fncs-gw-gid-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "app.sock")
	for _, gid := range []int64{-2, math.MaxUint32 + 1} {
		ln, err := listenGateway(path, uint32(os.Geteuid()), gid)
		if err == nil {
			_ = ln.Close()
			t.Fatalf("listenGateway with gid=%d succeeded, want error", gid)
		}
	}
}

func TestGatewayLogRejectedPeerRateLimited(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	l := &gatewayListener{uid: 0}
	l.logRejectedPeer(1000, nil)
	l.logRejectedPeer(1000, nil)
	l.logRejectedPeer(1001, nil)

	lines := strings.Count(buf.String(), "rejected gateway unix peer")
	if lines != 1 {
		t.Fatalf("got %d log lines, want 1: %s", lines, buf.String())
	}

	l.logMu.Lock()
	l.lastRejectLog = time.Now().Add(-gatewayRejectLogInterval - time.Second)
	l.logMu.Unlock()

	l.logRejectedPeer(1002, nil)
	out := buf.String()
	if got := strings.Count(out, "rejected gateway unix peer"); got != 2 {
		t.Fatalf("got %d log lines after interval, want 2: %s", got, out)
	}
	if !strings.Contains(out, "suppressed=2") {
		t.Fatalf("expected suppressed=2 in log output: %s", out)
	}
}
