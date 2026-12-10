package guangyapan

import (
	"encoding/json"
	"time"
)

// AccountInfo describes the authenticated GuangYaPan account and its storage usage.
type AccountInfo struct {
	Sub        string
	Name       string
	Nickname   string
	UsedBytes  int64
	TotalBytes int64
}

type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	Sub              string `json:"sub"`
	Error            string `json:"error"`
	ErrorCode        int    `json:"error_code"`
	ErrorDescription string `json:"error_description"`
}

type accountProfile struct {
	Sub      string `json:"sub"`
	Name     string `json:"name"`
	Nickname string `json:"nickname"`
	Data     *struct {
		Sub      string `json:"sub"`
		Name     string `json:"name"`
		Nickname string `json:"nickname"`
	} `json:"data"`
}

func (p accountProfile) normalized() accountProfile {
	if p.Sub == "" && p.Data != nil {
		p.Sub = p.Data.Sub
	}
	if p.Name == "" && p.Data != nil {
		p.Name = p.Data.Name
	}
	if p.Nickname == "" && p.Data != nil {
		p.Nickname = p.Data.Nickname
	}
	return p
}

type fileItem struct {
	FileID   string `json:"fileId"`
	ParentID string `json:"parentId"`
	FileName string `json:"fileName"`
	FileSize int64  `json:"fileSize"`
	ResType  int    `json:"resType"`
	CTime    int64  `json:"ctime"`
	UTime    int64  `json:"utime"`
}

type fileListData struct {
	Total int        `json:"total"`
	List  []fileItem `json:"list"`
}

type downloadData struct {
	SignedURL      string `json:"signedURL"`
	SignedURLLower string `json:"signedUrl"`
	DownloadURL    string `json:"downloadUrl"`
}

type createDirData struct {
	FileID   string `json:"fileId"`
	FileName string `json:"fileName"`
	ResType  int    `json:"resType"`
	CTime    int64  `json:"ctime"`
	UTime    int64  `json:"utime"`
}

type taskData struct {
	TaskID string `json:"taskId"`
}

type taskStatusData struct {
	Status int `json:"status"`
}

type assetsData struct {
	TotalSpaceSize int64 `json:"totalSpaceSize"`
	UsedSpaceSize  int64 `json:"usedSpaceSize"`
}

func unixOrZero(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	return time.Unix(value, 0).UTC()
}
