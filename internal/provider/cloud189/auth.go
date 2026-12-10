package cloud189

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

var (
	reLoginLt           = regexp.MustCompile(`lt\s*=\s*"(.+?)"`)
	reLoginReqID        = regexp.MustCompile(`reqId\s*=\s*"(.+?)"`)
	reLoginParamID      = regexp.MustCompile(`paramId\s*=\s*"(.+?)"`)
	reLoginCaptchaToken = regexp.MustCompile(`'captchaToken'\s+value='(.+?)'`)
	reLoginEncryptURL   = regexp.MustCompile(`encryptUrl\s*=\s*"(.+?)"`)
)

// Credentials returns a snapshot of the client's current persistable credentials.
func (c *Client) Credentials() map[string]string {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	return c.credentialsSnapshotLocked()
}

func (c *Client) credentialsSnapshotLocked() map[string]string {
	out := make(map[string]string, 7)
	if c.accessToken != "" {
		out["access_token"] = c.accessToken
	}
	if c.refreshToken != "" {
		out["refresh_token"] = c.refreshToken
	}
	if c.deviceID != "" {
		out["device_id"] = c.deviceID
	}
	if c.userFinger != "" {
		out["user_finger"] = c.userFinger
	}
	sk, ss := c.activeSessionLocked(c.isFamily())
	if sk != "" {
		out["session_key"] = sk
	}
	if ss != "" {
		out["session_secret"] = ss
	}
	if c.isFamily() && c.familyID != "" {
		out["family_id"] = c.familyID
	}
	return out
}

func (c *Client) notifyCredentials() error {
	if c.onCredentialUpdate == nil {
		return nil
	}
	c.authMu.RLock()
	snapshot := c.credentialsSnapshotLocked()
	c.authMu.RUnlock()
	if len(snapshot) > 0 {
		return c.onCredentialUpdate(snapshot)
	}
	return nil
}

func (c *Client) activeSessionLocked(isFamily bool) (sessionKey, sessionSecret string) {
	if isFamily {
		if c.familySessionKey != "" && c.familySessionSecret != "" {
			return c.familySessionKey, c.familySessionSecret
		}
		return c.sessionKey, c.sessionSecret
	}
	if c.sessionKey != "" && c.sessionSecret != "" {
		return c.sessionKey, c.sessionSecret
	}
	return c.familySessionKey, c.familySessionSecret
}

func (c *Client) activeSession(isFamily bool) (sessionKey, sessionSecret string) {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	return c.activeSessionLocked(isFamily)
}

func (c *Client) getFamilyIDValue() string {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	return c.familyID
}

func (c *Client) getLoginName() string {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	return c.loginName
}

func (c *Client) getOrCreateUserFinger() string {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.userFinger == "" {
		c.userFinger = newUserFinger()
	}
	return c.userFinger
}

func newUserFinger() string {
	return fmt.Sprint(mathrand.Int64N(9e9) + 1e9)
}

func (c *Client) deviceParams() map[string]string {
	params := map[string]string{"returnType": "JSON"}
	if c.clientSn != "" {
		params["clientSn"] = c.clientSn
	}
	if c.jgOpenID != "" {
		params["jgOpenId"] = c.jgOpenID
	}
	return params
}

func (c *Client) loginHeaders(bp baseLoginParam) map[string]string {
	ref := bp.Referer
	if ref == "" {
		ref = c.authBaseURL
	}
	return map[string]string{
		"REQID":       bp.ReqID,
		"lt":          bp.Lt,
		"user-finger": c.getOrCreateUserFinger(),
		"Referer":     ref,
	}
}

func (c *Client) applyDeviceID(jar http.CookieJar) {
	c.authMu.RLock()
	devID := c.deviceID
	c.authMu.RUnlock()
	if devID == "" || jar == nil {
		return
	}
	authURL, err := url.Parse(c.authBaseURL)
	if err != nil {
		return
	}
	cookie := &http.Cookie{
		Name:  deviceIDCookie,
		Value: devID,
		Path:  "/",
	}
	host := strings.ToLower(authURL.Hostname())
	if host == "e.189.cn" || strings.HasSuffix(host, ".e.189.cn") {
		cookie.Domain = "e.189.cn"
	}
	jar.SetCookies(authURL, []*http.Cookie{cookie})
}

