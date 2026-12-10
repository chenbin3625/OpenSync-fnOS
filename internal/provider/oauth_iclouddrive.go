package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	rcloneicloud "github.com/rclone/rclone/backend/iclouddrive"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
)

const (
	// ICloudDriveDefaultClientID mirrors rclone's default iCloud web client ID.
	ICloudDriveDefaultClientID = "d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d"
)

// Exposed for tests without reaching Apple's production endpoints.
var icloudDriveConfigFn = rcloneicloud.Config

// ICloudDriveAuthOption is one selectable phone/2FA option.
type ICloudDriveAuthOption struct {
	Value string `json:"value"`
	Help  string `json:"help,omitempty"`
}

// ICloudDriveAuthStep is one interactive step of the iCloud authentication state machine.
type ICloudDriveAuthStep struct {
	State      string                  `json:"state,omitempty"`
	Prompt     string                  `json:"prompt,omitempty"`
	InputName  string                  `json:"input_name,omitempty"`
	Options    []ICloudDriveAuthOption `json:"options,omitempty"`
	Done       bool                    `json:"done"`
	AppleID    string                  `json:"apple_id,omitempty"`
	ClientID   string                  `json:"client_id,omitempty"`
	TrustToken string                  `json:"trust_token,omitempty"`
	Cookies    string                  `json:"cookies,omitempty"`
}

type icloudDriveAuthMapper struct {
	mu     sync.Mutex
	values map[string]string
}

func (m *icloudDriveAuthMapper) Get(key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[key]
	return value, ok
}

func (m *icloudDriveAuthMapper) Set(key, value string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = make(map[string]string)
	}
	m.values[key] = value
}

// ICloudDriveAuthSession owns one non-interactive rclone iCloud config session.
type ICloudDriveAuthSession struct {
	mu           sync.Mutex
	name         string
	appleID      string
	clientID     string
	pendingState string
	mapper       *icloudDriveAuthMapper
}

// NewICloudDriveAuthSession creates an in-memory iCloud authentication session.
func NewICloudDriveAuthSession(name, appleID, password, clientID string) (*ICloudDriveAuthSession, error) {
	appleID = strings.TrimSpace(appleID)
	clientID = strings.TrimSpace(clientID)
	if appleID == "" {
		return nil, errors.New("iCloud Apple ID 不能为空")
	}
	if strings.TrimSpace(password) == "" {
		return nil, errors.New("iCloud 主密码不能为空")
	}
	if clientID == "" {
		clientID = ICloudDriveDefaultClientID
	}
	obscuredPassword, err := obscure.Obscure(password)
	if err != nil {
		return nil, fmt.Errorf("加密 iCloud 密码: %w", err)
	}
	mapper := &icloudDriveAuthMapper{values: map[string]string{
		"service":   "drive",
		"apple_id":  appleID,
		"password":  obscuredPassword,
		"client_id": clientID,
	}}
	return &ICloudDriveAuthSession{
		name:     name,
		appleID:  appleID,
		clientID: clientID,
		mapper:   mapper,
	}, nil
}

// Start performs the initial Apple SRP login and returns the first 2FA/SMS step.
func (s *ICloudDriveAuthSession) Start(ctx context.Context) (*ICloudDriveAuthStep, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.advanceLocked(ctx, fs.ConfigIn{})
}

// Continue submits a 2FA code, SMS code, "sms", or a phone selection value.
func (s *ICloudDriveAuthSession) Continue(ctx context.Context, result string) (*ICloudDriveAuthStep, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingState == "" {
		return nil, errors.New("iCloud 授权会话当前没有待输入的步骤")
	}
	result = strings.TrimSpace(result)
	if result == "" {
		return nil, errors.New("请输入验证码或选择验证方式")
	}
	return s.advanceLocked(ctx, fs.ConfigIn{State: s.pendingState, Result: result})
}

func (s *ICloudDriveAuthSession) advanceLocked(ctx context.Context, in fs.ConfigIn) (*ICloudDriveAuthStep, error) {
	for attempt := 0; attempt < 8; attempt++ {
		out, err := icloudDriveConfigFn(ctx, s.name, s.mapper, in)
		if err != nil {
			return nil, err
		}
		if out == nil {
			return s.finishLocked()
		}
		if out.Error != "" {
			return nil, errors.New(out.Error)
		}
		if out.Option != nil {
			s.pendingState = out.State
			step := &ICloudDriveAuthStep{
				State:     out.State,
				Prompt:    out.Option.Help,
				InputName: out.Option.Name,
			}
			for _, example := range out.Option.Examples {
				step.Options = append(step.Options, ICloudDriveAuthOption{
					Value: example.Value,
					Help:  example.Help,
				})
			}
			return step, nil
		}
		if out.State == "" {
			return s.finishLocked()
		}
		// ConfigChooseExclusiveFixed short-circuits a single choice by returning
		// State+Result without an Option. Feed it straight back to Config.
		in = fs.ConfigIn{State: out.State, Result: out.Result}
	}
	return nil, errors.New("iCloud 授权步骤未收敛，请重新开始授权")
}

func (s *ICloudDriveAuthSession) finishLocked() (*ICloudDriveAuthStep, error) {
	trustToken, _ := s.mapper.Get("trust_token")
	cookies, _ := s.mapper.Get("cookies")
	if strings.TrimSpace(trustToken) == "" {
		return nil, errors.New("iCloud 登录完成但未获取到 trust_token，请重试或改用手动 Token 导入")
	}
	s.pendingState = ""
	return &ICloudDriveAuthStep{
		Done:       true,
		AppleID:    s.appleID,
		ClientID:   s.clientID,
		TrustToken: strings.TrimSpace(trustToken),
		Cookies:    strings.TrimSpace(cookies),
	}, nil
}
