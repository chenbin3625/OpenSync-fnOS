// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// --- Stateful in-memory mock S3 server ---

type mockObject struct {
	data         []byte
	etag         string
	modTime      time.Time
	contentType  string
	acl          string
	storageClass string
	sse          string
}

type mockMultipartSession struct {
	key          string
	parts        map[int][]byte
	partETags    map[int]string
	acl          string
	storageClass string
	sse          string
}

type mockRawResponse struct {
	status  int
	body    string
	headers map[string]string
}

type mockListEntry struct {
	isPrefix bool
	key      string
	obj      *mockObject
}

type mockS3Server struct {
	mu sync.Mutex

	bucket          string
	accessKey       string
	secretKey       string
	sessionToken    string
	region          string
	virtualHostMode bool

	objects     map[string]*mockObject
	uploads     map[string]*mockMultipartSession
	nextUploadN int

	// Observability & fault injection knobs
	lastAuthHeader             string
	lastRequestHost            string
	lastRequestPath            string
	lastUserAgent              string
	headBucket405              bool
	ignoreRangeHeader          bool
	deleteReturns404           bool
	listPageSize               int
	listPartsPageSize          int
	listV1Requests             int
	listV2Requests             int
	listV2ErrorStatus          int
	listV2ErrorCode            string
	omitV1NextMarker           bool
	partUploadCounts           map[int]int
	abortedUploads             []string
	failUploadPartHook         func(partNum int, attempt int) (status int, code string, msg string)
	failUploadRetryAfter       string
	copyObjectCalls            int
	copyObjectErrorStatus      int
	copyObjectErrorCode        string
	uploadPartCopyCalls        int
	uploadPartCopyETags        []string
	uploadPartCopyUnsupported  bool
	failUploadPartCopyPart     int
	failUploadPartCopyStatus   int
	failUploadPartCopyCode     string
	afterUploadPartCopyHook    func(part int)
	beforeDeleteObjectHook     func(key string)
	beforeCompletePartCopyHook func(key string)
	deleteObjectETags          []string
	completeResponse           *mockRawResponse
	forceErrorStatus           int
	forceErrorCode             string
	forceErrorMessage          string
	forceRetryAfter            string
	verifySigV4Strict          bool
	recordedWriteHeader        map[string]string

	srv *httptest.Server
}

func newMockS3Server(t *testing.T, bucket string) *mockS3Server {
	t.Helper()
	m := &mockS3Server{
		bucket:            bucket,
		accessKey:         "AKIAIOSFODNN7EXAMPLE",
		secretKey:         "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		region:            "us-east-1",
		objects:           make(map[string]*mockObject),
		uploads:           make(map[string]*mockMultipartSession),
		partUploadCounts:  make(map[int]int),
		verifySigV4Strict: true,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockS3Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.lastAuthHeader = r.Header.Get("Authorization")
	m.lastRequestHost = r.Host
	m.lastRequestPath = r.URL.Path
	m.lastUserAgent = r.UserAgent()

	// Check injected global error first (for error classification tests).
	if m.forceErrorStatus != 0 {
		if m.forceRetryAfter != "" {
			w.Header().Set("Retry-After", m.forceRetryAfter)
		}
		writeS3Error(w, m.forceErrorStatus, m.forceErrorCode, m.forceErrorMessage)
		return
	}

	// Verify SigV4 Authorization header presence and (optionally) exact signature match.
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		writeS3Error(w, http.StatusForbidden, "AccessDenied", "missing AWS4-HMAC-SHA256 Authorization header")
		return
	}
	if m.sessionToken != "" && r.Header.Get("X-Amz-Security-Token") != m.sessionToken {
		writeS3Error(w, http.StatusForbidden, "ExpiredToken", "session token mismatch")
		return
	}
	if m.verifySigV4Strict {
		if err := m.verifySignature(r, body); err != nil {
			writeS3Error(w, http.StatusForbidden, "SignatureDoesNotMatch", err.Error())
			return
		}
	}

	// Resolve bucket and key from path-style or virtual-host style URL.
	reqBucket, key := m.extractBucketAndKey(r)
	if reqBucket != m.bucket {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket "+reqBucket+" not found")
		return
	}

	q := r.URL.Query()

	// Bucket-level operations
	if key == "" {
		switch r.Method {
		case http.MethodHead:
			if m.headBucket405 {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodGet:
			if q.Get("list-type") == "2" {
				m.listV2Requests++
				if m.listV2ErrorStatus != 0 {
					writeS3Error(w, m.listV2ErrorStatus, m.listV2ErrorCode, "injected ListObjectsV2 failure")
					return
				}
				m.handleListObjectsV2(w, q)
				return
			}
			m.listV1Requests++
			m.handleListObjectsV1(w, q)
			return
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
	}

	// Multipart operations
	if _, isInit := q["uploads"]; isInit && r.Method == http.MethodPost {
		m.handleCreateMultipart(w, r, key)
		return
	}
	if uploadID := q.Get("uploadId"); uploadID != "" {
		switch r.Method {
		case http.MethodPut:
			if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
				m.handleUploadPartCopy(w, r, key, uploadID, q.Get("partNumber"), copySrc)
				return
			}
			m.handleUploadPart(w, r, key, uploadID, q.Get("partNumber"), body)
			return
		case http.MethodGet:
			m.handleListParts(w, key, uploadID, q.Get("part-number-marker"))
			return
		case http.MethodPost:
			m.handleCompleteMultipart(w, r, key, uploadID, body)
			return
		case http.MethodDelete:
			m.handleAbortMultipart(w, uploadID)
			return
		}
	}

	// Object operations
	switch r.Method {
	case http.MethodHead:
		m.handleHeadObject(w, key)
	case http.MethodGet:
		m.handleGetObject(w, r, key)
	case http.MethodPut:
		if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
			m.copyObjectCalls++
			if m.copyObjectErrorStatus != 0 {
				writeS3Error(w, m.copyObjectErrorStatus, m.copyObjectErrorCode, "injected CopyObject failure")
				return
			}
			m.handleCopyObject(w, r, copySrc, key)
			return
		}
		m.handlePutObject(w, r, key, body)
	case http.MethodDelete:
		m.handleDeleteObject(w, r, key)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *mockS3Server) extractBucketAndKey(r *http.Request) (string, string) {
	if m.virtualHostMode {
		hostOnly := r.Host
		if idx := strings.LastIndexByte(hostOnly, ':'); idx > 0 {
			hostOnly = hostOnly[:idx]
		}
		b, _, _ := strings.Cut(hostOnly, ".")
		key := strings.TrimPrefix(r.URL.Path, "/")
		return b, key
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	b, key, _ := strings.Cut(trimmed, "/")
	return b, key
}

func (m *mockS3Server) verifySignature(r *http.Request, body []byte) error {
	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		return errors.New("missing X-Amz-Date")
	}
	t, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return fmt.Errorf("invalid X-Amz-Date: %w", err)
	}

	payloadHash := sha256Hex(body)
	if got := r.Header.Get("X-Amz-Content-Sha256"); got != payloadHash {
		return fmt.Errorf("payload hash mismatch: got %q, want %q", got, payloadHash)
	}

	// Recompute canonical request using the exact wire URI and query.
	rawURI := r.URL.EscapedPath()
	if rawURI == "" {
		rawURI = "/"
	}
	canonicalQuery := encodeCanonicalQuery(r.URL.Query())

	// Parse SignedHeaders from Authorization header.
	auth := r.Header.Get("Authorization")
	const sigPrefix = "AWS4-HMAC-SHA256 "
	rest := strings.TrimPrefix(auth, sigPrefix)
	var signedHeadersList, gotSig, gotCred string
	for _, part := range strings.Split(rest, ",") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch k {
		case "Credential":
			gotCred = v
		case "SignedHeaders":
			signedHeadersList = v
		case "Signature":
			gotSig = v
		}
	}
	dateStamp := t.UTC().Format("20060102")
	wantScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, m.region)
	wantCred := m.accessKey + "/" + wantScope
	if gotCred != wantCred {
		return fmt.Errorf("credential mismatch: got %q, want %q", gotCred, wantCred)
	}

	var canonicalHeaders strings.Builder
	for _, hk := range strings.Split(signedHeadersList, ";") {
		var val string
		if hk == "host" {
			val = canonicalHeaderValue(r.Host)
		} else {
			vals := r.Header.Values(hk)
			cleaned := make([]string, 0, len(vals))
			for _, v := range vals {
				cleaned = append(cleaned, canonicalHeaderValue(v))
			}
			val = strings.Join(cleaned, ",")
		}
		canonicalHeaders.WriteString(hk)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(val)
		canonicalHeaders.WriteByte('\n')
	}

	canonicalReq := strings.Join([]string{
		r.Method,
		rawURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeadersList,
		payloadHash,
	}, "\n")

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		wantScope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+m.secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(m.region))
	kService := hmacSHA256(kRegion, []byte("s3"))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	wantSig := hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))

	if gotSig != wantSig {
		return fmt.Errorf("signature mismatch: got %q, want %q\ncanonicalReq:\n%s", gotSig, wantSig, canonicalReq)
	}
	return nil
}

func (m *mockS3Server) listEntries(prefix, delimiter string) []mockListEntry {
	allKeys := make([]string, 0, len(m.objects))
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			allKeys = append(allKeys, k)
		}
	}
	sort.Strings(allKeys)

	var items []mockListEntry
	seenPrefixes := make(map[string]struct{})
	for _, k := range allKeys {
		if delimiter != "" {
			rest := strings.TrimPrefix(k, prefix)
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				cp := prefix + rest[:idx+len(delimiter)]
				// Exact directory marker matching prefix itself stays in Contents.
				if k == prefix {
					items = append(items, mockListEntry{key: k, obj: m.objects[k]})
					continue
				}
				if _, seen := seenPrefixes[cp]; !seen {
					seenPrefixes[cp] = struct{}{}
					items = append(items, mockListEntry{isPrefix: true, key: cp})
				}
				continue
			}
		}
		items = append(items, mockListEntry{key: k, obj: m.objects[k]})
	}
	return items
}

