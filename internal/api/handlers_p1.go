package api

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/fn-cloudsync/fn-cloudsync/internal/engine"
	"github.com/fn-cloudsync/fn-cloudsync/internal/fnos"
	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
	"github.com/fn-cloudsync/fn-cloudsync/internal/store"
)

var errInvalidConflictPath = errors.New("invalid or unsafe conflict path")

// RegisterP1Routes wires P1 task action history and OAuth web callback routes onto mux.
func (s *Server) RegisterP1Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/tasks/{id}/actions", s.handleListTaskActions)
	mux.HandleFunc("GET /api/v1/oauth/gdrive/callback", s.handleGDriveWebCallback)
	mux.HandleFunc("GET /api/v1/oauth/onedrive/callback", s.handleOneDriveWebCallback)
}

func (s *Server) handleListTaskActions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	actions, err := s.store.ListTaskActions(r.Context(), id, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ACTIONS_LIST_FAILED", err.Error())
		return
	}
	writeData(w, http.StatusOK, actions)
}

func (s *Server) handleGDriveWebCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	q := r.URL.Query()
	oauthErr := strings.TrimSpace(q.Get("error"))
	errDesc := strings.TrimSpace(q.Get("error_description"))
	state := strings.TrimSpace(q.Get("state"))
	code := strings.TrimSpace(q.Get("code"))

	if oauthErr != "" {
		if state != "" {
			s.deleteGDriveSessionByState(state)
		}
		detail := oauthErr
		if errDesc != "" {
			detail = fmt.Sprintf("%s (%s)", oauthErr, errDesc)
		}
		renderGDriveCallbackErrorHTML(w, http.StatusBadRequest, "Google Drive 授权未完成", detail)
		return
	}

	if state == "" || code == "" {
		renderGDriveCallbackErrorHTML(w, http.StatusBadRequest, "回调参数缺失", "缺少必要的 state 或 code 参数，请返回配置页重新发起授权。")
		return
	}

	matchedSID, sess, ok := s.lookupGDriveSessionByState(state)
	if !ok {
		renderGDriveCallbackErrorHTML(w, http.StatusBadRequest, "授权会话无效或已过期", "未找到对应的 Google Drive OAuth 会话，或会话已超时，请返回网盘管理页重新发起授权。")
		return
	}

	proxyURL := s.resolveProxy(r.Context(), "")
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		renderGDriveCallbackErrorHTML(w, http.StatusBadRequest, "全局代理配置无效", err.Error())
		return
	}

	tok, err := provider.ExchangeAuthCode(r.Context(), httpClient, sess.ClientID, sess.ClientSecret, code, sess.Verifier, sess.RedirectURI)
	if err != nil {
		renderGDriveCallbackErrorHTML(w, http.StatusBadGateway, "交换 Google Drive 令牌失败", err.Error())
		return
	}

	s.oauthSessions.mu.Lock()
	delete(s.oauthSessions.gdrive, matchedSID)
	s.oauthSessions.mu.Unlock()

	rawToken, err := json.Marshal(tok)
	if err != nil {
		renderGDriveCallbackErrorHTML(w, http.StatusInternalServerError, "令牌序列化失败", err.Error())
		return
	}
	tokenJSON := string(rawToken)
	renderGDriveCallbackSuccessHTML(w, tokenJSON)
}

