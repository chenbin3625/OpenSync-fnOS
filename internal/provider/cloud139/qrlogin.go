package cloud139

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	qrThirdLoginPath = "/user/thirdlogin"
	qrPagePrefix     = "https://yun.139.com/w/#/qrcLogin"

	qrClientType       = 670
	qrCPID             = 292
	qrPinType          = 21
	qrAppVersion       = "mCloud_4.3.0_536"
	qrWebClientVersion = "7.18.1"
	qrCodeTimeoutSec   = 300

	// Official yun.139.com web client protocol keys (public client constants, not account secrets).
	qrTransportKey = "UqEZkrjCKfa02pP6jntzFmkzOz86zHUC"
	qrDataKey      = "qPqDw263XgFgL3u8"
)

// QRLoginStatus represents the state of a China Mobile Cloud Drive QR login session.
type QRLoginStatus string

const (
	QRStatusWaiting   QRLoginStatus = "waiting"
	QRStatusScanned   QRLoginStatus = "scanned"
	QRStatusConfirmed QRLoginStatus = "confirmed"
	QRStatusExpired   QRLoginStatus = "expired"
	QRStatusCanceled  QRLoginStatus = "canceled"
	QRStatusFailed    QRLoginStatus = "failed"
)

// QROptions configures optional endpoint overrides for QR login (used in tests).
type QROptions struct {
	RouteBaseURL string
	PublicKeyURL string
	WebOrigin    string
	UserAgent    string
	Now          func() time.Time
}

// QRSession holds the opaque state for an active QR login session.
type QRSession struct {
	SessionID string
	DeviceID  string
	Skey      string // optional RSA-encrypted transport key (best-effort)
	QRCodeURL string
	CreatedAt time.Time
	ExpiresAt time.Time
	Terminal  *QRPollResult
}

// QRPollResult reports the outcome of a single QR login poll.
type QRPollResult struct {
	Status        QRLoginStatus `json:"status"`
	Code          string        `json:"code,omitempty"`
	Message       string        `json:"message,omitempty"`
	Account       string        `json:"account,omitempty"`
	Authorization string        `json:"authorization,omitempty"`
	ExpiresAt     time.Time     `json:"expires_at,omitempty"`
}

// StartQRLogin creates a new China Mobile Cloud Drive web QR login session.
// It constructs the official yun.139.com QR URL locally and best-effort fetches
// the RSA public key for optional mcloud-skey negotiation.
func StartQRLogin(ctx context.Context, httpClient *http.Client, opts QROptions) (*QRSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	sid := randomAlphaNum(16)
	deviceID := randomHex(16) // 32 hex chars

	var skey string
	if httpClient != nil && strings.TrimSpace(opts.PublicKeyURL) != "-" {
		pubURL := strings.TrimSpace(opts.PublicKeyURL)
		if pubURL == "" {
			pubURL = DefaultQRPublicKeyURL
		}
		pubCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if pubKey, err := fetchQRPublicKey(pubCtx, httpClient, pubURL, opts); err == nil && pubKey != "" {
			if enc, encErr := encryptQRRSA(qrTransportKey, pubKey); encErr == nil {
				skey = enc
			}
		}
		cancel()
	}

	qrURL := qrPagePrefix + "?" + url.Values{
		"sID":   {sid},
		"dID":   {deviceID},
		"cType": {"9"},
	}.Encode()

	now := nowFn()
	return &QRSession{
		SessionID: sid,
		DeviceID:  deviceID,
		Skey:      skey,
		QRCodeURL: qrURL,
		CreatedAt: now,
		ExpiresAt: now.Add(qrCodeTimeoutSec * time.Second),
	}, nil
}

// PollQRLogin queries thirdlogin once for the current state of session.
func PollQRLogin(ctx context.Context, session *QRSession, httpClient *http.Client, opts QROptions) (*QRPollResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if session == nil || strings.TrimSpace(session.SessionID) == "" {
		return &QRPollResult{
			Status:  QRStatusExpired,
			Message: "扫码会话无效，请重新获取二维码",
		}, nil
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	if !session.ExpiresAt.IsZero() && !now.Before(session.ExpiresAt) {
		return &QRPollResult{
			Status:  QRStatusExpired,
			Message: "二维码已过期，请刷新二维码重新扫码",
		}, nil
	}
	if session.Terminal != nil {
		cp := *session.Terminal
		return &cp, nil
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 25 * time.Second}
	}

	res, err := queryQRThirdLogin(ctx, session, httpClient, opts, now)
	if err != nil {
		return nil, err
	}
	if res.Status == QRStatusConfirmed || res.Status == QRStatusExpired || res.Status == QRStatusCanceled || res.Status == QRStatusFailed {
		cp := *res
		session.Terminal = &cp
	}
	return res, nil
}