func (c *Client) saveDeviceIDFromCookies(cookies []*http.Cookie) error {
	for _, ck := range cookies {
		if ck.Name == deviceIDCookie && ck.Value != "" {
			c.authMu.Lock()
			changed := c.deviceID != ck.Value
			c.deviceID = ck.Value
			c.authMu.Unlock()
			if changed {
				return c.notifyCredentials()
			}
			return nil
		}
	}
	return nil
}

// ensureSession guarantees that the client holds a valid PC session key/secret
// for the configured space (personal or family).
func (c *Client) ensureSession(ctx context.Context) error {
	sk, ss := c.activeSession(c.isFamily())
	if sk != "" && ss != "" {
		return nil
	}

	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	sk, ss = c.activeSession(c.isFamily())
	if sk != "" && ss != "" {
		return nil
	}

	c.authMu.RLock()
	at := c.accessToken
	rt := c.refreshToken
	c.authMu.RUnlock()

	switch {
	case at != "":
		return c.refreshSessionLocked(ctx, 0)
	case rt != "":
		return c.refreshTokenLocked(ctx, 0)
	case c.username != "" && c.password != "":
		return c.loginByPasswordLocked(ctx)
	default:
		return fmt.Errorf("%w: no session, token, or password credentials available", provider.ErrAuthExpired)
	}
}

// ensureReady ensures both an active session and (in family mode) a resolved FamilyID.
func (c *Client) ensureReady(ctx context.Context) error {
	if err := c.ensureSession(ctx); err != nil {
		return err
	}
	if c.isFamily() && c.getFamilyIDValue() == "" {
		if err := c.resolveFamilyID(ctx); err != nil {
			return err
		}
	}
	return nil
}

// refreshSessionOnAuthError refreshes the session once when an API request fails
// due to an expired/invalid session key. Concurrent callers share a single refresh.
func (c *Client) refreshSessionOnAuthError(ctx context.Context, failedSessionKey string) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	curKey, curSecret := c.activeSession(c.isFamily())
	if curKey != "" && curSecret != "" && curKey != failedSessionKey {
		return nil
	}

	c.authMu.RLock()
	at := c.accessToken
	rt := c.refreshToken
	c.authMu.RUnlock()

	switch {
	case at != "":
		return c.refreshSessionLocked(ctx, 0)
	case rt != "":
		return c.refreshTokenLocked(ctx, 0)
	case c.username != "" && c.password != "":
		return c.loginByPasswordLocked(ctx)
	default:
		return fmt.Errorf("%w: session expired and cannot be refreshed", provider.ErrAuthExpired)
	}
}

func (c *Client) refreshSessionLocked(ctx context.Context, retryCount int) error {
	c.authMu.RLock()
	at := c.accessToken
	c.authMu.RUnlock()
	if at == "" {
		return c.refreshTokenLocked(ctx, retryCount)
	}

	q := url.Values{}
	for k, v := range clientSuffix() {
		q.Set(k, v)
	}
	for k, v := range c.deviceParams() {
		q.Set(k, v)
	}
	q.Set("appId", appID)
	q.Set("accessToken", at)

	endpoint := c.apiBaseURL + "/getSessionForPC.action?" + q.Encode()
	headers := map[string]string{
		"X-Request-ID": newUUIDv4(),
		"Accept":       "application/json;charset=UTF-8",
		"Referer":      DefaultWebBaseURL,
	}

	body, _, err := c.doPlainRequest(ctx, c.httpClient, http.MethodGet, endpoint, headers, nil)
	if err != nil {
		var respErr *RespErr
		if errors.As(err, &respErr) {
			if strings.EqualFold(respErr.ResCodeString(), userInvalidOpenTokenError) ||
				strings.Contains(respErr.combinedText(), strings.ToLower(userInvalidOpenTokenError)) {
				return c.refreshTokenLocked(ctx, retryCount)
			}
		}
		return mapError(err)
	}

	var session userSessionResp
	if err := json.Unmarshal(body, &session); err != nil {
		return fmt.Errorf("cloud189: decode getSessionForPC response: %w", err)
	}
	if session.SessionKey == "" && session.FamilySessionKey == "" {
		return fmt.Errorf("%w: getSessionForPC returned empty session", provider.ErrAuthExpired)
	}

	c.storeUserSession(session)
	return c.notifyCredentials()
}