func (s *Server) handleOneDriveWebCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	q := r.URL.Query()
	oauthErr := strings.TrimSpace(q.Get("error"))
	errDesc := strings.TrimSpace(q.Get("error_description"))
	state := strings.TrimSpace(q.Get("state"))
	code := strings.TrimSpace(q.Get("code"))

	if oauthErr != "" {
		if state != "" {
			s.deleteOneDrivePKCESessionByState(state)
		}
		detail := oauthErr
		if errDesc != "" {
			detail = fmt.Sprintf("%s (%s)", oauthErr, errDesc)
		}
		renderOAuthCallbackErrorHTML(w, http.StatusBadRequest, "OneDrive 授权未完成", detail, "fn-cloudsync:onedrive-error")
		return
	}

	if state == "" || code == "" {
		renderOAuthCallbackErrorHTML(w, http.StatusBadRequest, "回调参数缺失", "缺少必要的 state 或 code 参数，请返回配置页重新发起授权。", "fn-cloudsync:onedrive-error")
		return
	}

	matchedSID, sess, ok := s.lookupOneDrivePKCESessionByState(state)
	if !ok {
		renderOAuthCallbackErrorHTML(w, http.StatusBadRequest, "授权会话无效或已过期", "未找到对应的 OneDrive OAuth 会话，或会话已超时，请返回网盘管理页重新发起授权。", "fn-cloudsync:onedrive-error")
		return
	}

	proxyURL := s.resolveProxy(r.Context(), sess.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		renderOAuthCallbackErrorHTML(w, http.StatusBadRequest, "代理配置无效", err.Error(), "fn-cloudsync:onedrive-error")
		return
	}

	tok, err := provider.ExchangeOneDriveAuthCode(
		r.Context(),
		httpClient,
		sess.Region,
		sess.TenantID,
		sess.ClientID,
		sess.ClientSecret,
		code,
		sess.Verifier,
		sess.RedirectURI,
	)
	if err != nil {
		renderOAuthCallbackErrorHTML(w, http.StatusBadGateway, "交换 OneDrive 令牌失败", err.Error(), "fn-cloudsync:onedrive-error")
		return
	}

	s.oauthSessions.mu.Lock()
	delete(s.oauthSessions.onedrivePKCE, matchedSID)
	s.oauthSessions.mu.Unlock()

	rawToken, err := json.Marshal(tok)
	if err != nil {
		renderOAuthCallbackErrorHTML(w, http.StatusInternalServerError, "令牌序列化失败", err.Error(), "fn-cloudsync:onedrive-error")
		return
	}

	payload := map[string]any{
		"type":       "fn-cloudsync:onedrive-token",
		"token_json": string(rawToken),
	}
	if !tok.Expiry.IsZero() {
		payload["expiry"] = tok.Expiry.UTC().Format(time.RFC3339)
	}
	if driveInfo, derr := provider.DiscoverOneDriveDrive(r.Context(), httpClient, sess.Region, "", tok.AccessToken); derr == nil && driveInfo != nil {
		payload["drive_id"] = driveInfo.DriveID
		payload["drive_type"] = driveInfo.DriveType
		if driveInfo.DriveName != "" {
			payload["drive_name"] = driveInfo.DriveName
		}
		if driveInfo.OwnerName != "" {
			payload["owner_name"] = driveInfo.OwnerName
		}
		if driveInfo.TotalBytes > 0 {
			payload["used_bytes"] = driveInfo.UsedBytes
			payload["total_bytes"] = driveInfo.TotalBytes
		}
	}

	renderOneDriveCallbackSuccessHTML(w, string(rawToken), payload)
}

func (s *Server) lookupOneDrivePKCESessionByState(state string) (string, oneDrivePKCESession, bool) {
	now := time.Now()
	s.oauthSessions.mu.Lock()
	defer s.oauthSessions.mu.Unlock()
	s.oauthSessions.pruneLocked(now)
	for sid, sess := range s.oauthSessions.onedrivePKCE {
		if sess.State == state {
			if now.After(sess.ExpiresAt) {
				delete(s.oauthSessions.onedrivePKCE, sid)
				return "", oneDrivePKCESession{}, false
			}
			return sid, sess, true
		}
	}
	return "", oneDrivePKCESession{}, false
}

func (s *Server) deleteOneDrivePKCESessionByState(state string) {
	s.oauthSessions.mu.Lock()
	defer s.oauthSessions.mu.Unlock()
	for sid, sess := range s.oauthSessions.onedrivePKCE {
		if sess.State == state {
			delete(s.oauthSessions.onedrivePKCE, sid)
		}
	}
}

