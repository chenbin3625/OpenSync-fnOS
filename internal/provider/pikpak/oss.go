package pikpak

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	ossUserAgent   = "aliyun-sdk-android/2.9.13(Linux/Android 14/M2004j7ac;UKQ1.231108.001)"
	ossMaxResponse = 1 << 20
)

var errOSSUploadGone = errors.New("PikPak OSS 上传会话已失效")

type ossUpload struct {
	client             *Client
	baseURL            string
	bucket             string
	key                string
	accessKeyID        string
	secret             string
	securityToken      string
	pathIncludesBucket bool
}

func newOSSUpload(client *Client, params *ResumableParams) (*ossUpload, error) {
	if params == nil {
		return nil, errors.New("PikPak 未返回 OSS 上传参数")
	}
	if strings.TrimSpace(params.AccessKeyID) == "" || strings.TrimSpace(params.AccessKeySecret) == "" ||
		strings.TrimSpace(params.Key) == "" {
		return nil, errors.New("PikPak 返回的 OSS 上传参数不完整")
	}
	endpoint := strings.TrimSpace(params.Endpoint)
	baseURL := ""
	pathIncludesBucket := false
	if endpoint == "" {
		baseURL = "https://mypikpak.com"
		pathIncludesBucket = true
	} else {
		if !strings.Contains(endpoint, "://") {
			endpoint = "https://" + endpoint
		}
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Host == "" || parsed.User != nil {
			return nil, errors.New("PikPak 返回了无效的 OSS 上传地址")
		}
		scheme := strings.ToLower(parsed.Scheme)
		if scheme != "http" && scheme != "https" {
			return nil, errors.New("PikPak OSS 上传地址必须使用 HTTP(S)")
		}
		baseURL = strings.TrimRight(parsed.String(), "/")
	}
	return &ossUpload{
		client:             client,
		baseURL:            baseURL,
		bucket:             strings.TrimSpace(params.Bucket),
		key:                strings.TrimSpace(params.Key),
		accessKeyID:        strings.TrimSpace(params.AccessKeyID),
		secret:             params.AccessKeySecret,
		securityToken:      strings.TrimSpace(params.SecurityToken),
		pathIncludesBucket: pathIncludesBucket,
	}, nil
}

func (o *ossUpload) objectURL() string {
	escapedKey := (&url.URL{Path: "/" + o.key}).EscapedPath()
	if o.pathIncludesBucket && o.bucket != "" {
		escapedKey = (&url.URL{Path: "/" + o.bucket + "/" + o.key}).EscapedPath()
	}
	return o.baseURL + escapedKey
}

func (o *ossUpload) requestURL(values url.Values) string {
	target := o.objectURL()
	if len(values) == 0 {
		return target
	}
	return target + "?" + values.Encode()
}

func (o *ossUpload) canonicalResource(req *http.Request) string {
	key := strings.TrimPrefix(o.key, "/")
	resource := "/" + key
	if o.bucket != "" {
		resource = "/" + strings.Trim(o.bucket, "/") + "/" + key
	}
	if req.URL.RawQuery != "" {
		resource += "?" + req.URL.RawQuery
	}
	return resource
}

func (o *ossUpload) sign(req *http.Request, contentType, date string) {
	canonicalHeaders := make([]string, 0, 4)
	for key, values := range req.Header {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "x-oss-") && len(values) > 0 {
			canonicalHeaders = append(canonicalHeaders, lower+":"+strings.TrimSpace(values[0])+"\n")
		}
	}
	sort.Strings(canonicalHeaders)
	stringToSign := req.Method + "\n" +
		req.Header.Get("Content-MD5") + "\n" +
		contentType + "\n" +
		date + "\n" +
		strings.Join(canonicalHeaders, "") +
		o.canonicalResource(req)
	mac := hmac.New(sha1.New, []byte(o.secret))
	_, _ = mac.Write([]byte(stringToSign))
	req.Header.Set("Authorization", "OSS "+o.accessKeyID+":"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

func (o *ossUpload) newRequest(ctx context.Context, method, target, contentType string, body io.Reader, contentLength int64) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("User-Agent", ossUserAgent)
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	if o.securityToken != "" {
		req.Header.Set("X-OSS-Security-Token", o.securityToken)
	}
	o.sign(req, contentType, req.Header.Get("Date"))
	return req, nil
}

func (o *ossUpload) do(ctx context.Context, method, target, contentType string, body io.Reader, contentLength int64) (*http.Response, error) {
	req, err := o.newRequest(ctx, method, target, contentType, body, contentLength)
	if err != nil {
		return nil, err
	}
	resp, err := o.client.uploadHTTP.Do(req)
	if err != nil {
		return nil, unwrapURLError(err)
	}
	return resp, nil
}