func (c *Client) refreshTokenLocked(ctx context.Context, retryCount int) error {
	if retryCount >= 3 {
		return fmt.Errorf("%w: refresh token failed after maximum retries", provider.ErrAuthExpired)
	}

	c.authMu.RLock()
	rt := c.refreshToken
	c.authMu.RUnlock()
	if rt == "" {
		if c.loginType != LoginTypeQRCode && c.username != "" && c.password != "" {
			return c.loginByPasswordLocked(ctx)
		}
		return fmt.Errorf("%w: refresh token is empty", provider.ErrAuthExpired)
	}

	form := url.Values{
		"clientId":     {appID},
		"refreshToken": {rt},
		"grantType":    {"refresh_token"},
		"format":       {"json"},
	}
	headers := map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Accept":       "application/json;charset=UTF-8",
	}

	endpoint := c.authBaseURL + "/api/oauth2/refreshToken.do"
	body, _, err := c.doPlainRequest(ctx, c.httpClient, http.MethodPost, endpoint, headers, strings.NewReader(form.Encode()))
	if err != nil {
		return mapError(err)
	}

	var resp refreshTokenResp
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("cloud189: decode refreshToken response: %w", err)
	}
	if resp.hasError() {
		c.authMu.Lock()
		c.refreshToken = ""
		c.authMu.Unlock()
		if c.loginType != LoginTypeQRCode && c.username != "" && c.password != "" {
			return c.loginByPasswordLocked(ctx)
		}
		return fmt.Errorf("%w: %s", provider.ErrAuthExpired, resp.errMsg())
	}

	c.authMu.Lock()
	c.accessToken = resp.AccessToken
	if resp.RefreshToken != "" {
		c.refreshToken = resp.RefreshToken
	}
	c.authMu.Unlock()
	if err := c.notifyCredentials(); err != nil {
		return err
	}

	return c.refreshSessionLocked(ctx, retryCount+1)
}

func (c *Client) newLoginHTTPClient() (*http.Client, http.CookieJar, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, nil, err
	}
	c.applyDeviceID(jar)
	cloned := *c.httpClient
	cloned.Jar = jar
	return &cloned, jar, nil
}

func (c *Client) loginByPasswordLocked(ctx context.Context) error {
	if c.username == "" || c.password == "" {
		return fmt.Errorf("%w: username and password are required for password login", provider.ErrAuthExpired)
	}

	loginClient, _, err := c.newLoginHTTPClient()
	if err != nil {
		return err
	}

	param, err := c.initLoginParam(ctx, loginClient)
	if err != nil {
		return err
	}

	form := url.Values{
		"version":      {"v2.0"},
		"apToken":      {""},
		"appKey":       {appID},
		"pageKey":      {"normal"},
		"accountType":  {accountType},
		"userName":     {param.RsaUsername},
		"password":     {param.RsaPassword},
		"epd":          {param.RsaPassword},
		"validateCode": {c.validateCode},
		"captchaToken": {param.CaptchaToken},
		"returnUrl":    {returnURL},
		"dynamicCheck": {"FALSE"},
		"clientType":   {clientType},
		"cb_SaveName":  {"1"},
		"isOauth2":     {"false"},
		"state":        {""},
		"paramId":      {param.ParamID},
	}

	headers := c.loginHeaders(param.baseLoginParam)
	headers["Content-Type"] = "application/x-www-form-urlencoded"
	headers["Accept"] = "application/json;charset=UTF-8"

	body, resp, err := c.doPlainRequest(ctx, loginClient, http.MethodPost, c.authBaseURL+"/api/logbox/oauth2/loginSubmit.do", headers, strings.NewReader(form.Encode()))
	if err != nil {
		return mapError(err)
	}
	if err := c.saveDeviceIDFromCookies(resp.Cookies()); err != nil {
		return err
	}

	var loginResp loginSubmitResp
	if err := json.Unmarshal(body, &loginResp); err != nil {
		return fmt.Errorf("cloud189: decode loginSubmit response: %w", err)
	}

	if loginResp.Result == secondDeviceAuthResult {
		return c.handleSecondDeviceAuth(ctx, loginClient, param, loginResp.Mobile)
	}

	if loginResp.Result != 0 || loginResp.ToURL == "" {
		msg := loginResp.Msg
		if msg == "" {
			msg = fmt.Sprintf("result=%d", loginResp.Result)
		}
		return fmt.Errorf("%w: loginSubmit failed: %s", provider.ErrAuthExpired, msg)
	}

	return c.getSessionByRedirectURL(ctx, loginClient, loginResp.ToURL)
}

