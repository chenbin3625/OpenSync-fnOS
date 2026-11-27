// Copyright 2026 fn-cloudsync Contributors
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	emptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	upperHexDigits     = "0123456789ABCDEF"
)

// awsURIEncode percent-encodes s per AWS Signature Version 4 canonical URI / query rules.
// Unreserved characters A-Z, a-z, 0-9, '-', '_', '.', '~' are kept verbatim.
// When encodeSlash is false, '/' is preserved as a path separator.
func awsURIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'A' && ch <= 'Z') ||
			(ch >= 'a' && ch <= 'z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.' || ch == '~' ||
			(!encodeSlash && ch == '/') {
			b.WriteByte(ch)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHexDigits[ch>>4])
			b.WriteByte(upperHexDigits[ch&0x0F])
		}
	}
	return b.String()
}

// escapeS3Key encodes each path segment of an S3 object key while preserving
// '/' delimiters (including any intentional trailing slash for directory markers).
func escapeS3Key(key string) string {
	key = strings.TrimPrefix(key, "/")
	if key == "" {
		return ""
	}
	return awsURIEncode(key, false)
}

// encodeCopySource formats the x-amz-copy-source header value as /<bucket>/<encodedKey>.
func encodeCopySource(bucket, key string) string {
	return "/" + awsURIEncode(bucket, true) + "/" + escapeS3Key(key)
}

// encodeCanonicalQuery encodes URL query parameters sorted by encoded parameter
// name (then by encoded value) as required by AWS SigV4.
func encodeCanonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type kv struct {
		key string
		val string
	}
	pairs := make([]kv, 0, len(q))
	for k, vals := range q {
		ek := awsURIEncode(k, true)
		if len(vals) == 0 {
			pairs = append(pairs, kv{key: ek, val: ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, kv{key: ek, val: awsURIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].key != pairs[j].key {
			return pairs[i].key < pairs[j].key
		}
		return pairs[i].val < pairs[j].val
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.key)
		b.WriteByte('=')
		b.WriteString(p.val)
	}
	return b.String()
}

// canonicalHeaderValue trims leading/trailing whitespace and collapses internal
// runs of spaces/tabs to a single space per AWS SigV4 trimall rules.
func canonicalHeaderValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(v))
	inSpace := false
	for i := 0; i < len(v); i++ {
		ch := v[i]
		if ch == ' ' || ch == '\t' {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteByte(ch)
	}
	return b.String()
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// buildURL computes the request URL, Host header, canonical URI, and canonical query
// string for either path-style (endpoint/bucket/key) or virtual-host style
// (bucket.endpoint/key) addressing.
func buildURL(baseURL *url.URL, forcePathStyle bool, bucket, key string, query url.Values) (rawURL, host, canonicalURI, canonicalQuery string) {
	basePath := strings.TrimRight(baseURL.Path, "/")
	if basePath != "" {
		basePath = awsURIEncode(basePath, false)
	}
	escapedKey := escapeS3Key(key)

	if forcePathStyle {
		host = baseURL.Host
		if escapedKey == "" {
			canonicalURI = basePath + "/" + awsURIEncode(bucket, true)
		} else {
			canonicalURI = basePath + "/" + awsURIEncode(bucket, true) + "/" + escapedKey
		}
	} else {
		host = bucket + "." + baseURL.Host
		if escapedKey == "" {
			if basePath == "" {
				canonicalURI = "/"
			} else {
				canonicalURI = basePath + "/"
			}
		} else {
			canonicalURI = basePath + "/" + escapedKey
		}
	}

	canonicalQuery = encodeCanonicalQuery(query)
	rawURL = baseURL.Scheme + "://" + host + canonicalURI
	if canonicalQuery != "" {
		rawURL += "?" + canonicalQuery
	}
	return rawURL, host, canonicalURI, canonicalQuery
}

func shouldSignHeader(lowerKey string) bool {
	if strings.HasPrefix(lowerKey, "x-amz-") {
		return true
	}
	switch lowerKey {
	case "host", "content-md5", "content-type", "range":
		return true
	default:
		return false
	}
}

// signRequest applies AWS Signature Version 4 (AWS4-HMAC-SHA256) headers and
// Authorization signature to req in place.
func signRequest(
	req *http.Request,
	canonicalURI string,
	canonicalQuery string,
	payloadHash string,
	now time.Time,
	region string,
	accessKey string,
	secretKey string,
	sessionToken string,
) {
	utcNow := now.UTC()
	amzDate := utcNow.Format("20060102T150405Z")
	dateStamp := utcNow.Format("20060102")

	host := req.Host
	if host == "" {
		host = req.URL.Host
		req.Host = host
	}

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}

	headerMap := map[string]string{
		"host": canonicalHeaderValue(host),
	}
	for k, vals := range req.Header {
		lk := strings.ToLower(k)
		if !shouldSignHeader(lk) || len(vals) == 0 {
			continue
		}
		cleaned := make([]string, 0, len(vals))
		for _, v := range vals {
			cleaned = append(cleaned, canonicalHeaderValue(v))
		}
		headerMap[lk] = strings.Join(cleaned, ",")
	}

	headerKeys := make([]string, 0, len(headerMap))
	for k := range headerMap {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)

	var canonicalHeaders strings.Builder
	for _, k := range headerKeys {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(headerMap[k])
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerKeys, ";")

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte("s3"))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	signature := hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))

	auth := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", auth)
}
