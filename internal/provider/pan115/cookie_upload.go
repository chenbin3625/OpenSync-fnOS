package pan115

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SheltonZhu/115driver/pkg/crypto/ec115"
)

type cookieUploadAccount struct {
	UserID        flexInt64 `json:"user_id"`
	UserKey       string    `json:"userkey"`
	SizeLimit     flexInt64 `json:"size_limit"`
	UploadAllowed *flexBool `json:"upload_allowed"`
}

const cookieUploadAccountCacheTTL = 5 * time.Minute

func (c *Client) cookieUploadInfo(ctx context.Context, size int64) (*cookieUploadAccount, error) {
	c.cookieUploadMu.Lock()
	cached := c.cachedCookieAccount
	valid := cached != nil && time.Now().Before(c.cookieAccountExp)
	c.cookieUploadMu.Unlock()
	if valid {
		if cached.SizeLimit > 0 && size > int64(cached.SizeLimit) {
			return nil, fmt.Errorf("115 文件大小超过当前账号的上传上限（%d 字节）", cached.SizeLimit)
		}
		cp := *cached
		return &cp, nil
	}

	var info cookieUploadAccount
	if _, err := c.cookieJSON(ctx, http.MethodPost, DefaultAPIBaseURL+"/app/uploadinfo", nil, nil, false, &info); err != nil {
		return nil, err
	}
	if info.UploadAllowed != nil && !bool(*info.UploadAllowed) {
		return nil, errors.New("115 网盘当前账号无法上传文件")
	}
	if info.UserID <= 0 || info.UserKey == "" {
		return nil, errors.New("115 Cookie API 返回的上传授权信息不完整")
	}
	cp := info
	c.cookieUploadMu.Lock()
	c.cachedCookieAccount = &cp
	c.cookieAccountExp = time.Now().Add(cookieUploadAccountCacheTTL)
	c.cookieUploadMu.Unlock()

	if info.SizeLimit > 0 && size > int64(info.SizeLimit) {
		return nil, fmt.Errorf("115 文件大小超过当前账号的上传上限（%d 字节）", info.SizeLimit)
	}
	return &info, nil
}

func (c *Client) cookieUploadInit(ctx context.Context, account *cookieUploadAccount, parentID, name string, size int64, sha1Upper, signKey, signValue string) (*uploadInitData, error) {
	// 115's Cookie upload protocol signs the file and account metadata and
	// exchanges encrypted form data before returning the OSS target.
	const md5Salt = "Qclm8MGWUv59TnrR0XPg"
	uid := strconv.FormatInt(int64(account.UserID), 10)
	fileSize := strconv.FormatInt(size, 10)
	target := "U_1_" + parentID
	now := time.Now().UnixMilli()
	timestamp := strconv.FormatInt(now, 10)
	fileDigest := sha1.Sum([]byte(uid + sha1Upper + target + "0"))
	sig := sha1.Sum([]byte(account.UserKey + hex.EncodeToString(fileDigest[:]) + "000000"))
	userDigest := md5.Sum([]byte(uid))
	token := md5.Sum([]byte(md5Salt + sha1Upper + fileSize + signKey + signValue + uid + timestamp + hex.EncodeToString(userDigest[:]) + cookieAppVersion))
	form := url.Values{
		"appid":      {"0"},
		"appversion": {cookieAppVersion},
		"userid":     {uid},
		"filename":   {name},
		"filesize":   {fileSize},
		"fileid":     {sha1Upper},
		"target":     {target},
		"sig":        {strings.ToUpper(hex.EncodeToString(sig[:]))},
		"t":          {timestamp},
		"token":      {hex.EncodeToString(token[:])},
	}
	if signKey != "" {
		form.Set("sign_key", signKey)
		form.Set("sign_val", signValue)
	}
	cipher, err := ec115.NewEcdhCipher()
	if err != nil {
		return nil, err
	}
	encodedToken, err := cipher.EncodeToken(now)
	if err != nil {
		return nil, err
	}
	encrypted, err := cipher.Encrypt([]byte(form.Encode()))
	if err != nil {
		return nil, err
	}
	raw, headers, err := c.cookieRequest(ctx, http.MethodPost, cookieUploadAPI+"/4.0/initupload.php", url.Values{"k_ec": {encodedToken}}, bytes.NewReader(encrypted))
	if err != nil {
		return nil, err
	}
	return c.decodeCookieUploadInit(raw, headers, cipher)
}

func (c *Client) decodeCookieUploadInit(raw []byte, headers http.Header, cipher *ec115.EcdhCipher) (*uploadInitData, error) {
	plain, err := cipher.Decrypt(raw)
	if err != nil {
		return nil, errors.New("115 Cookie API 上传初始化响应解密失败")
	}
	var out struct {
		Status    json.RawMessage `json:"status"`
		Code      flexInt64       `json:"statuscode"`
		Message   string          `json:"statusmsg"`
		PickCode  string          `json:"pickcode"`
		SignKey   string          `json:"sign_key"`
		SignCheck string          `json:"sign_check"`
		Bucket    string          `json:"bucket"`
		Object    string          `json:"object"`
		Callback  callbackField   `json:"callback"`
	}
	if json.Unmarshal(plain, &out) != nil {
		return nil, errors.New("115 Cookie API 返回了无效的上传初始化响应")
	}
	if out.Code != 0 && out.Code != 701 {
		return nil, c.cookieAPIError(int64(out.Code), out.Message, headers)
	}
	if bytes.Equal(bytes.TrimSpace(out.Status), []byte("false")) {
		return nil, c.cookieAPIError(int64(out.Code), out.Message, headers)
	}
	var status flexInt64
	if json.Unmarshal(out.Status, &status) != nil {
		return nil, errors.New("115 Cookie API 返回了无效的上传状态")
	}
	c.onSuccess()
	return &uploadInitData{
		Status: int(status), PickCode: out.PickCode, SignKey: out.SignKey, SignCheck: out.SignCheck,
		Bucket: out.Bucket, Object: out.Object, Callback: out.Callback,
	}, nil
}

func (c *Client) cookieOSSCredentials(ctx context.Context) (ossCredentials, time.Time, error) {
	raw, headers, err := c.cookieRequest(ctx, http.MethodGet, cookieUploadAPI+"/3.0/gettoken.php", nil, nil)
	if err != nil {
		return ossCredentials{}, time.Time{}, err
	}
	var out struct {
		uploadTokenData
		ExpirationUpper string    `json:"Expiration"`
		Status          flexInt64 `json:"StatusCode"`
		Errno           flexInt64 `json:"errno"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return ossCredentials{}, time.Time{}, errors.New("115 Cookie API 返回了无效的 OSS 凭据")
	}
	if out.Errno != 0 {
		return ossCredentials{}, time.Time{}, c.cookieAPIError(int64(out.Errno), "", headers)
	}
	if out.Status != http.StatusOK || out.AccessKeyID == "" || out.AccessKeySecret == "" || out.SecurityToken == "" {
		return ossCredentials{}, time.Time{}, errors.New("115 Cookie API 返回的 OSS 凭据不完整")
	}
	c.onSuccess()
	exp := parseOSSExpiration(firstNonEmpty(out.Expiration, out.ExpirationUpper))
	return ossCredentials{
		Endpoint:        "cn-shenzhen.oss.aliyuncs.com",
		AccessKeyID:     out.AccessKeyID,
		AccessKeySecret: out.AccessKeySecret,
		SecurityToken:   out.SecurityToken,
	}, exp, nil
}
