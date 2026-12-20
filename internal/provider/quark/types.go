package quark

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	ProviderQuark = "quark"
	ProviderUC    = "uc"

	DefaultBaseURL   = "https://drive-pc.quark.cn"
	DefaultReferer   = "https://pan.quark.cn/"
	DefaultOrigin    = "https://pan.quark.cn"
	DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) quark-cloud-drive/2.5.20 Chrome/100.0.4896.160 Electron/18.3.5.4-b478491100 Safari/537.36 Channel/pckk_other_ch"
	RootFID          = "0"

	DefaultPartSize       int64 = 10 << 20 // 10 MiB fallback when server omits part_size
	DefaultCacheTTL             = 30 * time.Second
	DefaultDownloadURLTTL       = 5 * time.Minute
	KeepaliveInterval           = 45 * time.Minute

	defaultPageSize         = 100
	defaultCacheCapacity    = 4096
	defaultDirCacheCapacity = 1024
	defaultDLCacheCapacity  = 2048
	defaultTaskPollInterval = 500 * time.Millisecond
	defaultTaskMaxPolls     = 120

	defaultStreamInMemoryRapidLimit int64 = 4 << 20 // 4 MiB
	ossUserAgent                          = "aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit"
)

// ProviderProfile defines endpoint & header differences between Quark Pan and UC Pan
// (which share the same Alibaba Cloud PDS clouddrive protocol).
type ProviderProfile struct {
	Name       string
	BaseURL    string
	AccountURL string
	QRAuthURL  string
	Referer    string
	Origin     string
	PR         string
	DefaultUA  string
}

var providerProfiles = map[string]ProviderProfile{
	ProviderQuark: {
		Name:       ProviderQuark,
		BaseURL:    DefaultBaseURL,
		AccountURL: "https://pan.quark.cn",
		QRAuthURL:  "https://uop.quark.cn",
		Referer:    DefaultReferer,
		Origin:     DefaultOrigin,
		PR:         "ucpro",
		DefaultUA:  DefaultUserAgent,
	},
	ProviderUC: {
		Name:       ProviderUC,
		BaseURL:    "https://pc-api.uc.cn",
		AccountURL: "https://drive.uc.cn",
		QRAuthURL:  "https://uop.uc.cn",
		Referer:    "https://drive.uc.cn/",
		Origin:     "https://drive.uc.cn",
		PR:         "UCBrowser",
		DefaultUA:  "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) uc-cloud-drive/2.5.20 Chrome/100.0.4896.160 Electron/18.3.5.4-b478491100 Safari/537.36 Channel/pckk_other_ch",
	},
}

// ProfileFor returns the protocol profile for provider ("quark" or "uc").
// Unknown or empty values default to Quark.
func ProfileFor(provider string) ProviderProfile {
	key := strings.ToLower(strings.TrimSpace(provider))
	if p, ok := providerProfiles[key]; ok {
		return p
	}
	return providerProfiles[ProviderQuark]
}

// Config configures a Quark/UC Pan HTTP client.
type Config struct {
	Provider         string
	BaseURL          string
	AccountURL       string
	QRAuthURL        string
	RootFolderID     string
	Cookie           string
	UserAgent        string
	HTTPClient       *http.Client
	RateLimitQPS     float64
	RateLimitBurst   int
	Pacer            *provider.AdaptivePacer
	Backoff          *BackoffConfig
	PageSize         int
	CacheCapacity    int
	CacheTTL         time.Duration
	DownloadURLTTL   time.Duration
	PartSize         int64
	TaskPollInterval time.Duration
	TaskMaxPolls     int
	OnCookieUpdate   func(newCookie string)
}

// AccountInfo summarizes Quark/UC account membership, profile, and quota info.
type AccountInfo struct {
	Nickname      string `json:"nickname"`
	Avatar        string `json:"avatar,omitempty"`
	MemberType    string `json:"member_type"`
	UseCapacity   int64  `json:"use_capacity"`
	TotalCapacity int64  `json:"total_capacity"`
}

// FileItem represents a file or directory item returned by Quark/UC's file/sort endpoint.
type FileItem struct {
	FID        string `json:"fid"`
	FileName   string `json:"file_name"`
	PdirFID    string `json:"pdir_fid"`
	Size       int64  `json:"size"`
	FormatType string `json:"format_type"`
	Status     int    `json:"status,omitempty"`
	Dir        bool   `json:"dir"`
	File       *bool  `json:"file"`
	FileType   int    `json:"file_type,omitempty"`
	MD5        string `json:"md5"`
	SHA1       string `json:"sha1"`
	UpdatedAt  int64  `json:"updated_at"`
	LUpdatedAt int64  `json:"l_updated_at"`
	CreatedAt  int64  `json:"created_at"`
}

// IsDir reports whether the item represents a directory.
func (f FileItem) IsDir() bool {
	if f.Dir {
		return true
	}
	if f.File != nil {
		return !*f.File
	}
	return false
}

// ModTime converts Quark/UC millisecond/second timestamps into time.Time.
func (f FileItem) ModTime() time.Time {
	ts := f.LUpdatedAt
	if ts == 0 {
		ts = f.UpdatedAt
	}
	if ts == 0 {
		ts = f.CreatedAt
	}
	if ts <= 0 {
		return time.Time{}
	}
	if ts > 1e11 {
		return time.UnixMilli(ts).UTC()
	}
	return time.Unix(ts, 0).UTC()
}

// TaskStatus captures the state returned by /1/clouddrive/task.
type TaskStatus struct {
	TaskID   string `json:"task_id"`
	Status   int    `json:"status"`
	Finished bool   `json:"finished"`
	Finish   bool   `json:"finish"`
	Message  string `json:"message"`
}

// UploadedPart tracks the part number and OSS ETag returned for each uploaded chunk.
type UploadedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
}

// UploadResult summarizes the outcome of a Quark/UC file upload.
type UploadResult struct {
	FID         string
	TaskID      string
	MD5         string
	SHA1        string
	Size        int64
	RapidUpload bool
	Parts       []UploadedPart
}

// DownloadLink holds the temporary download URL metadata returned by /1/clouddrive/file/download.
type DownloadLink struct {
	FID         string `json:"fid"`
	FileName    string `json:"file_name"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"download_url"`
	MD5         string `json:"md5"`
}

type apiEnvelope struct {
	Status   int             `json:"status"`
	Code     int             `json:"code"`
	Message  string          `json:"message"`
	Data     json.RawMessage `json:"data"`
	Metadata json.RawMessage `json:"metadata"`
}

type accountInfoResp struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Data    struct {
		Nickname  string `json:"nickname"`
		AvatarURI string `json:"avatarUri"`
	} `json:"data"`
}

type upCallback struct {
	CallbackURL  string `json:"callbackUrl"`
	CallbackBody string `json:"callbackBody"`
}
