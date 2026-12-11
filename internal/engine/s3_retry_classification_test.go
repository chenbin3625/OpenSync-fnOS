package engine

import (
	"errors"
	"fmt"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestS3NonRetryableErrorClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "quota exceeded", err: provider.ErrQuotaExceeded},
		{name: "permission denied", err: provider.ErrPermissionDenied},
		{name: "wrapped quota exceeded", err: fmt.Errorf("list bucket: %w", provider.ErrQuotaExceeded)},
		{name: "wrapped permission denied", err: fmt.Errorf("head bucket: %w", provider.ErrPermissionDenied)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if isScanRetryableError(tc.err) {
				t.Fatalf("isScanRetryableError(%v) = true, want false", tc.err)
			}
			if !isNonRetryableError(tc.err) {
				t.Fatalf("isNonRetryableError(%v) = false, want true", tc.err)
			}
		})
	}

	generic := errors.New("temporary network failure")
	if !isScanRetryableError(generic) {
		t.Fatalf("generic scan error must remain retryable")
	}
	if isNonRetryableError(generic) {
		t.Fatalf("generic executor error must remain retryable")
	}

	if isScanRetryableError(provider.ErrAuthExpired) || !isNonRetryableError(provider.ErrAuthExpired) {
		t.Fatalf("ErrAuthExpired classification changed")
	}
}
