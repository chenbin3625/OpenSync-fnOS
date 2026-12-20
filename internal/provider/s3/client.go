// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Client is a pure-Go S3-compatible object storage client implementing provider.Backend.
type Client struct {
	endpoint             string
	baseURL              *url.URL
	region               string
	bucket               string
	accessKeyID          string
	secretAccessKey      string
	sessionToken         string
	userAgent            string
	forcePathStyle       bool
	acl                  string
	storageClass         string
	serverSideEncryption string
	chunkSize            int64
	minPartSize          int64
	uploadConcurrency    int
	directoryMarkers     bool
	rateLimitQPS         float64
	listVersion          string
	etagMD5Mode          string
	singleCopyLimit      int64

	listVersionMu       sync.Mutex
	resolvedListVersion string

	httpClient *http.Client
	ownsHTTP   bool
	limiter    *tokenBucket
	pacer      *provider.AdaptivePacer
	now        func() time.Time
}

// NewClient constructs a pure-Go S3-compatible Client from opts.
func NewClient(opts Options) (*Client, error) {
	bucket := strings.TrimSpace(opts.Bucket)
	if bucket == "" {
		return nil, errors.New("s3: bucket must not be empty")
	}
	accessKey := strings.TrimSpace(opts.AccessKeyID)
	if accessKey == "" {
		return nil, errors.New("s3: access_key_id must not be empty")
	}
	if opts.SecretAccessKey == "" {
		return nil, errors.New("s3: secret_access_key must not be empty")
	}
	userAgentSuffix, err := provider.NormalizeS3UserAgentSuffix(opts.UserAgentSuffix)
	if err != nil {
		return nil, err
	}
	userAgent := defaultUserAgent
	if userAgentSuffix != "" {
		userAgent += " (" + userAgentSuffix + ")"
	}

	providerName := strings.TrimSpace(opts.Provider)
	region := strings.TrimSpace(opts.Region)
	if region == "" {
		region = DefaultRegion
	}
	listVersion, err := normalizeListVersion(opts.ListVersion)
	if err != nil {
		return nil, err
	}
	etagMD5Mode, err := normalizeETagMD5Mode(opts.ETagMD5Mode)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimSpace(opts.Endpoint)
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://s3.%s.amazonaws.com", region)
	} else if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	endpoint = strings.TrimRight(endpoint, "/")

	baseURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("s3: invalid endpoint %q: %w", opts.Endpoint, err)
	}
	scheme := strings.ToLower(baseURL.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("s3: unsupported endpoint scheme %q (must be http or https)", baseURL.Scheme)
	}
	if baseURL.Host == "" {
		return nil, fmt.Errorf("s3: invalid endpoint %q: missing host", opts.Endpoint)
	}
	baseURL.Scheme = scheme

	forcePathStyle := resolveForcePathStyle(opts.ForcePathStyle, providerName, baseURL)

	minPartSize := opts.MinPartSize
	if minPartSize <= 0 {
		minPartSize = DefaultMinPartSize
	}
	if minPartSize > MaxPartSize {
		return nil, fmt.Errorf("s3: min_part_size must be <= %d bytes", MaxPartSize)
	}
	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if chunkSize > MaxPartSize {
		return nil, fmt.Errorf("s3: chunk_size must be <= %d bytes", MaxPartSize)
	}
	if chunkSize < minPartSize {
		chunkSize = minPartSize
	}

	uploadConc := opts.UploadConcurrency
	if uploadConc <= 0 {
		uploadConc = DefaultUploadConcurrency
	}
	if uploadConc > MaxUploadConcurrency {
		uploadConc = MaxUploadConcurrency
	}

	httpClient := opts.HTTPClient
	ownsHTTP := httpClient == nil
	if ownsHTTP {
		httpClient, err = provider.NewHTTPClientWithOptions(provider.HTTPClientOptions{
			ProxyURL:           opts.ProxyURL,
			InsecureSkipVerify: opts.InsecureSkipVerify,
			DisableHTTP2:       opts.DisableHTTP2,
		})
		if err != nil {
			return nil, fmt.Errorf("s3: configure http client: %w", err)
		}
	}

	return &Client{
		endpoint:             endpoint,
		baseURL:              baseURL,
		region:               region,
		bucket:               bucket,
		accessKeyID:          accessKey,
		secretAccessKey:      opts.SecretAccessKey,
		sessionToken:         strings.TrimSpace(opts.SessionToken),
		userAgent:            userAgent,
		forcePathStyle:       forcePathStyle,
		acl:                  strings.TrimSpace(opts.ACL),
		storageClass:         strings.TrimSpace(opts.StorageClass),
		serverSideEncryption: strings.TrimSpace(opts.ServerSideEncryption),
		chunkSize:            chunkSize,
		minPartSize:          minPartSize,
		uploadConcurrency:    uploadConc,
		directoryMarkers:     opts.DirectoryMarkers,
		rateLimitQPS:         opts.RateLimitQPS,
		listVersion:          listVersion,
		etagMD5Mode:          etagMD5Mode,
		singleCopyLimit:      defaultSingleCopyLimit,
		httpClient:           httpClient,
		ownsHTTP:             ownsHTTP,
		limiter:              newTokenBucket(opts.RateLimitQPS),
		pacer:                opts.Pacer,
		now:                  time.Now,
	}, nil
}

