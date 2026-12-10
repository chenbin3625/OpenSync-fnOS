package api

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestVerifySystemPasswordRejectsUnknownUser(t *testing.T) {
	found := false
	for _, p := range unixChkpwdPaths {
		if _, err := os.Stat(p); err == nil {
			found = true
		}
	}
	if !found {
		t.Skip("unix_chkpwd not installed")
	}
	err := verifySystemPassword(t.Context(), "opensync_no_such_user_zz", "whatever")
	if !errors.Is(err, errAdminPasswordInvalid) {
		t.Fatalf("verifySystemPassword(unknown user) = %v, want errAdminPasswordInvalid", err)
	}
}

func TestAdminPasswordGuardLocksAfterFailures(t *testing.T) {
	var g adminPasswordGuard
	now := time.Unix(1_700_000_000, 0)
	for i := 0; i < adminPasswordMaxFailures-1; i++ {
		g.record(now, false)
	}
	if g.lockedFor(now) != 0 {
		t.Fatal("guard locked too early")
	}
	g.record(now, false)
	if g.lockedFor(now) != adminPasswordLockDuration {
		t.Fatalf("lockedFor = %v", g.lockedFor(now))
	}
	if g.lockedFor(now.Add(adminPasswordLockDuration)) != 0 {
		t.Fatal("guard did not unlock")
	}
	g.record(now, false)
	g.record(now, true)
	if g.failures != 0 {
		t.Fatal("success did not reset failures")
	}
}
