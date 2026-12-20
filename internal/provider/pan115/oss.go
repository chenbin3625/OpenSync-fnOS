package pan115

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
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// ossCredentials holds temporary STS credentials returned by 115 /open/upload/get_token.
type ossCredentials struct {
	Endpoint        string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
}

// ossCallbackHeaders holds base64-encoded 115 callback headers attached to
// single PUT or CompleteMultipartUpload requests.
type ossCallbackHeaders struct {
	Callback    string // already base64 encoded
	CallbackVar string // already base64 encoded
}

func encodeOSSCallback(spec *callbackSpec) ossCallbackHeaders {
	if spec == nil {
		return ossCallbackHeaders{}
	}
	var h ossCallbackHeaders
	if spec.Callback != "" {
		h.Callback = base64.StdEncoding.EncodeToString([]byte(spec.Callback))
	}
	if spec.CallbackVar != "" {
		h.CallbackVar = base64.StdEncoding.EncodeToString([]byte(spec.CallbackVar))
	}
	return h
}

// ossServiceError represents an XML error response from Aliyun OSS.
type ossServiceError struct {
	HTTPStatus int
	Code       string        `xml:"Code"`
	Message    string        `xml:"Message"`
	RequestID  string        `xml:"RequestId"`
	HostID     string        `xml:"HostId"`
	RetryAfter time.Duration `xml:"-"`
	RawBody    string
}

func (e *ossServiceError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("oss error (http=%d, code=%s): %s", e.HTTPStatus, e.Code, e.Message)
	}
	return fmt.Sprintf("oss http %d: %s", e.HTTPStatus, e.RawBody)
}

func (e *ossServiceError) isSecurityTokenExpired() bool {
	if e == nil {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(e.Code))
	if code == "securitytokenexpired" || code == "invalidaccesskeyid" {
		return true
	}
	if e.HTTPStatus == http.StatusForbidden && strings.Contains(strings.ToLower(e.Message), "security token") {
		return true
	}
	return false
}

func isOSSSecurityTokenExpired(err error) bool {
	var ossErr *ossServiceError
	return errors.As(err, &ossErr) && ossErr.isSecurityTokenExpired()
}

type ossInitiateMultipartResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadID string   `xml:"UploadId"`
}

type ossCompletePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type ossCompleteMultipartReq struct {
	XMLName xml.Name          `xml:"CompleteMultipartUpload"`
	Parts   []ossCompletePart `xml:"Part"`
}

type ossClient struct {
	httpClient    *http.Client
	uploadBaseURL string
	userAgent     string
	pacer         *provider.AdaptivePacer
}

func newOSSClient(httpClient *http.Client, uploadBaseURL, userAgent string, pacers ...*provider.AdaptivePacer) *ossClient {
	var pacer *provider.AdaptivePacer
	if len(pacers) > 0 {
		pacer = pacers[0]
	}
	return &ossClient{
		httpClient:    httpClient,
		uploadBaseURL: strings.TrimRight(strings.TrimSpace(uploadBaseURL), "/"),
		userAgent:     userAgent,
		pacer:         pacer,
	}
}

func (o *ossClient) waitPacer(ctx context.Context) error {
	if o.pacer == nil {
		return ctx.Err()
	}
	return o.pacer.Wait(ctx)
}

func (o *ossClient) recordResponse(resp *http.Response) time.Duration {
	retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	if o.pacer == nil {
		return retryAfter
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		o.pacer.OnRateLimit(retryAfter)
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		o.pacer.OnSuccess()
	}
	return retryAfter
}

