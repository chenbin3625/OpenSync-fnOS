// Package api provides functionality for interacting with the iCloud API
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/lib/rest"
)

const (
	baseEndpoint  = "https://www.icloud.com"
	setupEndpoint = "https://setup.icloud.com/setup/ws/1"
	authEndpoint  = "https://idmsa.apple.com/appleauth/auth"
)

type endpoints struct{ base, setup, auth string }

func endpointsForDomain(domain string) endpoints {
	if strings.EqualFold(domain, "iCloud.com.cn") {
		return endpoints{"https://www.icloud.com.cn", "https://setup.icloud.com.cn/setup/ws/1", "https://idmsa.apple.com.cn/appleauth/auth"}
	}
	return endpoints{baseEndpoint, setupEndpoint, authEndpoint}
}

// Webservice keys in AccountInfo.Webservices map
const (
	WsDrive  = "drivews"
	WsDocs   = "docws"
	WsPhotos = "ckdatabasews"
)

type sessionSave func(*Session)

// ErrAuthExpired means the caller must obtain a new trust token or correct its credentials.
var ErrAuthExpired = errors.New("iCloud authentication expired or invalid")

// ResponseError retains the HTTP status and backoff hint without exposing the response body.
type ResponseError struct {
	StatusCode int
	RetryAfter string
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("iCloud HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

func responseError(resp *http.Response) error {
	return &ResponseError{StatusCode: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After")}
}

// Client defines the client configuration
type Client struct {
	appleID             string
	password            string
	remoteName          string // rclone remote name, used for cache namespacing
	pcsWSKey            string // webservice key for PCS cookie scoping (e.g. WsDrive, WsPhotos)
	srv                 *rest.Client
	Session             *Session
	sessionSaveCallback sessionSave

	drive   *DriveService
	mu      sync.RWMutex // protects authentication state while requests are in flight
	authGen uint64
}

// New creates a new iCloud API client and initializes its HTTP session
// pcsWSKey scopes PCS cookie acquisition to the caller's webservice (WsDrive, WsPhotos);
// empty string skips PCS entirely
func New(ctx context.Context, appleID, password, trustToken string, clientID string, cookies []*http.Cookie, sessionSaveCallback sessionSave, remoteName string, pcsWSKey string) *Client {
	if remoteName != "" {
		remoteName = filepath.Base(remoteName)
	}
	session := NewSession(ctx)
	icloud := &Client{
		appleID:             strings.ToLower(appleID), // Apple SRP requires lowercase in client-side proof
		password:            password,
		remoteName:          remoteName,
		pcsWSKey:            pcsWSKey,
		srv:                 session.srv,
		Session:             session,
		sessionSaveCallback: sessionSaveCallback,
	}

	icloud.Session.TrustToken = trustToken
	icloud.Session.Cookies = cookies
	icloud.Session.ClientID = clientID
	return icloud
}

// CloseIdleConnections releases connections opened by this client.
func (c *Client) CloseIdleConnections() { c.Session.httpClient.CloseIdleConnections() }

// DriveService returns the DriveService instance, creating it on first call
func (c *Client) DriveService() (*DriveService, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.drive == nil {
		var err error
		c.drive, err = NewDriveService(c)
		if err != nil {
			return nil, err
		}
	}
	return c.drive, nil
}

// Request makes a request to the iCloud API, re-authenticating on 401/421
func (c *Client) Request(ctx context.Context, opts rest.Opts, request any, response any) (resp *http.Response, err error) {
	body, seekable := opts.Body.(io.Seeker)
	var start int64
	if seekable {
		start, err = body.Seek(0, io.SeekCurrent)
		seekable = err == nil
	}
	c.mu.RLock()
	// Snapshot headers/cookies and auth generation before releasing the lock.
	opts.ExtraHeaders = c.Session.GetHeaders(opts.ExtraHeaders)
	opts.ExtraHeaders["Cookie"] = c.Session.GetCookieString()
	failedGen := c.authGen
	c.mu.RUnlock()
	resp, err = c.Session.Request(ctx, opts, request, response)
	if err != nil && resp != nil {
		// 401/421 = session expired, 423 = missing PCS cookies (ADP)
		if resp.StatusCode == 401 || resp.StatusCode == 421 || resp.StatusCode == 423 {
			err = c.authenticate(ctx, true, failedGen)
			if err != nil {
				return nil, err
			}

			c.mu.RLock()
			requires2FA := c.Session.Requires2FA()
			var headers map[string]string
			if !requires2FA {
				headers = c.Session.GetHeaders(nil)
			}
			c.mu.RUnlock()
			if requires2FA {
				return nil, fmt.Errorf("%w: trust token expired, please reauthorize", ErrAuthExpired)
			}
			if opts.Body != nil {
				if !seekable {
					return nil, errors.New("iCloud session refreshed, retry the request with a new body")
				}
				if _, err := body.Seek(start, io.SeekStart); err != nil {
					return nil, fmt.Errorf("rewind iCloud request after authentication: %w", err)
				}
			}
			for _, key := range []string{"Cookie", "Origin", "Referer"} {
				opts.ExtraHeaders[key] = headers[key]
			}
			resp, err = c.Session.Request(ctx, opts, request, response)
			if err != nil && resp != nil && (resp.StatusCode == 401 || resp.StatusCode == 421) {
				return resp, fmt.Errorf("%w: %w", ErrAuthExpired, err)
			}
		}
	}
	return resp, err
}

// Authenticate authenticates the client, reusing existing session if valid
func (c *Client) Authenticate(ctx context.Context) error {
	return c.authenticate(ctx, false, 0)
}

func (c *Client) authenticate(ctx context.Context, refresh bool, failedGen uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if refresh && failedGen < c.authGen {
		return nil
	}
	if err := c.authenticateSession(ctx, refresh); err != nil {
		return err
	}
	if c.Session.Requires2FA() {
		return nil
	}

	// Ensure PCS cookies after any successful auth path (ADP accounts)
	_, err := c.Session.ensurePCSCookies(ctx, c.pcsWSKey)
	if err != nil {
		return err
	}
	c.authGen++
	if c.sessionSaveCallback != nil {
		c.sessionSaveCallback(c.Session)
	}
	return nil
}

// authenticateSession establishes a valid session via the cheapest available path
func (c *Client) authenticateSession(ctx context.Context, refresh bool) error {
	// Skip /validate round-trip when saved session has cookies + service endpoints
	// Native client behavior: use cached session, reauth lazily on 401/421
	if !refresh && len(c.Session.Cookies) > 0 && len(c.Session.AccountInfo.Webservices) > 0 {
		fs.Debugf(nil, "iclouddrive: reusing saved session")
		return nil
	}
	// Try loading cached service endpoints to avoid /validate round-trip (~5s)
	if !refresh && len(c.Session.Cookies) > 0 && c.loadCachedWebservices() {
		fs.Debugf(nil, "iclouddrive: reusing session with cached endpoints")
		return nil
	}
	if len(c.Session.Cookies) > 0 {
		err := c.Session.ValidateSession(ctx)
		if err == nil {
			fs.Debugf(nil, "iclouddrive: valid session, no need to reauth")
			c.saveCachedWebservices()
			return nil
		}
		var status *ResponseError
		if !errors.As(err, &status) || (status.StatusCode != 400 && status.StatusCode != 401 && status.StatusCode != 403 && status.StatusCode != 421) {
			return err
		}
	}

	fs.Debugf(nil, "iclouddrive: authenticating")
	for range 2 {
		c.Session.clearLogin()
		if err := c.Session.SignIn(ctx, c.appleID, c.password); err != nil {
			return err
		}
		// The caller completes 2FA before accountLogin.
		if c.Session.Requires2FA() {
			return nil
		}
		err := c.Session.AuthWithToken(ctx)
		if err == nil {
			c.saveCachedWebservices()
			return nil
		}
		if !errors.Is(err, ErrDomainChanged) {
			return err
		}
	}
	return errors.New("iCloud account domain changed repeatedly")
}

// loadCachedWebservices loads service endpoints from disk cache
func (c *Client) loadCachedWebservices() bool {
	dir := c.CacheDir()
	if dir == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dir, "webservices.json"))
	if err != nil {
		return false
	}
	var ws map[string]*webService
	if err := json.Unmarshal(data, &ws); err != nil {
		return false
	}
	if len(ws) == 0 {
		return false
	}
	c.Session.AccountInfo.Webservices = ws
	return true
}

// saveCachedWebservices persists service endpoints to disk
func (c *Client) saveCachedWebservices() {
	if dir := c.CacheDir(); dir != "" && len(c.Session.AccountInfo.Webservices) > 0 {
		saveJSONCache(dir, "webservices.json", c.Session.AccountInfo.Webservices)
	}
}

// CacheDir returns the disk cache directory for this remote
func (c *Client) CacheDir() string {
	if c.remoteName == "" {
		return ""
	}
	return filepath.Join(config.GetCacheDir(), cacheSubdir, c.remoteName)
}

// ClearCacheDir removes all disk cache files for a remote
func ClearCacheDir(remoteName string) {
	if remoteName == "" {
		return
	}
	dir := filepath.Join(config.GetCacheDir(), cacheSubdir, filepath.Base(remoteName))
	if err := os.RemoveAll(dir); err != nil {
		fs.Debugf(nil, "iclouddrive: failed to clear cache: %v", err)
	}
}

// IntoReader marshals the provided values into a JSON encoded reader
func IntoReader(values any) (*bytes.Reader, error) {
	m, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(m), nil
}

// RequestError holds info on a result state, icloud can return a 200 but the result is unknown
type RequestError struct {
	Status string
	Text   string
}

// Error satisfies the error interface
func (e *RequestError) Error() string {
	return fmt.Sprintf("%s: %s", e.Text, e.Status)
}

func newRequestError(status string, text string) *RequestError {
	return &RequestError{
		Status: strings.ToLower(status),
		Text:   text,
	}
}

// newRequestErrorf makes a new error from sprintf parameters
func newRequestErrorf(status string, text string, params ...any) *RequestError {
	return newRequestError(status, fmt.Sprintf(text, params...))
}