func normalizeListVersion(raw string) (string, error) {
	version := strings.ToLower(strings.TrimSpace(raw))
	if version == "" {
		version = listVersionAuto
	}
	switch version {
	case listVersionAuto, listVersionV1, listVersionV2:
		return version, nil
	default:
		return "", fmt.Errorf("%w: list_version must be auto, 1, or 2 (got %q)", provider.ErrInvalidS3Config, raw)
	}
}

func normalizeETagMD5Mode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		mode = etagMD5Auto
	}
	switch mode {
	case etagMD5Auto, etagMD5Always, etagMD5Never:
		return mode, nil
	default:
		return "", fmt.Errorf("%w: etag_md5_mode must be auto, always, or never (got %q)", provider.ErrInvalidS3Config, raw)
	}
}

// Pacer returns the shared account-level AdaptivePacer if configured.
func (c *Client) Pacer() *provider.AdaptivePacer { return c.pacer }

// Bucket returns the configured bucket name.
func (c *Client) Bucket() string { return c.bucket }

// Endpoint returns the normalized S3 endpoint URL.
func (c *Client) Endpoint() string { return c.endpoint }

// Region returns the SigV4 signing region.
func (c *Client) Region() string { return c.region }

// ForcePathStyle reports whether requests use path-style addressing.
func (c *Client) ForcePathStyle() bool { return c.forcePathStyle }

// resolveForcePathStyle determines whether path-style URL addressing should be used.
// When explicit is non-nil, its value is always honored. Otherwise:
//   - localhost, *.localhost, and literal IP addresses -> path-style (true)
//   - MinIO, Ceph, SeaweedFS, Garage, RustFS, Cloudflare R2 -> path-style (true)
//   - Known virtual-host cloud S3 endpoints (AWS, Aliyun OSS, Tencent COS, Huawei OBS,
//     Backblaze B2, Wasabi, DigitalOcean Spaces, Qiniu, Volcengine, etc.) -> virtual-host (false)
//   - Unrecognized custom non-AWS endpoints -> path-style (true)
func resolveForcePathStyle(explicit *bool, providerName string, baseURL *url.URL) bool {
	if explicit != nil {
		return *explicit
	}

	host := strings.ToLower(strings.TrimSpace(baseURL.Hostname()))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host) != nil {
		return true
	}

	prov := strings.ToLower(strings.TrimSpace(providerName))
	switch prov {
	case "minio", "ceph", "seaweedfs", "garage", "rustfs", "cloudflare", "r2", "cloudflarer2":
		return true
	}
	if strings.HasSuffix(host, ".r2.cloudflarestorage.com") {
		return true
	}

	virtualHostSuffixes := []string{
		".amazonaws.com",
		".amazonaws.com.cn",
		".aliyuncs.com",
		".myqcloud.com",
		".myhuaweicloud.com",
		".backblazeb2.com",
		".wasabisys.com",
		".digitaloceanspaces.com",
		".qiniucs.com",
		".volces.com",
		".bcebos.com",
		".ufileos.com",
		".jdcloud-oss.com",
		".scw.cloud",
		".vultrobjects.com",
		".linodeobjects.com",
		".oraclecloud.com",
		".cloud-object-storage.appdomain.cloud",
	}
	for _, suffix := range virtualHostSuffixes {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}

	switch prov {
	case "aws", "amazon", "alibaba", "aliyun", "oss", "tencent", "tencentcos", "cos",
		"huawei", "huaweiobs", "obs", "backblaze", "b2", "wasabi", "digitalocean":
		return false
	}

	// Custom self-hosted / non-AWS domains default safely to path-style.
	return true
}