// buildOSSObjectURL builds the request URL for an OSS object operation.
// For real Aliyun OSS endpoints, virtual-hosted style is used:
//
//	https://<bucket>.<endpoint>/<escapedObject>
//
// When uploadBaseURL is overridden or the endpoint host is an IP/localhost
// (typical for httptest servers), path style is used:
//
//	<scheme>://<host>/<bucket>/<escapedObject>
func (o *ossClient) buildOSSObjectURL(endpoint, bucket, object string, rawQuery string) (string, error) {
	bucket = strings.TrimSpace(bucket)
	object = strings.TrimPrefix(object, "/")
	if bucket == "" {
		return "", errors.New("oss: bucket is empty")
	}
	if object == "" {
		return "", errors.New("oss: object key is empty")
	}
	escapedObj := escapeOSSObjectPath(object)

	var base string
	if o.uploadBaseURL != "" {
		base = o.uploadBaseURL + "/" + url.PathEscape(bucket) + "/" + escapedObj
	} else {
		ep := strings.TrimSpace(endpoint)
		if ep == "" {
			return "", errors.New("oss: endpoint is empty")
		}
		if !strings.Contains(ep, "://") {
			ep = "https://" + ep
		}
		u, err := url.Parse(ep)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("oss: invalid endpoint %q", endpoint)
		}
		hostOnly := u.Hostname()
		isLocalOrIP := strings.EqualFold(hostOnly, "localhost") || net.ParseIP(hostOnly) != nil
		basePath := strings.TrimRight(u.Path, "/")
		if isLocalOrIP {
			base = fmt.Sprintf("%s://%s%s/%s/%s", u.Scheme, u.Host, basePath, url.PathEscape(bucket), escapedObj)
		} else if strings.HasPrefix(strings.ToLower(hostOnly), strings.ToLower(bucket)+".") {
			base = fmt.Sprintf("%s://%s%s/%s", u.Scheme, u.Host, basePath, escapedObj)
		} else {
			base = fmt.Sprintf("%s://%s.%s%s/%s", u.Scheme, bucket, u.Host, basePath, escapedObj)
		}
	}
	if rawQuery != "" {
		base += "?" + rawQuery
	}
	return base, nil
}