func (m *mockS3Server) listMaxKeys(q url.Values) int {
	maxKeys := 1000
	if mk := q.Get("max-keys"); mk != "" {
		if parsed, err := strconv.Atoi(mk); err == nil && parsed > 0 {
			maxKeys = parsed
		}
	}
	if m.listPageSize > 0 && m.listPageSize < maxKeys {
		maxKeys = m.listPageSize
	}
	return maxKeys
}

func (m *mockS3Server) handleListObjectsV2(w http.ResponseWriter, q url.Values) {
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	token := q.Get("continuation-token")
	maxKeys := m.listMaxKeys(q)
	items := m.listEntries(prefix, delimiter)

	start := 0
	if token != "" {
		if parsed, err := strconv.Atoi(token); err == nil && parsed >= 0 {
			start = parsed
		}
	}
	if start > len(items) {
		start = len(items)
	}
	end := start + maxKeys
	isTruncated := false
	nextToken := ""
	if end < len(items) {
		isTruncated = true
		nextToken = strconv.Itoa(end)
	} else {
		end = len(items)
	}

	var res listBucketResultV2
	res.IsTruncated = isTruncated
	res.NextContinuationToken = nextToken
	for _, item := range items[start:end] {
		if item.isPrefix {
			res.CommonPrefixes = append(res.CommonPrefixes, s3CommonPrefix{Prefix: item.key})
		} else {
			res.Contents = append(res.Contents, s3ObjectEntry{
				Key:                  item.key,
				LastModified:         item.obj.modTime.UTC().Format(time.RFC3339),
				ETag:                 item.obj.etag,
				Size:                 int64(len(item.obj.data)),
				ServerSideEncryption: item.obj.sse,
			})
		}
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(res)
}

func (m *mockS3Server) handleListObjectsV1(w http.ResponseWriter, q url.Values) {
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	marker := q.Get("marker")
	maxKeys := m.listMaxKeys(q)
	items := m.listEntries(prefix, delimiter)

	start := 0
	if marker != "" {
		for start < len(items) && items[start].key <= marker {
			start++
		}
	}
	end := start + maxKeys
	isTruncated := false
	if end < len(items) {
		isTruncated = true
	} else {
		end = len(items)
	}

	var res listBucketResultV1
	res.IsTruncated = isTruncated
	if isTruncated && !m.omitV1NextMarker && end > start {
		res.NextMarker = items[end-1].key
	}
	for _, item := range items[start:end] {
		if item.isPrefix {
			res.CommonPrefixes = append(res.CommonPrefixes, s3CommonPrefix{Prefix: item.key})
		} else {
			res.Contents = append(res.Contents, s3ObjectEntry{
				Key:                  item.key,
				LastModified:         item.obj.modTime.UTC().Format(time.RFC3339),
				ETag:                 item.obj.etag,
				Size:                 int64(len(item.obj.data)),
				ServerSideEncryption: item.obj.sse,
			})
		}
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(res)
}

func (m *mockS3Server) handleHeadObject(w http.ResponseWriter, key string) {
	obj, ok := m.objects[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))
	if obj.sse != "" {
		w.Header().Set("X-Amz-Server-Side-Encryption", obj.sse)
	}
	if obj.contentType != "" {
		w.Header().Set("Content-Type", obj.contentType)
	}
	w.WriteHeader(http.StatusOK)
}

func (m *mockS3Server) handleGetObject(w http.ResponseWriter, r *http.Request, key string) {
	obj, ok := m.objects[key]
	if !ok {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "key "+key+" not found")
		return
	}
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))

	rangeHdr := r.Header.Get("Range")
	if rangeHdr != "" && !m.ignoreRangeHeader && strings.HasPrefix(rangeHdr, "bytes=") {
		spec := strings.TrimPrefix(rangeHdr, "bytes=")
		startStr, endStr, _ := strings.Cut(spec, "-")
		start, err := strconv.ParseInt(startStr, 10, 64)
		if err != nil || start < 0 || start > int64(len(obj.data)) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end := int64(len(obj.data))
		if endStr != "" {
			if e, eErr := strconv.ParseInt(endStr, 10, 64); eErr == nil && e+1 <= end {
				end = e + 1
			}
		}
		slice := obj.data[start:end]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(obj.data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(obj.data)
}

func (m *mockS3Server) handlePutObject(w http.ResponseWriter, r *http.Request, key string, body []byte) {
	sum := md5.Sum(body)
	if gotMD5 := r.Header.Get("Content-MD5"); gotMD5 != "" {
		wantMD5 := base64.StdEncoding.EncodeToString(sum[:])
		if gotMD5 != wantMD5 {
			writeS3Error(w, http.StatusBadRequest, "BadDigest", "Content-MD5 mismatch")
			return
		}
	}
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	dataCopy := append([]byte(nil), body...)
	m.objects[key] = &mockObject{
		data:         dataCopy,
		etag:         etag,
		modTime:      time.Now().UTC().Truncate(time.Second),
		contentType:  r.Header.Get("Content-Type"),
		acl:          r.Header.Get("X-Amz-Acl"),
		storageClass: r.Header.Get("X-Amz-Storage-Class"),
		sse:          r.Header.Get("X-Amz-Server-Side-Encryption"),
	}
	m.recordedWriteHeader = map[string]string{
		"acl":           r.Header.Get("X-Amz-Acl"),
		"storage_class": r.Header.Get("X-Amz-Storage-Class"),
		"sse":           r.Header.Get("X-Amz-Server-Side-Encryption"),
	}
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (m *mockS3Server) handleCopyObject(w http.ResponseWriter, r *http.Request, rawCopySource, dstKey string) {
	decoded, err := url.PathUnescape(rawCopySource)
	if err != nil {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid x-amz-copy-source")
		return
	}
	trimmed := strings.TrimPrefix(decoded, "/")
	srcBucket, srcKey, ok := strings.Cut(trimmed, "/")
	if !ok || srcBucket != m.bucket {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "copy source bucket not found")
		return
	}
	srcObj, exists := m.objects[srcKey]
	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "copy source key not found: "+srcKey)
		return
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("X-Amz-Copy-Source-If-Match")); ifMatch != "" && ifMatch != srcObj.etag {
		writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "copy source changed")
		return
	}
	if _, exists := m.objects[dstKey]; exists && strings.TrimSpace(r.Header.Get("If-None-Match")) == "*" {
		writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "copy destination already exists")
		return
	}
	cp := *srcObj
	cp.data = append([]byte(nil), srcObj.data...)
	cp.modTime = time.Now().UTC().Truncate(time.Second)
	m.objects[dstKey] = &cp
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<CopyObjectResult><ETag>%s</ETag></CopyObjectResult>`, cp.etag)
}

func (m *mockS3Server) handleDeleteObject(w http.ResponseWriter, r *http.Request, key string) {
	if m.beforeDeleteObjectHook != nil {
		m.beforeDeleteObjectHook(key)
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" {
		m.deleteObjectETags = append(m.deleteObjectETags, ifMatch)
		obj, exists := m.objects[key]
		if !exists || ifMatch != obj.etag {
			writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "delete source changed")
			return
		}
	}
	if _, exists := m.objects[key]; !exists && m.deleteReturns404 {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "key "+key+" not found")
		return
	}
	delete(m.objects, key)
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockS3Server) handleCreateMultipart(w http.ResponseWriter, r *http.Request, key string) {
	m.nextUploadN++
	uploadID := fmt.Sprintf("upload-%d", m.nextUploadN)
	m.uploads[uploadID] = &mockMultipartSession{
		key:          key,
		parts:        make(map[int][]byte),
		partETags:    make(map[int]string),
		acl:          r.Header.Get("X-Amz-Acl"),
		storageClass: r.Header.Get("X-Amz-Storage-Class"),
		sse:          r.Header.Get("X-Amz-Server-Side-Encryption"),
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(initiateMultipartUploadResult{
		Bucket:   m.bucket,
		Key:      key,
		UploadID: uploadID,
	})
}

func (m *mockS3Server) handleUploadPart(w http.ResponseWriter, r *http.Request, key, uploadID, partNumStr string, body []byte) {
	sess, ok := m.uploads[uploadID]
	if !ok || sess.key != key {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload "+uploadID+" not found")
		return
	}
	pn, err := strconv.Atoi(partNumStr)
	if err != nil || pn < 1 {
		writeS3Error(w, http.StatusBadRequest, "InvalidPart", "invalid partNumber")
		return
	}

	m.partUploadCounts[pn]++
	attempt := m.partUploadCounts[pn]
	if m.failUploadPartHook != nil {
		if status, code, msg := m.failUploadPartHook(pn, attempt); status != 0 {
			if m.failUploadRetryAfter != "" {
				w.Header().Set("Retry-After", m.failUploadRetryAfter)
			}
			writeS3Error(w, status, code, msg)
			return
		}
	}

	sum := md5.Sum(body)
	if gotMD5 := r.Header.Get("Content-MD5"); gotMD5 != "" {
		wantMD5 := base64.StdEncoding.EncodeToString(sum[:])
		if gotMD5 != wantMD5 {
			writeS3Error(w, http.StatusBadRequest, "BadDigest", "part Content-MD5 mismatch")
			return
		}
	}

	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	sess.parts[pn] = append([]byte(nil), body...)
	sess.partETags[pn] = etag
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (m *mockS3Server) handleUploadPartCopy(w http.ResponseWriter, r *http.Request, key, uploadID, partNumStr, rawCopySource string) {
	m.uploadPartCopyCalls++
	if m.uploadPartCopyUnsupported {
		writeS3Error(w, http.StatusNotImplemented, "NotImplemented", "UploadPartCopy is not supported")
		return
	}
	sess, ok := m.uploads[uploadID]
	if !ok || sess.key != key {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload "+uploadID+" not found")
		return
	}
	pn, err := strconv.Atoi(partNumStr)
	if err != nil || pn < 1 {
		writeS3Error(w, http.StatusBadRequest, "InvalidPart", "invalid partNumber")
		return
	}
	if m.failUploadPartCopyPart == pn {
		status := m.failUploadPartCopyStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		code := m.failUploadPartCopyCode
		if code == "" {
			code = "InternalError"
		}
		writeS3Error(w, status, code, "injected UploadPartCopy failure")
		return
	}

	decoded, err := url.PathUnescape(rawCopySource)
	if err != nil {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid x-amz-copy-source")
		return
	}
	trimmed := strings.TrimPrefix(decoded, "/")
	srcBucket, srcKey, ok := strings.Cut(trimmed, "/")
	if !ok || srcBucket != m.bucket {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "copy source bucket not found")
		return
	}
	srcObj, exists := m.objects[srcKey]
	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "copy source key not found: "+srcKey)
		return
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("X-Amz-Copy-Source-If-Match")); ifMatch != "" {
		m.uploadPartCopyETags = append(m.uploadPartCopyETags, ifMatch)
		if ifMatch != srcObj.etag {
			writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "copy source changed")
			return
		}
	}

	start := int64(0)
	end := int64(len(srcObj.data)) - 1
	if rangeHdr := strings.TrimSpace(r.Header.Get("X-Amz-Copy-Source-Range")); rangeHdr != "" {
		spec := strings.TrimPrefix(rangeHdr, "bytes=")
		startStr, endStr, found := strings.Cut(spec, "-")
		if !found {
			writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid copy source range")
			return
		}
		start, err = strconv.ParseInt(startStr, 10, 64)
		if err != nil {
			writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid copy source range start")
			return
		}
		end, err = strconv.ParseInt(endStr, 10, 64)
		if err != nil {
			writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid copy source range end")
			return
		}
	}
	if start < 0 || end < start || end >= int64(len(srcObj.data)) {
		writeS3Error(w, http.StatusBadRequest, "InvalidRange", "copy source range is outside the object")
		return
	}

	data := append([]byte(nil), srcObj.data[start:end+1]...)
	sum := md5.Sum(data)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	sess.parts[pn] = data
	sess.partETags[pn] = etag

	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(copyPartResult{ETag: etag})
	if m.afterUploadPartCopyHook != nil {
		m.afterUploadPartCopyHook(pn)
	}
}

func (m *mockS3Server) handleListParts(w http.ResponseWriter, key, uploadID, markerStr string) {
	sess, ok := m.uploads[uploadID]
	if !ok || sess.key != key {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload "+uploadID+" not found")
		return
	}

	marker := 0
	if markerStr != "" {
		marker, _ = strconv.Atoi(markerStr)
	}
	nums := make([]int, 0, len(sess.parts))
	for pn := range sess.parts {
		if pn > marker {
			nums = append(nums, pn)
		}
	}
	sort.Ints(nums)

	pageSize := len(nums)
	if m.listPartsPageSize > 0 && m.listPartsPageSize < pageSize {
		pageSize = m.listPartsPageSize
	}
	var res listPartsResult
	if pageSize < len(nums) {
		res.IsTruncated = true
		res.NextPartNumberMarker = strconv.Itoa(nums[pageSize-1])
		nums = nums[:pageSize]
	}
	for _, pn := range nums {
		res.Parts = append(res.Parts, s3PartInfo{
			PartNumber: pn,
			ETag:       sess.partETags[pn],
			Size:       int64(len(sess.parts[pn])),
		})
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(res)
}

func (m *mockS3Server) handleCompleteMultipart(w http.ResponseWriter, r *http.Request, key, uploadID string, body []byte) {
	if m.beforeCompletePartCopyHook != nil {
		m.beforeCompletePartCopyHook(key)
	}
	if _, exists := m.objects[key]; exists && strings.TrimSpace(r.Header.Get("If-None-Match")) == "*" {
		writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "copy destination already exists")
		return
	}
	sess, ok := m.uploads[uploadID]
	if !ok || sess.key != key {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload "+uploadID+" not found")
		return
	}
	if m.completeResponse != nil {
		for k, v := range m.completeResponse.headers {
			w.Header().Set(k, v)
		}
		status := m.completeResponse.status
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, m.completeResponse.body)
		return
	}
	var req completeMultipartUploadRequest
	if err := xml.Unmarshal(body, &req); err != nil {
		writeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}

	var assembled bytes.Buffer
	var md5Concat bytes.Buffer
	for _, p := range req.Parts {
		data, exists := sess.parts[p.PartNumber]
		if !exists {
			writeS3Error(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("missing part %d", p.PartNumber))
			return
		}
		if strings.Trim(p.ETag, `"`) != strings.Trim(sess.partETags[p.PartNumber], `"`) {
			writeS3Error(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("etag mismatch on part %d", p.PartNumber))
			return
		}
		assembled.Write(data)
		rawMD5 := md5.Sum(data)
		md5Concat.Write(rawMD5[:])
	}

	finalSum := md5.Sum(md5Concat.Bytes())
	finalETag := fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(finalSum[:]), len(req.Parts))
	m.objects[key] = &mockObject{
		data:         assembled.Bytes(),
		etag:         finalETag,
		modTime:      time.Now().UTC().Truncate(time.Second),
		acl:          sess.acl,
		storageClass: sess.storageClass,
		sse:          sess.sse,
	}
	delete(m.uploads, uploadID)

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(completeMultipartUploadResult{
		Bucket: m.bucket,
		Key:    key,
		ETag:   finalETag,
	})
}

func (m *mockS3Server) handleAbortMultipart(w http.ResponseWriter, uploadID string) {
	delete(m.uploads, uploadID)
	m.abortedUploads = append(m.abortedUploads, uploadID)
	w.WriteHeader(http.StatusNoContent)
}

func writeS3Error(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(s3ErrorXML{
		Code:      code,
		Message:   msg,
		RequestID: "req-test-123",
	})
}

func boolPtr(v bool) *bool { return &v }

func newTestClient(t *testing.T, m *mockS3Server, mutate func(*Options)) *Client {
	t.Helper()
	opts := Options{
		Endpoint:        m.srv.URL,
		Region:          m.region,
		Bucket:          m.bucket,
		AccessKeyID:     m.accessKey,
		SecretAccessKey: m.secretKey,
		SessionToken:    m.sessionToken,
		HTTPClient:      m.srv.Client(),
	}
	if mutate != nil {
		mutate(&opts)
	}
	c, err := NewClient(opts)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// --- Unit Tests ---

func TestForcePathStyleAutoDetection(t *testing.T) {
	cases := []struct {
		name     string
		opts     Options
		wantPath bool
	}{
		{
			name:     "AWS default endpoint uses virtual-host",
			opts:     Options{Region: "us-west-2", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: false,
		},
		{
			name:     "AWS explicit endpoint uses virtual-host",
			opts:     Options{Endpoint: "https://s3.ap-northeast-1.amazonaws.com", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: false,
		},
		{
			name:     "Aliyun OSS uses virtual-host",
			opts:     Options{Endpoint: "https://oss-cn-hangzhou.aliyuncs.com", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: false,
		},
		{
			name:     "Tencent COS uses virtual-host",
			opts:     Options{Endpoint: "https://cos.ap-guangzhou.myqcloud.com", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: false,
		},
		{
			name:     "Backblaze B2 uses virtual-host",
			opts:     Options{Endpoint: "https://s3.us-west-004.backblazeb2.com", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: false,
		},
		{
			name:     "Cloudflare R2 uses path-style",
			opts:     Options{Endpoint: "https://abc123.r2.cloudflarestorage.com", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: true,
		},
		{
			name:     "MinIO provider uses path-style",
			opts:     Options{Provider: "Minio", Endpoint: "https://minio.example.com", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: true,
		},
		{
			name:     "Localhost uses path-style",
			opts:     Options{Endpoint: "http://localhost:9000", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: true,
		},
		{
			name:     "IP address uses path-style",
			opts:     Options{Endpoint: "http://192.168.1.50:9000", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: true,
		},
		{
			name:     "Custom non-AWS endpoint defaults to path-style",
			opts:     Options{Endpoint: "https://s3.nas.home.lan", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: true,
		},
		{
			name:     "Explicit ForcePathStyle=true overrides AWS",
			opts:     Options{Endpoint: "https://s3.us-east-1.amazonaws.com", ForcePathStyle: boolPtr(true), Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: true,
		},
		{
			name:     "Explicit ForcePathStyle=false overrides localhost",
			opts:     Options{Endpoint: "http://localhost:9000", ForcePathStyle: boolPtr(false), Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s"},
			wantPath: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient(tc.opts)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			defer c.Close()
			if c.ForcePathStyle() != tc.wantPath {
				t.Fatalf("ForcePathStyle() = %v, want %v", c.ForcePathStyle(), tc.wantPath)
			}
		})
	}
}

func TestVirtualHostAndPathStyleAddressingAndSigV4(t *testing.T) {
	ctx := context.Background()

	// 1. Path-style with special characters and SessionToken.
	mPath := newMockS3Server(t, "test-bucket")
	mPath.sessionToken = "FwoGZXIvYXdzEBYaDTestSessionToken"
	cPath := newTestClient(t, mPath, func(o *Options) {
		o.ForcePathStyle = boolPtr(true)
		o.ACL = "private"
		o.StorageClass = "STANDARD_IA"
		o.ServerSideEncryption = "AES256"
	})

	specialKey := "中文目录/a b+c(1)%20test.txt"
	payload := []byte("sigv4 special key payload")
	entry, err := cPath.Put(ctx, specialKey, bytes.NewReader(payload), int64(len(payload)), time.Now())
	if err != nil {
		t.Fatalf("Put special key failed: %v", err)
	}
	if entry.HashAlgo != provider.HashMD5 || len(entry.Hash) != 32 || entry.ETag == "" {
		t.Fatalf("unexpected entry hash/etag: %+v", entry)
	}

	mPath.mu.Lock()
	gotAuth := mPath.lastAuthHeader
	gotPath := mPath.lastRequestPath
	gotHeaders := mPath.recordedWriteHeader
	mPath.mu.Unlock()

	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=") {
		t.Fatalf("missing SigV4 Authorization header: %q", gotAuth)
	}
	if !strings.HasPrefix(gotPath, "/test-bucket/") {
		t.Fatalf("expected path-style URL starting with /test-bucket/, got %q", gotPath)
	}
	if gotHeaders["acl"] != "private" || gotHeaders["storage_class"] != "STANDARD_IA" || gotHeaders["sse"] != "AES256" {
		t.Fatalf("unexpected write headers: %+v", gotHeaders)
	}

	// 2. Virtual-host style using custom RoundTripper forwarding to mock server.
	mVHost := newMockS3Server(t, "mybucket")
	mVHost.virtualHostMode = true
	srvURL, _ := url.Parse(mVHost.srv.URL)
	vhostHTTP := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.Host = req.Host
			cloned.URL.Scheme = srvURL.Scheme
			cloned.URL.Host = srvURL.Host
			return mVHost.srv.Client().Transport.RoundTrip(cloned)
		}),
	}
	cVHost, err := NewClient(Options{
		Endpoint:        "https://s3.us-east-1.amazonaws.com",
		Region:          mVHost.region,
		Bucket:          "mybucket",
		AccessKeyID:     mVHost.accessKey,
		SecretAccessKey: mVHost.secretKey,
		ForcePathStyle:  boolPtr(false),
		HTTPClient:      vhostHTTP,
	})
	if err != nil {
		t.Fatalf("NewClient vhost: %v", err)
	}
	defer cVHost.Close()

	if _, err := cVHost.Put(ctx, "hello/world.txt", strings.NewReader("vhost-data"), 10, time.Now()); err != nil {
		t.Fatalf("vhost Put failed: %v", err)
	}
	mVHost.mu.Lock()
	vhHost := mVHost.lastRequestHost
	vhPath := mVHost.lastRequestPath
	mVHost.mu.Unlock()
	if vhHost != "mybucket.s3.us-east-1.amazonaws.com" {
		t.Fatalf("expected virtual host mybucket.s3.us-east-1.amazonaws.com, got %q", vhHost)
	}
	if vhPath != "/hello/world.txt" {
		t.Fatalf("expected virtual-host path /hello/world.txt, got %q", vhPath)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTestConnection(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "conn-bucket")
	c := newTestClient(t, m, nil)

	if err := c.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection (HeadBucket 200) failed: %v", err)
	}

	// HeadBucket returns 405 -> fallback to ListObjectsV2 max-keys=1.
	m.mu.Lock()
	m.headBucket405 = true
	m.mu.Unlock()
	if err := c.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection (HeadBucket 405 fallback) failed: %v", err)
	}
}

func TestS3UserAgentSuffix(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "conn-bucket")
	defaultClient := newTestClient(t, m, nil)
	labeledClient := newTestClient(t, m, func(opts *Options) {
		opts.UserAgentSuffix = " nas-backup_01.prod "
	})
	badCredentials := newTestClient(t, m, func(opts *Options) {
		opts.UserAgentSuffix = "nas-backup_01.prod"
		opts.SecretAccessKey = "wrong-secret"
	})
	for _, tc := range []struct {
		name      string
		client    *Client
		userAgent string
		wantErr   error
	}{
		{name: "default", client: defaultClient, userAgent: "opensync-s3/1.0"},
		{name: "labeled", client: labeledClient, userAgent: "opensync-s3/1.0 (nas-backup_01.prod)"},
		{name: "wrong secret", client: badCredentials, userAgent: "opensync-s3/1.0 (nas-backup_01.prod)", wantErr: provider.ErrAuthExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.client.TestConnection(ctx); !errors.Is(err, tc.wantErr) {
				t.Fatalf("TestConnection error = %v, want %v", err, tc.wantErr)
			}
			m.mu.Lock()
			got := m.lastUserAgent
			m.mu.Unlock()
			if got != tc.userAgent {
				t.Errorf("User-Agent = %q, want %q", got, tc.userAgent)
			}
		})
	}
}

func TestListPaginationSubdirsAndMarkers(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "list-bucket")
	m.listPageSize = 2 // force multiple ContinuationToken pages

	c := newTestClient(t, m, nil)

	// Seed directory marker, nested files, and direct files.
	files := map[string]string{
		"photos/":              "",
		"photos/a.jpg":         "aaa",
		"photos/b.jpg":         "bbbb",
		"photos/c.jpg":         "ccccc",
		"photos/2025/img1.jpg": "1111",
		"photos/2026/img2.jpg": "2222",
		"other/root.txt":       "root",
		"top-level-file.txt":   "top",
	}
	for k, v := range files {
		if _, err := c.putObject(ctx, k, []byte(v), ""); err != nil {
			t.Fatalf("seed %q: %v", k, err)
		}
	}

	// List root: expects dirs "other", "photos" and file "top-level-file.txt".
	rootEntries, err := c.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(rootEntries) != 3 {
		t.Fatalf("expected 3 root entries, got %d: %+v", len(rootEntries), rootEntries)
	}

	// List "photos": must skip "photos/" marker itself, return 2 subdirs ("2025", "2026") and 3 files ("a.jpg", "b.jpg", "c.jpg").
	photoEntries, err := c.List(ctx, "photos")
	if err != nil {
		t.Fatalf("List photos: %v", err)
	}
	gotNames := make(map[string]provider.RemoteEntry, len(photoEntries))
	for _, e := range photoEntries {
		gotNames[e.Name] = e
	}
	if len(photoEntries) != 5 {
		t.Fatalf("expected 5 entries under photos (marker skipped), got %d: %+v", len(photoEntries), photoEntries)
	}
	for _, dirName := range []string{"2025", "2026"} {
		e, ok := gotNames[dirName]
		if !ok || !e.IsDir || e.RelPath != "photos/"+dirName {
			t.Fatalf("expected subdir %q, got %+v", dirName, e)
		}
	}
	for _, fileName := range []string{"a.jpg", "b.jpg", "c.jpg"} {
		e, ok := gotNames[fileName]
		if !ok || e.IsDir || e.RelPath != "photos/"+fileName || e.HashAlgo != provider.HashMD5 || len(e.Hash) != 32 || e.ETag == "" {
			t.Fatalf("expected file %q with MD5 & ETag, got %+v", fileName, e)
		}
	}
}

func TestListVersionPaginationAndAutoFallback(t *testing.T) {
	ctx := context.Background()
	seed := func(t *testing.T, m *mockS3Server, c *Client) {
		t.Helper()
		for key, data := range map[string]string{
			"a.txt":       "a",
			"b.txt":       "b",
			"dir/c.txt":   "c",
			"dir/d.txt":   "d",
			"other/e.txt": "e",
		} {
			if _, err := c.putObject(ctx, key, []byte(data), ""); err != nil {
				t.Fatalf("seed %q: %v", key, err)
			}
		}
	}

	t.Run("v1", func(t *testing.T) {
		m := newMockS3Server(t, "list-v1")
		m.listPageSize = 1
		m.omitV1NextMarker = true
		c := newTestClient(t, m, func(o *Options) { o.ListVersion = "1" })
		seed(t, m, c)

		entries, err := c.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 4 {
			t.Fatalf("List V1 entries = %d, want 4: %+v", len(entries), entries)
		}
		m.mu.Lock()
		v1Calls, v2Calls := m.listV1Requests, m.listV2Requests
		m.mu.Unlock()
		if v1Calls < 3 || v2Calls != 0 {
			t.Fatalf("unexpected list calls: v1=%d v2=%d", v1Calls, v2Calls)
		}

		keys, err := c.listAllKeys(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) != 5 {
			t.Fatalf("listAllKeys V1 = %v, want 5 keys", keys)
		}
	})

	t.Run("v2", func(t *testing.T) {
		m := newMockS3Server(t, "list-v2")
		m.listPageSize = 1
		c := newTestClient(t, m, func(o *Options) { o.ListVersion = "2" })
		seed(t, m, c)

		if _, err := c.List(ctx, ""); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		v1Calls, v2Calls := m.listV1Requests, m.listV2Requests
		m.mu.Unlock()
		if v2Calls < 3 || v1Calls != 0 {
			t.Fatalf("unexpected list calls: v1=%d v2=%d", v1Calls, v2Calls)
		}
	})

	t.Run("auto fallback caches v1", func(t *testing.T) {
		m := newMockS3Server(t, "list-auto")
		m.listPageSize = 1
		m.listV2ErrorStatus = http.StatusNotImplemented
		m.listV2ErrorCode = "NotImplemented"
		c := newTestClient(t, m, func(o *Options) { o.ListVersion = "auto" })
		seed(t, m, c)

		if _, err := c.List(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := c.cachedListVersion(); got != listVersionV1 {
			t.Fatalf("cached list version = %q, want %q", got, listVersionV1)
		}
		if _, err := c.List(ctx, ""); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		v1Calls, v2Calls := m.listV1Requests, m.listV2Requests
		m.mu.Unlock()
		if v2Calls != 1 {
			t.Fatalf("auto fallback retried V2: calls=%d", v2Calls)
		}
		if v1Calls == 0 {
			t.Fatal("auto fallback did not use V1")
		}
	})

	t.Run("test connection fallback", func(t *testing.T) {
		m := newMockS3Server(t, "list-conn")
		m.headBucket405 = true
		m.listV2ErrorStatus = http.StatusBadRequest
		m.listV2ErrorCode = "InvalidArgument"
		c := newTestClient(t, m, nil)
		if err := c.TestConnection(ctx); err != nil {
			t.Fatalf("TestConnection fallback failed: %v", err)
		}
	})
}

func TestETagMD5Policies(t *testing.T) {
	md5ETag := strings.Repeat("A", 32)
	multipartETag := md5ETag + "-3"
	cases := []struct {
		name     string
		raw      string
		mode     string
		sse      string
		wantAlgo provider.HashAlgo
		wantHash string
	}{
		{name: "auto md5", raw: md5ETag, mode: etagMD5Auto, wantAlgo: provider.HashMD5, wantHash: strings.ToLower(md5ETag)},
		{name: "auto kms", raw: md5ETag, mode: etagMD5Auto, sse: "aws:kms", wantAlgo: provider.HashNone},
		{name: "auto sse-c", raw: md5ETag, mode: etagMD5Auto, sse: "SSE-C", wantAlgo: provider.HashNone},
		{name: "always kms", raw: md5ETag, mode: etagMD5Always, sse: "aws:kms", wantAlgo: provider.HashMD5, wantHash: strings.ToLower(md5ETag)},
		{name: "never", raw: md5ETag, mode: etagMD5Never, wantAlgo: provider.HashNone},
		{name: "auto multipart", raw: multipartETag, mode: etagMD5Auto, wantAlgo: provider.HashNone},
		{name: "always multipart", raw: multipartETag, mode: etagMD5Always, wantAlgo: provider.HashNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, algo, hash := parseETagWithMode(tc.raw, tc.mode, tc.sse)
			if algo != tc.wantAlgo || hash != tc.wantHash {
				t.Fatalf("parseETagWithMode = (%s,%q), want (%s,%q)", algo, hash, tc.wantAlgo, tc.wantHash)
			}
		})
	}

	ctx := context.Background()
	m := newMockS3Server(t, "etag-bucket")
	cAuto := newTestClient(t, m, func(o *Options) {
		o.ServerSideEncryption = "aws:kms"
		o.ETagMD5Mode = "auto"
	})
	entry, err := cAuto.Put(ctx, "kms.bin", strings.NewReader("kms"), 3, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if entry.HashAlgo != provider.HashNone {
		t.Fatalf("KMS Put hash algo = %s, want none", entry.HashAlgo)
	}
	stat, err := cAuto.Stat(ctx, "kms.bin")
	if err != nil {
		t.Fatal(err)
	}
	if stat.HashAlgo != provider.HashNone {
		t.Fatalf("KMS Stat hash algo = %s, want none", stat.HashAlgo)
	}
	listed, err := cAuto.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].HashAlgo != provider.HashNone {
		t.Fatalf("KMS List entries = %+v, want hash none", listed)
	}
	if cAuto.Capabilities().PreferredHash != provider.HashNone {
		t.Fatalf("auto KMS capabilities = %+v, want hash none", cAuto.Capabilities())
	}

	cAlways := newTestClient(t, m, func(o *Options) {
		o.ServerSideEncryption = "aws:kms"
		o.ETagMD5Mode = "always"
	})
	stat, err = cAlways.Stat(ctx, "kms.bin")
	if err != nil {
		t.Fatal(err)
	}
	if stat.HashAlgo != provider.HashMD5 {
		t.Fatalf("always KMS Stat hash algo = %s, want md5", stat.HashAlgo)
	}
	if cAlways.Capabilities().PreferredHash != provider.HashMD5 {
		t.Fatalf("always capabilities = %+v", cAlways.Capabilities())
	}

	cNever := newTestClient(t, m, func(o *Options) { o.ETagMD5Mode = "never" })
	if cNever.Capabilities().PreferredHash != provider.HashNone {
		t.Fatalf("never capabilities = %+v", cNever.Capabilities())
	}
}

func TestNewClientValidatesS3CompatibilityOptions(t *testing.T) {
	base := Options{
		Endpoint:        "http://127.0.0.1:9000",
		Bucket:          "bucket",
		AccessKeyID:     "access",
		SecretAccessKey: "secret",
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Options)
	}{
		{name: "list version", mutate: func(o *Options) { o.ListVersion = "3" }},
		{name: "etag mode", mutate: func(o *Options) { o.ETagMD5Mode = "sometimes" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := base
			tc.mutate(&opts)
			if _, err := NewClient(opts); !errors.Is(err, provider.ErrInvalidS3Config) {
				t.Fatalf("NewClient error = %v, want ErrInvalidS3Config", err)
			}
		})
	}
}

func TestStatFileVirtualDirAndNotFound(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "stat-bucket")
	c := newTestClient(t, m, nil)

	if _, err := c.Put(ctx, "nested/sub/doc.txt", strings.NewReader("hello stat"), 10, time.Now()); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Root
	rootSt, err := c.Stat(ctx, "")
	if err != nil || !rootSt.IsDir || rootSt.RelPath != "" {
		t.Fatalf("Stat root: %+v, err=%v", rootSt, err)
	}

	// Exact file
	fileSt, err := c.Stat(ctx, "nested/sub/doc.txt")
	if err != nil || fileSt.IsDir || fileSt.Size != 10 || fileSt.HashAlgo != provider.HashMD5 || fileSt.Name != "doc.txt" {
		t.Fatalf("Stat file: %+v, err=%v", fileSt, err)
	}

	// Virtual directory (no "nested/" marker exists, only "nested/sub/doc.txt")
	dirSt, err := c.Stat(ctx, "nested")
	if err != nil || !dirSt.IsDir || dirSt.Name != "nested" || dirSt.RelPath != "nested" {
		t.Fatalf("Stat virtual dir: %+v, err=%v", dirSt, err)
	}

	// Missing key -> ErrNotFound
	_, err = c.Stat(ctx, "missing/nope.txt")
	if !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

// pureReadSeeker implements io.ReadSeeker WITHOUT io.ReaderAt so tests exercise seekReaderAt.
type pureReadSeeker struct {
	data []byte
	pos  int64
}

func (p *pureReadSeeker) Read(b []byte) (int, error) {
	if p.pos >= int64(len(p.data)) {
		return 0, io.EOF
	}
	n := copy(b, p.data[p.pos:])
	p.pos += int64(n)
	return n, nil
}

func (p *pureReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = p.pos + offset
	case io.SeekEnd:
		next = int64(len(p.data)) + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative seek")
	}
	p.pos = next
	return next, nil
}

// pureReader implements only io.Reader (non-seekable streaming path).
type pureReader struct {
	r io.Reader
}

func (p pureReader) Read(b []byte) (int, error) { return p.r.Read(b) }

func makePatternBytes(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((i*31 + int(seed)) % 251)
	}
	return b
}

func TestMultipartUploadVariants(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "mp-bucket")
	c := newTestClient(t, m, func(o *Options) {
		o.MinPartSize = 4096
		o.ChunkSize = 8192
		o.UploadConcurrency = 3
	})

	data := makePatternBytes(25000, 7) // 4 parts: 8192, 8192, 8192, 424

	// 1. io.ReaderAt (*bytes.Reader)
	entry1, err := c.Put(ctx, "mp/reader-at.bin", bytes.NewReader(data), int64(len(data)), time.Now())
	if err != nil {
		t.Fatalf("multipart Put (ReaderAt): %v", err)
	}
	if !strings.Contains(entry1.ETag, "-4") || entry1.HashAlgo != provider.HashNone {
		t.Fatalf("expected multipart ETag ending in -4 and HashNone, got %+v", entry1)
	}
	assertRemoteContent(t, c, "mp/reader-at.bin", data)

	// 2. io.ReadSeeker without io.ReaderAt (mutex-protected seekReaderAt)
	rs := &pureReadSeeker{data: data}
	if _, err := c.Put(ctx, "mp/read-seeker.bin", rs, -1, time.Now()); err != nil {
		t.Fatalf("multipart Put (ReadSeeker): %v", err)
	}
	assertRemoteContent(t, c, "mp/read-seeker.bin", data)

	// 3. Non-seekable streaming io.Reader (zero-spill streaming multipart)
	if _, err := c.Put(ctx, "mp/streaming.bin", pureReader{r: bytes.NewReader(data)}, -1, time.Now()); err != nil {
		t.Fatalf("multipart Put (streaming): %v", err)
	}
	assertRemoteContent(t, c, "mp/streaming.bin", data)

	// 4. Non-seekable small stream -> single-shot PutObject (with MD5 hash)
	small := []byte("small non-seekable body")
	smallEntry, err := c.Put(ctx, "mp/small-stream.txt", pureReader{r: bytes.NewReader(small)}, -1, time.Now())
	if err != nil {
		t.Fatalf("small streaming Put: %v", err)
	}
	if smallEntry.HashAlgo != provider.HashMD5 {
		t.Fatalf("expected single-shot MD5 hash, got %+v", smallEntry)
	}
	assertRemoteContent(t, c, "mp/small-stream.txt", small)

	// 5. 0-byte file
	if _, err := c.Put(ctx, "mp/empty.txt", bytes.NewReader(nil), 0, time.Now()); err != nil {
		t.Fatalf("empty Put: %v", err)
	}
	assertRemoteContent(t, c, "mp/empty.txt", nil)

	// 6. Exact 1x chunkSize non-seekable stream -> single-shot PutObject
	exact1 := makePatternBytes(8192, 41)
	eExact1, err := c.Put(ctx, "mp/exact-1x.bin", pureReader{r: bytes.NewReader(exact1)}, -1, time.Now())
	if err != nil {
		t.Fatalf("exact 1x streaming Put: %v", err)
	}
	if eExact1.HashAlgo != provider.HashMD5 {
		t.Fatalf("expected single-shot MD5 for exact 1x chunkSize, got %+v", eExact1)
	}
	assertRemoteContent(t, c, "mp/exact-1x.bin", exact1)

	// 7. Exact 2x chunkSize non-seekable stream -> 2-part multipart (no empty 3rd part)
	exact2 := makePatternBytes(16384, 53)
	eExact2, err := c.Put(ctx, "mp/exact-2x.bin", pureReader{r: bytes.NewReader(exact2)}, -1, time.Now())
	if err != nil {
		t.Fatalf("exact 2x streaming Put: %v", err)
	}
	if !strings.Contains(eExact2.ETag, "-2") {
		t.Fatalf("expected 2-part ETag for exact 2x chunkSize, got %+v", eExact2)
	}
	assertRemoteContent(t, c, "mp/exact-2x.bin", exact2)
}

func TestMultipartCrossRestartListPartsResume(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "resume-bucket")
	m.listPartsPageSize = 1 // also verify ListParts pagination!

	// Simulate crash on part 3 during first upload attempt (concurrency=1 ensures parts 1 and 2 upload deterministically first).
	m.failUploadPartHook = func(partNum int, attempt int) (int, string, string) {
		if partNum == 3 && attempt == 1 {
			return http.StatusInternalServerError, "InternalError", "simulated network crash on part 3"
		}
		return 0, "", ""
	}

	data := makePatternBytes(36000, 19) // chunkSize=8192 => 5 parts (8192*4 + 3232)
	resumeDir := t.TempDir()
	resumePath := filepath.Join(resumeDir, "upload-state.json")

	// Run 1: starts multipart upload, uploads parts 1 & 2, crashes on part 3.
	c1 := newTestClient(t, m, func(o *Options) {
		o.MinPartSize = 4096
		o.ChunkSize = 8192
		o.UploadConcurrency = 1
	})
	resumeCtx := provider.WithUploadResumePath(ctx, resumePath)
	_, err := c1.Put(resumeCtx, "big/archive.tar", bytes.NewReader(data), int64(len(data)), time.Now())
	if err == nil {
		t.Fatalf("expected simulated crash error on run 1, got nil")
	}

	// Verify resume JSON state file persisted on disk and upload was NOT aborted.
	if _, statErr := os.Stat(resumePath); statErr != nil {
		t.Fatalf("expected resume state file to persist after crash: %v", statErr)
	}
	m.mu.Lock()
	abortedCount := len(m.abortedUploads)
	p1AfterRun1 := m.partUploadCounts[1]
	p2AfterRun1 := m.partUploadCounts[2]
	p3AfterRun1 := m.partUploadCounts[3]
	m.mu.Unlock()
	if abortedCount != 0 {
		t.Fatalf("resumable upload must not abort on mid-upload failure; got %d aborts", abortedCount)
	}
	if p1AfterRun1 != 1 || p2AfterRun1 != 1 || p3AfterRun1 != 1 {
		t.Fatalf("unexpected run 1 upload counts: p1=%d p2=%d p3=%d", p1AfterRun1, p2AfterRun1, p3AfterRun1)
	}

	// Run 2: brand new Client (simulating process restart!) resumes via ListParts.
	c2 := newTestClient(t, m, func(o *Options) {
		o.MinPartSize = 4096
		o.ChunkSize = 8192
		o.UploadConcurrency = 3
	})
	entry, err := c2.Put(resumeCtx, "big/archive.tar", bytes.NewReader(data), int64(len(data)), time.Now())
	if err != nil {
		t.Fatalf("resumed Put failed: %v", err)
	}
	if entry.Size != int64(len(data)) {
		t.Fatalf("expected size %d, got %d", len(data), entry.Size)
	}

	// CRITICAL ASSERTION: parts 1 and 2 were NOT re-uploaded!
	m.mu.Lock()
	counts := map[int]int{}
	for k, v := range m.partUploadCounts {
		counts[k] = v
	}
	m.mu.Unlock()
	if counts[1] != 1 || counts[2] != 1 {
		t.Fatalf("already-uploaded parts 1 and 2 must NOT be re-uploaded; got counts=%v", counts)
	}
	if counts[3] != 2 || counts[4] != 1 || counts[5] != 1 {
		t.Fatalf("expected part 3 retried once (total 2) and parts 4,5 uploaded once; got counts=%v", counts)
	}

	// Verify assembled remote object matches byte-for-byte.
	assertRemoteContent(t, c2, "big/archive.tar", data)

	// Verify resume state file was removed after CompleteMultipartUpload.
	if _, statErr := os.Stat(resumePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected resume state file removed after completion, statErr=%v", statErr)
	}
}

func TestMultipartResumeStaleNoSuchUploadAndChangedFile(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "stale-bucket")
	c := newTestClient(t, m, func(o *Options) {
		o.MinPartSize = 4096
		o.ChunkSize = 8192
		o.UploadConcurrency = 2
	})

	data := makePatternBytes(20000, 33)
	headHash, err := computeHeadHash(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("computeHeadHash: %v", err)
	}

	// Case 1: Stale uploadId on disk that returns 404 / NoSuchUpload from ListParts -> cleans stale state & starts fresh.
	stalePath := filepath.Join(t.TempDir(), "stale.json")
	if err := saveResumeRecord(stalePath, s3ResumeRecord{
		Bucket:   "stale-bucket",
		Key:      "stale/file.bin",
		UploadID: "upload-expired-999",
		PartSize: 8192,
		FileSize: int64(len(data)),
		HeadHash: headHash,
	}); err != nil {
		t.Fatalf("saveResumeRecord: %v", err)
	}

	if _, err := c.Put(provider.WithUploadResumePath(ctx, stalePath), "stale/file.bin", bytes.NewReader(data), int64(len(data)), time.Now()); err != nil {
		t.Fatalf("Put after stale NoSuchUpload failed: %v", err)
	}
	assertRemoteContent(t, c, "stale/file.bin", data)
	if _, err := os.Stat(stalePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale state cleaned up, err=%v", err)
	}

	// Case 2: Local file changed since previous upload -> old upload aborted, new content uploaded cleanly.
	oldUploadID, err := c.createMultipartUpload(ctx, "changed/file.bin")
	if err != nil {
		t.Fatalf("createMultipartUpload: %v", err)
	}
	changedPath := filepath.Join(t.TempDir(), "changed.json")
	if err := saveResumeRecord(changedPath, s3ResumeRecord{
		Bucket:   "stale-bucket",
		Key:      "changed/file.bin",
		UploadID: oldUploadID,
		PartSize: 8192,
		FileSize: int64(len(data)),
		HeadHash: "0000000000000000000000000000000000000000000000000000000000000000",
	}); err != nil {
		t.Fatalf("saveResumeRecord changed: %v", err)
	}
	if _, err := c.Put(provider.WithUploadResumePath(ctx, changedPath), "changed/file.bin", bytes.NewReader(data), int64(len(data)), time.Now()); err != nil {
		t.Fatalf("Put after file change failed: %v", err)
	}
	assertRemoteContent(t, c, "changed/file.bin", data)
	m.mu.Lock()
	aborted := append([]string(nil), m.abortedUploads...)
	m.mu.Unlock()
	foundAbort := false
	for _, id := range aborted {
		if id == oldUploadID {
			foundAbort = true
			break
		}
	}
	if !foundAbort {
		t.Fatalf("expected old upload %q to be aborted on file change; aborted=%v", oldUploadID, aborted)
	}
}

func TestOpenFullAndRangeOffset(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "open-bucket")
	c := newTestClient(t, m, nil)

	content := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	if _, err := c.Put(ctx, "data/sample.txt", bytes.NewReader(content), int64(len(content)), time.Now()); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Full read
	assertRemoteContent(t, c, "data/sample.txt", content)

	// Range offset (206 Partial Content)
	rc, err := c.Open(ctx, "data/sample.txt", 10)
	if err != nil {
		t.Fatalf("Open offset 10: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll offset 10: %v", err)
	}
	if !bytes.Equal(got, content[10:]) {
		t.Fatalf("offset 10 mismatch: got %q, want %q", got, content[10:])
	}

	// Range fallback when server returns 200 OK instead of 206
	m.mu.Lock()
	m.ignoreRangeHeader = true
	m.mu.Unlock()
	rc2, err := c.Open(ctx, "data/sample.txt", 15)
	if err != nil {
		t.Fatalf("Open 200-fallback offset 15: %v", err)
	}
	got2, err := io.ReadAll(rc2)
	_ = rc2.Close()
	if err != nil {
		t.Fatalf("ReadAll 200-fallback: %v", err)
	}
	if !bytes.Equal(got2, content[15:]) {
		t.Fatalf("200-fallback mismatch: got %q, want %q", got2, content[15:])
	}

	// 404
	if _, err := c.Open(ctx, "data/missing.txt", 0); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestMkdirMoveAndDelete(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "ops-bucket")
	m.deleteReturns404 = true // verify Delete handles 404 cleanly too

	// Mkdir without DirectoryMarkers -> no-op
	cNoMarker := newTestClient(t, m, func(o *Options) { o.DirectoryMarkers = false })
	dirEntry, err := cNoMarker.Mkdir(ctx, "virtual/dir")
	if err != nil || !dirEntry.IsDir {
		t.Fatalf("Mkdir virtual: %+v, err=%v", dirEntry, err)
	}
	if _, err := cNoMarker.Stat(ctx, "virtual/dir"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected virtual dir without marker or objects to be not found, got %v", err)
	}

	// Mkdir with DirectoryMarkers -> puts 0-byte "marked/" object
	cMarker := newTestClient(t, m, func(o *Options) { o.DirectoryMarkers = true })
	if _, err := cMarker.Mkdir(ctx, "marked"); err != nil {
		t.Fatalf("Mkdir marked: %v", err)
	}
	if st, err := cMarker.Stat(ctx, "marked"); err != nil || !st.IsDir {
		t.Fatalf("expected marked dir to Stat as dir, got %+v, err=%v", st, err)
	}

	// File Move (including spaces/special characters in source key)
	if _, err := cMarker.Put(ctx, "src/my file (1).txt", strings.NewReader("move-me"), 7, time.Now()); err != nil {
		t.Fatalf("Put move src: %v", err)
	}
	if err := cMarker.Move(ctx, "src/my file (1).txt", "dst/renamed file.txt"); err != nil {
		t.Fatalf("Move file: %v", err)
	}
	if _, err := cMarker.Stat(ctx, "src/my file (1).txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected old file gone after Move, got %v", err)
	}
	assertRemoteContent(t, cMarker, "dst/renamed file.txt", []byte("move-me"))

	// Directory Move
	if _, err := cMarker.Put(ctx, "folderA/one.txt", strings.NewReader("111"), 3, time.Now()); err != nil {
		t.Fatalf("Put folderA/one.txt: %v", err)
	}
	if _, err := cMarker.Put(ctx, "folderA/sub/two.txt", strings.NewReader("222"), 3, time.Now()); err != nil {
		t.Fatalf("Put folderA/sub/two.txt: %v", err)
	}
	if err := cMarker.Move(ctx, "folderA", "folderB"); err != nil {
		t.Fatalf("Move dir: %v", err)
	}
	if _, err := cMarker.Stat(ctx, "folderA"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected folderA gone after dir Move, got %v", err)
	}
	assertRemoteContent(t, cMarker, "folderB/one.txt", []byte("111"))
	assertRemoteContent(t, cMarker, "folderB/sub/two.txt", []byte("222"))

	// Delete file
	if err := cMarker.Delete(ctx, "dst/renamed file.txt"); err != nil {
		t.Fatalf("Delete file: %v", err)
	}
	if _, err := cMarker.Stat(ctx, "dst/renamed file.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected deleted file gone, got %v", err)
	}

	// Delete directory prefix with children
	if err := cMarker.Delete(ctx, "folderB"); err != nil {
		t.Fatalf("Delete dir: %v", err)
	}
	if _, err := cMarker.Stat(ctx, "folderB"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected deleted dir gone, got %v", err)
	}

	// Delete non-existent path -> handled cleanly
	if err := cMarker.Delete(ctx, "does-not-exist/at-all"); err != nil {
		t.Fatalf("Delete non-existent should succeed cleanly, got %v", err)
	}
}

func TestErrorClassificationAndDeltaUnsupported(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "err-bucket")
	c := newTestClient(t, m, nil)

	// DeltaList -> ErrUnsupported
	if _, _, _, err := c.DeltaList(ctx, ""); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported from DeltaList, got %v", err)
	}

	// 403 AccessDenied -> ErrPermissionDenied
	m.mu.Lock()
	m.forceErrorStatus = http.StatusForbidden
	m.forceErrorCode = "AccessDenied"
	m.forceErrorMessage = "access denied"
	m.mu.Unlock()
	if _, err := c.List(ctx, ""); !errors.Is(err, provider.ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied for 403 AccessDenied, got %v", err)
	}

	// 403 InvalidAccessKeyId -> ErrAuthExpired
	m.mu.Lock()
	m.forceErrorCode = "InvalidAccessKeyId"
	m.forceErrorMessage = "invalid access key"
	m.mu.Unlock()
	if _, err := c.List(ctx, ""); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for 403 InvalidAccessKeyId, got %v", err)
	}
	if err := c.TestConnection(ctx); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected HeadBucket 403 InvalidAccessKeyId to probe list and return ErrAuthExpired, got %v", err)
	}

	// 403 QuotaExceeded -> ErrQuotaExceeded
	m.mu.Lock()
	m.forceErrorCode = "QuotaExceeded"
	m.forceErrorMessage = "quota exceeded"
	m.mu.Unlock()
	if _, err := c.List(ctx, ""); !errors.Is(err, provider.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded for 403 QuotaExceeded, got %v", err)
	}

	// 507 without an XML code -> ErrQuotaExceeded
	m.mu.Lock()
	m.forceErrorStatus = http.StatusInsufficientStorage
	m.forceErrorCode = ""
	m.forceErrorMessage = "quota exceeded"
	m.mu.Unlock()
	if _, err := c.List(ctx, ""); !errors.Is(err, provider.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded for 507, got %v", err)
	}

	// 401 ExpiredToken -> ErrAuthExpired
	m.mu.Lock()
	m.forceErrorStatus = http.StatusUnauthorized
	m.forceErrorCode = "ExpiredToken"
	m.forceErrorMessage = "token expired"
	m.mu.Unlock()
	if err := c.TestConnection(ctx); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for 401, got %v", err)
	}

	// 429 SlowDown with Retry-After -> ErrRateLimited + RateLimitError
	m.mu.Lock()
	m.forceErrorStatus = http.StatusTooManyRequests
	m.forceErrorCode = "SlowDown"
	m.forceErrorMessage = "reduce request rate"
	m.forceRetryAfter = "7"
	m.mu.Unlock()
	err := c.TestConnection(ctx)
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for 429, got %v", err)
	}
	var rlErr *provider.RateLimitError
	if !errors.As(err, &rlErr) || rlErr.RetryAfter != 7*time.Second {
		t.Fatalf("expected RateLimitError with RetryAfter=7s, got %#v", err)
	}

	// 503 SlowDown -> ErrRateLimited
	m.mu.Lock()
	m.forceErrorStatus = http.StatusServiceUnavailable
	m.forceErrorCode = "SlowDown"
	m.forceRetryAfter = ""
	m.mu.Unlock()
	if _, err := c.List(ctx, ""); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for 503 SlowDown, got %v", err)
	}

	// 404 NoSuchKey -> ErrNotFound
	m.mu.Lock()
	m.forceErrorStatus = http.StatusNotFound
	m.forceErrorCode = "NoSuchKey"
	m.forceErrorMessage = "not found"
	m.mu.Unlock()
	if _, err := c.Open(ctx, "x.txt", 0); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for 404, got %v", err)
	}
}

func TestDirectProxyAndCapabilities(t *testing.T) {
	c, err := NewClient(Options{
		Endpoint:          "http://127.0.0.1:9000",
		Bucket:            "b",
		AccessKeyID:       "ak",
		SecretAccessKey:   "sk",
		ProxyURL:          "direct",
		UploadConcurrency: 5,
		RateLimitQPS:      12.5,
	})
	if err != nil {
		t.Fatalf("NewClient direct proxy: %v", err)
	}
	defer c.Close()

	tr, ok := c.httpClient.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("expected nil Transport.Proxy for ProxyURL=direct, got %#v", tr)
	}
	caps := c.Capabilities()
	if caps.DefaultConcurrency != 5 || caps.DefaultQPS != 12.5 || caps.PreferredHash != provider.HashMD5 || !caps.SupportsServerMove {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
}

func TestS3OpenerRegistration(t *testing.T) {
	prev := provider.GetS3Opener()
	defer provider.RegisterS3Opener(prev)

	provider.RegisterS3Opener(func(ctx context.Context, opts provider.S3Options) (provider.Backend, error) {
		return NewClient(Options{
			Provider:             opts.Provider,
			Endpoint:             opts.Endpoint,
			Region:               opts.Region,
			Bucket:               opts.Bucket,
			AccessKeyID:          opts.AccessKeyID,
			SecretAccessKey:      opts.SecretAccessKey,
			SessionToken:         opts.SessionToken,
			ForcePathStyle:       opts.ForcePathStyle,
			ACL:                  opts.ACL,
			StorageClass:         opts.StorageClass,
			ServerSideEncryption: opts.ServerSideEncryption,
			ChunkSize:            opts.ChunkSize,
			UploadConcurrency:    opts.UploadConcurrency,
			DirectoryMarkers:     opts.DirectoryMarkers,
			HTTPClient:           opts.HTTPClient,
			ProxyURL:             opts.ProxyURL,
			InsecureSkipVerify:   opts.InsecureSkipVerify,
			RateLimitQPS:         opts.RateLimitQPS,
		})
	})

	opener := provider.GetS3Opener()
	if opener == nil {
		t.Fatal("expected non-nil S3Opener after registration")
	}

	m := newMockS3Server(t, "opener-bucket")
	b, err := opener(context.Background(), provider.S3Options{
		Endpoint:        m.srv.URL,
		Region:          m.region,
		Bucket:          m.bucket,
		AccessKeyID:     m.accessKey,
		SecretAccessKey: m.secretKey,
		HTTPClient:      m.srv.Client(),
	})
	if err != nil {
		t.Fatalf("S3Opener failed: %v", err)
	}
	defer b.Close()

	if err := b.TestConnection(context.Background()); err != nil {
		t.Fatalf("TestConnection via S3Opener failed: %v", err)
	}
}

func TestSigV4OfficialVector(t *testing.T) {
	// AWS S3 Signature Version 4 official GET Object example vector:
	// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
	fixedTime := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	baseURL, _ := url.Parse("https://s3.amazonaws.com")
	rawURL, host, canonicalURI, canonicalQuery := buildURL(baseURL, false, "examplebucket", "test.txt", nil)
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Host = host
	req.Header.Set("Range", "bytes=0-9")

	signRequest(
		req,
		canonicalURI,
		canonicalQuery,
		emptyPayloadSHA256,
		fixedTime,
		"us-east-1",
		"AKIAIOSFODNN7EXAMPLE",
		"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"",
	)

	wantAuth := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("SigV4 official vector mismatch:\ngot:  %s\nwant: %s", got, wantAuth)
	}
}

func assertRemoteContent(t *testing.T, c *Client, key string, want []byte) {
	t.Helper()
	rc, err := c.Open(context.Background(), key, 0)
	if err != nil {
		t.Fatalf("Open %q: %v", key, err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll %q: %v", key, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("content mismatch for %q: got %d bytes, want %d bytes", key, len(got), len(want))
	}
}

func TestCompleteMultipartUploadStrictConfirmation(t *testing.T) {
	const key = "strict/object.bin"
	cases := []struct {
		name            string
		status          int
		body            string
		etagHeader      string
		wantETag        string
		wantRateLimited bool
		wantErrContains string
	}{
		{name: "empty 200", wantErrContains: "empty response"},
		{name: "whitespace 200", body: " \n\t", wantErrContains: "empty response"},
		{
			name:            "malformed XML 200",
			body:            `<CompleteMultipartUploadResult><ETag>"x"`,
			wantErrContains: "decode CompleteMultipartUpload XML",
		},
		{
			name:            "error body 200",
			body:            `<Error><Code>SlowDown</Code><Message>slow down</Message></Error>`,
			wantRateLimited: true,
		},
		{
			name:            "unexpected root 200",
			body:            `<CopyObjectResult><ETag>"copy"</ETag></CopyObjectResult>`,
			wantErrContains: "unexpected XML root",
		},
		{
			name:            "missing ETag 200",
			body:            `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>k</Key></CompleteMultipartUploadResult>`,
			wantErrContains: "did not confirm",
		},
		{
			name:       "header ETag fallback",
			body:       `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>k</Key></CompleteMultipartUploadResult>`,
			etagHeader: `"header-etag"`,
			wantETag:   `"header-etag"`,
		},
		{
			name:     "valid result",
			body:     `<CompleteMultipartUploadResult><Location>l</Location><Bucket>b</Bucket><Key>k</Key><ETag>"body-etag-3"</ETag></CompleteMultipartUploadResult>`,
			wantETag: `"body-etag-3"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockS3Server(t, "complete-bucket")
			c := newTestClient(t, m, nil)
			c.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				status := tc.status
				if status == 0 {
					status = http.StatusOK
				}
				header := make(http.Header)
				if tc.etagHeader != "" {
					header.Set("ETag", tc.etagHeader)
				}
				return &http.Response{
					StatusCode: status,
					Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
					Header:     header,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Request:    req,
				}, nil
			})}

			etag, err := c.completeMultipartUpload(context.Background(), key, "upload-strict", map[int]string{1: `"part-1"`})
			if tc.wantRateLimited {
				if !errors.Is(err, provider.ErrRateLimited) {
					t.Fatalf("expected rate-limit error from 200 Error body, got %v", err)
				}
				return
			}
			if tc.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErrContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if etag != tc.wantETag {
				t.Fatalf("etag = %q, want %q", etag, tc.wantETag)
			}
		})
	}
}