func (s *Server) lookupGDriveSessionByState(state string) (string, gdrivePKCESession, bool) {
	now := time.Now()
	s.oauthSessions.mu.Lock()
	defer s.oauthSessions.mu.Unlock()
	s.oauthSessions.pruneLocked(now)
	for sid, sess := range s.oauthSessions.gdrive {
		if sess.State == state {
			if now.After(sess.ExpiresAt) {
				delete(s.oauthSessions.gdrive, sid)
				return "", gdrivePKCESession{}, false
			}
			return sid, sess, true
		}
	}
	return "", gdrivePKCESession{}, false
}

func (s *Server) deleteGDriveSessionByState(state string) {
	s.oauthSessions.mu.Lock()
	defer s.oauthSessions.mu.Unlock()
	for sid, sess := range s.oauthSessions.gdrive {
		if sess.State == state {
			delete(s.oauthSessions.gdrive, sid)
		}
	}
}

func renderGDriveCallbackErrorHTML(w http.ResponseWriter, status int, title, detail string) {
	renderOAuthCallbackErrorHTML(w, status, title, detail, "fn-cloudsync:gdrive-error")
}

func renderOAuthCallbackErrorHTML(w http.ResponseWriter, status int, title, detail, eventType string) {
	errJS, _ := json.Marshal(detail)
	typeJS, _ := json.Marshal(eventType)
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>%s - fn-cloudsync</title>
<style>
  body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#f5f7fa;color:#1f2329;margin:0;padding:32px 16px;display:flex;justify-content:center;align-items:center;min-height:100vh;box-sizing:border-box;}
  .card{background:#fff;border-radius:12px;box-shadow:0 6px 24px rgba(0,0,0,.08);max-width:520px;width:100%%;padding:28px;}
  .badge{display:inline-block;padding:4px 10px;border-radius:999px;font-size:12px;font-weight:600;background:#fff1f0;color:#cf1322;margin-bottom:12px;}
  h1{font-size:20px;margin:0 0 12px;}
  p{font-size:14px;line-height:1.6;color:#4e5969;margin:0 0 20px;word-break:break-word;}
  button{background:#165dff;color:#fff;border:none;border-radius:6px;padding:8px 16px;font-size:14px;cursor:pointer;}
</style>
</head>
<body>
  <div class="card">
    <div class="badge">授权失败</div>
    <h1>%s</h1>
    <p>%s</p>
    <button type="button" onclick="window.close()">关闭窗口</button>
  </div>
  <script>
  (function () {
    const type = %s;
    const error = %s;
    try {
      window.opener?.postMessage({ type, error }, window.location.origin);
    } catch (e) {}
  })();
  </script>
</body>
</html>`, html.EscapeString(title), html.EscapeString(title), html.EscapeString(detail), string(typeJS), string(errJS))
}

func renderOneDriveCallbackSuccessHTML(w http.ResponseWriter, tokenJSON string, messagePayload map[string]any) {
	tokenJS, _ := json.Marshal(tokenJSON)
	payloadJS, _ := json.Marshal(messagePayload)
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>OneDrive 授权成功 - fn-cloudsync</title>
<style>
  body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#f5f7fa;color:#1f2329;margin:0;padding:32px 16px;display:flex;justify-content:center;align-items:center;min-height:100vh;box-sizing:border-box;}
  .card{background:#fff;border-radius:12px;box-shadow:0 6px 24px rgba(0,0,0,.08);max-width:560px;width:100%%;padding:28px;}
  .badge{display:inline-block;padding:4px 10px;border-radius:999px;font-size:12px;font-weight:600;background:#e8ffea;color:#009a29;margin-bottom:12px;}
  h1{font-size:20px;margin:0 0 10px;}
  p{font-size:14px;line-height:1.6;color:#4e5969;margin:0 0 14px;}
  textarea{width:100%%;height:120px;box-sizing:border-box;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px;padding:10px;border:1px solid #d9d9d9;border-radius:8px;background:#fafafa;color:#1f2329;resize:vertical;}
  .actions{display:flex;gap:10px;margin-top:14px;align-items:center;}
  button{background:#165dff;color:#fff;border:none;border-radius:6px;padding:8px 16px;font-size:14px;cursor:pointer;}
  button.secondary{background:#f2f3f5;color:#1f2329;}
  #copy-tip{font-size:13px;color:#009a29;}
</style>
</head>
<body>
  <div class="card">
    <div class="badge">授权成功</div>
    <h1>OneDrive 已完成授权</h1>
    <p>授权令牌与 Drive 信息已自动回传至原配置窗口。如原窗口未自动填充，可点击下方按钮复制令牌 JSON 并手动粘贴：</p>
    <textarea id="token-json" readonly>%s</textarea>
    <div class="actions">
      <button type="button" onclick="copyToken()">复制令牌 JSON</button>
      <button type="button" class="secondary" onclick="window.close()">关闭窗口</button>
      <span id="copy-tip"></span>
    </div>
  </div>
  <script>
  (function () {
    const token_json = %s;
    const payload = %s;
    try {
      window.opener?.postMessage(payload, window.location.origin);
    } catch (e) {}
    window.copyToken = function () {
      const el = document.getElementById('token-json');
      const tip = document.getElementById('copy-tip');
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(token_json).then(function () {
          tip.textContent = '已复制';
        }).catch(function () {
          el.select();
          document.execCommand('copy');
          tip.textContent = '已复制';
        });
      } else {
        el.select();
        document.execCommand('copy');
        tip.textContent = '已复制';
      }
    };
  })();
  </script>
</body>
</html>`, html.EscapeString(tokenJSON), string(tokenJS), string(payloadJS))
}

func renderGDriveCallbackSuccessHTML(w http.ResponseWriter, tokenJSON string) {
	tokenJS, _ := json.Marshal(tokenJSON)
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Google Drive 授权成功 - fn-cloudsync</title>
<style>
  body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#f5f7fa;color:#1f2329;margin:0;padding:32px 16px;display:flex;justify-content:center;align-items:center;min-height:100vh;box-sizing:border-box;}
  .card{background:#fff;border-radius:12px;box-shadow:0 6px 24px rgba(0,0,0,.08);max-width:560px;width:100%%;padding:28px;}
  .badge{display:inline-block;padding:4px 10px;border-radius:999px;font-size:12px;font-weight:600;background:#e8ffea;color:#009a29;margin-bottom:12px;}
  h1{font-size:20px;margin:0 0 10px;}
  p{font-size:14px;line-height:1.6;color:#4e5969;margin:0 0 14px;}
  textarea{width:100%%;height:120px;box-sizing:border-box;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px;padding:10px;border:1px solid #d9d9d9;border-radius:8px;background:#fafafa;color:#1f2329;resize:vertical;}
  .actions{display:flex;gap:10px;margin-top:14px;align-items:center;}
  button{background:#165dff;color:#fff;border:none;border-radius:6px;padding:8px 16px;font-size:14px;cursor:pointer;}
  button.secondary{background:#f2f3f5;color:#1f2329;}
  #copy-tip{font-size:13px;color:#009a29;}
</style>
</head>
<body>
  <div class="card">
    <div class="badge">授权成功</div>
    <h1>Google Drive 已完成授权</h1>
    <p>授权令牌已自动回传至原配置窗口。如原窗口未自动填充，可点击下方按钮复制令牌 JSON 并手动粘贴：</p>
    <textarea id="token-json" readonly>%s</textarea>
    <div class="actions">
      <button type="button" onclick="copyToken()">复制令牌 JSON</button>
      <button type="button" class="secondary" onclick="window.close()">关闭窗口</button>
      <span id="copy-tip"></span>
    </div>
  </div>
  <script>
  (function () {
    const token_json = %s;
    try {
      window.opener?.postMessage({ type: 'fn-cloudsync:gdrive-token', token_json }, window.location.origin);
    } catch (e) {}
    window.copyToken = function () {
      const el = document.getElementById('token-json');
      const tip = document.getElementById('copy-tip');
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(token_json).then(function () {
          tip.textContent = '已复制';
        }).catch(function () {
          el.select();
          document.execCommand('copy');
          tip.textContent = '已复制';
        });
      } else {
        el.select();
        document.execCommand('copy');
        tip.textContent = '已复制';
      }
    };
  })();
  </script>
</body>
</html>`, html.EscapeString(tokenJSON), string(tokenJS))
}

// resolveConflictFiles reports whether the restored directory needs a follow-up scan.
func (s *Server) resolveConflictFiles(ctx context.Context, c store.ConflictRecord, action string) (bool, error) {
	task, err := s.store.GetTask(ctx, c.TaskID)
	if err != nil {
		return false, fmt.Errorf("load task %s: %w", c.TaskID, err)
	}
	current, err := s.store.GetConflict(ctx, c.ID)
	if err != nil {
		return false, fmt.Errorf("reload conflict %s: %w", c.ID, err)
	}
	if current.TaskID != c.TaskID || current.Status != "resolving" {
		return false, fmt.Errorf("此冲突记录已关闭或已失效: %w", errInvalidConflictPath)
	}

	validRoot, err := s.fnosMgr.ValidatePath(task.LocalPath)
	if err != nil {
		return false, fmt.Errorf("validate task local path: %w", err)
	}
	localRoot, err := os.OpenRoot(validRoot)
	if err != nil {
		return false, fmt.Errorf("open task local root: %w", err)
	}
	defer localRoot.Close()
	revalidatedRoot, err := s.fnosMgr.ValidatePath(validRoot)
	if err != nil || filepath.Clean(revalidatedRoot) != filepath.Clean(validRoot) {
		if err == nil {
			err = fnos.ErrPathNotAuthorized
		}
		return false, fmt.Errorf("revalidate task local root: %w", err)
	}

	relClean, _, err := resolveSafePathWithinRoot(validRoot, current.RelPath)
	if err != nil {
		return false, fmt.Errorf("rel_path %q: %w", current.RelPath, err)
	}
	copyClean, _, err := resolveSafePathWithinRoot(validRoot, current.ConflictCopyPath)
	if err != nil {
		return false, fmt.Errorf("conflict_copy_path %q: %w", current.ConflictCopyPath, err)
	}

	opCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	commitBaseline := func(upserts []store.TreeBaselineRow, deletes []string) error {
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelCommit()
		return s.store.BatchUpdateBaseline(commitCtx, task.ID, upserts, deletes)
	}

	switch action {
	case "delete_copy", "keep_remote":
		if copyClean == "" {
			return false, nil
		}
		rem, err := s.store.GetRemote(opCtx, s.cipher, task.RemoteID)
		if err != nil {
			return false, fmt.Errorf("load remote %s: %w", task.RemoteID, err)
		}
		backend, err := s.openRemoteBackend(opCtx, rem, task.RemotePath)
		if err != nil {
			return false, fmt.Errorf("open remote backend: %w", err)
		}
		defer backend.Close()

		if err := backend.Delete(opCtx, copyClean); err != nil && !errors.Is(err, provider.ErrNotFound) {
			return false, fmt.Errorf("delete remote conflict copy %q: %w", copyClean, err)
		}
		if err := localRoot.RemoveAll(filepath.FromSlash(copyClean)); err != nil {
			return false, fmt.Errorf("remove local conflict copy %q: %w", copyClean, err)
		}
		if err := commitBaseline(nil, []string{copyClean}); err != nil {
			return false, fmt.Errorf("update baseline after deleting conflict copy: %w", err)
		}
		return false, nil

	case "keep_local":
		if relClean == "" {
			return false, fmt.Errorf("rel_path is empty: %w", errInvalidConflictPath)
		}
		if err := opCtx.Err(); err != nil {
			return false, err
		}

		// 1. If local conflict copy exists, atomically replace local rel_path with it.
		if copyClean != "" {
			if _, statErr := localRoot.Lstat(filepath.FromSlash(copyClean)); statErr == nil {
				if err := replacePathAtomically(localRoot, copyClean, relClean); err != nil {
					return false, fmt.Errorf("restore local conflict copy %q -> %q: %w", copyClean, relClean, err)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return false, fmt.Errorf("stat local conflict copy %q: %w", copyClean, statErr)
			}
		}

		// 2. Open remote backend and delete remote conflict copy (ignoring ErrNotFound).
		rem, err := s.store.GetRemote(opCtx, s.cipher, task.RemoteID)
		if err != nil {
			return false, fmt.Errorf("load remote %s: %w", task.RemoteID, err)
		}
		backend, err := s.openRemoteBackend(opCtx, rem, task.RemotePath)
		if err != nil {
			return false, fmt.Errorf("open remote backend: %w", err)
		}
		defer backend.Close()

		var baselineDeletes []string
		if copyClean != "" {
			if err := backend.Delete(opCtx, copyClean); err != nil && !errors.Is(err, provider.ErrNotFound) {
				return false, fmt.Errorf("delete remote conflict copy %q: %w", copyClean, err)
			}
			baselineDeletes = append(baselineDeletes, copyClean)
		}

		// 3. Upload restored local rel_path to remote and update tree_baseline cleanly.
		fi, err := localRoot.Lstat(filepath.FromSlash(relClean))
		if err != nil {
			return false, fmt.Errorf("stat restored local path %q: %w", relClean, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("restored local path %q is a symlink: %w", relClean, errInvalidConflictPath)
		}

		if fi.IsDir() {
			if _, err := backend.Mkdir(opCtx, relClean); err != nil {
				return false, fmt.Errorf("mkdir remote %q: %w", relClean, err)
			}
			if len(baselineDeletes) > 0 {
				if err := commitBaseline(nil, baselineDeletes); err != nil {
					return false, fmt.Errorf("commit baseline after keep_local directory: %w", err)
				}
			}
			return true, nil
		}

		baseRow, err := uploadLocalConflictWinner(opCtx, localRoot, backend, rem.CryptEnabled, task.ID, relClean, fi)
		if err != nil {
			return false, fmt.Errorf("upload restored local %q: %w", relClean, err)
		}
		if err := commitBaseline([]store.TreeBaselineRow{baseRow}, baselineDeletes); err != nil {
			return false, fmt.Errorf("commit baseline after keep_local: %w", err)
		}
		return false, nil

	default:
		return false, fmt.Errorf("unsupported conflict resolution action: %s", action)
	}
}

func resolveSafePathWithinRoot(validRoot, rawRel string) (string, string, error) {
	if rawRel == "" {
		return "", "", nil
	}
	if !provider.ValidRelativePath(rawRel) {
		return "", "", fmt.Errorf("invalid relative path: %w", errInvalidConflictPath)
	}
	cleanRel := rawRel

	cleanRoot := filepath.Clean(validRoot)
	absPath := filepath.Join(cleanRoot, filepath.FromSlash(cleanRel))
	relCheck, err := filepath.Rel(cleanRoot, absPath)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path escapes task root: %w", errInvalidConflictPath)
	}

	// Verify existing path segments and symlinks never escape validRoot.
	realRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		realRoot = cleanRoot
	}
	for probe := absPath; probe != cleanRoot && probe != filepath.Dir(probe); probe = filepath.Dir(probe) {
		if _, lerr := os.Lstat(probe); lerr == nil {
			resolved, rerr := filepath.EvalSymlinks(probe)
			if rerr != nil {
				return "", "", fmt.Errorf("resolve symlink %q: %w", cleanRel, errInvalidConflictPath)
			}
			relReal, rerr := filepath.Rel(realRoot, resolved)
			if rerr != nil || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
				return "", "", fmt.Errorf("symlink escapes task root: %w", errInvalidConflictPath)
			}
			break
		}
	}

	return cleanRel, absPath, nil
}

func replacePathAtomically(root *os.Root, src, dst string) error {
	srcName := filepath.FromSlash(src)
	dstName := filepath.FromSlash(dst)
	srcInfo, err := root.Lstat(srcName)
	if err != nil {
		return err
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refuse to replace using symlink: %w", errInvalidConflictPath)
	}
	if err := root.MkdirAll(filepath.Dir(dstName), 0o755); err != nil {
		return err
	}
	if dstInfo, dstErr := root.Lstat(dstName); dstErr == nil {
		if dstInfo.IsDir() {
			if err := root.RemoveAll(dstName); err != nil {
				return err
			}
		}
	}
	if err := root.Rename(srcName, dstName); err == nil {
		return nil
	} else if srcInfo.IsDir() {
		return err
	}

	// Cross-device fallback: atomic copy to temp file in dst directory + rename + remove src.
	in, err := root.Open(srcName)
	if err != nil {
		return err
	}
	defer in.Close()

	tmpName := filepath.Join(filepath.Dir(dstName), engine.TempPrefix+ulid.Make().String())
	out, err := root.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, srcInfo.Mode().Perm())
	if err != nil {
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = root.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = root.Chtimes(tmpName, srcInfo.ModTime(), srcInfo.ModTime())
	if err := root.Rename(tmpName, dstName); err != nil {
		return err
	}
	cleanupTmp = false
	return root.Remove(srcName)
}

func uploadLocalConflictWinner(
	ctx context.Context,
	root *os.Root,
	backend provider.Backend,
	cryptEnabled bool,
	taskID, relPath string,
	fi os.FileInfo,
) (store.TreeBaselineRow, error) {
	f, err := root.Open(filepath.FromSlash(relPath))
	if err != nil {
		return store.TreeBaselineRow{}, err
	}
	defer f.Close()

	caps := backend.Capabilities()
	var reader io.Reader = f
	var hasher hash.Hash
	var localHashAlgo string
	switch caps.PreferredHash {
	case provider.HashMD5:
		hasher = md5.New()
		localHashAlgo = string(provider.HashMD5)
	case provider.HashSHA1:
		hasher = sha1.New()
		localHashAlgo = string(provider.HashSHA1)
	}
	if hasher != nil {
		reader = io.TeeReader(f, hasher)
	}

	modTime := fi.ModTime()
	size := fi.Size()
	remEntry, err := backend.Put(ctx, relPath, reader, size, modTime)
	if err != nil {
		return store.TreeBaselineRow{}, err
	}

	// Query authoritative remote metadata (real remote mtime, ETag, and ciphertext size for crypt).
	if stEntry, stErr := backend.Stat(ctx, relPath); stErr == nil {
		remEntry = stEntry
	} else if errors.Is(stErr, provider.ErrAuthExpired) {
		return store.TreeBaselineRow{}, stErr
	}

	var localHash string
	if hasher != nil {
		localHash = hex.EncodeToString(hasher.Sum(nil))
	}
	remSize := remEntry.Size
	if remSize == 0 && !cryptEnabled {
		remSize = size
	}
	var remModNs int64
	if !remEntry.ModTime.IsZero() {
		remModNs = remEntry.ModTime.UnixNano()
	}
	remHashAlgo := string(remEntry.HashAlgo)
	if remHashAlgo == string(provider.HashNone) {
		remHashAlgo = ""
	}

	return store.TreeBaselineRow{
		TaskID:          taskID,
		RelPath:         relPath,
		ParentPath:      engine.ParentPath(relPath),
		EntryType:       string(engine.EntryFile),
		Size:            size,
		LocalModTimeNs:  modTime.UnixNano(),
		LocalHashAlgo:   localHashAlgo,
		LocalHash:       localHash,
		RemoteID:        remEntry.RemoteID,
		RemoteSize:      remSize,
		RemoteModTimeNs: remModNs,
		RemoteHashAlgo:  remHashAlgo,
		RemoteHash:      remEntry.Hash,
		RemoteETag:      remEntry.ETag,
		SyncedAt:        time.Now().Unix(),
	}, nil
}
