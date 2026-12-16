package cloud189

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// overrideResponse makes c receive reply (HTTP 200) for requests that match,
// forwarding everything else to the mock server.
func overrideResponse(c *Client, match func(*http.Request) bool, reply string) {
	next := c.httpClient.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if match(r) {
			return &http.Response{
				Request:    r,
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(reply)),
				Header:     make(http.Header),
			}, nil
		}
		return next.RoundTrip(r)
	})
}

// isMoveCheck matches checkBatchTask polls for MOVE tasks only, so DELETE
// tasks and rollbacks still reach the mock server's real state.
func isMoveCheck(r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/checkBatchTask.action") || r.Body == nil {
		return false
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return false
	}
	r.Body = io.NopCloser(strings.NewReader(string(data)))
	return strings.Contains(string(data), "type=MOVE")
}

func isListFiles(folderID string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/listFiles.action") &&
			(folderID == "" || r.URL.Query().Get("folderId") == folderID)
	}
}

// A batch task that completes with skipped or missing successes must not be
// treated as applied; the overwritten destination has to be restored.
func TestMoveOverwriteIncompleteBatchTaskRestoresDestination(t *testing.T) {
	cases := map[string]string{
		"skipped":        `{"taskStatus":4,"failedCount":0,"skipCount":1,"subTaskCount":1,"successedCount":0}`,
		"no success":     `{"taskStatus":4,"failedCount":0,"skipCount":0,"subTaskCount":1,"successedCount":0}`,
		"claims success": `{"taskStatus":4,"failedCount":0,"skipCount":0,"subTaskCount":1,"successedCount":1}`,
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			m := newMock189Server(t)
			src := m.addFolder(DefaultPersonalRootID, "src")
			dst := m.addFolder(DefaultPersonalRootID, "dst")
			srcID := m.addFile(src, "a", []byte("new"), "")
			oldID := m.addFile(dst, "a", []byte("old"), "")
			c := newTestClient(t, m)
			m.moveOutcomes = []string{"rejected"} // the server does not move anything
			overrideResponse(c, isMoveCheck, reply)

			if err := c.Move(t.Context(), "src/a", "dst/a"); err == nil {
				t.Fatal("Move succeeded although the batch task was not applied")
			}
			if n, ok := m.childrenByName(dst)["a"]; !ok || n.ID != oldID || string(n.Data) != "old" {
				t.Fatalf("destination not restored: %+v (present=%v)", n, ok)
			}
			if n, ok := m.childrenByName(src)["a"]; !ok || n.ID != srcID {
				t.Fatalf("source changed: %+v (present=%v)", n, ok)
			}
			assertNoStagingLeftovers(t, m)
		})
	}
}

func TestWaitBatchTaskRequiresAllSubtasksSucceeded(t *testing.T) {
	m := newMock189Server(t)
	src := m.addFolder(DefaultPersonalRootID, "src")
	m.addFolder(DefaultPersonalRootID, "dst")
	m.addFile(src, "a", []byte("x"), "")
	c := newTestClient(t, m)
	m.moveOutcomes = []string{"rejected"}
	overrideResponse(c, isMoveCheck, `{"taskStatus":4,"failedCount":0,"skipCount":0,"subTaskCount":1,"successedCount":0}`)

	if err := c.Move(t.Context(), "src/a", "dst/a"); err == nil {
		t.Fatal("Move without overwrite succeeded although no subtask succeeded")
	}
	if _, ok := m.childrenByName(src)["a"]; !ok {
		t.Fatal("source disappeared")
	}
}

func TestListRejectsResponseWithoutFileList(t *testing.T) {
	for name, reply := range map[string]string{
		"empty object":   `{}`,
		"null list":      `{"res_code":0,"fileListAO":null}`,
		"negative count": `{"res_code":0,"fileListAO":{"count":-1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			m := newMock189Server(t)
			m.addFile(DefaultPersonalRootID, "keep", []byte("x"), "")
			c := newTestClient(t, m)
			overrideResponse(c, isListFiles(""), reply)

			items, err := c.List(t.Context(), "")
			if err == nil {
				t.Fatalf("malformed listing returned %d entries and no error", len(items))
			}
		})
	}
}

func TestListAcceptsEmptyFolderResponse(t *testing.T) {
	for name, reply := range map[string]string{
		"with lists":    `{"res_code":0,"fileListAO":{"count":0,"fileList":[],"folderList":[]}}`,
		"without lists": `{"res_code":0,"fileListAO":{"count":0}}`,
	} {
		t.Run(name, func(t *testing.T) {
			m := newMock189Server(t)
			c := newTestClient(t, m)
			overrideResponse(c, isListFiles(""), reply)

			items, err := c.List(t.Context(), "")
			if err != nil || len(items) != 0 {
				t.Fatalf("List = %d entries, err=%v; want empty listing", len(items), err)
			}
		})
	}
}

func TestDeleteIfUnchangedMalformedListingKeepsDirectory(t *testing.T) {
	m := newMock189Server(t)
	id := m.addFolder(DefaultPersonalRootID, "dir")
	m.addFile(id, "keep", []byte("x"), "")
	c := newTestClient(t, m)
	orig, err := c.Stat(t.Context(), "dir")
	if err != nil || !orig.IsDir {
		t.Fatalf("Stat dir: %+v, %v", orig, err)
	}
	overrideResponse(c, isListFiles(id), `{}`)

	if err := c.DeleteIfUnchanged(t.Context(), "dir", orig); err == nil {
		t.Fatal("DeleteIfUnchanged succeeded on an unverifiable listing")
	}
	if n := m.batchCreateCalls.Load(); n != 0 {
		t.Fatalf("issued %d batch tasks; want none", n)
	}
	if _, ok := m.childrenByName(DefaultPersonalRootID)["dir"]; !ok {
		t.Fatal("directory was deleted")
	}
}

func TestDeleteIfUnchangedEmptyDirectoryStillDeletes(t *testing.T) {
	m := newMock189Server(t)
	m.addFolder(DefaultPersonalRootID, "dir")
	c := newTestClient(t, m)
	orig, err := c.Stat(t.Context(), "dir")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteIfUnchanged(t.Context(), "dir", orig); err != nil {
		t.Fatalf("DeleteIfUnchanged on empty dir: %v", err)
	}
	if _, ok := m.childrenByName(DefaultPersonalRootID)["dir"]; ok {
		t.Fatal("empty directory was not deleted")
	}
}
