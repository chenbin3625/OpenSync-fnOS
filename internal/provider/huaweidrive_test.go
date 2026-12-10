package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func huaweiTestFactory(server *httptest.Server, persist CredentialPersistFunc) *Factory {
	factory := NewFactory(NewSQLiteConfigStorage(), nil, persist)
	factory.huaweiEndpoints = huaweiDriveEndpoints{server.URL + "/drive/v1", server.URL + "/upload/drive/v1", server.URL + "/token"}
	return factory
}

func huaweiTestSpec() RemoteSpec {
	return RemoteSpec{
		ID: "huawei-test", Revision: 2, Driver: DriverHuaweiDrive, ProxyURL: "direct", RateLimitQPS: 1000,
		Config: map[string]string{"client_id": "app", "client_secret": "secret", "token": `{"access_token":"old","refresh_token":"r1"}`},
	}
}

func huaweiTestOpen(t *testing.T, factory *Factory, spec RemoteSpec) Backend {
	t.Helper()
	backend, err := factory.Open(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	return backend
}

func TestHuaweiDriveRefreshAndPersist(t *testing.T) {
	var refreshes, writes atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			refreshes.Add(1)
			if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "refresh_token" ||
				r.Form.Get("client_id") != "app" || r.Form.Get("client_secret") != "secret" || r.Form.Get("refresh_token") != "r1" {
				t.Errorf("bad refresh request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"access_token":"new","refresh_token":"r2","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer new" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"files":[]}`)
	}))
	defer mock.Close()
	spec := huaweiTestSpec()
	var saved string
	factory := huaweiTestFactory(mock, func(id string, revision int64, expected, changes map[string]string) error {
		writes.Add(1)
		if id != spec.ID || revision != spec.Revision || !maps.Equal(expected, spec.Config) || len(changes) != 1 {
			return errors.New("unexpected credential persistence parameters")
		}
		saved = changes["token"]
		return nil
	})
	first, second := huaweiTestOpen(t, factory, spec), huaweiTestOpen(t, factory, spec)
	readOnly := spec
	readOnly.SkipCredentialRefresh = true
	if err := huaweiTestOpen(t, factory, readOnly).TestConnection(t.Context()); !errors.Is(err, ErrAuthExpired) || refreshes.Load() != 0 {
		t.Fatalf("read-only probe = %v, refresh calls = %d", err, refreshes.Load())
	}
	results := make(chan error, 2)
	for _, backend := range []Backend{first, second} {
		go func() { results <- backend.TestConnection(t.Context()) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	var token OAuthToken
	if err := json.Unmarshal([]byte(saved), &token); err != nil || token.RefreshToken != "r2" || token.AccessToken != "new" || time.Until(token.Expiry) < time.Minute {
		t.Fatalf("unexpected persisted token: %+v, err = %v", token, err)
	}
	if refreshes.Load() != 1 || writes.Load() != 1 {
		t.Fatalf("refresh calls = %d, writes = %d", refreshes.Load(), writes.Load())
	}
	reopened := spec
	reopened.Config = maps.Clone(spec.Config)
	reopened.Config["token"] = saved
	if err := huaweiTestOpen(t, huaweiTestFactory(mock, nil), reopened).TestConnection(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestHuaweiDriveDirectoryPaginationAndRange(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const record = `{"id":"f2","fileName":"第二.txt","mimeType":"text/plain","parentFolder":["root"],"size":"6","sha256":"` + hash + `","etag":"\"v2\""}`
	var badRange, repeatedCursor, unexpectedContent atomic.Bool
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/drive/v1/files":
			if !strings.Contains(q.Get("queryParam"), "'root' in parentFolder") || q.Get("fields") != "*" || q.Get("pageSize") != "100" {
				t.Errorf("wrong list query: %v", q)
			}
			switch q.Get("cursor") {
			case "":
				fmt.Fprint(w, `{"files":[{"id":"f1","fileName":"第一.txt","mimeType":"text/plain"}],"nextCursor":"page+a"}`)
			case "page+a":
				fmt.Fprint(w, `{"files":[],"nextCursor":"page/b"}`)
			case "page/b":
				if repeatedCursor.Load() {
					fmt.Fprint(w, `{"files":[],"nextCursor":"page+a"}`)
				} else {
					fmt.Fprint(w, `{"files":[`+record+`]}`)
				}
			default:
				t.Errorf("unknown list cursor: %v", q)
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/drive/v1/files/f1":
			if q.Get("form") != "content" || r.Header.Get("Range") != "" {
				t.Errorf("wrong content request for a file without size: %v %v", q, r.Header)
			}
			if unexpectedContent.Load() {
				fmt.Fprint(w, "content")
			} else {
				w.WriteHeader(http.StatusOK)
			}
		case "/drive/v1/files/f2":
			if q.Get("form") != "content" || r.Header.Get("Range") != "bytes=2-" || r.Header.Get("If-Match") != `"v2"` {
				t.Errorf("wrong content request: %v %v", q, r.Header)
			}
			contentRange := "bytes 2-5/6"
			if badRange.Load() {
				contentRange = "bytes 1-5/6"
			}
			w.Header().Set("Content-Range", contentRange)
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, "cdef")
		default:
			t.Errorf("unexpected URL: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock.Close()
	b := huaweiTestOpen(t, huaweiTestFactory(mock, nil), huaweiTestSpec())
	entries, err := b.List(t.Context(), "/")
	if err != nil || len(entries) != 2 || entries[1].RelPath != "第二.txt" || entries[1].Hash != hash || entries[1].Size != 6 {
		t.Fatalf("list = %+v, err = %v", entries, err)
	}
	empty, err := b.Open(t.Context(), "第一.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(empty)
	empty.Close()
	if err != nil || len(data) != 0 {
		t.Fatalf("empty download = %q, %v", data, err)
	}
	unexpectedContent.Store(true)
	if body, err := b.Open(t.Context(), "第一.txt", 0); !errors.Is(err, ErrRemoteChanged) {
		if body != nil {
			body.Close()
		}
		t.Fatalf("download without size in metadata = %v", err)
	}
	rc, err := b.Open(t.Context(), "第二.txt", 2)
	if err != nil {
		t.Fatal(err)
	}
	data, err = io.ReadAll(rc)
	rc.Close()
	if err != nil || string(data) != "cdef" {
		t.Fatalf("download = %q, err = %v", data, err)
	}
	badRange.Store(true)
	if _, err := b.Open(t.Context(), "第二.txt", 2); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("inconsistent partial response = %v", err)
	}
	repeatedCursor.Store(true)
	if _, err := b.List(t.Context(), ""); err == nil {
		t.Fatal("expected repeated cursor to fail listing")
	}
}

func TestHuaweiDriveScopedChanges(t *testing.T) {
	const folder = `{"id":"scope","fileName":"同步","mimeType":"` + huaweiDriveFolder + `","parentFolder":["root"]}`
	var folderReplaced atomic.Bool
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/drive/v1/files":
			payload := folder
			if folderReplaced.Load() {
				payload = strings.Replace(payload, `"scope"`, `"different"`, 1)
			}
			fmt.Fprint(w, `{"files":[`+payload+`]}`)
		case "/drive/v1/files/sub":
			fmt.Fprintf(w, `{"id":"sub","fileName":"子目录","mimeType":"%s","parentFolder":["scope"]}`, huaweiDriveFolder)
		case "/drive/v1/changes/getStartCursor":
			fmt.Fprint(w, `{"startCursor":"start"}`)
		case "/drive/v1/changes":
			if q.Get("includeDeleted") != "true" {
				t.Errorf("tombstones were omitted: %v", q)
			}
			switch q.Get("cursor") {
			case "start":
				fmt.Fprint(w, `{"changes":[],"nextCursor":"page"}`)
			case "page":
				fmt.Fprint(w, `{"changes":[
					{"fileId":"one","deleted":false,"file":{"id":"one","fileName":"最终.txt","parentFolder":["sub"],"size":3,"mimeType":"text/plain"}},
					{"fileId":"gone","deleted":true},
					{"fileId":"moved-out","deleted":false,"file":{"id":"moved-out","fileName":"外部.txt","parentFolder":["root"],"mimeType":"text/plain"}}
				],"newStartCursor":"finished"}`)
			case "finished":
				fmt.Fprintf(w, `{"changes":[{"fileId":"new","deleted":false,"file":{"id":"new","fileName":"移入的目录","parentFolder":["scope"],"mimeType":"%s"}}],"newStartCursor":"after-directory"}`, huaweiDriveFolder)
			case "expired":
				w.WriteHeader(http.StatusGone)
			default:
				t.Errorf("unexpected cursor: %v", q)
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("unexpected URL: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock.Close()
	spec := huaweiTestSpec()
	spec.RemoteRoot = "/同步"
	b := huaweiTestOpen(t, huaweiTestFactory(mock, nil), spec)
	changes, cursor, reset, err := b.DeltaList(t.Context(), "")
	if err != nil || reset || len(changes) != 0 || cursor == "" {
		t.Fatalf("start delta = %+v, %q, %v, %v", changes, cursor, reset, err)
	}
	changes, next, reset, err := b.DeltaList(t.Context(), cursor)
	if err != nil || reset || !reflect.DeepEqual(changes, []DeltaChange{
		{RemoteID: "one", ParentID: "sub", Name: "最终.txt", RelPath: "子目录/最终.txt", EntryType: "file", Size: 3},
		{RemoteID: "gone", Deleted: true}, {RemoteID: "moved-out", Deleted: true},
	}) {
		t.Fatalf("delta = %+v, %q, %v, %v", changes, next, reset, err)
	}
	for _, state := range []string{next, `{"root":"scope","cursor":"expired"}`} {
		if _, _, reset, err := b.DeltaList(t.Context(), state); err != nil || !reset {
			t.Fatalf("expected delta rescan for %q, got %v, %v", state, reset, err)
		}
	}
	folderReplaced.Store(true)
	if _, _, reset, err := b.DeltaList(t.Context(), cursor); err != nil || !reset {
		t.Fatalf("expected replacement root rescan, got %v, %v", reset, err)
	}
}

func TestHuaweiDriveResumesConfirmedSlicesAfterReopen(t *testing.T) {
	const sliceSize = 8 << 20
	source := bytes.Repeat([]byte("abcdefgh"), (huaweiMultipartCutoff+128)/8)
	size := len(source)
	finalSHA := fmt.Sprintf("%x", sha256.Sum256(source))
	var initCalls, chunks atomic.Int32
	var interrupted atomic.Bool
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v1/files":
			fmt.Fprint(w, `{"files":[]}`)
		case "/upload/drive/v1/files":
			initCalls.Add(1)
			var metadata huaweiWriteMetadata
			if r.Method != http.MethodPost || r.Header.Get("X-Upload-Content-Length") != strconv.Itoa(size) ||
				r.URL.Query().Get("uploadType") != "resume" || json.NewDecoder(r.Body).Decode(&metadata) != nil || metadata.AutoRename != 3 {
				t.Errorf("incorrect resume init: %s %s %v", r.Method, r.URL, r.Header)
			}
			w.Header().Set("Location", "/session/first")
			fmt.Fprintf(w, `{"sliceSize":%d}`, sliceSize)
		case "/session/first", "/session/second":
			if r.Method != http.MethodPut || r.Header.Get("Authorization") != "Bearer old" {
				t.Errorf("incorrect session request: %s %v", r.Method, r.Header)
			}
			contentRange := r.Header.Get("Content-Range")
			if contentRange == fmt.Sprintf("bytes */%d", size) {
				if r.ContentLength != 0 {
					t.Errorf("status request has %d bytes", r.ContentLength)
				}
				if !interrupted.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
				} else if r.URL.Path == "/session/first" {
					w.Header().Set("Location", "/session/second")
					w.WriteHeader(http.StatusPermanentRedirect)
					fmt.Fprintf(w, `{"rangeList":["0-%d"]}`, 2*sliceSize-1)
				} else {
					fmt.Fprintf(w, `{"id":"done","fileName":"大文件.bin","mimeType":"application/octet-stream","size":%d,"sha256":"%s"}`, size, finalSHA)
				}
				return
			}
			part := int(chunks.Add(1))
			start, end := (part-1)*sliceSize, min(part*sliceSize, size)
			if part > 3 || contentRange != fmt.Sprintf("bytes %d-%d/%d", start, end-1, size) || (part == 3 && r.URL.Path != "/session/second") {
				t.Errorf("incorrect part %d: %s %s", part, contentRange, r.URL)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(data, source[start:end]) {
				t.Errorf("wrong payload for slice %d: %d bytes, %v", part, len(data), err)
			}
			if part == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusPermanentRedirect)
			fmt.Fprintf(w, `{"rangeList":["0-%d"]}`, end-1)
		default:
			t.Errorf("unexpected URL: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock.Close()
	statePath := filepath.Join(t.TempDir(), "transfer.json")
	ctx := WithUploadResumePath(t.Context(), statePath)
	b := huaweiTestOpen(t, huaweiTestFactory(mock, nil), huaweiTestSpec())
	if _, err := b.Put(ctx, "大文件.bin", bytes.NewReader(source), int64(size), time.Time{}); err == nil {
		t.Fatal("expected interruption")
	}
	if info, err := os.Stat(statePath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("resume file: %v %v", info, err)
	}
	interrupted.Store(true)
	b = huaweiTestOpen(t, huaweiTestFactory(mock, nil), huaweiTestSpec())
	entry, err := b.Put(ctx, "大文件.bin", bytes.NewReader(source), int64(size), time.Time{})
	if err != nil || entry.RemoteID != "done" || entry.Hash != finalSHA || entry.Size != int64(size) {
		t.Fatalf("resumed upload = %+v, err = %v", entry, err)
	}
	if initCalls.Load() != 1 || chunks.Load() != 3 {
		t.Fatalf("init calls = %d, chunks = %d", initCalls.Load(), chunks.Load())
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume file still exists: %v", err)
	}
}

func TestHuaweiDriveMutationsAndCrypt(t *testing.T) {
	files := make(map[string]huaweiDriveFile)
	var serial int
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		id := strings.TrimPrefix(r.URL.Path, "/drive/v1/files/")
		if strings.HasPrefix(r.URL.Path, "/upload/drive/v1/files") {
			typ, fields, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || typ != "multipart/related" || q.Get("uploadType") != "multipart" {
				t.Errorf("bad multipart request: %v %s %s", err, typ, r.URL)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			reader := multipart.NewReader(r.Body, fields["boundary"])
			metaPart, err := reader.NextPart()
			var meta huaweiWriteMetadata
			if err != nil || json.NewDecoder(metaPart).Decode(&meta) != nil {
				t.Error("missing multipart metadata")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if (r.Method == http.MethodPost && meta.AutoRename != 3) || (r.Method == http.MethodPatch && meta.AutoRename != 0) {
				t.Errorf("wrong duplicate policy for %s: %d", r.Method, meta.AutoRename)
			}
			contentPart, err := reader.NextPart()
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			content, err := io.ReadAll(contentPart)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			file := huaweiDriveFile{Name: meta.Name, MimeType: meta.MimeType, Parents: meta.Parents}
			switch r.Method {
			case http.MethodPost:
				serial++
				file.ID = strconv.Itoa(serial)
			case http.MethodPatch:
				id := strings.TrimPrefix(r.URL.Path, "/upload/drive/v1/files/")
				file = files[id]
			default:
				t.Errorf("unexpected upload method: %s", r.Method)
			}
			if len(file.Parents) == 0 {
				file.Parents = []string{"root"}
			}
			size := json.Number(strconv.Itoa(len(content)))
			file.Size, file.SHA256 = &size, fmt.Sprintf("%x", sha256.Sum256(content))
			files[file.ID] = file
			_ = json.NewEncoder(w).Encode(file)
			return
		}
		var metadata huaweiWriteMetadata
		switch r.Method {
		case http.MethodGet:
			if r.URL.Path == "/drive/v1/files" {
				query := strings.Split(q.Get("queryParam"), "'")
				results := make([]huaweiDriveFile, 0)
				for _, file := range files {
					if len(query) >= 2 && file.Parents[0] == query[1] && !file.Recycled {
						results = append(results, file)
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"files": results})
			} else if file, ok := files[id]; ok {
				_ = json.NewEncoder(w).Encode(file)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPost:
			if err := json.NewDecoder(r.Body).Decode(&metadata); err != nil || metadata.AutoRename != 3 {
				t.Errorf("invalid creation: %v %s, duplicate policy %d", err, r.URL, metadata.AutoRename)
			}
			if len(metadata.Parents) == 0 {
				metadata.Parents = []string{"root"}
			}
			serial++
			file := huaweiDriveFile{ID: strconv.Itoa(serial), Name: metadata.Name, MimeType: metadata.MimeType, Parents: metadata.Parents}
			files[file.ID] = file
			_ = json.NewEncoder(w).Encode(file)
		case http.MethodPatch:
			if err := json.NewDecoder(r.Body).Decode(&metadata); err != nil {
				t.Error(err)
			}
			file := files[id]
			if metadata.Recycled {
				file.Recycled = true
			} else {
				file.Name = metadata.Name
				if parent := q.Get("addParentFolder"); parent != "" {
					if q.Get("removeParentFolder") != file.Parents[0] {
						t.Errorf("move omitted original parent: %v", q)
					}
					file.Parents = []string{parent}
				}
			}
			files[id] = file
			_ = json.NewEncoder(w).Encode(file)
		default:
			t.Errorf("unexpected mutation: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer mock.Close()
	factory, spec := huaweiTestFactory(mock, nil), huaweiTestSpec()
	b := huaweiTestOpen(t, factory, spec)
	if dir, err := b.Mkdir(t.Context(), "备份/子目录"); err != nil || !dir.IsDir {
		t.Fatalf("mkdir = %+v, %v", dir, err)
	}
	if empty, err := b.Put(t.Context(), "备份/子目录/空文件.txt", strings.NewReader(""), 0, time.Time{}); err != nil || empty.Size != 0 {
		t.Fatalf("create empty file = %+v, %v", empty, err)
	}
	entry, err := b.Put(t.Context(), "备份/子目录/文件.txt", strings.NewReader("first"), 5, time.Time{})
	if err != nil || entry.Size != 5 || entry.ParentID == "root" {
		t.Fatalf("create = %+v, %v", entry, err)
	}
	overwritten, err := b.Put(t.Context(), "备份/子目录/文件.txt", strings.NewReader("new"), 3, time.Time{})
	if err != nil || overwritten.RemoteID != entry.RemoteID || overwritten.Size != 3 {
		t.Fatalf("overwrite = %+v, %v", overwritten, err)
	}
	if err := b.Delete(t.Context(), "备份"); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("expected nonempty directory delete to fail, got %v", err)
	}
	if err := b.Move(t.Context(), "备份/子目录/文件.txt", "移动后.txt"); err != nil {
		t.Fatal(err)
	}
	if err := b.Move(t.Context(), "移动后.txt", "重命名.txt"); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(t.Context(), "重命名.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(t.Context(), "重命名.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recycled entry is still visible: %v", err)
	}

	spec.CryptEnabled = true
	spec.CryptConfig = map[string]string{"password": "local test password", "filename_encryption": "standard"}
	crypt := huaweiTestOpen(t, factory, spec)
	if caps := crypt.Capabilities(); caps.SupportsDelta || caps.PreferredHash != HashNone {
		t.Fatalf("crypt exposed underlying delta or hash: %+v", caps)
	}
	if _, err := crypt.Put(t.Context(), "private.txt", strings.NewReader("private"), 7, time.Time{}); err != nil {
		t.Fatalf("encrypted upload: %v", err)
	}
	if _, err := crypt.Stat(t.Context(), "private.txt"); err != nil {
		t.Fatalf("encrypted stat: %v", err)
	}
	if _, err := b.Stat(t.Context(), "private.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("clear filename visible to unencrypted backend: %v", err)
	}
}
