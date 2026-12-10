package xunlei

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	kindFile   = "drive#file"
	kindFolder = "drive#folder"

	uploadTypeResumable = "UPLOAD_TYPE_RESUMABLE"
)

type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "null" || raw == `""` {
		*f = 0
		return nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*f = flexInt64(n)
		return nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return err
	}
	*f = flexInt64(n)
	return nil
}

func (f flexInt64) Int64() int64 { return int64(f) }

type flexTime struct {
	time.Time
}

func (t *flexTime) UnmarshalJSON(data []byte) error {
	raw := bytes.TrimSpace(data)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		t.Time = time.Time{}
		return nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			t.Time = time.Time{}
			return nil
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
		} {
			if parsed, err := time.Parse(layout, s); err == nil {
				t.Time = parsed
				return nil
			}
		}
		return fmt.Errorf("invalid xunlei timestamp %q", s)
	}
	var seconds flexInt64
	if err := json.Unmarshal(raw, &seconds); err != nil {
		return err
	}
	if seconds > 0 {
		t.Time = time.Unix(seconds.Int64(), 0).UTC()
	}
	return nil
}

type apiErrorBody struct {
	ErrorCode        flexInt64 `json:"error_code"`
	Error            string    `json:"error"`
	ErrorDescription string    `json:"error_description"`
}

type tokenResponse struct {
	TokenType    string `json:"token_type"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Sub          string `json:"sub"`
	UserID       string `json:"user_id"`
}

type fileListResponse struct {
	Kind          string     `json:"kind"`
	NextPageToken string     `json:"next_page_token"`
	Files         []fileItem `json:"files"`
}

type mediaItem struct {
	Link struct {
		URL string `json:"url"`
	} `json:"link"`
}

type fileItem struct {
	Kind           string      `json:"kind"`
	ID             string      `json:"id"`
	ParentID       string      `json:"parent_id"`
	Name           string      `json:"name"`
	Size           flexInt64   `json:"size"`
	Hash           string      `json:"hash"`
	WebContentLink string      `json:"web_content_link"`
	CreatedTime    flexTime    `json:"created_time"`
	ModifiedTime   flexTime    `json:"modified_time"`
	Trashed        bool        `json:"trashed"`
	Phase          string      `json:"phase"`
	Space          string      `json:"space"`
	Medias         []mediaItem `json:"medias"`
}

func (f fileItem) isDir() bool {
	return f.Kind == kindFolder
}

type uploadTaskResponse struct {
	UploadType string `json:"upload_type"`
	Resumable  struct {
		Kind     string `json:"kind"`
		Provider string `json:"provider"`
		Params   struct {
			AccessKeyID     string   `json:"access_key_id"`
			AccessKeySecret string   `json:"access_key_secret"`
			Bucket          string   `json:"bucket"`
			Endpoint        string   `json:"endpoint"`
			Expiration      flexTime `json:"expiration"`
			Key             string   `json:"key"`
			SecurityToken   string   `json:"security_token"`
		} `json:"params"`
	} `json:"resumable"`
	File *fileItem `json:"file"`
}

type captchaInitRequest struct {
	Action       string            `json:"action"`
	CaptchaToken string            `json:"captcha_token"`
	ClientID     string            `json:"client_id"`
	DeviceID     string            `json:"device_id"`
	Meta         map[string]string `json:"meta"`
	RedirectURI  string            `json:"redirect_uri"`
}

type captchaInitResponse struct {
	CaptchaToken string `json:"captcha_token"`
	ExpiresIn    int64  `json:"expires_in"`
	URL          string `json:"url"`
}