func (c *Client) parseObjectETag(rawETag, objectSSE string) (string, provider.HashAlgo, string) {
	sse := strings.TrimSpace(objectSSE)
	if sse == "" {
		sse = c.serverSideEncryption
	}
	return parseETagWithMode(rawETag, c.etagMD5Mode, sse)
}

func readResponseBody(resp *http.Response, limit int64) ([]byte, error) {
	if resp == nil || resp.Body == nil || resp.StatusCode == http.StatusNoContent ||
		(resp.ContentLength == 0 && resp.Header.Get("Content-Length") == "0") {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

func (c *Client) doRequest(
	ctx context.Context,
	method string,
	key string,
	query url.Values,
	payload []byte,
	extraHeaders map[string]string,
) (*http.Response, error) {
	return c.doRequestWithHash(ctx, method, key, query, payload, "", extraHeaders)
}

func (c *Client) doRequestWithHash(
	ctx context.Context,
	method string,
	key string,
	query url.Values,
	payload []byte,
	payloadHash string,
	extraHeaders map[string]string,
) (*http.Response, error) {
	if c.pacer != nil {
		if err := c.pacer.Wait(ctx); err != nil {
			return nil, err
		}
	} else if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	rawURL, host, canonicalURI, canonicalQuery := buildURL(c.baseURL, c.forcePathStyle, c.bucket, key, query)

	var body io.Reader
	if len(payload) > 0 {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, fmt.Errorf("s3: build %s request: %w", method, err)
	}
	req.Host = host
	if len(payload) > 0 {
		req.ContentLength = int64(len(payload))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(payload)), nil
		}
	}
	for k, v := range extraHeaders {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("User-Agent", c.userAgent)

	if len(payload) == 0 {
		payloadHash = emptyPayloadSHA256
	} else if payloadHash == "" {
		payloadHash = sha256Hex(payload)
	}

	signRequest(
		req,
		canonicalURI,
		canonicalQuery,
		payloadHash,
		c.now(),
		c.region,
		c.accessKeyID,
		c.secretAccessKey,
		c.sessionToken,
	)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if c.pacer != nil {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), c.now())
			c.pacer.OnRateLimit(retryAfter)
		} else if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			c.pacer.OnSuccess()
		}
	}
	return resp, nil
}

func (c *Client) objectWriteHeaders(contentType string) map[string]string {
	headers := make(map[string]string, 4)
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	if c.acl != "" {
		headers["X-Amz-Acl"] = c.acl
	}
	if c.storageClass != "" {
		headers["X-Amz-Storage-Class"] = c.storageClass
	}
	if c.serverSideEncryption != "" {
		headers["X-Amz-Server-Side-Encryption"] = c.serverSideEncryption
	}
	return headers
}

