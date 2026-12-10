// Copyright 2026 opensync Contributors
// SPDX-License-Identifier: Apache-2.0

// Package s3 implements a pure-Go (stdlib-only) S3-compatible object storage
// driver supporting AWS Signature Version 4, path-style and virtual-host URLs,
// zero-spill multipart uploads, and cross-restart ListParts upload resume.
package s3

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	// DefaultRegion is used for SigV4 signing when no region is configured.
	DefaultRegion = "us-east-1"

	// DefaultChunkSize is the default multipart upload part size (8 MiB).
	DefaultChunkSize int64 = 8 << 20

	// DefaultMinPartSize is the S3 specification minimum multipart part size (5 MiB).
	DefaultMinPartSize int64 = 5 << 20

	// MaxPartSize is the S3 specification maximum size of a non-final multipart
	// upload part (5 GiB).
	MaxPartSize int64 = 5 << 30

	// MaxMultipartParts is the S3 specification maximum number of parts per object.
	MaxMultipartParts = 10000

	// DefaultUploadConcurrency is the default concurrent part upload worker count.
	DefaultUploadConcurrency = 3

	// MaxUploadConcurrency bounds concurrent part uploads per file.
	MaxUploadConcurrency = 16

	headHashBytes      int64 = 64 << 10 // 64 KiB head digest for resume file identity
	defaultListMaxKeys       = 1000
	defaultUserAgent         = "opensync-s3/1.0"
)

// Options configures an S3-compatible storage Client.
type Options struct {
	Provider             string
	Endpoint             string
	Region               string
	Bucket               string
	AccessKeyID          string
	SecretAccessKey      string
	SessionToken         string
	ForcePathStyle       *bool // nil = auto-detect (MinIO / localhost / IP / custom non-AWS default smartly)
	ACL                  string
	StorageClass         string
	ServerSideEncryption string
	ChunkSize            int64 // default 8 MiB, clamped >= MinPartSize (default 5 MiB)
	MinPartSize          int64 // default 5 MiB; lower positive values permitted for unit tests
	UploadConcurrency    int   // default 3
	DirectoryMarkers     bool
	HTTPClient           *http.Client
	ProxyURL             string
	InsecureSkipVerify   bool
	RateLimitQPS         float64
	Pacer                *provider.AdaptivePacer
}

// APIError represents an HTTP/XML error returned by an S3-compatible endpoint.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	RequestID  string
	Operation  string
}

func (e *APIError) Error() string {
	var parts []string
	if e.Operation != "" {
		parts = append(parts, e.Operation)
	}
	parts = append(parts, fmt.Sprintf("HTTP %d", e.StatusCode))
	if e.Code != "" {
		parts = append(parts, e.Code)
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if e.RequestID != "" {
		parts = append(parts, "request_id="+e.RequestID)
	}
	return "s3: " + strings.Join(parts, ": ")
}

type s3ErrorXML struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	RequestID string   `xml:"RequestId"`
}

type listBucketResultV2 struct {
	IsTruncated           bool             `xml:"IsTruncated"`
	NextContinuationToken string           `xml:"NextContinuationToken"`
	Contents              []s3ObjectEntry  `xml:"Contents"`
	CommonPrefixes        []s3CommonPrefix `xml:"CommonPrefixes"`
}

type s3ObjectEntry struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
}

type s3CommonPrefix struct {
	Prefix string `xml:"Prefix"`
}

type initiateMultipartUploadResult struct {
	Bucket   string `xml:"Bucket"`
	Key      string `xml:"Key"`
	UploadID string `xml:"UploadId"`
}

type listPartsResult struct {
	IsTruncated          bool         `xml:"IsTruncated"`
	NextPartNumberMarker string       `xml:"NextPartNumberMarker"`
	Parts                []s3PartInfo `xml:"Part"`
}

type s3PartInfo struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
	Size       int64  `xml:"Size"`
}

type completePartXML struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type completeMultipartUploadRequest struct {
	XMLName xml.Name          `xml:"CompleteMultipartUpload"`
	Parts   []completePartXML `xml:"Part"`
}

type completeMultipartUploadResult struct {
	XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
	Location string   `xml:"Location"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	ETag     string   `xml:"ETag"`
}

type s3ResumeRecord struct {
	Bucket    string               `json:"bucket"`
	Key       string               `json:"key"`
	UploadID  string               `json:"uploadId"`
	PartSize  int64                `json:"partSize"`
	FileSize  int64                `json:"fileSize"`
	HeadHash  string               `json:"headHash"`
	UpdatedAt int64                `json:"updatedAt"`
	Parts     map[int]s3ResumePart `json:"parts,omitempty"`
}

type s3ResumePart struct {
	ETag   string `json:"etag"`
	SHA256 string `json:"sha256"`
}

func cleanRemotePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" || p == "/" || p == "." {
		return ""
	}
	cleaned := path.Clean("/" + p)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func parseETag(raw string) (etag string, hashAlgo provider.HashAlgo, hashVal string) {
	clean := strings.TrimSpace(raw)
	clean = strings.TrimPrefix(clean, "W/")
	clean = strings.Trim(clean, `"`)
	if clean == "" {
		return "", provider.HashNone, ""
	}
	if len(clean) == 32 && !strings.ContainsRune(clean, '-') && isHexString(clean) {
		lower := strings.ToLower(clean)
		return clean, provider.HashMD5, lower
	}
	return clean, provider.HashNone, ""
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

func parseS3Time(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	if t, err := http.ParseTime(s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}
