package cloud189

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	TypePersonal = "personal"
	TypeFamily   = "family"

	LoginTypePassword = "password"
	LoginTypeQRCode   = "qrcode"

	DefaultWebBaseURL    = "https://cloud.189.cn"
	DefaultAuthBaseURL   = "https://open.e.189.cn"
	DefaultAPIBaseURL    = "https://api.cloud.189.cn"
	DefaultUploadBaseURL = "https://upload.cloud.189.cn"

	DefaultPersonalRootID = "-11"
	DefaultFamilyRootID   = ""

	DefaultUserAgent         = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	DefaultUploadConcurrency = 3
	MaxUploadConcurrency     = 16
	DefaultCacheTTL          = 30 * time.Second
	DefaultPageSize          = 1000
	DefaultBatchPollInterval = 200 * time.Millisecond

	accountType    = "02"
	appID          = "9317140619"
	clientType     = "10020"
	clientPC       = "TELEPC"
	clientVersion  = "7.2.4.0"
	channelID      = "web_cloud.189.cn"
	returnURL      = "https://m.cloud.189.cn/zhuanti/2020/loginErrorPc/index.html"
	deviceIDCookie = "DEVICEID"

	userInvalidOpenTokenError = "UserInvalidOpenToken"
	secondDeviceAuthResult    = -133

	// Non-seekable upload streams up to 4 MiB are buffered in memory; larger
	// non-seekable streams spool to a private temporary file.
	maxMemorySpoolBytes int64 = 4 << 20
)

var (
	// ErrInvalidConfig indicates invalid or incomplete Cloud189Options.
	ErrInvalidConfig = errors.New("cloud189: invalid configuration")
	// ErrBatchConflict indicates a batch task reported a naming conflict (taskStatus=2).
	ErrBatchConflict = errors.New("cloud189: batch task target conflict")
	// ErrCaptchaRequired indicates login requires a graphical captcha code.
	ErrCaptchaRequired = errors.New("cloud189: image verification code required")
	// ErrSecondDeviceAuthRequired indicates login requires SMS second-device verification.
	ErrSecondDeviceAuthRequired = errors.New("cloud189: second device SMS verification required")
)

var cnLoc = time.FixedZone("CST", 8*3600)

// VerifyResult contains account, capacity, and persistable credential metadata
// returned by Client.Verify.
type VerifyResult struct {
	Account      string            `json:"account,omitempty"`
	LoginName    string            `json:"login_name,omitempty"`
	Type         string            `json:"type"`
	FamilyID     string            `json:"family_id,omitempty"`
	RootFolderID string            `json:"root_folder_id"`
	TotalSpace   int64             `json:"total_space"`
	UsedSpace    int64             `json:"used_space"`
	FreeSpace    int64             `json:"free_space"`
	Credentials  map[string]string `json:"credentials,omitempty"`
}

// RespErr captures the four error envelope formats returned by Tianyi Cloud 189PC APIs.
type RespErr struct {
	ResCode    any    `json:"res_code"`
	ResMessage string `json:"res_message"`

	ErrorStr string `json:"error"`

	XMLName xml.Name `xml:"error"`
	Code    string   `json:"code" xml:"code"`
	Message string   `json:"message" xml:"message"`
	Msg     string   `json:"msg"`

	ErrorCode string `json:"errorCode"`
	ErrorMsg  string `json:"errorMsg"`

	HTTPStatus int           `json:"-" xml:"-"`
	RetryAfter time.Duration `json:"-" xml:"-"`
}

// ResCodeString returns ResCode formatted as a string, or "" when zero/empty.
func (e *RespErr) ResCodeString() string {
	switch v := e.ResCode.(type) {
	case nil:
		return ""
	case float64:
		if v == 0 {
			return ""
		}
		return strconv.FormatInt(int64(v), 10)
	case int:
		if v == 0 {
			return ""
		}
		return strconv.Itoa(v)
	case int64:
		if v == 0 {
			return ""
		}
		return strconv.FormatInt(v, 10)
	case json.Number:
		s := strings.TrimSpace(v.String())
		if s == "" || s == "0" {
			return ""
		}
		return s
	case string:
		s := strings.TrimSpace(v)
		if s == "" || s == "0" {
			return ""
		}
		return s
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "" || s == "0" {
			return ""
		}
		return s
	}
}