func (c *Client) parseErrorResponse(op string, resp *http.Response, body []byte) error {
	var xmlErr s3ErrorXML
	if len(body) > 0 {
		_ = xml.Unmarshal(body, &xmlErr)
	}
	apiErr := &APIError{
		StatusCode: resp.StatusCode,
		Code:       strings.TrimSpace(xmlErr.Code),
		Message:    strings.TrimSpace(xmlErr.Message),
		RequestID:  strings.TrimSpace(xmlErr.RequestID),
		Operation:  op,
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: %w。请检查 S3 凭据和网关的 User-Agent 白名单", provider.ErrAuthExpired, apiErr)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		return &provider.RateLimitError{
			RetryAfter: provider.ParseRetryAfter(resp.Header.Get("Retry-After"), c.now()),
			Message:    apiErr.Error(),
		}
	}

	switch apiErr.Code {
	case "InvalidAccessKeyId", "SignatureDoesNotMatch", "ExpiredToken",
		"InvalidToken", "TokenRefreshRequired", "AccountProblem":
		return fmt.Errorf("%w: %w", provider.ErrAuthExpired, apiErr)
	case "QuotaExceeded", "BucketQuotaExceeded", "StorageQuotaExceeded", "InsufficientCapacity":
		return fmt.Errorf("%w: %w", provider.ErrQuotaExceeded, apiErr)
	case "SlowDown", "RequestLimitExceeded", "Throttling", "ThrottlingException",
		"TooManyRequests", "ServiceUnavailable":
		return &provider.RateLimitError{
			RetryAfter: provider.ParseRetryAfter(resp.Header.Get("Retry-After"), c.now()),
			Message:    apiErr.Error(),
		}
	case "NoSuchKey", "NoSuchBucket", "NotFound":
		return fmt.Errorf("%w: %w", provider.ErrNotFound, apiErr)
	case "AccessDenied", "AllAccessDisabled":
		return fmt.Errorf("%w: %w", provider.ErrPermissionDenied, apiErr)
	}

	switch resp.StatusCode {
	case http.StatusForbidden:
		return fmt.Errorf("%w: %w", provider.ErrPermissionDenied, apiErr)
	case http.StatusInsufficientStorage:
		return fmt.Errorf("%w: %w", provider.ErrQuotaExceeded, apiErr)
	case http.StatusNotFound:
		return fmt.Errorf("%w: %w", provider.ErrNotFound, apiErr)
	default:
		return apiErr
	}
}

func (c *Client) headBucket(ctx context.Context) (int, error) {
	resp, err := c.doRequest(ctx, http.MethodHead, "", nil, nil, nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, nil
	}
	if resp.StatusCode == http.StatusForbidden {
		// S3 HEAD responses do not carry an XML error body. Probe a one-object
		// list so InvalidAccessKeyId/QuotaExceeded/AccessDenied can be
		// distinguished instead of treating every 403 as a permission error.
		_ = resp.Body.Close()
		if _, listErr := c.listPage(ctx, "", "", "", 1); listErr != nil {
			return resp.StatusCode, listErr
		}
	}
	return resp.StatusCode, c.parseErrorResponse("HeadBucket", resp, nil)
}

func (c *Client) cachedListVersion() string {
	c.listVersionMu.Lock()
	defer c.listVersionMu.Unlock()
	return c.resolvedListVersion
}

func (c *Client) cacheListVersion(version string) {
	c.listVersionMu.Lock()
	c.resolvedListVersion = version
	c.listVersionMu.Unlock()
}

func (c *Client) listPage(
	ctx context.Context,
	prefix string,
	delimiter string,
	token string,
	maxKeys int,
) (*listPageResult, error) {
	version := c.listVersion
	if version == listVersionAuto {
		version = c.cachedListVersion()
		if version == "" {
			page, err := c.listPageV2(ctx, prefix, delimiter, token, maxKeys)
			if err == nil {
				c.cacheListVersion(listVersionV2)
				return page, nil
			}
			if !isListV2CompatibilityError(err) {
				return nil, err
			}
			page, err = c.listPageV1(ctx, prefix, delimiter, token, maxKeys)
			if err != nil {
				return nil, err
			}
			c.cacheListVersion(listVersionV1)
			return page, nil
		}
	}

	switch version {
	case listVersionV1:
		return c.listPageV1(ctx, prefix, delimiter, token, maxKeys)
	case listVersionV2:
		return c.listPageV2(ctx, prefix, delimiter, token, maxKeys)
	default:
		return nil, fmt.Errorf("s3: invalid list version %q", version)
	}
}

func isListV2CompatibilityError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == http.StatusMethodNotAllowed || apiErr.StatusCode == http.StatusNotImplemented {
		return true
	}
	switch apiErr.Code {
	case "NotImplemented", "NotSupported", "UnsupportedOperation",
		"InvalidRequest", "MethodNotAllowed", "InvalidArgument":
		return true
	default:
		return false
	}
}