func escapeOSSObjectPath(object string) string {
	segs := strings.Split(object, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// signOSSRequest attaches OSS V1 Authorization and Date/STS headers to req.
// subresources must contain the OSS subresource query pairs (e.g. "uploads" -> "",
// "partNumber" -> "1", "uploadId" -> "abc").
func signOSSRequest(req *http.Request, creds ossCredentials, bucket, object string, subresources map[string]string, now time.Time) {
	dateStr := now.UTC().Format(http.TimeFormat)
	req.Header.Set("Date", dateStr)
	if creds.SecurityToken != "" {
		req.Header.Set("x-oss-security-token", creds.SecurityToken)
	}

	verb := strings.ToUpper(req.Method)
	contentMD5 := req.Header.Get("Content-MD5")
	contentType := req.Header.Get("Content-Type")
	canonHeaders := buildCanonicalizedOSSHeaders(req.Header)
	canonResource := buildCanonicalizedOSSResource(bucket, object, subresources)

	stringToSign := verb + "\n" +
		contentMD5 + "\n" +
		contentType + "\n" +
		dateStr + "\n" +
		canonHeaders +
		canonResource

	mac := hmac.New(sha1.New, []byte(creds.AccessKeySecret))
	_, _ = mac.Write([]byte(stringToSign))
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	req.Header.Set("Authorization", "OSS "+creds.AccessKeyID+":"+sig)
}

func buildCanonicalizedOSSHeaders(h http.Header) string {
	ossHeaders := make(map[string][]string)
	for k, vals := range h {
		lk := strings.ToLower(k)
		if !strings.HasPrefix(lk, "x-oss-") {
			continue
		}
		for _, v := range vals {
			ossHeaders[lk] = append(ossHeaders[lk], strings.TrimSpace(v))
		}
	}
	if len(ossHeaders) == 0 {
		return ""
	}
	keys := make([]string, 0, len(ossHeaders))
	for k := range ossHeaders {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteByte(':')
		sb.WriteString(strings.Join(ossHeaders[k], ","))
		sb.WriteByte('\n')
	}
	return sb.String()
}

func buildCanonicalizedOSSResource(bucket, object string, subresources map[string]string) string {
	resource := "/" + bucket + "/" + strings.TrimPrefix(object, "/")
	if len(subresources) == 0 {
		return resource
	}
	keys := make([]string, 0, len(subresources))
	for k := range subresources {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := subresources[k]
		if v == "" {
			parts = append(parts, k)
		} else {
			parts = append(parts, k+"="+v)
		}
	}
	return resource + "?" + strings.Join(parts, "&")
}

func parseOSSError(statusCode int, body []byte) *ossServiceError {
	e := &ossServiceError{
		HTTPStatus: statusCode,
		RawBody:    truncateSnippet(body, 512),
	}
	_ = xml.Unmarshal(body, e)
	return e
}

// putObject uploads an entire object to Aliyun OSS in a single HTTP PUT with
// STS token and optional 115 callback headers. Returns the raw response body
// (which contains 115's JSON callback result when callback headers are used).
func (o *ossClient) putObject(
	ctx context.Context,
	creds ossCredentials,
	bucket, object string,
	body io.Reader,
	size int64,
	cb ossCallbackHeaders,
) ([]byte, error) {
	reqURL, err := o.buildOSSObjectURL(creds.Endpoint, bucket, object, "")
	if err != nil {
		return nil, err
	}
	if size == 0 || body == nil {
		body = http.NoBody
		size = 0
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	if o.userAgent != "" {
		req.Header.Set("User-Agent", o.userAgent)
	}
	if cb.Callback != "" {
		req.Header.Set("x-oss-callback", cb.Callback)
	}
	if cb.CallbackVar != "" {
		req.Header.Set("x-oss-callback-var", cb.CallbackVar)
	}
	signOSSRequest(req, creds, bucket, object, nil, time.Now())

	if err := o.waitPacer(ctx); err != nil {
		return nil, err
	}
	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	retryAfter := o.recordResponse(resp)

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		ossErr := parseOSSError(resp.StatusCode, raw)
		ossErr.RetryAfter = retryAfter
		return nil, ossErr
	}
	if cb.Callback != "" && resp.StatusCode != http.StatusOK {
		return nil, parseOSSError(resp.StatusCode, raw)
	}
	return raw, nil
}

// initiateMultipartUpload starts a multipart upload on Aliyun OSS and returns
// the server-assigned UploadId.
func (o *ossClient) initiateMultipartUpload(
	ctx context.Context,
	creds ossCredentials,
	bucket, object string,
	sequential bool,
) (string, error) {
	subresources := map[string]string{"uploads": ""}
	rawQuery := "uploads"
	if sequential {
		subresources["sequential"] = ""
		rawQuery = "sequential&uploads"
	}
	reqURL, err := o.buildOSSObjectURL(creds.Endpoint, bucket, object, rawQuery)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, http.NoBody)
	if err != nil {
		return "", err
	}
	req.ContentLength = 0
	if o.userAgent != "" {
		req.Header.Set("User-Agent", o.userAgent)
	}
	signOSSRequest(req, creds, bucket, object, subresources, time.Now())

	if err := o.waitPacer(ctx); err != nil {
		return "", err
	}
	resp, err := o.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	retryAfter := o.recordResponse(resp)

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		ossErr := parseOSSError(resp.StatusCode, raw)
		ossErr.RetryAfter = retryAfter
		return "", ossErr
	}
	var res ossInitiateMultipartResult
	if err := xml.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("oss initiate multipart decode XML: %w", err)
	}
	if strings.TrimSpace(res.UploadID) == "" {
		return "", errors.New("oss initiate multipart returned empty UploadId")
	}
	return res.UploadID, nil
}