func TestCompleteMultipartUploadKeepsResumeStateOnUnconfirmedSuccess(t *testing.T) {
	ctx := context.Background()
	const key = "resume/complete.bin"
	m := newMockS3Server(t, "resume-complete-bucket")
	m.completeResponse = &mockRawResponse{
		status: http.StatusOK,
		body:   `<CompleteMultipartUploadResult><ETag>"unterminated`,
	}

	resumePath := filepath.Join(t.TempDir(), "s3-resume.json")
	c := newTestClient(t, m, func(o *Options) {
		o.MinPartSize = 4096
		o.ChunkSize = 8192
		o.UploadConcurrency = 2
	})
	data := makePatternBytes(20000, 73)
	resumeCtx := provider.WithUploadResumePath(ctx, resumePath)

	if _, err := c.Put(resumeCtx, key, bytes.NewReader(data), int64(len(data)), time.Now()); err == nil {
		t.Fatal("expected malformed CompleteMultipartUpload 200 response to fail")
	}
	if _, err := os.Stat(resumePath); err != nil {
		t.Fatalf("resume checkpoint must survive unconfirmed completion: %v", err)
	}

	m.mu.Lock()
	aborted := len(m.abortedUploads)
	created := m.objects[key] != nil
	counts := make(map[int]int, len(m.partUploadCounts))
	for partNum, count := range m.partUploadCounts {
		counts[partNum] = count
	}
	m.mu.Unlock()
	if created {
		t.Fatal("malformed 200 response must not be treated as a committed object")
	}
	if aborted != 0 {
		t.Fatalf("resumable upload must retain its session, got %d aborts", aborted)
	}
	for partNum := 1; partNum <= 3; partNum++ {
		if counts[partNum] != 1 {
			t.Fatalf("part %d uploaded %d times on first run, want 1", partNum, counts[partNum])
		}
	}

	m.mu.Lock()
	m.completeResponse = nil
	m.mu.Unlock()

	entry, err := c.Put(resumeCtx, key, bytes.NewReader(data), int64(len(data)), time.Now())
	if err != nil {
		t.Fatalf("resume after unconfirmed completion failed: %v", err)
	}
	if entry.Size != int64(len(data)) {
		t.Fatalf("resumed entry size = %d, want %d", entry.Size, len(data))
	}
	assertRemoteContent(t, c, key, data)

	m.mu.Lock()
	for partNum, count := range m.partUploadCounts {
		counts[partNum] = count
	}
	m.mu.Unlock()
	for partNum := 1; partNum <= 3; partNum++ {
		if counts[partNum] != 1 {
			t.Fatalf("resume re-uploaded part %d (count=%d)", partNum, counts[partNum])
		}
	}
	if _, err := os.Stat(resumePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume checkpoint must be removed after confirmed success, statErr=%v", err)
	}
}