type qrPollPayload struct {
	Msisdn     string   `json:"msisdn"`
	Random     string   `json:"random"`
	Dycpwd     string   `json:"dycpwd"`
	Cpid       int      `json:"cpid"`
	Clienttype int      `json:"clienttype"`
	Version    string   `json:"version"`
	Pintype    int      `json:"pintype"`
	Secinfo    string   `json:"secinfo"`
	LoginMode  string   `json:"loginMode"`
	ExtInfo    struct{} `json:"extInfo"`
}

func queryQRThirdLogin(ctx context.Context, session *QRSession, httpClient *http.Client, opts QROptions, now time.Time) (*QRPollResult, error) {
	plain, err := json.Marshal(qrPollPayload{
		Msisdn:     "",
		Random:     "",
		Dycpwd:     session.SessionID,
		Cpid:       qrCPID,
		Clienttype: qrClientType,
		Version:    qrAppVersion,
		Pintype:    qrPinType,
		Secinfo:    qrSecInfo(session.SessionID),
		LoginMode:  "0",
	})
	if err != nil {
		return nil, err
	}

	envelope, err := qrEncryptCBC(plain)
	if err != nil {
		return nil, err
	}

	routeBase := strings.TrimRight(firstNonEmpty(opts.RouteBaseURL, DefaultRouteBaseURL), "/")
	loginURL := routeBase + qrThirdLoginPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginURL, strings.NewReader(envelope))
	if err != nil {
		return nil, err
	}

	ts := now.In(chinaLocation).Format("2006-01-02 15:04:05")
	nonce := randomAlphaNum(16)
	sign := calcSign(string(plain), ts, nonce)

	origin := strings.TrimRight(firstNonEmpty(opts.WebOrigin, DefaultWebOrigin), "/")
	ua := firstNonEmpty(opts.UserAgent, DefaultUserAgent)
	devInfo := qrDeviceInfo(session.DeviceID)
	clientInfo := qrClientInfo(session.DeviceID)

	for k, v := range map[string]string{
		"Accept":                 "application/json, text/plain, */*",
		"Content-Type":           "application/json;charset=UTF-8",
		"User-Agent":             ua,
		"Origin":                 origin,
		"Referer":                origin + "/w/",
		"Caller":                 "web",
		"CMS-DEVICE":             "default",
		"Inner-Hcy-Router-Https": "1",
		"hcy-cool-flag":          "1",
		"mcloud-channel":         "1000101",
		"mcloud-client":          "10701",
		"mcloud-route":           "001",
		"mcloud-version":         qrWebClientVersion,
		"mcloud-sign":            ts + "," + nonce + "," + sign,
		"x-DeviceInfo":           devInfo,
		"x-huawei-channelSrc":    "10000034",
		"x-inner-ntwk":           "2",
		"x-m4c-caller":           "PC",
		"x-m4c-src":              "10002",
		"x-SvcType":              "1",
		"x-yun-api-version":      "v1",
		"x-yun-app-channel":      "10000034",
		"x-yun-channel-source":   "10000034",
		"x-yun-client-info":      clientInfo,
		"x-yun-module-type":      "100",
		"x-yun-svc-type":         "1",
	} {
		req.Header.Set(k, v)
	}
	if session.Skey != "" {
		req.Header.Set("mcloud-skey", session.Skey)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cloud139 qr: 请求扫码接口失败: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("cloud139 qr: 读取扫码响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cloud139 qr: 扫码接口返回 HTTP %d", resp.StatusCode)
	}

	plainResp, err := qrDecryptEnvelope(raw)
	if err != nil {
		if len(raw) > 1000 {
			return &QRPollResult{
				Status:  QRStatusFailed,
				Message: "扫码成功但解密登录响应失败，请刷新二维码重试",
			}, nil
		}
		return nil, errors.New("cloud139 qr: 扫码响应无法解密")
	}

	env, ok := parseQREnvelope(plainResp)
	if !ok {
		return nil, errors.New("cloud139 qr: 扫码响应格式异常")
	}

	data, dataErr := parseQRData(env.Data)
	code := qrEffectiveCode(env, data)

	// Determine terminal or waiting status cleanly.
	if qrHasCreds(data) || env.Success || code == "0" || code == "0000" || env.StatusCode == "200" {
		if dataErr != nil {
			return &QRPollResult{
				Status:  QRStatusFailed,
				Code:    code,
				Message: "扫码成功但解析凭证失败，请重试",
			}, nil
		}
		authInfo, buildErr := buildQRAuthInfo(data)
		if buildErr != nil {
			return &QRPollResult{
				Status:  QRStatusFailed,
				Code:    code,
				Message: buildErr.Error(),
			}, nil
		}
		return &QRPollResult{
			Status:        QRStatusConfirmed,
			Code:          code,
			Message:       "中国移动云盘扫码登录成功",
			Account:       authInfo.Account,
			Authorization: authInfo.Authorization,
			ExpiresAt:     authInfo.ExpiresAt,
		}, nil
	}

	switch code {
	case "", "9999", "200059541":
		return &QRPollResult{
			Status:  QRStatusWaiting,
			Code:    code,
			Message: "请使用中国移动云盘 App 或微信扫描二维码",
		}, nil
	case "200059548":
		return &QRPollResult{
			Status:  QRStatusScanned,
			Code:    code,
			Message: "已扫码，请在手机上确认登录",
		}, nil
	case "200059542":
		return &QRPollResult{
			Status:  QRStatusExpired,
			Code:    code,
			Message: "二维码已过期，请刷新二维码重新扫码",
		}, nil
	case "200059549":
		return &QRPollResult{
			Status:  QRStatusCanceled,
			Code:    code,
			Message: "手机端已取消登录，请重新扫码",
		}, nil
	case "200059543", "200059545", "200059546", "200059547", "01000001", "9101":
		return &QRPollResult{
			Status:  QRStatusFailed,
			Code:    code,
			Message: fmt.Sprintf("扫码登录失败（错误码 %s），请刷新二维码重试", code),
		}, nil
	default:
		return &QRPollResult{
			Status:  QRStatusFailed,
			Code:    code,
			Message: fmt.Sprintf("扫码登录返回异常状态（错误码 %s），请刷新二维码重试", code),
		}, nil
	}
}

