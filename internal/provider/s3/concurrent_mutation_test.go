package s3

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/membudget"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
)

func TestConditionalDeleteRejectsConcurrentOverwrite(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "beta")
	c := newTestClient(t, m, nil)
	if _, e := c.putObject(ctx, "src", []byte("v1"), ""); e != nil {
		t.Fatal(e)
	}
	obs, e := c.Stat(ctx, "src")
	if e != nil {
		t.Fatal(e)
	}
	m.beforeDeleteObjectHook = func(k string) { overwriteMockS3Object(m, k, []byte("v2")) }
	e = c.DeleteIfUnchanged(ctx, "src", obs)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !errors.Is(e, provider.ErrRemoteChanged) || m.objects["src"] == nil || string(m.objects["src"].data) != "v2" {
		t.Errorf("new version deleted; err=%v, If-Match=%v", e, m.deleteObjectETags)
	}
}

func TestConditionalMoveRejectsFileReplacedByDirectory(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "beta")
	c := newTestClient(t, m, nil)
	if _, e := c.putObject(ctx, "src", []byte("v1"), ""); e != nil {
		t.Fatal(e)
	}
	obs, e := c.Stat(ctx, "src")
	if e != nil {
		t.Fatal(e)
	}
	m.mu.Lock()
	delete(m.objects, "src")
	overwriteMockS3Object(m, "src/new", []byte("v2"))
	m.mu.Unlock()
	e = c.MoveIfUnchanged(ctx, "src", "dst", obs)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !errors.Is(e, provider.ErrRemoteChanged) || m.objects["src/new"] == nil || m.objects["dst/new"] != nil {
		t.Errorf("new directory moved; err=%v, dst/new exists=%t", e, m.objects["dst/new"] != nil)
	}
}

func TestStreamingFitsSinglePartBudget(t *testing.T) {
	m := newMockS3Server(t, "beta")
	c := newTestClient(t, m, nil)
	const part = 1 << 20
	c.chunkSize, c.minPartSize = part, part
	b := membudget.Global()
	defer b.SetLimit(b.Limit())
	b.SetLimit(part)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tail := range []string{"", "next part"} {
		input := append(make([]byte, part), tail...)
		if _, err := c.Put(ctx, "stream", pureReader{r: bytes.NewReader(input)}, -1, time.Now()); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		got := m.objects["stream"]
		m.mu.Unlock()
		if got == nil || !bytes.Equal(got.data, input) {
			t.Fatalf("stream with tail %q corrupted", tail)
		}
	}
}

type insertAfterEmptyList struct{ *Client }

func (b insertAfterEmptyList) List(ctx context.Context, rel string) ([]provider.RemoteEntry, error) {
	entries, err := b.Client.List(ctx, rel)
	if err == nil && len(entries) == 0 {
		_, err = b.putObject(ctx, rel+"/new", []byte("new"), "")
	}
	return entries, err
}

func TestRcloneRmdirPreservesConcurrentChild(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "beta")
	c := newTestClient(t, m, func(o *Options) { o.DirectoryMarkers = true })
	if _, e := c.Mkdir(ctx, "empty"); e != nil {
		t.Fatal(e)
	}
	defer provider.RegisterS3Opener(provider.GetS3Opener())
	provider.RegisterS3Opener(func(context.Context, provider.S3Options) (provider.Backend, error) {
		return insertAfterEmptyList{c}, nil
	})
	reg, e := fs.Find("s3")
	if e != nil {
		t.Fatal(e)
	}
	f, e := reg.NewFs(ctx, "concurrent-s3", "", configmap.Simple{"bucket": "beta", "directory_markers": "true"})
	if e != nil {
		t.Fatal(e)
	}
	e = f.Rmdir(ctx, "empty")
	m.mu.Lock()
	defer m.mu.Unlock()
	if e == nil || m.objects["empty/new"] == nil {
		t.Errorf("rmdir deleted concurrent child, err=%v", e)
	}
}