// uploadPart uploads a single part (1-based partNumber) and returns its ETag.
func (o *ossClient) uploadPart(
	ctx context.Context,
	creds ossCredentials,
	bucket, object, uploadID string,
	partNumber int,
	body io.Reader,
	size int64,
) (string, error) {
	partStr := strconv.Itoa(partNumber)
	subresources := map[string]string{
		"partNumber": partStr,
		"uploadId":   uploadID,
	}
	rawQuery := "partNumber=" + url.QueryEscape(partStr) + "&uploadId=" + url.QueryEscape(uploadID)
	reqURL, err := o.buildOSSObjectURL(creds.Endpoint, bucket, object, rawQuery)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, reqURL, body)
	if err != nil {
		return "", err
	}
	req.ContentLength = size
	if o.userAgent != "" {
		req.Header.Set("User-Agent", o.userAgent)
	}
	signOSSRequest(req, creds, bucket, object, subresources, time.Now())

	if err := o.waitPacer(ctx); err != nil {
		return "", err
	}
	resp, err := o.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	retryAfter := o.recordResponse(resp)

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		ossErr := parseOSSError(resp.StatusCode, raw)
		ossErr.RetryAfter = retryAfter
		return "", ossErr
	}
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if etag == "" {
		return "", fmt.Errorf("oss upload part %d returned empty ETag", partNumber)
	}
	return etag, nil
}

// completeMultipartUpload finalizes a multipart upload with optional 115
// callback headers and returns the raw response body.
func (o *ossClient) completeMultipartUpload(
	ctx context.Context,
	creds ossCredentials,
	bucket, object, uploadID string,
	parts []ossCompletePart,
	cb ossCallbackHeaders,
) ([]byte, error) {
	sortedParts := make([]ossCompletePart, len(parts))
	copy(sortedParts, parts)
	sort.Slice(sortedParts, func(i, j int) bool {
		return sortedParts[i].PartNumber < sortedParts[j].PartNumber
	})

	payload, err := xml.Marshal(ossCompleteMultipartReq{Parts: sortedParts})
	if err != nil {
		return nil, fmt.Errorf("oss marshal CompleteMultipartUpload XML: %w", err)
	}

	subresources := map[string]string{"uploadId": uploadID}
	rawQuery := "uploadId=" + url.QueryEscape(uploadID)
	reqURL, err := o.buildOSSObjectURL(creds.Endpoint, bucket, object, rawQuery)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", "application/xml")
	if o.userAgent != "" {
		req.Header.Set("User-Agent", o.userAgent)
	}
	if cb.Callback != "" {
		req.Header.Set("x-oss-callback", cb.Callback)
	}
	if cb.CallbackVar != "" {
		req.Header.Set("x-oss-callback-var", cb.CallbackVar)
	}
	signOSSRequest(req, creds, bucket, object, subresources, time.Now())

	if err := o.waitPacer(ctx); err != nil {
		return nil, err
	}
	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	retryAfter := o.recordResponse(resp)

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		ossErr := parseOSSError(resp.StatusCode, raw)
		ossErr.RetryAfter = retryAfter
		return nil, ossErr
	}
	if cb.Callback != "" && resp.StatusCode != http.StatusOK {
		return nil, parseOSSError(resp.StatusCode, raw)
	}
	return raw, nil
}

// abortMultipartUpload performs best-effort cleanup of an abandoned multipart upload.
func (o *ossClient) abortMultipartUpload(
	ctx context.Context,
	creds ossCredentials,
	bucket, object, uploadID string,
) error {
	subresources := map[string]string{"uploadId": uploadID}
	rawQuery := "uploadId=" + url.QueryEscape(uploadID)
	reqURL, err := o.buildOSSObjectURL(creds.Endpoint, bucket, object, rawQuery)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, http.NoBody)
	if err != nil {
		return err
	}
	if o.userAgent != "" {
		req.Header.Set("User-Agent", o.userAgent)
	}
	signOSSRequest(req, creds, bucket, object, subresources, time.Now())

	if err := o.waitPacer(ctx); err != nil {
		return err
	}
	resp, err := o.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_ = o.recordResponse(resp)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}