// HasError reports whether the parsed API response represents an error.
func (e *RespErr) HasError() bool {
	if e == nil {
		return false
	}
	if e.ResCodeString() != "" {
		return true
	}
	if e.Code != "" && !strings.EqualFold(e.Code, "SUCCESS") {
		return true
	}
	return e.ErrorCode != "" || e.ErrorStr != ""
}

func (e *RespErr) Error() string {
	if e == nil {
		return ""
	}
	if rc := e.ResCodeString(); rc != "" {
		if e.ResMessage != "" {
			return fmt.Sprintf("cloud189 api error (res_code=%s): %s", rc, e.ResMessage)
		}
		return fmt.Sprintf("cloud189 api error (res_code=%s)", rc)
	}
	if e.Code != "" && !strings.EqualFold(e.Code, "SUCCESS") {
		if e.Msg != "" {
			return fmt.Sprintf("cloud189 api error (code=%s): %s", e.Code, e.Msg)
		}
		if e.Message != "" {
			return fmt.Sprintf("cloud189 api error (code=%s): %s", e.Code, e.Message)
		}
		return fmt.Sprintf("cloud189 api error (code=%s)", e.Code)
	}
	if e.ErrorCode != "" {
		if e.ErrorMsg != "" {
			return fmt.Sprintf("cloud189 api error (errorCode=%s): %s", e.ErrorCode, e.ErrorMsg)
		}
		return fmt.Sprintf("cloud189 api error (errorCode=%s)", e.ErrorCode)
	}
	if e.ErrorStr != "" {
		if e.Message != "" {
			return fmt.Sprintf("cloud189 api error (error=%s): %s", e.ErrorStr, e.Message)
		}
		return fmt.Sprintf("cloud189 api error (error=%s)", e.ErrorStr)
	}
	if e.HTTPStatus >= 400 {
		return fmt.Sprintf("cloud189 http error (status=%d)", e.HTTPStatus)
	}
	return ""
}

func (e *RespErr) combinedText() string {
	return strings.ToLower(strings.Join([]string{
		e.ResCodeString(),
		e.ResMessage,
		e.Code,
		e.Msg,
		e.Message,
		e.ErrorCode,
		e.ErrorMsg,
		e.ErrorStr,
	}, " "))
}

// cloud189Time parses the various timestamp formats returned by 189PC JSON and XML APIs.
type cloud189Time time.Time

func (t cloud189Time) Time() time.Time {
	return time.Time(t)
}

func (t *cloud189Time) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*t = cloud189Time(time.Time{})
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	if strings.TrimSpace(s) == "" {
		*t = cloud189Time(time.Time{})
		return nil
	}
	return t.parseString(s)
}

func (t *cloud189Time) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var s string
	if err := d.DecodeElement(&s, &start); err != nil {
		return err
	}
	if strings.TrimSpace(s) == "" {
		*t = cloud189Time(time.Time{})
		return nil
	}
	return t.parseString(s)
}

func (t *cloud189Time) parseString(raw string) error {
	bs := strings.TrimSpace(strings.Trim(raw, `"`))
	// 189PC timestamps may contain U+202F narrow no-break space or U+00A0 no-break space before AM/PM.
	bs = strings.ReplaceAll(bs, "\u202f", " ")
	bs = strings.ReplaceAll(bs, "\u00a0", " ")

	if v, err := time.Parse(time.RFC3339, bs); err == nil {
		*t = cloud189Time(v.UTC())
		return nil
	}

	layouts := []string{
		"2006-01-02 15:04:05 -07",
		"2006-01-02 15:04:05 -0700",
		"Jan 2, 2006 3:04:05 PM -07",
		"Jan 2, 2006, 3:04:05 PM -07",
		"2006-01-02T15:04:05 -07",
	}
	var lastErr error
	for _, candidate := range []string{bs, bs + " +08"} {
		for _, layout := range layouts {
			v, err := time.ParseInLocation(layout, candidate, cnLoc)
			if err == nil {
				*t = cloud189Time(v)
				return nil
			}
			lastErr = err
		}
	}
	return fmt.Errorf("cloud189: parse time %q: %w", raw, lastErr)
}