func (c *Client) handleSecondDeviceAuth(ctx context.Context, loginClient *http.Client, param *loginParam, mobile string) error {
	if mobile != "" {
		param.SecondAuthMobile = mobile
	}
	if param.SecondAuthMobile == "" {
		return fmt.Errorf("%w: %w (no mobile returned)", provider.ErrAuthExpired, ErrSecondDeviceAuthRequired)
	}

	if c.smsCode != "" {
		encSMS, err := rsaEncrypt(param.PubKeyPEM, c.smsCode)
		if err != nil {
			return err
		}
		form := url.Values{
			"mobile":      {param.SecondAuthMobile},
			"appKey":      {appID},
			"userName":    {param.RsaUsername},
			"epd":         {param.RsaPrefix + encSMS},
			"accountType": {accountType},
			"returnUrl":   {returnURL},
			"isOauth2":    {"false"},
			"cb_SaveName": {"1"},
			"state":       {""},
			"paramId":     {param.ParamID},
		}
		headers := c.loginHeaders(param.baseLoginParam)
		headers["Content-Type"] = "application/x-www-form-urlencoded"
		headers["Accept"] = "application/json;charset=UTF-8"

		body, resp, err := c.doPlainRequest(ctx, loginClient, http.MethodPost, c.authBaseURL+"/api/logbox/oauth2/submitForSecondAuth.do", headers, strings.NewReader(form.Encode()))
		if err != nil {
			return mapError(err)
		}
		if err := c.saveDeviceIDFromCookies(resp.Cookies()); err != nil {
			return err
		}

		var authResp loginSubmitResp
		if err := json.Unmarshal(body, &authResp); err != nil {
			return fmt.Errorf("cloud189: decode submitForSecondAuth response: %w", err)
		}
		if authResp.Result != 0 || authResp.ToURL == "" {
			return fmt.Errorf("%w: second device verification failed: %s", provider.ErrAuthExpired, authResp.Msg)
		}
		return c.getSessionByRedirectURL(ctx, loginClient, authResp.ToURL)
	}

	// Trigger SMS delivery and instruct caller to provide sms_code.
	form := url.Values{
		"mobile": {param.SecondAuthMobile},
		"appKey": {appID},
	}
	headers := c.loginHeaders(param.baseLoginParam)
	headers["Content-Type"] = "application/x-www-form-urlencoded"
	headers["Accept"] = "application/json;charset=UTF-8"

	body, _, err := c.doPlainRequest(ctx, loginClient, http.MethodPost, c.authBaseURL+"/api/logbox/oauth2/sendSmsCodeForSecondAuth.do", headers, strings.NewReader(form.Encode()))
	if err != nil {
		return mapError(err)
	}
	var smsResp loginSubmitResp
	if err := json.Unmarshal(body, &smsResp); err == nil && smsResp.Result != 0 {
		return fmt.Errorf("%w: failed to send verification SMS: %s", provider.ErrAuthExpired, smsResp.Msg)
	}
	return fmt.Errorf("%w: %w", provider.ErrAuthExpired, ErrSecondDeviceAuthRequired)
}

func (c *Client) initBaseParams(ctx context.Context, loginClient *http.Client) (*baseLoginParam, error) {
	q := url.Values{
		"appId":      {appID},
		"clientType": {clientType},
		"returnURL":  {returnURL},
		"timeStamp":  {fmt.Sprint(unixMillisNow())},
	}
	endpoint := c.webBaseURL + "/api/portal/unifyLoginForPC.action?" + q.Encode()
	body, resp, err := c.doPlainRequest(ctx, loginClient, http.MethodGet, endpoint, map[string]string{
		"Referer": DefaultWebBaseURL,
	}, nil)
	if err != nil {
		return nil, mapError(err)
	}

	bp, err := parseBaseParamFromRedirect(resp.Request.URL)
	if err != nil {
		bp, err = parseBaseParamFromPage(c.authBaseURL, string(body))
		if err != nil {
			return nil, fmt.Errorf("%w: %v", provider.ErrAuthExpired, err)
		}
		return bp, nil
	}

	// Fetch paramId from appConf.do.
	form := url.Values{
		"version": {"2.0"},
		"appKey":  {appID},
	}
	headers := c.loginHeaders(*bp)
	headers["Content-Type"] = "application/x-www-form-urlencoded"
	headers["Accept"] = "application/json;charset=UTF-8"

	confBody, _, err := c.doPlainRequest(ctx, loginClient, http.MethodPost, c.authBaseURL+"/api/logbox/oauth2/appConf.do", headers, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, mapError(err)
	}
	var conf appConfResp
	if err := json.Unmarshal(confBody, &conf); err != nil {
		return nil, fmt.Errorf("cloud189: decode appConf response: %w", err)
	}
	if !conf.succeeded() || conf.Data.ParamID == "" {
		return nil, fmt.Errorf("%w: failed to get login paramId: %s", provider.ErrAuthExpired, conf.Msg)
	}
	bp.ParamID = conf.Data.ParamID
	return bp, nil
}

