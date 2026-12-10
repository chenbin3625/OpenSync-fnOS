package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func testMegaMasterKey() string {
	return base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
}

func TestMegaRemoteSecretsMaskedAndDiagnosticsRedacted(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}

	masterKey := testMegaMasterKey()
	body := fmt.Sprintf(`{"driver":"mega","name":"MEGA","config":{"user":"user@example.com","pass":"mega-secret","2fa":"123456","session_id":"session-secret","master_key":"%s"}}`, masterKey)
	rec := request(http.MethodPost, "/api/v1/remotes", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	for _, key := range []string{"pass", "2fa", "session_id", "master_key"} {
		if created.Data.Config[key] != "********" {
			t.Fatalf("expected %s to be masked, got %q", key, created.Data.Config[key])
		}
	}
	if strings.Contains(rec.Body.String(), "session-secret") || strings.Contains(rec.Body.String(), masterKey) {
		t.Fatalf("MEGA session leaked in response: %s", rec.Body.String())
	}
	stored, err := st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Config["session_id"] != "session-secret" || stored.Config["master_key"] != masterKey {
		t.Fatalf("stored MEGA session was damaged: %+v", stored.Config)
	}

	sample := fmt.Sprintf(`{"session_id":"json-session-secret","master_key":"%s"} session_id=kv-session-secret master_key=kv-%s`, masterKey, masterKey)
	redacted := redactSecretsText(sample)
	for _, leaked := range []string{"json-session-secret", "kv-session-secret", "kv-" + masterKey, masterKey} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("diagnostic redaction leaked %q in %q", leaked, redacted)
		}
	}
}

func TestMegaCredentialRotationClearsStoredSession(t *testing.T) {
	_, st, cipher, handler := newDriversTestServer(t)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}

	masterKey := testMegaMasterKey()
	body := fmt.Sprintf(`{"driver":"mega","name":"MEGA","config":{"user":"user@example.com","pass":"old-pass","2fa":"123456","session_id":"old-session","master_key":"%s"}}`, masterKey)
	rec := request(http.MethodPost, "/api/v1/remotes", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data store.Remote `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	base := "/api/v1/remotes/" + created.Data.ID

	if rec := request(http.MethodPut, base, `{"proxy_url":"http://127.0.0.1:7890"}`); rec.Code != http.StatusOK {
		t.Fatalf("proxy update: %d %s", rec.Code, rec.Body.String())
	}
	stored, err := st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Config["session_id"] != "old-session" || stored.Config["master_key"] != masterKey {
		t.Fatalf("proxy update should retain MEGA session: %+v", stored.Config)
	}

	if rec := request(http.MethodPut, base, `{"config":{"pass":"new-pass","2fa":"654321"}}`); rec.Code != http.StatusOK {
		t.Fatalf("credential update: %d %s", rec.Code, rec.Body.String())
	}
	stored, err = st.GetRemote(context.Background(), cipher, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Config["pass"] != "new-pass" || stored.Config["2fa"] != "654321" {
		t.Fatalf("credentials were not updated: %+v", stored.Config)
	}
	if stored.Config["session_id"] != "" || stored.Config["master_key"] != "" {
		t.Fatalf("credential rotation retained stale MEGA session: %+v", stored.Config)
	}
}

func TestMegaSessionPairValidation(t *testing.T) {
	_, _, _, handler := newDriversTestServer(t)
	request := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/remotes", strings.NewReader(body)))
		return rec
	}

	for _, body := range []string{
		`{"driver":"mega","name":"MEGA","config":{"user":"user@example.com","session_id":"half"}}`,
		`{"driver":"mega","name":"MEGA","config":{"user":"user@example.com","master_key":"` + testMegaMasterKey() + `"}}`,
		`{"driver":"mega","name":"MEGA","config":{"user":"user@example.com","session_id":"half","master_key":"not-base64!"}}`,
	} {
		if rec := request(body); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected invalid MEGA auth pair to be rejected: %d %s", rec.Code, rec.Body.String())
		}
	}
}