func TestStreamingUploadSurfacesRateLimitAndRetryAfter(t *testing.T) {
	fixedNow := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name       string
		status     int
		code       string
		retryAfter string
		want       time.Duration
	}{
		{
			name:       "429 numeric Retry-After",
			status:     http.StatusTooManyRequests,
			code:       "SlowDown",
			retryAfter: "2",
			want:       2 * time.Second,
		},
		{
			name:       "503 HTTP-date Retry-After",
			status:     http.StatusServiceUnavailable,
			retryAfter: fixedNow.Add(3 * time.Second).Format(http.TimeFormat),
			want:       3 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockS3Server(t, "stream-limit-bucket")
			m.failUploadPartHook = func(partNum int, attempt int) (int, string, string) {
				if partNum == 2 && attempt == 1 {
					return tc.status, tc.code, "rate limited"
				}
				return 0, "", ""
			}
			m.failUploadRetryAfter = tc.retryAfter

			c := newTestClient(t, m, func(o *Options) {
				o.MinPartSize = 4096
				o.ChunkSize = 8192
				o.UploadConcurrency = 1
			})
			c.now = func() time.Time { return fixedNow }

			data := makePatternBytes(20000, 29)
			_, err := c.Put(context.Background(), "stream/limited.bin", pureReader{r: bytes.NewReader(data)}, int64(len(data)), time.Now())
			if !errors.Is(err, provider.ErrRateLimited) {
				t.Fatalf("expected streaming upload to surface rate limiting, got %v", err)
			}
			var rateLimitErr *provider.RateLimitError
			if !errors.As(err, &rateLimitErr) || rateLimitErr.RetryAfter != tc.want {
				t.Fatalf("expected RetryAfter=%v, got %#v", tc.want, err)
			}

			m.mu.Lock()
			aborted := len(m.abortedUploads)
			_, created := m.objects["stream/limited.bin"]
			m.mu.Unlock()
			if aborted != 1 {
				t.Fatalf("expected one aborted multipart upload, got %d", aborted)
			}
			if created {
				t.Fatal("rate-limited streaming upload must not create the object")
			}
		})
	}
}

