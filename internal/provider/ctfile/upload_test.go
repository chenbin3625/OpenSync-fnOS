package ctfile

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type mockEntry struct {
	name, parent, data string
}

type testUploadSource struct {
	*strings.Reader
	throttled, reported int64
}

func (s *testUploadSource) Read([]byte) (int, error) {
	return 0, errors.New("expected uploads to use the unthrottled ReaderAt")
}

func (s *testUploadSource) UnthrottledReaderAt() io.ReaderAt { return s.Reader }
func (s *testUploadSource) ReportProgress(n int64)           { s.reported += n }
func (s *testUploadSource) ThrottleBytes(_ context.Context, n int) error {
	s.throttled += int64(n)
	return nil
}

func TestUploadAndMutate(t *testing.T) {
	var mu sync.Mutex
	objects := map[string]mockEntry{"f1": {"报告.txt", "d0", "old"}}
	nextID, postedFiles := 2, 0
	rejectNextPublication, loseNextRenameResponse, loseNextUploadResponse := false, false, false
	newObject := func(prefix string, entry mockEntry) string {
		id := prefix + strconv.Itoa(nextID)
		nextID++
		objects[id] = entry
		return id
	}
	const content = "new version"
	const rapidContent = "deduplicated"
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/download" {
			entry, ok := objects[r.URL.Query().Get("key")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			http.ServeContent(w, r, entry.name, time.Time{}, strings.NewReader(entry.data))
			return
		}
		if r.URL.Path == "/upload" {
			postedFiles++
			if r.Method != http.MethodPost || len(r.TransferEncoding) != 0 || r.ContentLength <= int64(len(content)) || r.URL.Query().Get("session") != "" {
				t.Errorf("wrong multipart framing: %v", r)
			}
			if err := r.ParseMultipartForm(32 << 10); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			name := r.FormValue("name")
			file, header, err := r.FormFile("file")
			if err != nil || r.FormValue("session") != "" || header.Filename != name || !strings.HasPrefix(name, ".opensync-up-") {
				t.Errorf("unexpected upload form: %v %v", r.MultipartForm, err)
				w.WriteHeader(400)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil || r.FormValue("filesize") != strconv.Itoa(len(data)) || r.URL.Query().Get("checksum") != fmt.Sprintf("%x-%d", md5.Sum(data), len(data)) {
				t.Errorf("invalid upload body %q: %v", data, err)
				w.WriteHeader(400)
				return
			}
			newObject("f", mockEntry{name, r.URL.Query().Get("parent"), string(data)})
			if loseNextUploadResponse {
				loseNextUploadResponse = false
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, `{"code":200}`)
			return
		}
		req := controlRequest(t, r)
		parent, _ := req["folder_id"].(string)
		name, _ := req["name"].(string)
		switch r.URL.Path {
		case "/v1/public/folder/list", "/v1/public/file/list":
			dirs := strings.Contains(r.URL.Path, "/folder/")
			results := make([]map[string]any, 0)
			if dirs || req["start"] == float64(0) {
				ids := make([]string, 0, len(objects))
				for id, item := range objects {
					if item.parent == parent && strings.HasPrefix(id, "d") == dirs {
						ids = append(ids, id)
					}
				}
				slices.Sort(ids)
				for _, id := range ids {
					item := objects[id]
					results = append(results, map[string]any{"key": id, "name": item.name, "size": len(item.data), "date": 1767225600})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "results": results})
		case "/v1/public/folder/create":
			fmt.Fprintf(w, `{"code":200,"folder_id":%q}`, newObject("d", mockEntry{name: name, parent: parent}))
		case "/v1/public/file/upload":
			checksum, _ := req["checksum"].(string)
			if size, ok := req["size"].(float64); !ok || !strings.HasSuffix(checksum, "-"+strconv.FormatInt(int64(size), 10)) {
				t.Errorf("upload ticket request has wrong size or checksum: %v", req)
			}
			if checksum == fmt.Sprintf("%x-%d", md5.Sum([]byte(rapidContent)), len(rapidContent)) {
				newObject("f", mockEntry{name, parent, rapidContent})
				fmt.Fprint(w, `{"code":200,"exists":"1"}`)
				return
			}
			fmt.Fprintf(w, `{"code":200,"upload_url":%q}`, "http://"+r.Host+"/upload?parent="+parent+"&checksum="+checksum)
		case "/v1/public/file/fetch_url":
			fmt.Fprintf(w, `{"code":200,"download_url":%q}`, "http://"+r.Host+"/download?key=f"+req["file_id"].(string))
		case "/v1/public/file/modify_meta", "/v1/public/folder/modify_meta":
			id := "d" + parent
			if r.URL.Path == "/v1/public/file/modify_meta" {
				id = "f" + req["file_id"].(string)
			} else if req["is_rename"] != true {
				t.Errorf("missing is_rename: %v", req)
			}
			item, ok := objects[id]
			if !ok {
				t.Errorf("unknown rename source %q", id)
				fmt.Fprint(w, `{"code":404}`)
				return
			}
			if rejectNextPublication && name == "报告.txt" && strings.HasPrefix(item.name, ".opensync-up-") {
				rejectNextPublication = false
				fmt.Fprint(w, `{"code":403,"message":"模拟发布失败"}`)
				return
			}
			item.name = name
			objects[id] = item
			if loseNextRenameResponse {
				loseNextRenameResponse = false
				w.WriteHeader(500)
				return
			}
			fmt.Fprint(w, `{"code":200}`)
		case "/v1/public/file/move", "/v1/public/file/copy", "/v1/public/file/delete":
			id, _ := req["ids"].(string)
			item, ok := objects[id]
			if !ok {
				t.Errorf("unknown batch source %q", id)
				fmt.Fprint(w, `{"code":404}`)
				return
			}
			item.parent = parent
			switch r.URL.Path {
			case "/v1/public/file/move":
				objects[id] = item
			case "/v1/public/file/copy":
				newObject(id[:1], item)
			case "/v1/public/file/delete":
				delete(objects, id)
			}
			fmt.Fprint(w, `{"code":200}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, provider.CtFileOptions{})
	ctx := context.Background()
	mu.Lock()
	rejectNextPublication = true
	mu.Unlock()
	if _, err := c.Put(ctx, "报告.txt", strings.NewReader(content), int64(len(content)), time.Now()); err == nil || !strings.Contains(err.Error(), "模拟发布失败") {
		t.Fatalf("publication failure: %v", err)
	}
	entries, err := c.List(ctx, "")
	if err != nil || len(entries) != 1 || entries[0].RemoteID != "f1" || entries[0].Name != "报告.txt" {
		t.Fatalf("original was not restored: %v %v", entries, err)
	}
	source := &testUploadSource{Reader: strings.NewReader(content)}
	entry, err := c.Put(ctx, "报告.txt", source, source.Size(), time.Now())
	if err != nil || entry.Name != "报告.txt" || entry.RemoteID == "f1" || entry.Size != int64(len(content)) ||
		entry.Hash != fmt.Sprintf("%x", md5.Sum([]byte(content))) || entry.ModTime.Unix() != 1767225600 {
		t.Fatalf("replacement: %+v %v", entry, err)
	}
	if source.throttled != source.Size() || source.reported != source.Size() {
		t.Fatalf("upload accounting: throttled=%d reported=%d size=%d", source.throttled, source.reported, source.Size())
	}
	mu.Lock()
	loseNextUploadResponse = true
	mu.Unlock()
	recovered, err := c.Put(ctx, "recovered.txt", strings.NewReader(content), int64(len(content)), time.Now())
	if err != nil || recovered.Name != "recovered.txt" {
		t.Fatalf("ambiguous upload response was not recovered: %+v %v", recovered, err)
	}
	if _, err := c.Put(ctx, "目录/快速.bin", io.LimitReader(strings.NewReader(rapidContent), int64(len(rapidContent))), -1, time.Time{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if postedFiles != 3 || objects["f1"].name != "" {
		t.Errorf("rapid reuse or old file cleanup failed: %d %v", postedFiles, objects)
	}
	loseNextRenameResponse = true
	mu.Unlock()
	if err := c.Move(ctx, "目录", "归档"); err != nil {
		t.Fatalf("directory rename with lost response: %v", err)
	}
	if err := c.Move(ctx, "报告.txt", "归档/归档报告.txt"); err != nil {
		t.Fatalf("move and rename: %v", err)
	}
	moved, err := c.Stat(ctx, "归档/归档报告.txt")
	if err != nil || moved.RemoteID != entry.RemoteID {
		t.Fatalf("moved file: %+v %v", moved, err)
	}
	if err := c.Copy(ctx, "归档/归档报告.txt", "/"); err != nil {
		t.Fatalf("copy: %v", err)
	}
	copied, err := c.Stat(ctx, "归档报告.txt")
	if err != nil || copied.RemoteID == moved.RemoteID {
		t.Fatalf("copied file: %+v %v", copied, err)
	}
	if err := c.Delete(ctx, "归档报告.txt"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := c.Stat(ctx, "归档报告.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("deleted file still present: %v", err)
	}
	directory, err := c.Stat(ctx, "归档")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteIfUnchanged(ctx, "归档", directory); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("nonempty directory deletion should be blocked: %v", err)
	}

	provider.RegisterCtFileOpener(Open)
	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	spec := provider.RemoteSpec{
		ID: "ctfile-test", Driver: provider.DriverCtFile, ProxyURL: "direct", RateLimitQPS: 1000,
		Config: map[string]string{"session": testSession, "base_url": c.apiURL}, RemoteRoot: "/归档",
	}
	t.Run("scoped direct", func(t *testing.T) {
		backend, err := factory.Open(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		defer backend.Close()
		entry, err := backend.Stat(ctx, "归档报告.txt")
		if err != nil || entry.RelPath != "归档报告.txt" || entry.RemoteID != moved.RemoteID {
			t.Fatalf("scoped Stat: %+v %v", entry, err)
		}
		if _, err := backend.Mkdir(ctx, "Copies"); err != nil {
			t.Fatal(err)
		}
		if err := backend.(provider.DirectoryCopier).Copy(ctx, "归档报告.txt", "Copies"); err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Stat(ctx, "Copies/归档报告.txt"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rclone crypt", func(t *testing.T) {
		spec.CryptEnabled = true
		spec.CryptConfig = map[string]string{"password": "test-only-password", "filename_encryption": "standard"}
		spec.RemoteRoot = "/密文"
		backend, err := factory.Open(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		defer backend.Close()
		if _, err := backend.Mkdir(ctx, ""); err != nil {
			t.Fatal(err)
		}
		const plaintext = "rclone crypt upload stream"
		if _, err := backend.Put(ctx, "secret.txt", strings.NewReader(plaintext), int64(len(plaintext)), time.Now()); err != nil {
			t.Fatal(err)
		}
		rc, err := backend.Open(ctx, "secret.txt", 7)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err != nil || string(data) != plaintext[7:] {
			t.Fatalf("crypt Range read: %q %v", data, err)
		}
	})
}

func TestUploadFailureConfirmsServerState(t *testing.T) {
	const content = "failed upload contents"
	for _, tc := range []struct {
		name         string
		status       int
		store        bool
		wantRate     bool
		wantRecovery bool
	}{
		{name: "rate limit", status: http.StatusTooManyRequests, wantRate: true},
		{name: "server error", status: http.StatusInternalServerError},
		{name: "server error with stale partial", status: http.StatusInternalServerError, store: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			objects := make(map[string]mockEntry)
			nextID, uploadCalls := 1, 0
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.URL.Path == "/upload" {
					uploadCalls++
					if tc.store {
						data, err := io.ReadAll(r.Body)
						if err != nil {
							t.Errorf("read upload body: %v", err)
						}
						id := "f" + strconv.Itoa(nextID)
						nextID++
						objects[id] = mockEntry{name: r.URL.Query().Get("name"), parent: r.URL.Query().Get("parent"), data: string(data)}
					}
					w.WriteHeader(tc.status)
					return
				}
				req := controlRequest(t, r)
				parent, _ := req["folder_id"].(string)
				switch r.URL.Path {
				case "/v1/public/folder/list":
					fmt.Fprint(w, `{"code":200,"results":[]}`)
				case "/v1/public/file/list":
					results := make([]map[string]any, 0, len(objects))
					start, _ := req["start"].(float64)
					if start == 0 {
						for id, item := range objects {
							if item.parent == parent {
								results = append(results, map[string]any{"key": id, "name": item.name, "size": len(item.data)})
							}
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "results": results})
				case "/v1/public/file/upload":
					name, _ := req["name"].(string)
					uploadURL := "http://" + r.Host + "/upload?parent=" + url.QueryEscape(parent) + "&name=" + url.QueryEscape(name)
					fmt.Fprintf(w, `{"code":200,"upload_url":%q}`, uploadURL)
				case "/v1/public/file/delete":
					id, _ := req["ids"].(string)
					delete(objects, id)
					fmt.Fprint(w, `{"code":200}`)
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}, provider.CtFileOptions{})

			if _, err := c.Put(context.Background(), "failed.txt", strings.NewReader(content), int64(len(content)), time.Now()); err == nil {
				t.Fatal("failed upload was reported as successful")
			} else {
				if tc.wantRate != errors.Is(err, provider.ErrRateLimited) {
					t.Fatalf("rate-limit classification = %v, error: %v", tc.wantRate, err)
				}
				if errors.Is(err, provider.ErrRecoveryRequired) != tc.wantRecovery {
					t.Fatalf("recovery classification = %v, error: %v", tc.wantRecovery, err)
				}
				if tc.wantRate && (c.Pacer().ConsecutiveRateLimits() == 0 || c.Pacer().CooldownRemaining() <= 0) {
					t.Fatalf("429 did not update the shared pacer: %v", err)
				}
			}
			mu.Lock()
			calls, remaining := uploadCalls, len(objects)
			mu.Unlock()
			if calls != 1 {
				t.Fatalf("upload attempts = %d, want 1", calls)
			}
			if remaining != 0 {
				t.Fatalf("failed upload left %d server objects", remaining)
			}
		})
	}
}

func TestFactoryCtFileSharesPacerAndReportsQPS(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":200,"results":[]}`)
	}))
	defer server.Close()

	var mu sync.Mutex
	var opened []provider.CtFileOptions
	provider.RegisterCtFileOpener(func(ctx context.Context, opts provider.CtFileOptions) (provider.Backend, error) {
		mu.Lock()
		opened = append(opened, opts)
		mu.Unlock()
		return Open(ctx, opts)
	})
	t.Cleanup(func() { provider.RegisterCtFileOpener(Open) })

	factory := provider.NewFactory(provider.NewSQLiteConfigStorage(), nil, nil)
	spec := provider.RemoteSpec{
		ID:           "ctfile-pacer",
		Driver:       provider.DriverCtFile,
		ProxyURL:     "direct",
		RateLimitQPS: 1.25,
		Config:       map[string]string{"session": testSession, "base_url": server.URL + "/v1"},
	}
	direct, err := factory.Open(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	shared := factory.PacerFor(spec.ID)
	if shared == nil || direct.(provider.PacerProvider).Pacer() != shared {
		t.Fatalf("direct backend did not use the factory pacer")
	}
	if got := direct.Capabilities().DefaultQPS; got != 1.25 {
		t.Fatalf("direct capability QPS = %v, want 1.25", got)
	}

	spec.CryptEnabled = true
	spec.CryptConfig = map[string]string{"password": "test-only-password", "filename_encryption": "standard"}
	encrypted, err := factory.Open(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer encrypted.Close()
	if encrypted.(provider.PacerProvider).Pacer() != shared {
		t.Fatalf("crypt backend did not reuse the factory pacer")
	}
	if got := encrypted.Capabilities().DefaultQPS; got != 1.25 {
		t.Fatalf("crypt capability QPS = %v, want 1.25", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(opened) != 2 {
		t.Fatalf("ctfile opener calls = %d, want 2", len(opened))
	}
	for _, opts := range opened {
		if opts.Pacer != shared || opts.RateLimitQPS != 1.25 {
			t.Fatalf("opener received a different pacer or QPS: %+v", opts)
		}
	}
}