func (c *Client) initLoginParam(ctx context.Context, loginClient *http.Client) (*loginParam, error) {
	bp, err := c.initBaseParams(ctx, loginClient)
	if err != nil {
		return nil, err
	}

	// Fetch RSA public key from encryptConf.do.
	form := url.Values{"appId": {appID}}
	headers := map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Accept":       "application/json;charset=UTF-8",
	}
	encBody, _, err := c.doPlainRequest(ctx, loginClient, http.MethodPost, c.authBaseURL+"/api/logbox/config/encryptConf.do", headers, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, mapError(err)
	}
	var encConf encryptConfResp
	if err := json.Unmarshal(encBody, &encConf); err != nil {
		return nil, fmt.Errorf("cloud189: decode encryptConf response: %w", err)
	}
	if encConf.Data.PubKey == "" {
		return nil, fmt.Errorf("%w: encryptConf returned empty RSA public key", provider.ErrAuthExpired)
	}

	pubPEM := fmt.Sprintf("-----BEGIN PUBLIC KEY-----\n%s\n-----END PUBLIC KEY-----", strings.TrimSpace(encConf.Data.PubKey))
	encUser, err := rsaEncrypt(pubPEM, c.username)
	if err != nil {
		return nil, err
	}
	encPass, err := rsaEncrypt(pubPEM, c.password)
	if err != nil {
		return nil, err
	}

	lp := &loginParam{
		baseLoginParam: *bp,
		PubKeyPEM:      pubPEM,
		RsaPrefix:      encConf.Data.Pre,
		RsaUsername:    encConf.Data.Pre + encUser,
		RsaPassword:    encConf.Data.Pre + encPass,
	}

	// Check whether image captcha is required.
	capForm := url.Values{
		"appKey":      {appID},
		"accountType": {accountType},
		"userName":    {lp.RsaUsername},
	}
	capHeaders := c.loginHeaders(lp.baseLoginParam)
	capHeaders["Content-Type"] = "application/x-www-form-urlencoded"

	capBody, _, err := c.doPlainRequest(ctx, loginClient, http.MethodPost, c.authBaseURL+"/api/logbox/oauth2/needcaptcha.do", capHeaders, strings.NewReader(capForm.Encode()))
	if err != nil {
		return nil, mapError(err)
	}
	if strings.TrimSpace(string(capBody)) != "0" && c.validateCode == "" {
		return nil, fmt.Errorf("%w: %w", provider.ErrAuthExpired, ErrCaptchaRequired)
	}

	return lp, nil
}

func (c *Client) getSessionByRedirectURL(ctx context.Context, loginClient *http.Client, redirectURL string) error {
	q := url.Values{}
	for k, v := range clientSuffix() {
		q.Set(k, v)
	}
	for k, v := range c.deviceParams() {
		q.Set(k, v)
	}
	q.Set("redirectURL", redirectURL)

	endpoint := c.apiBaseURL + "/getSessionForPC.action?" + q.Encode()
	headers := map[string]string{
		"X-Request-ID": newUUIDv4(),
		"Accept":       "application/json;charset=UTF-8",
		"Referer":      DefaultWebBaseURL,
	}

	body, _, err := c.doPlainRequest(ctx, loginClient, http.MethodPost, endpoint, headers, nil)
	if err != nil {
		return mapError(err)
	}

	var appSess appSessionResp
	if err := json.Unmarshal(body, &appSess); err != nil {
		return fmt.Errorf("cloud189: decode getSessionForPC response: %w", err)
	}
	if appSess.SessionKey == "" && appSess.FamilySessionKey == "" {
		return fmt.Errorf("%w: getSessionForPC returned empty session", provider.ErrAuthExpired)
	}

	c.authMu.Lock()
	if appSess.AccessToken != "" {
		c.accessToken = appSess.AccessToken
	}
	if appSess.RefreshToken != "" {
		c.refreshToken = appSess.RefreshToken
	}
	c.storeUserSessionLocked(appSess.userSessionResp)
	c.authMu.Unlock()

	return c.notifyCredentials()
}

func (c *Client) storeUserSession(s userSessionResp) {
	c.authMu.Lock()
	c.storeUserSessionLocked(s)
	c.authMu.Unlock()
}