func (o *ossUpload) initiate(ctx context.Context) (string, error) {
	target := o.objectURL() + "?uploads"
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := o.client.pacer.Wait(ctx); err != nil {
			return "", err
		}
		resp, err := o.do(ctx, http.MethodPost, target, "application/octet-stream", nil, 0)
		if err != nil {
			lastErr = err
			if attempt < 2 && ctx.Err() == nil {
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(attempt+1)*300*time.Millisecond)); sleepErr != nil {
					return "", sleepErr
				}
				continue
			}
			return "", err
		}
		data, readErr := readOSSResponse(resp)
		if readErr != nil {
			return "", readErr
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			if retryAfter <= 0 {
				retryAfter = 5 * time.Second
			}
			o.client.pacer.OnRateLimit(retryAfter)
			return "", &provider.RateLimitError{RetryAfter: retryAfter, Message: "PikPak OSS 初始化分片被限频"}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = ossHTTPError("PikPak OSS 初始化分片失败", resp.StatusCode, data)
			if resp.StatusCode >= 500 && attempt < 2 && ctx.Err() == nil {
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(attempt+1)*400*time.Millisecond)); sleepErr != nil {
					return "", sleepErr
				}
				continue
			}
			return "", lastErr
		}
		var result initiateMultipartResult
		if err := xml.Unmarshal(data, &result); err != nil {
			return "", fmt.Errorf("解析 PikPak OSS 分片响应: %w", err)
		}
		if strings.TrimSpace(result.UploadID) == "" {
			return "", errors.New("PikPak OSS 未返回 UploadId")
		}
		o.client.pacer.OnSuccess()
		return result.UploadID, nil
	}
	return "", lastErr
}

func (o *ossUpload) uploadPart(ctx context.Context, uploadID string, partNumber int, body io.Reader, length int64) (string, error) {
	values := url.Values{
		"partNumber": {strconv.Itoa(partNumber)},
		"uploadId":   {uploadID},
	}
	resp, err := o.do(ctx, http.MethodPut, o.requestURL(values), "application/octet-stream", body, length)
	if err != nil {
		return "", err
	}
	data, readErr := readOSSResponse(resp)
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if retryAfter <= 0 {
			retryAfter = 5 * time.Second
		}
		o.client.pacer.OnRateLimit(retryAfter)
		return "", &provider.RateLimitError{RetryAfter: retryAfter, Message: "PikPak OSS 分片上传被限频"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusNotFound {
			return "", fmt.Errorf("%w: HTTP 404", errOSSUploadGone)
		}
		return "", ossHTTPError(fmt.Sprintf("PikPak OSS 分片 %d 上传失败", partNumber), resp.StatusCode, data)
	}
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if etag == "" {
		return "", fmt.Errorf("PikPak OSS 分片 %d 缺少 ETag", partNumber)
	}
	o.client.pacer.OnSuccess()
	return etag, nil
}

func (o *ossUpload) complete(ctx context.Context, uploadID string, parts []completedPart) error {
	payload := completeMultipartUpload{Parts: parts}
	body, err := xml.Marshal(payload)
	if err != nil {
		return err
	}
	body = append([]byte(xml.Header), body...)
	values := url.Values{"uploadId": {uploadID}}
	target := o.requestURL(values)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := o.client.pacer.Wait(ctx); err != nil {
			return err
		}
		resp, err := o.do(ctx, http.MethodPost, target, "application/xml", bytes.NewReader(body), int64(len(body)))
		if err != nil {
			lastErr = err
			if attempt < 2 && ctx.Err() == nil {
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(attempt+1)*300*time.Millisecond)); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return err
		}
		data, readErr := readOSSResponse(resp)
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			if retryAfter <= 0 {
				retryAfter = 5 * time.Second
			}
			o.client.pacer.OnRateLimit(retryAfter)
			return &provider.RateLimitError{RetryAfter: retryAfter, Message: "PikPak OSS 合并分片被限频"}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if resp.StatusCode == http.StatusNotFound {
				return fmt.Errorf("%w: HTTP 404", errOSSUploadGone)
			}
			lastErr = ossHTTPError("PikPak OSS 合并分片失败", resp.StatusCode, data)
			if resp.StatusCode >= 500 && attempt < 2 && ctx.Err() == nil {
				if sleepErr := sleepContext(ctx, provider.JitterDuration(time.Duration(attempt+1)*400*time.Millisecond)); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return lastErr
		}
		if len(bytes.TrimSpace(data)) > 0 {
			var ossErr ossError
			if xml.Unmarshal(data, &ossErr) == nil && ossErr.Code != "" {
				return &ossErr
			}
		}
		o.client.pacer.OnSuccess()
		return nil
	}
	return lastErr
}

func (o *ossUpload) abort(ctx context.Context, uploadID string) error {
	values := url.Values{"uploadId": {uploadID}}
	if err := o.client.pacer.Wait(ctx); err != nil {
		return err
	}
	resp, err := o.do(ctx, http.MethodDelete, o.requestURL(values), "", nil, 0)
	if err != nil {
		return err
	}
	_, _ = readOSSResponse(resp)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("PikPak OSS 取消分片失败: HTTP %d", resp.StatusCode)
}

func readOSSResponse(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, ossMaxResponse))
	if err != nil {
		return nil, fmt.Errorf("读取 PikPak OSS 响应失败: %w", err)
	}
	return data, nil
}

func ossHTTPError(prefix string, status int, data []byte) error {
	var ossErr ossError
	if xml.Unmarshal(data, &ossErr) == nil && ossErr.Code != "" {
		return fmt.Errorf("%s: HTTP %d: %v", prefix, status, &ossErr)
	}
	return fmt.Errorf("%s: HTTP %d", prefix, status)
}