func fetchQRPublicKey(ctx context.Context, httpClient *http.Client, pubURL string, opts QROptions) (string, error) {
	body := []byte(`{"clientCode":"10701","type":1}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pubURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	ts := time.Now().In(chinaLocation).Format("2006-01-02 15:04:05")
	nonce := randomAlphaNum(16)
	origin := strings.TrimRight(firstNonEmpty(opts.WebOrigin, DefaultWebOrigin), "/")
	ua := firstNonEmpty(opts.UserAgent, DefaultUserAgent)

	for k, v := range map[string]string{
		"Accept":                 "application/json;charset=UTF-8",
		"Content-Type":           "application/json;charset=UTF-8",
		"User-Agent":             ua,
		"Origin":                 origin,
		"Referer":                origin + "/w/",
		"mcloud-channel":         "1000101",
		"mcloud-client":          "10701",
		"mcloud-version":         "7.14.0",
		"mcloud-sign":            ts + "," + nonce + "," + calcSign(string(body), ts, nonce),
		"x-DeviceInfo":           "||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||",
		"x-huawei-channelSrc":    "10000034",
		"x-inner-ntwk":           "2",
		"x-m4c-caller":           "PC",
		"x-m4c-src":              "10002",
		"x-SvcType":              "1",
		"Inner-Hcy-Router-Https": "1",
	} {
		req.Header.Set(k, v)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		plain, decErr := qrDecryptEnvelope(raw)
		if decErr != nil {
			return "", err
		}
		if err2 := json.Unmarshal(plain, &obj); err2 != nil {
			return "", err2
		}
	}
	key := qrFindString(obj, "publicKey")
	if key == "" {
		return "", errors.New("missing publicKey")
	}
	return key, nil
}

func encryptQRRSA(plain, pubB64 string) (string, error) {
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubB64))
	if err != nil {
		return "", err
	}
	var pub *rsa.PublicKey
	if parsed, err := x509.ParsePKIXPublicKey(der); err == nil {
		rsaPub, ok := parsed.(*rsa.PublicKey)
		if !ok {
			return "", errors.New("public key is not RSA")
		}
		pub = rsaPub
	} else if rsaPub, err := x509.ParsePKCS1PublicKey(der); err == nil {
		pub = rsaPub
	} else {
		return "", err
	}
	out, err := rsa.EncryptPKCS1v15(rand.Reader, pub, []byte(plain))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(out), nil
}

func qrDeviceInfo(deviceID string) string {
	return fmt.Sprintf("||9|%s|chrome|120.0.0.0|%s||windows 10||zh-CN|||", qrWebClientVersion, strings.TrimSpace(deviceID))
}

func qrClientInfo(deviceID string) string {
	return qrDeviceInfo(deviceID) + "dW5kZWZpbmVk||"
}

func qrSecInfo(sid string) string {
	sum := sha1.Sum([]byte("fetion.com.cn:" + sid))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func qrEncryptCBC(plain []byte) (string, error) {
	block, err := aes.NewCipher([]byte(qrTransportKey))
	if err != nil {
		return "", err
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	padded := pkcs7Pad(plain, aes.BlockSize)
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)
	return base64.StdEncoding.EncodeToString(append(iv, encrypted...)), nil
}

func qrDecryptEnvelope(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty response")
	}
	if trimmed[0] == '{' {
		return trimmed, nil
	}
	s := string(trimmed)
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		var unquoted string
		if err := json.Unmarshal(trimmed, &unquoted); err != nil {
			return nil, err
		}
		s = strings.TrimSpace(unquoted)
	}
	decoded, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(decoded) < 2*aes.BlockSize || len(decoded)%aes.BlockSize != 0 {
		return nil, errors.New("invalid encrypted envelope")
	}
	block, err := aes.NewCipher([]byte(qrTransportKey))
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(decoded)-aes.BlockSize)
	cipher.NewCBCDecrypter(block, decoded[:aes.BlockSize]).CryptBlocks(plain, decoded[aes.BlockSize:])
	if out, err := pkcs7Unpad(plain); err == nil {
		return out, nil
	}
	if i := bytes.IndexByte(plain, '{'); i >= 0 {
		if j := bytes.LastIndexByte(plain, '}'); j > i {
			return bytes.TrimSpace(plain[i : j+1]), nil
		}
	}
	return nil, errors.New("failed to decrypt envelope")
}

func qrDecryptDataField(cipherText string) ([]byte, error) {
	cipherText = strings.TrimSpace(cipherText)
	raw, err := hex.DecodeString(cipherText)
	if err != nil {
		raw, err = base64.StdEncoding.DecodeString(cipherText)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return nil, errors.New("invalid encrypted data length")
	}
	block, err := aes.NewCipher([]byte(qrDataKey))
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(raw))
	for i := 0; i < len(raw); i += aes.BlockSize {
		block.Decrypt(plain[i:i+aes.BlockSize], raw[i:i+aes.BlockSize])
	}
	if out, err := pkcs7Unpad(plain); err == nil {
		return out, nil
	}
	if i := bytes.IndexByte(plain, '{'); i >= 0 {
		if j := bytes.LastIndexByte(plain, '}'); j > i {
			return bytes.TrimSpace(plain[i : j+1]), nil
		}
	}
	return nil, errors.New("failed to decrypt data field")
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+padLen)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(padLen)
	}
	return out
}

func pkcs7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty data")
	}
	padLen := int(data[len(data)-1])
	if padLen <= 0 || padLen > aes.BlockSize || padLen > len(data) {
		return nil, errors.New("invalid padding")
	}
	for i := 0; i < padLen; i++ {
		if data[len(data)-1-i] != byte(padLen) {
			return nil, errors.New("invalid padding")
		}
	}
	return data[:len(data)-padLen], nil
}

type qrEnvelope struct {
	Success    bool
	Code       string
	StatusCode string
	Message    string
	Data       json.RawMessage
}

type qrData struct {
	Account        string
	EncryptAccount string
	Token          string
	AuthToken      string
	ExpireTime     string
	ResultCode     string
	ResultDesc     string
}

func parseQREnvelope(raw []byte) (qrEnvelope, bool) {
	var out qrEnvelope
	var top map[string]any
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil || top == nil {
		return out, false
	}
	out.Success = anyTruthy(top["success"])
	out.Code = anyToString(top["code"])
	out.StatusCode = anyToString(top["statusCode"])
	out.Message = firstNonEmpty(anyToString(top["message"]), anyToString(top["msg"]))
	if d, ok := top["data"]; ok && d != nil {
		if b, err := json.Marshal(d); err == nil {
			out.Data = b
		}
	}
	return out, true
}

func parseQRData(raw json.RawMessage) (qrData, error) {
	var out qrData
	if len(raw) == 0 || string(raw) == "null" {
		return out, nil
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil && strings.TrimSpace(asStr) != "" {
		plain, decErr := qrDecryptDataField(asStr)
		if decErr != nil {
			if strings.HasPrefix(strings.TrimSpace(asStr), "{") {
				return decodeQRDataObject([]byte(asStr))
			}
			return out, decErr
		}
		return decodeQRDataObject(plain)
	}
	return decodeQRDataObject(raw)
}

func decodeQRDataObject(raw []byte) (qrData, error) {
	var out qrData
	var top map[string]any
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil || top == nil {
		return out, errors.New("invalid qr data json")
	}
	out.Account = firstNonEmpty(
		anyToString(top["account"]),
		anyToString(top["msisdn"]),
		anyToString(top["phoneNumber"]),
		anyToString(top["simplifyAccount"]),
		qrFindString(top, "account", "msisdn", "phoneNumber"),
	)
	out.EncryptAccount = firstNonEmpty(
		anyToString(top["encryptAccount"]),
		qrFindString(top, "encryptAccount"),
	)
	out.Token = firstNonEmpty(
		anyToString(top["token"]),
		anyToString(top["authToken"]),
		anyToString(top["accessToken"]),
		qrFindString(top, "authToken", "token", "accessToken"),
	)
	out.AuthToken = firstNonEmpty(anyToString(top["authToken"]), anyToString(top["token"]), out.Token)
	out.ExpireTime = firstNonEmpty(anyToString(top["expireTime"]), qrFindString(top, "expireTime"))
	if result, ok := top["result"].(map[string]any); ok {
		out.ResultCode = anyToString(result["resultCode"])
		out.ResultDesc = anyToString(result["resultDesc"])
	}
	return out, nil
}

func qrEffectiveCode(env qrEnvelope, data qrData) string {
	code := strings.TrimSpace(env.Code)
	if code != "" && code != "0" && code != "0000" {
		return code
	}
	if rc := strings.TrimSpace(data.ResultCode); rc != "" {
		return rc
	}
	return code
}

func qrHasCreds(data qrData) bool {
	acc := firstNonEmpty(data.Account, data.EncryptAccount)
	tok := firstNonEmpty(data.Token, data.AuthToken)
	return acc != "" && tok != ""
}

func buildQRAuthInfo(data qrData) (AuthorizationInfo, error) {
	account := strings.TrimSpace(data.Account)
	if account == "" && strings.TrimSpace(data.EncryptAccount) != "" {
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(data.EncryptAccount)); err == nil {
			account = strings.TrimSpace(string(b))
		}
	}
	token := firstNonEmpty(data.AuthToken, data.Token)
	if account == "" || token == "" {
		return AuthorizationInfo{}, errors.New("扫码成功但未返回有效账号或令牌")
	}

	var candidate string
	switch {
	case strings.HasPrefix(token, "Basic "):
		candidate = token
	case strings.HasPrefix(token, "pc:"):
		candidate = base64.StdEncoding.EncodeToString([]byte(token))
	default:
		candidate = base64.StdEncoding.EncodeToString([]byte("pc:" + account + ":" + token))
	}

	info, err := ParseAuthorization(candidate)
	if err != nil {
		return AuthorizationInfo{}, errors.New("扫码成功但令牌格式无效")
	}
	if info.ExpiresAt.IsZero() && data.ExpireTime != "" {
		if exp, parseErr := strconv.ParseInt(strings.TrimSpace(data.ExpireTime), 10, 64); parseErr == nil && exp > 0 {
			if exp > 1e12 {
				info.ExpiresAt = time.UnixMilli(exp).UTC()
			} else {
				info.ExpiresAt = time.Now().UTC().Add(time.Duration(exp) * time.Second)
			}
		}
	}
	return info, nil
}

func qrFindString(root any, keys ...string) string {
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[strings.ToLower(k)] = true
	}
	var walk func(any) string
	walk = func(v any) string {
		switch t := v.(type) {
		case map[string]any:
			for k, child := range t {
				if want[strings.ToLower(k)] {
					if s := anyToString(child); s != "" {
						return s
					}
				}
			}
			for _, child := range t {
				if s := walk(child); s != "" {
					return s
				}
			}
		case []any:
			for _, child := range t {
				if s := walk(child); s != "" {
					return s
				}
			}
		}
		return ""
	}
	return walk(root)
}

func anyTruthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		s := strings.ToLower(strings.TrimSpace(t))
		return s == "true" || s == "1" || s == "yes"
	case float64:
		return t != 0
	case json.Number:
		i, err := t.Int64()
		return err == nil && i != 0
	default:
		return false
	}
}

func anyToString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return strings.TrimSpace(t.String())
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strings.TrimSpace(strconv.FormatFloat(t, 'f', -1, 64))
	case bool:
		return strconv.FormatBool(t)
	default:
		return ""
	}
}
