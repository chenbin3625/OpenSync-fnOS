package api

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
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

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

var errInvalidConflictPath = errors.New("invalid or unsafe conflict path")
var errConflictVersionChanged = errors.New("冲突文件版本已变化")
var errConflictModeForbidden = errors.New("当前同步模式不允许该冲突处理动作")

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
		renderOAuthCallbackErrorHTML(w, http.StatusBadRequest, "OneDrive 授权未完成", detail, "opensync:onedrive-error")
		return
	}

	if state == "" || code == "" {
		renderOAuthCallbackErrorHTML(w, http.StatusBadRequest, "回调参数缺失", "缺少必要的 state 或 code 参数，请返回配置页重新发起授权。", "opensync:onedrive-error")
		return
	}

	matchedSID, sess, ok := s.lookupOneDrivePKCESessionByState(state)
	if !ok {
		renderOAuthCallbackErrorHTML(w, http.StatusBadRequest, "授权会话无效或已过期", "未找到对应的 OneDrive OAuth 会话，或会话已超时，请返回网盘管理页重新发起授权。", "opensync:onedrive-error")
		return
	}

	proxyURL := s.resolveProxy(r.Context(), sess.ProxyURL)
	httpClient, err := provider.NewHTTPClient(proxyURL, false, 20*time.Second)
	if err != nil {
		renderOAuthCallbackErrorHTML(w, http.StatusBadRequest, "代理配置无效", err.Error(), "opensync:onedrive-error")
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
		renderOAuthCallbackErrorHTML(w, http.StatusBadGateway, "交换 OneDrive 令牌失败", err.Error(), "opensync:onedrive-error")
		return
	}

	s.oauthSessions.mu.Lock()
	delete(s.oauthSessions.onedrivePKCE, matchedSID)
	s.oauthSessions.mu.Unlock()

	rawToken, err := json.Marshal(tok)
	if err != nil {
		renderOAuthCallbackErrorHTML(w, http.StatusInternalServerError, "令牌序列化失败", err.Error(), "opensync:onedrive-error")
		return
	}

	payload := map[string]any{
		"type":       "opensync:onedrive-token",
		"token_json": string(rawToken),
	}
	if !tok.Expiry.IsZero() {
		payload["expiry"] = tok.Expiry.UTC().Format(time.RFC3339)
	}
	addOneDriveDriveInfo(r.Context(), httpClient, sess.Region, sess.DriveID, tok.AccessToken, payload)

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
	renderOAuthCallbackErrorHTML(w, status, title, detail, "opensync:gdrive-error")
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
<title>%s - opensync</title>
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
<title>OneDrive 授权成功 - opensync</title>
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
<title>Google Drive 授权成功 - opensync</title>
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
      window.opener?.postMessage({ type: 'opensync:gdrive-token', token_json }, window.location.origin);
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
	runtime, err := s.store.GetTaskRuntime(ctx, c.TaskID)
	if err != nil {
		return false, fmt.Errorf("load task %s: %w", c.TaskID, err)
	}
	task := runtime.Task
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
	rootInfo, err := localRoot.Stat(".")
	if err != nil {
		return false, err
	}
	currentRootInfo, err := os.Lstat(validRoot)
	if err != nil || !os.SameFile(rootInfo, currentRootInfo) {
		return false, fmt.Errorf("%w: 本地同步根目录已更换", errConflictVersionChanged)
	}
	if err := s.reconcileTaskLocalRoot(ctx, runtime, localRoot); err != nil {
		if errors.Is(err, engine.ErrLocalRootReplaced) {
			return false, fmt.Errorf("%w: 本地同步根目录已更换", errConflictVersionChanged)
		}
		return false, err
	}
	// The rebind may have rewritten the stored device numbers of this conflict.
	if current, err = s.store.GetConflict(ctx, c.ID); err != nil {
		return false, fmt.Errorf("reload conflict %s: %w", c.ID, err)
	}

	relClean, _, err := resolveSafePathWithinRoot(validRoot, current.RelPath)
	if err != nil {
		return false, fmt.Errorf("rel_path %q: %w", current.RelPath, err)
	}
	copyClean, _, err := resolveSafePathWithinRoot(validRoot, current.ConflictCopyPath)
	if err != nil {
		return false, fmt.Errorf("conflict_copy_path %q: %w", current.ConflictCopyPath, err)
	}
	downloadWinner := copyClean == "" && action == "keep_remote" && current.ResolutionApplied == "skipped"
	mode := engine.SyncMode(task.Mode)
	isUploadMode := mode == engine.ModeUploadOnly || mode == engine.ModeMirrorUpload
	if isUploadMode && (action != "keep_local" || copyClean != "") {
		return false, fmt.Errorf("%w: 上传模式不允许修改或删除本地文件", errConflictModeForbidden)
	}
	if mode.IsDownload() && action == "keep_local" {
		return false, fmt.Errorf("%w: 下载模式不允许修改远端文件", errConflictModeForbidden)
	}
	if copyClean == "" && action != "keep_local" && !downloadWinner {
		return false, nil
	}
	if relClean == "" || relClean == copyClean {
		return false, fmt.Errorf("invalid main or copy path: %w", errInvalidConflictPath)
	}

	var versions struct {
		Copy   *store.TreeBaselineRow `json:"copy"`
		Main   *store.TreeBaselineRow `json:"main"`
		Winner *store.TreeBaselineRow `json:"winner"`
	}
	if err := json.Unmarshal([]byte(current.FileVersionsJSON), &versions); err != nil {
		return false, fmt.Errorf("decode conflict versions: %w", err)
	}
	if versions.Winner != nil && action != "keep_local" {
		return false, fmt.Errorf("%w: 请继续完成已发布的本地版本", errConflictVersionChanged)
	}

	opCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	rem, backend, err := s.openTaskBackend(opCtx, task)
	if err != nil {
		return false, fmt.Errorf("open remote backend: %w", err)
	}
	defer backend.Close()
	transformed := rem.CryptEnabled || task.CompressionEnabled

	commitBaseline := func(upserts []store.TreeBaselineRow, deletes []string) error {
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelCommit()
		return s.store.BatchUpdateBaseline(commitCtx, task.ID, upserts, deletes)
	}
	clearCursor := func() error {
		return s.store.UpdateTaskCursor(opCtx, task.ID, "")
	}

	relLocalActual, relRemoteActual := s.resolveTaskActualPaths(opCtx, task, relClean)
	copyLocalActual, copyRemoteActual := relClean, relClean
	if copyClean != "" {
		copyLocalActual, copyRemoteActual = s.resolveTaskActualPaths(opCtx, task, copyClean)
	}

	if downloadWinner {
		var local, remote engine.EntrySnapshot
		if json.Unmarshal([]byte(current.LocalMetaJSON), &local) != nil ||
			json.Unmarshal([]byte(current.RemoteMetaJSON), &remote) != nil ||
			!remote.Present || remote.EntryType != engine.EntryFile || (local.Present && local.EntryType != engine.EntryFile) {
			return false, fmt.Errorf("%w: 无法从当前云端文件恢复 %q", errConflictVersionChanged, relClean)
		}
		if s.scheduler == nil {
			return false, errors.New("同步调度器不可用")
		}
		if err := clearCursor(); err != nil {
			return false, err
		}
		winner, err := s.scheduler.DownloadConflictWinner(opCtx, task.ID, localRoot, backend, relClean, relLocalActual, relRemoteActual, local, remote)
		if errors.Is(err, engine.ErrConflictLocalChanged) {
			return false, fmt.Errorf("%w: %q", errConflictVersionChanged, relClean)
		}
		if err != nil {
			return false, err
		}
		return false, commitBaseline([]store.TreeBaselineRow{toStoreBaselineRow(task.ID, winner)}, nil)
	}

	if copyClean == "" {
		// A skipped conflict has no generated copy. Read the main path's observed version.
		fi, err := localRoot.Lstat(filepath.FromSlash(relLocalActual))
		if err != nil {
			return false, err
		}
		var local, remote engine.EntrySnapshot
		localValid := json.Unmarshal([]byte(current.LocalMetaJSON), &local) == nil
		remoteValid := json.Unmarshal([]byte(current.RemoteMetaJSON), &remote) == nil
		if fi.IsDir() {
			if !localValid || !remoteValid {
				return false, fmt.Errorf("%w: %q", errConflictVersionChanged, relClean)
			}
			if local.Present {
				if local.EntryType != engine.EntryDir || !engine.MatchesLocalVersion(engine.LocalEntry{
					EntryType: local.EntryType, Size: local.Size, ModTimeNs: local.ModTimeNs,
					Dev: local.Dev, Ino: local.Ino, ChangeTimeNs: local.ChangeTimeNs,
				}, fi) {
					return false, fmt.Errorf("%w: %q", errConflictVersionChanged, relClean)
				}
			}
			if remote.Present {
				observed := conflictRemoteVersion(store.TreeBaselineRow{
					EntryType: string(remote.EntryType), RemoteID: remote.RemoteID, RemoteSize: remote.Size,
					RemoteModTimeNs: remote.ModTimeNs, RemoteHashAlgo: remote.HashAlgo, RemoteHash: remote.Hash, RemoteETag: remote.ETag,
				})
				if err := provider.CheckRemoteVersion(opCtx, backend, relRemoteActual, &observed); err != nil {
					return false, err
				}
			}
			if err := clearCursor(); err != nil {
				return false, err
			}
			if _, err := backend.Mkdir(opCtx, relRemoteActual); err != nil {
				return false, fmt.Errorf("mkdir remote %q: %w", relClean, err)
			}
			return true, nil
		}
		if !localValid || !remoteValid ||
			!local.Present || !engine.MatchesLocalVersion(engine.LocalEntry{
			EntryType: local.EntryType, Size: local.Size, ModTimeNs: local.ModTimeNs,
			Dev: local.Dev, Ino: local.Ino, ChangeTimeNs: local.ChangeTimeNs,
		}, fi) {
			return false, fmt.Errorf("%w: %q", errConflictVersionChanged, relClean)
		}
		var expected *provider.RemoteEntry
		if remote.Present {
			observed := conflictRemoteVersion(store.TreeBaselineRow{
				EntryType: string(remote.EntryType), RemoteID: remote.RemoteID, RemoteSize: remote.Size,
				RemoteModTimeNs: remote.ModTimeNs, RemoteHashAlgo: remote.HashAlgo, RemoteHash: remote.Hash, RemoteETag: remote.ETag,
			})
			expected = &observed
		}
		if err := provider.CheckRemoteVersion(opCtx, backend, relRemoteActual, expected); err != nil {
			return false, err
		}
		if err := clearCursor(); err != nil {
			return false, err
		}
		winner, err := uploadLocalConflictWinner(opCtx, localRoot, backend, transformed, task.ID, relLocalActual, relRemoteActual, fi)
		if err != nil {
			return false, err
		}
		winner.RelPath = relClean
		winner.ParentPath = engine.ParentPath(relClean)
		return false, commitBaseline([]store.TreeBaselineRow{winner}, nil)
	}

	copyInfo, err := conflictLocalFile(localRoot, copyLocalActual, versions.Copy)
	if err != nil {
		return false, err
	}
	remoteCopy, err := backend.Stat(provider.WithFreshMetadata(opCtx), copyRemoteActual)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return false, fmt.Errorf("inspect remote conflict copy %q: %w", copyClean, err)
	}
	remoteCopyExists := err == nil
	if mode.IsDownload() && remoteCopyExists {
		return false, fmt.Errorf("%w: 下载模式不允许删除远端冲突副本 %q", errConflictModeForbidden, copyClean)
	}
	if remoteCopyExists && (versions.Copy == nil || remoteCopy.IsDir ||
		!provider.MatchesRemoteVersion(conflictRemoteVersion(*versions.Copy), remoteCopy)) {
		return false, fmt.Errorf("%w: 冲突副本已变化或缺少版本记录 %q", errConflictVersionChanged, copyClean)
	}

	if action == "delete_copy" || action == "keep_remote" {
		if err := clearCursor(); err != nil {
			return false, err
		}
		if remoteCopyExists {
			if err := provider.DeleteIfUnchanged(opCtx, backend, copyRemoteActual, conflictRemoteVersion(*versions.Copy)); err != nil && !errors.Is(err, provider.ErrNotFound) {
				return false, fmt.Errorf("delete remote conflict copy %q: %w", copyClean, err)
			}
		}
		if copyInfo, err = conflictLocalFile(localRoot, copyLocalActual, versions.Copy); err != nil {
			return false, err
		}
		if copyInfo != nil {
			if err := localRoot.Remove(filepath.FromSlash(copyLocalActual)); err != nil {
				return false, fmt.Errorf("remove local conflict copy %q: %w", copyClean, err)
			}
		}
		return false, commitBaseline(nil, []string{copyClean})
	}

	if versions.Copy == nil || versions.Main == nil || versions.Main.EntryType != string(engine.EntryFile) {
		return false, fmt.Errorf("%w: 缺少可验证的冲突文件版本 %q", errConflictVersionChanged, relClean)
	}
	if err := clearCursor(); err != nil {
		return false, err
	}
	winner := versions.Winner
	if winner == nil {
		mainInfo, err := conflictLocalFile(localRoot, relLocalActual, versions.Main)
		if err != nil {
			return false, err
		}
		if copyInfo == nil || mainInfo == nil {
			return false, fmt.Errorf("%w: 本地主文件或冲突副本已移走", errConflictVersionChanged)
		}
		expectedMain := conflictRemoteVersion(*versions.Main)
		if err := provider.CheckRemoteVersion(opCtx, backend, relRemoteActual, &expectedMain); err != nil {
			return false, fmt.Errorf("verify remote conflict main file: %w", err)
		}
		published, err := uploadLocalConflictWinner(opCtx, localRoot, backend, transformed, task.ID, copyLocalActual, relRemoteActual, copyInfo)
		if err != nil {
			return false, fmt.Errorf("publish local conflict winner %q: %w", relClean, err)
		}
		published.RelPath = relClean
		published.ParentPath = engine.ParentPath(relClean)
		published.LocalDev, published.LocalIno = versions.Copy.LocalDev, versions.Copy.LocalIno
		checkpointCtx, cancelCheckpoint := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelCheckpoint()
		if err := s.store.RecordConflictWinner(checkpointCtx, current.ID, published); err != nil {
			return false, err
		}
		winner = &published
	}
	expectedWinner := conflictRemoteVersion(*winner)
	if err := provider.CheckRemoteVersion(opCtx, backend, relRemoteActual, &expectedWinner); err != nil {
		return false, fmt.Errorf("verify published conflict winner: %w", err)
	}

	// A checkpointed retry may find that the local rename already completed.
	if copyInfo, err = conflictLocalFile(localRoot, copyLocalActual, versions.Copy); err != nil {
		return false, err
	}
	if copyInfo != nil {
		mainInfo, err := conflictLocalFile(localRoot, relLocalActual, versions.Main)
		if err != nil {
			return false, err
		}
		if mainInfo == nil {
			return false, fmt.Errorf("%w: 本地主文件已移走", errConflictVersionChanged)
		}
		if err := localRoot.Rename(filepath.FromSlash(copyLocalActual), filepath.FromSlash(relLocalActual)); err != nil {
			return false, fmt.Errorf("promote local conflict copy %q: %w", copyClean, err)
		}
	}
	if fi, err := conflictLocalFile(localRoot, relLocalActual, winner); err != nil {
		return false, err
	} else if fi == nil {
		return false, fmt.Errorf("%w: 已发布的本地主文件不存在", errConflictVersionChanged)
	}
	if remoteCopyExists {
		if err := provider.DeleteIfUnchanged(opCtx, backend, copyRemoteActual, conflictRemoteVersion(*versions.Copy)); err != nil && !errors.Is(err, provider.ErrNotFound) {
			return false, fmt.Errorf("delete remote conflict copy %q: %w", copyClean, err)
		}
	}
	return false, commitBaseline([]store.TreeBaselineRow{*winner}, []string{copyClean})
}