func TestDoRequestAppliesHTTPDateRetryAfterToPacer(t *testing.T) {
	fixedNow := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m := newMockS3Server(t, "pacer-retry-bucket")
	pacer := provider.NewAdaptivePacer(100, 2)
	c := newTestClient(t, m, func(o *Options) {
		o.Pacer = pacer
	})
	c.now = func() time.Time { return fixedNow }
	c.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header: http.Header{
				"Retry-After": []string{fixedNow.Add(30 * time.Second).Format(http.TimeFormat)},
			},
			Body:    http.NoBody,
			Request: req,
		}, nil
	})}

	resp, err := c.doRequest(context.Background(), http.MethodGet, "x", nil, nil, nil)
	if err != nil {
		t.Fatalf("doRequest: %v", err)
	}
	_ = resp.Body.Close()

	if got := pacer.ConsecutiveRateLimits(); got != 1 {
		t.Fatalf("pacer recorded %d rate limits, want 1", got)
	}
	if remaining := pacer.CooldownRemaining(); remaining < 25*time.Second {
		t.Fatalf("pacer cooldown = %v, want about 30s from HTTP-date Retry-After", remaining)
	}
}

func TestNewClientRejectsPartSizesAboveS3Limit(t *testing.T) {
	base := Options{
		Endpoint:        "http://127.0.0.1:9000",
		Bucket:          "bucket",
		AccessKeyID:     "access",
		SecretAccessKey: "secret",
	}
	cases := []struct {
		name      string
		mutate    func(*Options)
		wantError string
	}{
		{
			name:      "chunk size above 5 GiB",
			mutate:    func(o *Options) { o.ChunkSize = MaxPartSize + 1 },
			wantError: "chunk_size",
		},
		{
			name:      "min part size above 5 GiB",
			mutate:    func(o *Options) { o.MinPartSize = MaxPartSize + 1 },
			wantError: "min_part_size",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := base
			if tc.mutate != nil {
				tc.mutate(&opts)
			}
			if _, err := NewClient(opts); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("NewClient error = %v, want %q", err, tc.wantError)
			}
		})
	}

	opts := base
	opts.ChunkSize = MaxPartSize
	c, err := NewClient(opts)
	if err != nil {
		t.Fatalf("NewClient with 5 GiB chunk size: %v", err)
	}
	defer c.Close()
	if c.chunkSize != MaxPartSize {
		t.Fatalf("chunk size = %d, want %d", c.chunkSize, MaxPartSize)
	}
}