// flexString unmarshals either a JSON string or JSON number (or XML text) into a string.
type flexString string

func (s *flexString) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		*s = flexString(str)
		return nil
	}
	*s = flexString(string(trimmed))
	return nil
}

func (s *flexString) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var str string
	if err := d.DecodeElement(&str, &start); err != nil {
		return err
	}
	*s = flexString(strings.TrimSpace(str))
	return nil
}

// params encodes sorted key=value pairs used for AES-ECB encrypted upload requests.
type params map[string]string

func (p params) Set(k, v string) {
	p[k] = v
}

func (p params) Encode() string {
	if len(p) == 0 {
		return ""
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf strings.Builder
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte('&')
		}
		buf.WriteString(k)
		buf.WriteByte('=')
		buf.WriteString(p[k])
	}
	return buf.String()
}

// --- Auth & Session API payloads ---

type baseLoginParam struct {
	Lt           string
	ReqID        string
	Referer      string
	ParamID      string
	CaptchaToken string
}

type loginParam struct {
	baseLoginParam
	RsaUsername      string
	RsaPassword      string
	PubKeyPEM        string
	RsaPrefix        string
	SecondAuthMobile string
}

type appConfResp struct {
	Result any    `json:"result"`
	Msg    string `json:"msg"`
	Data   struct {
		ParamID     string `json:"paramId"`
		AccountType string `json:"accountType"`
		ReturnURL   string `json:"returnUrl"`
		MailSuffix  string `json:"mailSuffix"`
	} `json:"data"`
}

func (r *appConfResp) succeeded() bool {
	switch v := r.Result.(type) {
	case nil:
		return true
	case string:
		return v == "0" || v == ""
	case float64:
		return v == 0
	case int:
		return v == 0
	default:
		return false
	}
}

type encryptConfResp struct {
	Result int `json:"result"`
	Data   struct {
		UpSmsOn   string `json:"upSmsOn"`
		Pre       string `json:"pre"`
		PreDomain string `json:"preDomain"`
		PubKey    string `json:"pubKey"`
	} `json:"data"`
}

type loginSubmitResp struct {
	Msg    string `json:"msg"`
	Result int    `json:"result"`
	ToURL  string `json:"toUrl"`
	Mobile string `json:"mobile"`
}

type userSessionResp struct {
	ResCode    any    `json:"res_code"`
	ResMessage string `json:"res_message"`

	LoginName string `json:"loginName"`

	KeepAlive       int `json:"keepAlive"`
	GetFileDiffSpan int `json:"getFileDiffSpan"`
	GetUserInfoSpan int `json:"getUserInfoSpan"`

	SessionKey          string `json:"sessionKey"`
	SessionSecret       string `json:"sessionSecret"`
	FamilySessionKey    string `json:"familySessionKey"`
	FamilySessionSecret string `json:"familySessionSecret"`
}

type appSessionResp struct {
	userSessionResp
	IsSaveName   string `json:"isSaveName"`
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

type refreshTokenResp struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int    `json:"expiresIn"`
	Result       int    `json:"result"`
	Msg          string `json:"msg"`
}

func (r *refreshTokenResp) hasError() bool {
	return r.Result != 0 || r.AccessToken == ""
}

func (r *refreshTokenResp) errMsg() string {
	if r.Msg != "" {
		return fmt.Sprintf("refresh token failed (result=%d): %s", r.Result, r.Msg)
	}
	return fmt.Sprintf("refresh token failed (result=%d)", r.Result)
}

type familyInfoListResp struct {
	FamilyInfoResp []familyInfoResp `json:"familyInfoResp"`
}

type familyInfoResp struct {
	Count      int        `json:"count"`
	CreateTime string     `json:"createTime"`
	FamilyID   flexString `json:"familyId"`
	RemarkName string     `json:"remarkName"`
	Type       int        `json:"type"`
	UseFlag    int        `json:"useFlag"`
	UserRole   int        `json:"userRole"`
}

