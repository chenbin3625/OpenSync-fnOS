package pikpak

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	kindFolder    = "drive#folder"
	kindFile      = "drive#file"
	phaseComplete = "PHASE_TYPE_COMPLETE"
	phaseError    = "PHASE_TYPE_ERROR"
	phasePending  = "PHASE_TYPE_PENDING"
	phaseRunning  = "PHASE_TYPE_RUNNING"

	listLimit = 500
)

// Int64 accepts both JSON strings and numbers from PikPak responses.
type Int64 int64

func (n *Int64) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*n = 0
		return nil
	}
	if data[0] == '"' {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			*n = 0
			return nil
		}
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return err
		}
		*n = Int64(value)
		return nil
	}
	value, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil {
		return err
	}
	*n = Int64(value)
	return nil
}

// PikPakTime parses the RFC3339 timestamps returned by PikPak.
type PikPakTime time.Time

func (t *PikPakTime) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		*t = PikPakTime(time.Time{})
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		*t = PikPakTime(time.Time{})
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			*t = PikPakTime(parsed)
			return nil
		}
	}
	return fmt.Errorf("invalid PikPak timestamp %q", raw)
}

func (t PikPakTime) MarshalJSON() ([]byte, error) {
	value := t.Time()
	if value.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(value.Format(time.RFC3339Nano))
}

func (t PikPakTime) Time() time.Time { return time.Time(t) }

// Link is a signed PikPak download link.
type Link struct {
	URL    string     `json:"url"`
	Token  string     `json:"token"`
	Expire PikPakTime `json:"expire"`
}

type FileLinks struct {
	ApplicationOctetStream *Link `json:"application/octet-stream"`
}

// File is a PikPak drive file or folder.
type File struct {
	ID             string     `json:"id"`
	ParentID       string     `json:"parent_id"`
	Name           string     `json:"name"`
	Kind           string     `json:"kind"`
	Phase          string     `json:"phase"`
	MimeType       string     `json:"mime_type"`
	Hash           string     `json:"hash"`
	Md5Checksum    string     `json:"md5_checksum"`
	Size           Int64      `json:"size"`
	CreatedTime    PikPakTime `json:"created_time"`
	ModifiedTime   PikPakTime `json:"modified_time"`
	WebContentLink string     `json:"web_content_link"`
	Links          *FileLinks `json:"links"`
	Medias         []*Media   `json:"medias"`
	Trashed        bool       `json:"trashed"`
}

type Media struct {
	Link *Link `json:"link"`
}

// FileList is one page of /drive/v1/files.
type FileList struct {
	Files         []*File `json:"files"`
	NextPageToken string  `json:"next_page_token"`
}

type NewFile struct {
	File       *File      `json:"file"`
	Form       any        `json:"form"`
	Resumable  *Resumable `json:"resumable"`
	Task       *Task      `json:"task"`
	UploadType string     `json:"upload_type"`
}

type Resumable struct {
	Kind     string           `json:"kind"`
	Provider string           `json:"provider"`
	Params   *ResumableParams `json:"params"`
}

type ResumableParams struct {
	AccessKeyID     string     `json:"access_key_id"`
	AccessKeySecret string     `json:"access_key_secret"`
	Bucket          string     `json:"bucket"`
	Endpoint        string     `json:"endpoint"`
	Expiration      PikPakTime `json:"expiration"`
	Key             string     `json:"key"`
	SecurityToken   string     `json:"security_token"`
}

type Task struct {
	ID      string `json:"id"`
	Phase   string `json:"phase"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

type aboutResponse struct {
	Quota struct {
		Limit     Int64 `json:"limit"`
		Usage     Int64 `json:"usage"`
		Unlimited bool  `json:"is_unlimited"`
	} `json:"quota"`
}

// APIError is PikPak's structured error response.
type APIError struct {
	Code        int    `json:"error_code"`
	Reason      string `json:"error"`
	Description string `json:"error_description"`
}

func (e *APIError) Error() string {
	if e == nil {
		return "PikPak API error"
	}
	parts := make([]string, 0, 3)
	if e.Code != 0 {
		parts = append(parts, fmt.Sprintf("code %d", e.Code))
	}
	if e.Reason = strings.TrimSpace(e.Reason); e.Reason != "" {
		parts = append(parts, e.Reason)
	}
	if e.Description = strings.TrimSpace(e.Description); e.Description != "" {
		parts = append(parts, e.Description)
	}
	if len(parts) == 0 {
		return "PikPak API error"
	}
	return "PikPak API: " + strings.Join(parts, ": ")
}

type captchaResponse struct {
	CaptchaToken string `json:"captcha_token"`
	ExpiresIn    int64  `json:"expires_in"`
	URL          string `json:"url"`
	APIError
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Sub          string `json:"sub"`
	APIError
}

type batchRequest struct {
	IDs []string          `json:"ids"`
	To  map[string]string `json:"to,omitempty"`
}

type batchResponse struct {
	TaskID string `json:"task_id"`
}

type initiateMultipartResult struct {
	Bucket   string `xml:"Bucket"`
	Key      string `xml:"Key"`
	UploadID string `xml:"UploadId"`
}

type completedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type completeMultipartUpload struct {
	XMLName xml.Name        `xml:"CompleteMultipartUpload"`
	Parts   []completedPart `xml:"Part"`
}

type ossError struct {
	Code      string `xml:"Code"`
	Message   string `xml:"Message"`
	RequestID string `xml:"RequestId"`
}

func (e *ossError) Error() string {
	return fmt.Sprintf("PikPak OSS error %s: %s", e.Code, e.Message)
}
