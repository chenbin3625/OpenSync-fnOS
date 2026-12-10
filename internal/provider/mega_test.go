package provider

import (
	"errors"
	"fmt"
	"testing"

	mega "github.com/t3rm1n4l/go-mega"
)

func TestClassifyMegaBusinessErrors(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		target error
	}{
		{
			name:   "expired session",
			err:    fmt.Errorf("list failed: %w", fmt.Errorf("mega authentication expired: %w", mega.ESID)),
			target: ErrAuthExpired,
		},
		{
			name:   "mfa required",
			err:    fmt.Errorf("login: %w", fmt.Errorf("mega authentication expired: %w", mega.EMFAREQUIRED)),
			target: ErrAuthExpired,
		},
		{
			name:   "business rate limit",
			err:    fmt.Errorf("list failed: %w", fmt.Errorf("mega rate limit reached: %w", mega.ERATELIMIT)),
			target: ErrRateLimited,
		},
		{
			name:   "raw session message",
			err:    errors.New("MEGA: Invalid or expired user session, please relogin"),
			target: ErrAuthExpired,
		},
		{
			name:   "raw rate message",
			err:    errors.New("MEGA: Rate limit reached"),
			target: ErrRateLimited,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if classified := ClassifyError(tc.err); !errors.Is(classified, tc.target) {
				t.Fatalf("ClassifyError(%v) = %v, want %v", tc.err, classified, tc.target)
			}
		})
	}
}