func (s *Server) openTaskBackend(ctx context.Context, task store.SyncTask) (store.Remote, provider.Backend, error) {
	rem, err := s.store.GetRemote(ctx, s.cipher, task.RemoteID)
	if err != nil {
		return store.Remote{}, nil, fmt.Errorf("load remote: %w", err)
	}
	backend, err := s.openRemoteBackend(ctx, rem, task.RemotePath,
		task.CompressionEnabled, task.CompressionMode, task.CompressionLevel)
	if err != nil {
		return store.Remote{}, nil, fmt.Errorf("open remote backend: %w", err)
	}
	return rem, backend, nil
}

func (s *Server) resolveTaskActualPaths(ctx context.Context, task store.SyncTask, logicalRel string) (localActual, remoteActual string) {
	localActual = logicalRel
	remoteActual = logicalRel
	if !task.NormalizeNFC || s == nil || s.store == nil || logicalRel == "" {
		return localActual, remoteActual
	}
	if localTree, err := s.store.LoadLocalTree(ctx, task.ID); err == nil {
		if row, ok := localTree[logicalRel]; ok && row.RawRelPath != "" {
			localActual = row.RawRelPath
		} else {
			ancs := engine.AncestorDirs(logicalRel)
			for i := len(ancs) - 1; i >= 0; i-- {
				if row, ok := localTree[ancs[i]]; ok && row.RawRelPath != "" {
					localActual = row.RawRelPath + strings.TrimPrefix(logicalRel, ancs[i])
					break
				}
			}
		}
	}
	if remoteTree, err := s.store.LoadRemoteTree(ctx, task.ID); err == nil {
		if row, ok := remoteTree[logicalRel]; ok && row.RawRelPath != "" {
			remoteActual = row.RawRelPath
		} else {
			ancs := engine.AncestorDirs(logicalRel)
			for i := len(ancs) - 1; i >= 0; i-- {
				if row, ok := remoteTree[ancs[i]]; ok && row.RawRelPath != "" {
					remoteActual = row.RawRelPath + strings.TrimPrefix(logicalRel, ancs[i])
					break
				}
			}
		}
	}
	return localActual, remoteActual
}