func (c *Client) storeUserSessionLocked(s userSessionResp) {
	if s.LoginName != "" {
		c.loginName = s.LoginName
	}
	if s.SessionKey != "" {
		c.sessionKey = s.SessionKey
	}
	if s.SessionSecret != "" {
		c.sessionSecret = s.SessionSecret
	}
	if s.FamilySessionKey != "" {
		c.familySessionKey = s.FamilySessionKey
	}
	if s.FamilySessionSecret != "" {
		c.familySessionSecret = s.FamilySessionSecret
	}
}

func (c *Client) resolveFamilyID(ctx context.Context) error {
	c.familyMu.Lock()
	defer c.familyMu.Unlock()

	if c.getFamilyIDValue() != "" {
		return nil
	}

	var resp familyInfoListResp
	if err := c.doSignedRequest(ctx, http.MethodGet, c.apiBaseURL+"/family/manage/getFamilyList.action", nil, nil, nil, &resp, true); err != nil {
		return err
	}
	if len(resp.FamilyInfoResp) == 0 {
		return fmt.Errorf("%w: no family cloud found for account; please configure family_id", ErrInvalidConfig)
	}

	loginName := c.getLoginName()
	chosen := string(resp.FamilyInfoResp[0].FamilyID)
	for _, info := range resp.FamilyInfoResp {
		if info.RemarkName != "" && loginName != "" && strings.Contains(loginName, info.RemarkName) {
			chosen = string(info.FamilyID)
			break
		}
	}

	c.authMu.Lock()
	c.familyID = chosen
	c.authMu.Unlock()
	return c.notifyCredentials()
}

func parseBaseParamFromRedirect(finalURL *url.URL) (*baseLoginParam, error) {
	if finalURL == nil {
		return nil, errors.New("no login redirect URL")
	}
	q := finalURL.Query()
	lt := q.Get("lt")
	reqID := q.Get("reqId")
	if lt == "" || reqID == "" {
		return nil, errors.New("lt/reqId missing from login redirect URL")
	}
	return &baseLoginParam{
		Lt:      lt,
		ReqID:   reqID,
		Referer: finalURL.String(),
	}, nil
}

func parseBaseParamFromPage(authBaseURL, body string) (*baseLoginParam, error) {
	lt := firstSubmatch(reLoginLt, body)
	if lt == "" {
		return nil, errors.New("failed to extract lt from login page")
	}
	reqID := firstSubmatch(reLoginReqID, body)
	if reqID == "" {
		return nil, errors.New("failed to extract reqId from login page")
	}
	paramID := firstSubmatch(reLoginParamID, body)
	if paramID == "" {
		return nil, errors.New("failed to extract paramId from login page")
	}
	captchaToken := firstSubmatch(reLoginCaptchaToken, body)
	encryptURL := firstSubmatch(reLoginEncryptURL, body)

	ref := authBaseURL + "/api/logbox/separate/web/index.html?" + strings.Join([]string{
		"appId=" + url.QueryEscape(appID),
		"lt=" + url.QueryEscape(lt),
		"reqId=" + url.QueryEscape(reqID),
	}, "&")
	if encryptURL != "" {
		ref += "&encryptUrl=" + url.QueryEscape(encryptURL)
	}
	return &baseLoginParam{
		Lt:           lt,
		ReqID:        reqID,
		ParamID:      paramID,
		CaptchaToken: captchaToken,
		Referer:      ref,
	}, nil
}

func firstSubmatch(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// doPlainRequest executes an unsigned HTTP request (used by auth endpoints) through
// the shared AdaptivePacer and maps rate-limit / HTTP / API errors consistently.
func (c *Client) doPlainRequest(
	ctx context.Context,
	httpCli *http.Client,
	method string,
	rawURL string,
	headers map[string]string,
	body io.Reader,
) ([]byte, *http.Response, error) {
	if err := c.pacer.Wait(ctx); err != nil {
		return nil, nil, err
	}

	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := httpCli.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp, err
	}

	if apiErr := parseAPIError(resp.StatusCode, resp.Header, respBody); apiErr != nil {
		if isRateLimitError(apiErr) {
			c.pacer.OnRateLimit(apiErr.RetryAfter)
			return respBody, resp, &provider.RateLimitError{
				RetryAfter: apiErr.RetryAfter,
				Message:    apiErr.Error(),
			}
		}
		return respBody, resp, apiErr
	}

	c.pacer.OnSuccess()
	return respBody, resp, nil
}
