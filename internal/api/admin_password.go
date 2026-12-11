package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	errAdminPasswordInvalid     = errors.New("admin password invalid")
	errAdminPasswordUnavailable = errors.New("system password verification unavailable")
)

// adminPasswordVerifier checks the system password of username.
type adminPasswordVerifier func(ctx context.Context, username, password string) error

const (
	adminPasswordMaxBytes      = 512 // unix_chkpwd MAXPASS
	adminPasswordMaxFailures   = 5
	adminPasswordLockDuration  = time.Minute
	adminPasswordVerifyTimeout = 10 * time.Second
)

var (
	unixChkpwdPaths      = []string{"/usr/sbin/unix_chkpwd", "/sbin/unix_chkpwd"}
	systemUsernameRegexp = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,63}$`)
)

// verifySystemPassword validates a fnOS (Debian) account password through PAM's
// unix_chkpwd helper. OpenSync runs as root, so the helper may check any user.
func verifySystemPassword(ctx context.Context, username, password string) error {
	helper := ""
	for _, candidate := range unixChkpwdPaths {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			helper = candidate
			break
		}
	}
	if helper == "" {
		return fmt.Errorf("%w: unix_chkpwd not found", errAdminPasswordUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, adminPasswordVerifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, helper, username, "nonull")
	cmd.Stdin = bytes.NewReader(append([]byte(password), 0))
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && ctx.Err() == nil {
		switch exitErr.ExitCode() {
		case 7, 9, 10: // PAM_AUTH_ERR, PAM_AUTHINFO_UNAVAIL, PAM_USER_UNKNOWN
			return errAdminPasswordInvalid
		}
	}
	return fmt.Errorf("%w: %v", errAdminPasswordUnavailable, err)
}

// adminPasswordGuard throttles repeated wrong admin passwords.
type adminPasswordGuard struct {
	mu          sync.Mutex
	failures    int
	lockedUntil time.Time
}

func (g *adminPasswordGuard) lockedFor(now time.Time) time.Duration {
	if now.Before(g.lockedUntil) {
		return g.lockedUntil.Sub(now)
	}
	return 0
}

func (g *adminPasswordGuard) record(now time.Time, ok bool) {
	if ok {
		g.failures = 0
		g.lockedUntil = time.Time{}
		return
	}
	g.failures++
	if g.failures >= adminPasswordMaxFailures {
		g.failures = 0
		g.lockedUntil = now.Add(adminPasswordLockDuration)
	}
}

// requestUsername returns the fnOS account behind the request. In dev mode
// without gateway headers it falls back to the account running OpenSync.
func (s *Server) requestUsername(r *http.Request) string {
	if name := strings.TrimSpace(r.Header.Get("X-Trim-Username")); name != "" {
		return name
	}
	if s.devMode && s.verifyAdminPassword != nil {
		if u, err := user.Current(); err == nil {
			return u.Username
		}
	}
	return ""
}

// confirmAdminPassword re-authenticates the current fnOS administrator and
// writes the error response itself when it returns false.
func (s *Server) confirmAdminPassword(w http.ResponseWriter, r *http.Request, password string) bool {
	if password == "" {
		writeError(w, http.StatusBadRequest, "ADMIN_PASSWORD_REQUIRED", "请输入 fnOS 管理员密码")
		return false
	}
	if len(password) > adminPasswordMaxBytes || strings.ContainsRune(password, 0) {
		writeError(w, http.StatusForbidden, "ADMIN_PASSWORD_INVALID", "管理员密码错误")
		return false
	}
	verify := s.verifyAdminPassword
	if verify == nil {
		if s.devMode {
			writeError(w, http.StatusServiceUnavailable, "ADMIN_PASSWORD_UNAVAILABLE", "请通过 fnOS 桌面访问 OpenSync 完成管理员密码验证")
			return false
		}
		verify = verifySystemPassword
	}
	username := s.requestUsername(r)
	if !systemUsernameRegexp.MatchString(username) {
		writeError(w, http.StatusBadRequest, "ADMIN_USER_UNKNOWN", "无法识别当前 fnOS 管理员账号，请从 fnOS 桌面重新打开 OpenSync")
		return false
	}
	guard := &s.adminPasswordGuard
	if !guard.mu.TryLock() {
		writeError(w, http.StatusTooManyRequests, "ADMIN_PASSWORD_BUSY", "正在验证管理员密码，请稍后重试")
		return false
	}
	defer guard.mu.Unlock()
	if wait := guard.lockedFor(time.Now()); wait > 0 {
		writeError(w, http.StatusTooManyRequests, "ADMIN_PASSWORD_LOCKED",
			fmt.Sprintf("密码错误次数过多，请 %d 秒后重试", int(wait.Seconds())+1))
		return false
	}
	err := verify(r.Context(), username, password)
	switch {
	case err == nil:
		guard.record(time.Now(), true)
		return true
	case errors.Is(err, errAdminPasswordInvalid):
		guard.record(time.Now(), false)
		writeError(w, http.StatusForbidden, "ADMIN_PASSWORD_INVALID", "管理员密码错误")
	default:
		writeError(w, http.StatusServiceUnavailable, "ADMIN_PASSWORD_UNAVAILABLE", "系统密码校验不可用："+err.Error())
	}
	return false
}