func (c *Client) listPageV2(
	ctx context.Context,
	prefix string,
	delimiter string,
	continuationToken string,
	maxKeys int,
) (*listPageResult, error) {
	parsed, err := c.fetchListObjectsV2(ctx, prefix, delimiter, continuationToken, maxKeys)
	if err != nil {
		return nil, err
	}
	return &listPageResult{
		Contents:       parsed.Contents,
		CommonPrefixes: parsed.CommonPrefixes,
		IsTruncated:    parsed.IsTruncated,
		NextToken:      parsed.NextContinuationToken,
	}, nil
}

func (c *Client) listPageV1(
	ctx context.Context,
	prefix string,
	delimiter string,
	marker string,
	maxKeys int,
) (*listPageResult, error) {
	q := url.Values{}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if delimiter != "" {
		q.Set("delimiter", delimiter)
	}
	if marker != "" {
		q.Set("marker", marker)
	}
	if maxKeys > 0 {
		q.Set("max-keys", strconv.Itoa(maxKeys))
	}

	resp, err := c.doRequest(ctx, http.MethodGet, "", q, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, readErr := readResponseBody(resp, 16<<20)
	if readErr != nil {
		return nil, fmt.Errorf("s3: read ListObjectsV1 response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse("ListObjectsV1", resp, body)
	}

	var parsed listBucketResultV1
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("s3: decode ListObjectsV1 XML: %w", err)
	}
	nextToken := strings.TrimSpace(parsed.NextMarker)
	if nextToken == "" && parsed.IsTruncated {
		nextToken = lastListMarker(parsed.Contents, parsed.CommonPrefixes)
	}
	return &listPageResult{
		Contents:       parsed.Contents,
		CommonPrefixes: parsed.CommonPrefixes,
		IsTruncated:    parsed.IsTruncated,
		NextToken:      nextToken,
	}, nil
}

func (c *Client) fetchListObjectsV2(
	ctx context.Context,
	prefix string,
	delimiter string,
	continuationToken string,
	maxKeys int,
) (*listBucketResultV2, error) {
	q := url.Values{
		"list-type": {"2"},
	}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if delimiter != "" {
		q.Set("delimiter", delimiter)
	}
	if continuationToken != "" {
		q.Set("continuation-token", continuationToken)
	}
	if maxKeys > 0 {
		q.Set("max-keys", strconv.Itoa(maxKeys))
	}

	resp, err := c.doRequest(ctx, http.MethodGet, "", q, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, readErr := readResponseBody(resp, 16<<20)
	if readErr != nil {
		return nil, fmt.Errorf("s3: read ListObjectsV2 response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse("ListObjectsV2", resp, body)
	}

	var parsed listBucketResultV2
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("s3: decode ListObjectsV2 XML: %w", err)
	}
	return &parsed, nil
}

func (c *Client) listAllKeys(ctx context.Context, prefix string) ([]string, error) {
	objects, err := c.listAllObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(objects))
	for _, object := range objects {
		keys = append(keys, object.RelPath)
	}
	return keys, nil
}

func (c *Client) listAllObjects(ctx context.Context, prefix string) ([]provider.RemoteEntry, error) {
	var objects []provider.RemoteEntry
	token := ""
	seen := make(map[string]struct{})
	for {
		page, err := c.listPage(ctx, prefix, "", token, defaultListMaxKeys)
		if err != nil {
			return nil, err
		}
		for _, obj := range page.Contents {
			if obj.Key == "" {
				continue
			}
			etag, hashAlgo, hashVal := c.parseObjectETag(obj.ETag, obj.ServerSideEncryption)
			objects = append(objects, provider.RemoteEntry{
				Name:     path.Base(obj.Key),
				RelPath:  obj.Key,
				Size:     obj.Size,
				ModTime:  parseS3Time(obj.LastModified),
				HashAlgo: hashAlgo,
				Hash:     hashVal,
				ETag:     etag,
			})
		}
		if !page.IsTruncated {
			break
		}
		if page.NextToken == "" {
			return nil, errors.New("s3: ListObjects truncated response missing next token")
		}
		if _, exists := seen[page.NextToken]; exists {
			return nil, errors.New("s3: ListObjects returned a repeated next token")
		}
		seen[page.NextToken] = struct{}{}
		token = page.NextToken
	}
	return objects, nil
}

func (c *Client) headObject(ctx context.Context, key string) (provider.RemoteEntry, error) {
	resp, err := c.doRequest(ctx, http.MethodHead, key, nil, nil, nil)
	if err != nil {
		return provider.RemoteEntry{}, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return provider.RemoteEntry{}, c.parseErrorResponse("HeadObject", resp, nil)
	}

	size := resp.ContentLength
	if size < 0 {
		if rawLen := strings.TrimSpace(resp.Header.Get("Content-Length")); rawLen != "" {
			if parsed, pErr := strconv.ParseInt(rawLen, 10, 64); pErr == nil {
				size = parsed
			}
		}
		if size < 0 {
			size = 0
		}
	}

	serverSideEncryption := strings.TrimSpace(resp.Header.Get("X-Amz-Server-Side-Encryption"))
	if strings.TrimSpace(resp.Header.Get("X-Amz-Server-Side-Encryption-Customer-Algorithm")) != "" {
		serverSideEncryption += " sse-c"
	}
	etag, hashAlgo, hashVal := c.parseObjectETag(resp.Header.Get("ETag"), serverSideEncryption)
	modTime := parseS3Time(resp.Header.Get("Last-Modified"))

	return provider.RemoteEntry{
		Name:     path.Base(key),
		RelPath:  key,
		IsDir:    false,
		Size:     size,
		ModTime:  modTime,
		HashAlgo: hashAlgo,
		Hash:     hashVal,
		ETag:     etag,
		MimeType: strings.TrimSpace(resp.Header.Get("Content-Type")),
	}, nil
}

func (c *Client) putObject(ctx context.Context, key string, data []byte, contentType string) (string, error) {
	headers := c.objectWriteHeaders(contentType)
	sum := md5.Sum(data)
	headers["Content-MD5"] = base64.StdEncoding.EncodeToString(sum[:])

	resp, err := c.doRequest(ctx, http.MethodPut, key, nil, data, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := readResponseBody(resp, 256<<10)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", c.parseErrorResponse("PutObject", resp, body)
	}
	return strings.TrimSpace(resp.Header.Get("ETag")), nil
}

func (c *Client) getObject(ctx context.Context, key string, offset int64) (io.ReadCloser, error) {
	var headers map[string]string
	if offset > 0 {
		headers = map[string]string{
			"Range": fmt.Sprintf("bytes=%d-", offset),
		}
	}
	resp, err := c.doRequest(ctx, http.MethodGet, key, nil, nil, headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		body, _ := readResponseBody(resp, 256<<10)
		_ = resp.Body.Close()
		return nil, c.parseErrorResponse("GetObject", resp, body)
	}
	// If the server ignored Range and returned 200 OK, advance past offset cleanly.
	if offset > 0 && resp.StatusCode == http.StatusOK {
		if _, copyErr := io.CopyN(io.Discard, resp.Body, offset); copyErr != nil {
			_ = resp.Body.Close()
			if errors.Is(copyErr, io.EOF) {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return nil, fmt.Errorf("s3: skip %d bytes on 200 OK GetObject: %w", offset, copyErr)
		}
	}
	return resp.Body, nil
}

func (c *Client) deleteObject(ctx context.Context, key string) error {
	resp, err := c.doRequest(ctx, http.MethodDelete, key, nil, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := readResponseBody(resp, 256<<10)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return c.parseErrorResponse("DeleteObject", resp, body)
}

func (c *Client) deleteObjects(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	reqBody := deleteObjectsRequest{
		Quiet:   true,
		Objects: make([]deleteObjectsObject, len(keys)),
	}
	for i, k := range keys {
		reqBody.Objects[i] = deleteObjectsObject{Key: k}
	}
	payload, err := xml.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("s3: marshal DeleteObjects XML: %w", err)
	}
	sum := md5.Sum(payload)
	headers := map[string]string{
		"Content-Type": "application/xml",
		"Content-MD5":  base64.StdEncoding.EncodeToString(sum[:]),
	}
	resp, err := c.doRequest(ctx, http.MethodPost, "", url.Values{"delete": {""}}, payload, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, readErr := readResponseBody(resp, 2<<20)
	if readErr != nil {
		return fmt.Errorf("s3: read DeleteObjects response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.parseErrorResponse("DeleteObjects", resp, body)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var envelope struct {
		XMLName xml.Name
	}
	if err := xml.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("s3: decode DeleteObjects XML: %w", err)
	}
	if strings.EqualFold(envelope.XMLName.Local, "Error") {
		return c.parseErrorResponse("DeleteObjects", resp, body)
	}
	var result deleteObjectsResult
	if err := xml.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("s3: decode DeleteObjects XML: %w", err)
	}
	for _, item := range result.Errors {
		code := strings.TrimSpace(item.Code)
		if code == "NoSuchKey" {
			continue
		}
		return c.parseErrorResponse("DeleteObjects", resp, []byte(fmt.Sprintf(
			"<Error><Code>%s</Code><Message>%s</Message></Error>",
			xmlEscape(code),
			xmlEscape(strings.TrimSpace(item.Key+": "+item.Message)),
		)))
	}
	return nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (c *Client) copyObjectSingle(ctx context.Context, srcKey, dstKey, sourceETag string) error {
	headers := c.objectWriteHeaders("")
	headers["X-Amz-Copy-Source"] = encodeCopySource(c.bucket, srcKey)
	headers["X-Amz-Copy-Source-If-Match"] = conditionalETag(sourceETag)
	headers["If-None-Match"] = "*"

	resp, err := c.doRequest(ctx, http.MethodPut, dstKey, nil, nil, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readResponseBody(resp, 256<<10)
	if err != nil {
		return fmt.Errorf("s3: read CopyObject response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.parseErrorResponse("CopyObject", resp, body)
	}
	var result struct {
		XMLName xml.Name
		ETag    string `xml:"ETag"`
	}
	if err := xml.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("s3: decode CopyObject result: %w", err)
	}
	// S3 CopyObject can report an embedded <Error> inside an HTTP 200 response.
	if strings.EqualFold(result.XMLName.Local, "Error") {
		return c.parseErrorResponse("CopyObject", resp, body)
	}
	if !strings.EqualFold(result.XMLName.Local, "CopyObjectResult") {
		return fmt.Errorf("s3: unexpected CopyObject response element %q", result.XMLName.Local)
	}
	if strings.TrimSpace(result.ETag) == "" {
		return errors.New("s3: CopyObject result did not confirm the destination")
	}
	return nil
}

func (c *Client) deleteObjectIfMatch(ctx context.Context, key, etag string) error {
	headers := map[string]string{"If-Match": conditionalETag(etag)}
	resp, err := c.doRequest(ctx, http.MethodDelete, key, nil, nil, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := readResponseBody(resp, 256<<10)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return c.parseErrorResponse("DeleteObject", resp, body)
}

func conditionalETag(etag string) string {
	etag = strings.TrimSpace(etag)
	if etag == "" || strings.HasPrefix(etag, `"`) || strings.HasPrefix(etag, "W/") {
		return etag
	}
	return `"` + etag + `"`
}

// --- Pure-Go token bucket rate limiter ---

type tokenBucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate float64) *tokenBucket {
	if rate <= 0 {
		return nil
	}
	burst := math.Ceil(rate)
	if burst < 1 {
		burst = 1
	}
	return &tokenBucket{
		rate:   rate,
		burst:  burst,
		tokens: burst,
		last:   time.Now(),
	}
}

func (tb *tokenBucket) Wait(ctx context.Context) error {
	if tb == nil || tb.rate <= 0 {
		return ctx.Err()
	}
	for {
		tb.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(tb.last).Seconds()
		if elapsed > 0 {
			tb.tokens += elapsed * tb.rate
			if tb.tokens > tb.burst {
				tb.tokens = tb.burst
			}
			tb.last = now
		}
		if tb.tokens >= 1 {
			tb.tokens -= 1
			tb.mu.Unlock()
			return nil
		}
		waitSec := (1 - tb.tokens) / tb.rate
		tb.mu.Unlock()

		waitDur := time.Duration(waitSec * float64(time.Second))
		if waitDur < 5*time.Millisecond {
			waitDur = 5 * time.Millisecond
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
