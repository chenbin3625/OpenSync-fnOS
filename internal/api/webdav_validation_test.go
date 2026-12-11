package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func doAdminJSON(t *testing.T, handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Trim-Isadmin", "true")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestWebDAVValidationOnCreateAndUpdate(t *testing.T) {
	srv, _ := setupTestServer(t, false)
	handler := srv.Handler()

	for _, body := range []string{
		`{"name":"Bad","driver":"webdav","config":{}}`,
		`{"name":"Bad","driver":"webdav","config":{"url":"ftp://dav.example.com"}}`,
		`{"name":"Bad","driver":"webdav","config":{"url":"https://user:pass@dav.example.com"}}`,
		`{"name":"Bad","driver":"webdav","config":{"url":"https://dav.example.com/dav?token=1"}}`,
	} {
		rec := doAdminJSON(t, handler, http.MethodPost, "/api/v1/remotes", body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_WEBDAV_CONFIG") {
			t.Fatalf("create %s = %d %s, want 400 INVALID_WEBDAV_CONFIG", body, rec.Code, rec.Body.String())
		}
	}

	created := doAdminJSON(t, handler, http.MethodPost, "/api/v1/remotes",
		`{"name":"Good","driver":"webdav","config":{"url":"https://dav.example.com/dav","pass":"secret"}}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("valid create = %d %s", created.Code, created.Body.String())
	}
	var payload struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &payload); err != nil || payload.Data.ID == "" {
		t.Fatalf("decode created remote: %v body=%s", err, created.Body.String())
	}
	updatePath := "/api/v1/remotes/" + payload.Data.ID

	rec := doAdminJSON(t, handler, http.MethodPut, updatePath, `{"config":{"url":"ftp://dav.example.com"}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_WEBDAV_CONFIG") {
		t.Fatalf("invalid edit = %d %s, want 400 INVALID_WEBDAV_CONFIG", rec.Code, rec.Body.String())
	}

	rec = doAdminJSON(t, handler, http.MethodPut, updatePath,
		`{"config":{"url":"http://dav.example.com/dav","pass":"********"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid edit = %d %s", rec.Code, rec.Body.String())
	}
}
