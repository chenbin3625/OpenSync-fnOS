package provider_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/pcloud/api"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type pcloudMock struct {
	mu           sync.Mutex
	listCalls    int
	checksumCall int
	authParams   []string
	listStatuses []int
}

func (m *pcloudMock) serveHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.authParams = append(m.authParams, r.URL.Query().Get("auth"))
	var status int
	if len(m.listStatuses) > 0 {
		status = m.listStatuses[0]
		m.listStatuses = m.listStatuses[1:]
	}
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/listfolder":
		m.mu.Lock()
		m.listCalls++
		m.mu.Unlock()
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, `{"result":4000,"error":"Too many requests"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"result":0,"metadata":{"id":"d0","folderid":0,"isfolder":true,"name":"","path":"/","contents":[`+pcloudFileJSON(`"hash":123456789`)+`]}}`)
	case "/checksumfile":
		m.mu.Lock()
		m.checksumCall++
		m.mu.Unlock()
		_, _ = fmt.Fprint(w, `{"result":0,"metadata":{"id":"f1","fileid":1,"name":"report.txt","isfolder":false,"size":12,"modified":"Wed, 02 Oct 2013 13:23:19 +0000","created":"Wed, 02 Oct 2013 13:23:19 +0000","hash":123456789},"sha1":"should-not-be-called","md5":"should-not-be-called"}`)
	default:
		http.NotFound(w, r)
	}
}

func pcloudFileJSON(extra string) string {
	return `{"id":"f1","fileid":1,"name":"report.txt.bin","isfolder":false,"size":12,"contenttype":"text/plain","modified":"Wed, 02 Oct 2013 13:23:19 +0000","created":"Wed, 02 Oct 2013 13:23:19 +0000",` + extra + `}`
}

func openPCloudMockBackend(t *testing.T, mock *pcloudMock, crypt bool) provider.Backend {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(mock.serveHTTP))
	t.Cleanup(server.Close)
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	host := parsed.Host
	storage := provider.NewSQLiteConfigStorage()
	factory := provider.NewFactory(storage, nil, nil)
	spec := provider.RemoteSpec{
		ID:     "pcloud-regression",
		Driver: provider.DriverPCloud,
		Config: map[string]string{
			"token":                `{"access_token":"fixture-token","token_type":"bearer"}`,
			"hostname":             host,
			"insecure_skip_verify": "true",
		},
	}
	if crypt {
		spec.CryptEnabled = true
		spec.CryptConfig = map[string]string{"password": "fixture-crypt-password", "filename_encryption": "off"}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	backend, err := factory.Open(ctx, spec)
	if err != nil {
		t.Fatalf("open backend: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	return backend
}

func TestPCloudListUsesResponseHash(t *testing.T) {
	for _, crypt := range []bool{false, true} {
		name := "plain"
		if crypt {
			name = "crypt"
		}
		t.Run(name, func(t *testing.T) {
			mock := &pcloudMock{}
			backend := openPCloudMockBackend(t, mock, crypt)
			entries, err := backend.List(context.Background(), "")
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(entries) != 1 || entries[0].IsDir {
				t.Fatalf("unexpected entries: %+v", entries)
			}
			if entries[0].ETag != "123456789" {
				t.Fatalf("expected pCloud response hash as ETag, got %+v", entries[0])
			}
			if entries[0].Hash != "" || entries[0].HashAlgo != provider.HashNone {
				t.Fatalf("listing must not request checksumfile hashes: %+v", entries[0])
			}

			mock.mu.Lock()
			defer mock.mu.Unlock()
			if mock.checksumCall != 0 {
				t.Fatalf("expected no checksumfile requests, got %d", mock.checksumCall)
			}
			if mock.listCalls == 0 {
				t.Fatal("expected listfolder request")
			}
			for _, auth := range mock.authParams {
				if auth != "fixture-token" {
					t.Fatalf("expected auth query parameter on every request, got %q", auth)
				}
			}
		})
	}
}

func TestPCloudListRetries429(t *testing.T) {
	mock := &pcloudMock{listStatuses: []int{http.StatusTooManyRequests}}
	backend := openPCloudMockBackend(t, mock, false)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	entries, err := backend.List(ctx, "")
	var rate *provider.RateLimitError
	if !errors.As(err, &rate) {
		t.Fatalf("expected rate-limit error from list, got entries=%+v err=%v", entries, err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.listCalls != 1 {
		t.Fatalf("expected the transport to surface 429 once, listfolder calls=%d", mock.listCalls)
	}
	if mock.checksumCall != 0 {
		t.Fatalf("expected no checksumfile requests, got %d", mock.checksumCall)
	}
}

func TestPCloudErrorClassification(t *testing.T) {
	rateLimit := provider.ClassifyError(&api.Error{Result: 4000, ErrorString: "Too many requests"})
	if !errors.Is(rateLimit, provider.ErrRateLimited) {
		t.Fatalf("pcloud 4xxx should be rate limited, got %v", rateLimit)
	}
	var retry *provider.RateLimitError
	if !errors.As(rateLimit, &retry) {
		t.Fatalf("expected RateLimitError, got %T", rateLimit)
	}

	authExpired := provider.ClassifyError(&api.Error{Result: 2095, ErrorString: "Access token is invalid or expired"})
	if !errors.Is(authExpired, provider.ErrAuthExpired) {
		t.Fatalf("pcloud token error should be auth expired, got %v", authExpired)
	}

	notFound := &api.Error{Result: 2009, ErrorString: "File not found"}
	if got := provider.ClassifyError(notFound); errors.Is(got, provider.ErrAuthExpired) || errors.Is(got, provider.ErrRateLimited) {
		t.Fatalf("pcloud 2xxx should not be reclassified: %v", got)
	}
}