type capacityResp struct {
	ResCode           any    `json:"res_code"`
	ResMessage        string `json:"res_message"`
	Account           string `json:"account"`
	CloudCapacityInfo struct {
		FreeSize     int64 `json:"freeSize"`
		MailUsedSize int64 `json:"mail189UsedSize"`
		TotalSize    int64 `json:"totalSize"`
		UsedSize     int64 `json:"usedSize"`
	} `json:"cloudCapacityInfo"`
	FamilyCapacityInfo struct {
		FreeSize  int64 `json:"freeSize"`
		TotalSize int64 `json:"totalSize"`
		UsedSize  int64 `json:"usedSize"`
	} `json:"familyCapacityInfo"`
	TotalSize uint64 `json:"totalSize"`
}

// --- File & Folder API payloads ---

type cloud189File struct {
	ID         flexString   `json:"id"`
	Name       string       `json:"name"`
	Size       int64        `json:"size"`
	Md5        string       `json:"md5"`
	ParentID   flexString   `json:"parentId"`
	LastOpTime cloud189Time `json:"lastOpTime"`
	CreateDate cloud189Time `json:"createDate"`
}

type cloud189Folder struct {
	ID         flexString   `json:"id"`
	ParentID   flexString   `json:"parentId"`
	Name       string       `json:"name"`
	LastOpTime cloud189Time `json:"lastOpTime"`
	CreateDate cloud189Time `json:"createDate"`
}

type listFilesResp struct {
	// FileListAO is a pointer so a response without the field (for example
	// HTTP 200 with "{}") is distinguishable from a genuinely empty folder.
	FileListAO *listFilesAO `json:"fileListAO"`
}

type listFilesAO struct {
	Count      int              `json:"count"`
	FileList   []cloud189File   `json:"fileList"`
	FolderList []cloud189Folder `json:"folderList"`
}

type downloadURLResp struct {
	URL string `json:"fileDownloadUrl"`
}

type renameResp struct {
	ResCode    any          `json:"res_code"`
	ResMessage string       `json:"res_message"`
	ID         flexString   `json:"id"`
	ParentID   flexString   `json:"parentId"`
	Name       string       `json:"name"`
	Size       int64        `json:"size"`
	MD5        string       `json:"md5"`
	CreateDate cloud189Time `json:"createDate"`
	LastOpTime cloud189Time `json:"lastOpTime"`
}

// --- Batch Task API payloads ---

type batchTaskInfo struct {
	FileID      string `json:"fileId"`
	FileName    string `json:"fileName"`
	IsFolder    int    `json:"isFolder"`
	SrcParentID string `json:"srcParentId,omitempty"`
	DealWay     int    `json:"dealWay,omitempty"`
	IsConflict  int    `json:"isConflict,omitempty"`
}

type createBatchTaskResp struct {
	TaskID string `json:"taskId"`
}

type batchTaskStateResp struct {
	FailedCount         int     `json:"failedCount"`
	Process             int     `json:"process"`
	SkipCount           int     `json:"skipCount"`
	SubTaskCount        int     `json:"subTaskCount"`
	SuccessedCount      int     `json:"successedCount"`
	SuccessedFileIDList []int64 `json:"successedFileIdList"`
	TaskID              string  `json:"taskId"`
	TaskStatus          int     `json:"taskStatus"` // 1 init, 2 conflict, 3 running, 4 done
}

// --- Upload API payloads ---

type initMultiUploadResp struct {
	Code string `json:"code"`
	Data struct {
		UploadType     int    `json:"uploadType"`
		UploadHost     string `json:"uploadHost"`
		UploadFileID   string `json:"uploadFileId"`
		FileDataExists int    `json:"fileDataExists"`
	} `json:"data"`
}

type uploadURLsResp struct {
	Code string                    `json:"code"`
	Data map[string]uploadURLsData `json:"uploadUrls"`
}

type uploadURLsData struct {
	RequestURL    string `json:"requestURL"`
	RequestHeader string `json:"requestHeader"`
}

type uploadURLInfo struct {
	PartNumber int
	RequestURL string
	Headers    map[string]string
}

type commitMultiUploadFileResp struct {
	Code string `json:"code"`
	File struct {
		UserFileID flexString   `json:"userFileId"`
		FileName   string       `json:"fileName"`
		FileSize   int64        `json:"fileSize"`
		FileMd5    string       `json:"fileMd5"`
		CreateDate cloud189Time `json:"createDate"`
	} `json:"file"`
}