func TestSingleFileMoveRejectsExistingDestinationDirectory(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "beta")
	c := newTestClient(t, m, nil)
	if _, err := c.putObject(ctx, "src", []byte("file"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.putObject(ctx, "dst/child", []byte("child"), ""); err != nil {
		t.Fatal(err)
	}
	obs, err := c.Stat(ctx, "src")
	if err != nil {
		t.Fatal(err)
	}
	err = c.MoveIfUnchanged(ctx, "src", "dst", obs)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !errors.Is(err, provider.ErrRemoteChanged) || m.objects["src"] == nil || m.objects["dst"] != nil || m.objects["dst/child"] == nil {
		t.Fatalf("single-file move shadowed existing dir: err=%v src=%v dst=%v child=%v", err, m.objects["src"] != nil, m.objects["dst"] != nil, m.objects["dst/child"] != nil)
	}
}

func TestCopyObjectSingleClassifiesHTTP200EmbeddedError(t *testing.T) {
	for _, tc := range []struct {
		code string
		want error
	}{
		{code: "PreconditionFailed", want: provider.ErrRemoteChanged},
		{code: "SlowDown", want: provider.ErrRateLimited},
	} {
		t.Run(tc.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "" {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`<Error><Code>` + tc.code + `</Code><Message>embedded failure</Message></Error>`))
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()
			forcePathStyle := true
			c, err := NewClient(Options{
				Endpoint:        srv.URL,
				Region:          "us-east-1",
				Bucket:          "beta",
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
				ForcePathStyle:  &forcePathStyle,
				HTTPClient:      srv.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			err = classifyS3MoveError(c.copyObjectSingle(context.Background(), "src", "dst", `"etag-1"`))
			if !errors.Is(err, tc.want) {
				t.Fatalf("copyObjectSingle(%s) = %v, want %v", tc.code, err, tc.want)
			}
		})
	}
}

func TestRcloneS3AdapterPreservesETagAndConditionalMutations(t *testing.T) {
	ctx := context.Background()
	m := newMockS3Server(t, "beta")
	c := newTestClient(t, m, func(o *Options) { o.DirectoryMarkers = true })
	if _, err := c.putObject(ctx, "a", []byte("v1"), ""); err != nil {
		t.Fatal(err)
	}
	defer provider.RegisterS3Opener(provider.GetS3Opener())
	provider.RegisterS3Opener(func(context.Context, provider.S3Options) (provider.Backend, error) {
		return c, nil
	})
	reg, err := fs.Find("s3")
	if err != nil {
		t.Fatal(err)
	}
	rfs, err := reg.NewFs(ctx, "cond-s3", "", configmap.Simple{"bucket": "beta", "directory_markers": "true"})
	if err != nil {
		t.Fatal(err)
	}
	obj, err := rfs.NewObject(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	etagObj, ok := obj.(interface{ ETag() string })
	if !ok || strings.TrimSpace(etagObj.ETag()) == "" {
		t.Fatalf("s3Object missing ETag(): ok=%v", ok)
	}

	// Overwrite "a" with v2: conditional Remove and Move using stale obj must fail.
	overwriteMockS3Object(m, "a", []byte("v2"))
	if err := obj.Remove(ctx); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("stale s3Object.Remove = %v, want ErrRemoteChanged", err)
	}
	if _, err := rfs.Features().Move(ctx, obj, "b"); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("stale s3Fs.Move = %v, want ErrRemoteChanged", err)
	}

	// Replace "a" with directory "a/child": stale obj.Remove must NOT recursively delete "a/child".
	m.mu.Lock()
	delete(m.objects, "a")
	overwriteMockS3Object(m, "a/child", []byte("keep"))
	m.mu.Unlock()
	if err := obj.Remove(ctx); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("file-to-dir s3Object.Remove = %v, want ErrRemoteChanged", err)
	}
	m.mu.Lock()
	kept := m.objects["a/child"] != nil
	m.mu.Unlock()
	if !kept {
		t.Fatal("stale s3Object.Remove deleted replacement directory child")
	}
}