func conflictLocalFile(root *os.Root, rel string, version *store.TreeBaselineRow) (os.FileInfo, error) {
	fi, err := root.Lstat(filepath.FromSlash(rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if version == nil || version.EntryType != string(engine.EntryFile) ||
		!engine.MatchesLocalVersion(engine.LocalEntry{
			EntryType: engine.EntryFile, Size: version.Size, ModTimeNs: version.LocalModTimeNs,
			Dev: version.LocalDev, Ino: version.LocalIno,
		}, fi) {
		return nil, fmt.Errorf("%w: 本地文件已变化或缺少版本记录 %q", errConflictVersionChanged, rel)
	}
	return fi, nil
}

func conflictRemoteVersion(version store.TreeBaselineRow) provider.RemoteEntry {
	var modTime time.Time
	if version.RemoteModTimeNs != 0 {
		modTime = time.Unix(0, version.RemoteModTimeNs)
	}
	return provider.RemoteEntry{
		IsDir: version.EntryType == string(engine.EntryDir), RemoteID: version.RemoteID, Size: version.RemoteSize,
		ModTime: modTime, HashAlgo: provider.HashAlgo(version.RemoteHashAlgo), Hash: version.RemoteHash, ETag: version.RemoteETag,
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

func uploadLocalConflictWinner(
	ctx context.Context,
	root *os.Root,
	backend provider.Backend,
	transformed bool,
	taskID, sourcePath, relPath string,
	fi os.FileInfo,
) (store.TreeBaselineRow, error) {
	f, err := root.Open(filepath.FromSlash(sourcePath))
	if err != nil {
		return store.TreeBaselineRow{}, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return store.TreeBaselineRow{}, err
	}
	if !os.SameFile(fi, opened) || !opened.Mode().IsRegular() ||
		opened.Size() != fi.Size() || !opened.ModTime().Equal(fi.ModTime()) {
		return store.TreeBaselineRow{}, fmt.Errorf("%w: %q", errConflictVersionChanged, sourcePath)
	}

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
	case provider.HashSHA256:
		hasher = sha256.New()
		localHashAlgo = string(provider.HashSHA256)
	}
	if hasher != nil {
		reader = io.TeeReader(f, hasher)
	}

	modTime := fi.ModTime()
	size := fi.Size()
	remEntry, err := backend.Put(provider.WithFreshMetadata(ctx), relPath, reader, size, modTime)
	if err != nil {
		return store.TreeBaselineRow{}, err
	}
	if latest, err := f.Stat(); err != nil || latest.Size() != size || !latest.ModTime().Equal(modTime) {
		return store.TreeBaselineRow{}, fmt.Errorf("%w: %q", errConflictVersionChanged, sourcePath)
	}

	// Query authoritative remote metadata (real remote mtime, ETag, and ciphertext size for crypt).
	if stEntry, stErr := backend.Stat(provider.WithFreshMetadata(ctx), relPath); stErr == nil {
		remEntry = stEntry
	} else if errors.Is(stErr, provider.ErrAuthExpired) {
		return store.TreeBaselineRow{}, stErr
	}

	var localHash string
	if hasher != nil {
		localHash = hex.EncodeToString(hasher.Sum(nil))
	}
	remSize := remEntry.Size
	if remSize == 0 && !transformed && !caps.CompressionEnabled {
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
