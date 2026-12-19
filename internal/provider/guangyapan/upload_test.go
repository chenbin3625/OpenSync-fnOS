package guangyapan

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type uploadRenameCall struct {
	FileID  string
	NewName string
}

type uploadTestAPI struct {
	t *testing.T

	mu            sync.Mutex
	entries       map[string]map[string]any
	tokenResponse any
	waitResponses []any
	tokenBodies   []map[string]any
	waitBodies    []map[string]any
	renameCalls   []uploadRenameCall
	deleteCalls   [][]string
	listCalls     int

	pendingName   string
	pendingParent string
	pendingSize   int64
}

func newUploadTestAPI(t *testing.T) *uploadTestAPI {
	t.Helper()
	return &uploadTestAPI{t: t, entries: make(map[string]map[string]any)}
}

func (a *uploadTestAPI) addFile(id, name string, size int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries[id] = testFile(id, "root", name, size, 1)
}

func (a *uploadTestAPI) handle(w http.ResponseWriter, r *http.Request) {
	if got := r.Header.Get("Authorization"); got != "Bearer access-1" {
		a.t.Errorf("Authorization = %q", got)
	}
	switch r.URL.Path {
	case "/api/nd.bizuserres.s/v1/file/get_file_list":
		a.handleList(w, r)
	case "/api/nd.bizuserres.s/v1/get_res_center_token":
		a.handleToken(w, r)
	case "/api/nd.bizuserres.s/v1/file/get_info_by_task_id":
		a.handleWait(w, r)
	case "/api/nd.bizuserres.s/v1/file/rename":
		a.handleRename(w, r)
	case "/api/nd.bizuserres.s/v1/file/delete_file":
		a.handleDelete(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (a *uploadTestAPI) handleList(w http.ResponseWriter, r *http.Request) {
	body := decodeTestBody(a.t, r)
	parentID, _ := body["parentId"].(string)
	page, _ := body["page"].(float64)
	a.mu.Lock()
	a.listCalls++
	items := make([]map[string]any, 0)
	if int(page) == 0 {
		for _, item := range a.entries {
			if item["parentId"] == parentID {
				items = append(items, item)
			}
		}
	}
	a.mu.Unlock()
	writeTestJSON(a.t, w, http.StatusOK, map[string]any{
		"code": 0,
		"msg":  "success",
		"data": map[string]any{"total": len(items), "list": items},
	})
}

func (a *uploadTestAPI) handleToken(w http.ResponseWriter, r *http.Request) {
	body := decodeTestBody(a.t, r)
	a.mu.Lock()
	a.tokenBodies = append(a.tokenBodies, body)
	a.pendingName, _ = body["name"].(string)
	a.pendingParent, _ = body["parentId"].(string)
	a.pendingSize = 0
	if res, ok := body["res"].(map[string]any); ok {
		if size, ok := res["fileSize"].(float64); ok {
			a.pendingSize = int64(size)
		}
	}
	response := a.tokenResponse
	a.mu.Unlock()
	if response == nil {
		writeTestJSON(a.t, w, http.StatusOK, map[string]any{"code": 500, "msg": "missing token response"})
		return
	}
	writeTestJSON(a.t, w, http.StatusOK, response)
}

func (a *uploadTestAPI) handleWait(w http.ResponseWriter, r *http.Request) {
	body := decodeTestBody(a.t, r)
	a.mu.Lock()
	a.waitBodies = append(a.waitBodies, body)
	var response any
	if len(a.waitResponses) > 0 {
		response = a.waitResponses[0]
		a.waitResponses = a.waitResponses[1:]
	}
	if response == nil {
		response = uploadTaskResult("uploaded-file")
	}
	if fileID := uploadFileIDFromResponse(response); fileID != "" {
		item := testFile(fileID, a.pendingParent, a.pendingName, a.pendingSize, 1)
		a.entries[fileID] = item
	}
	a.mu.Unlock()
	writeTestJSON(a.t, w, http.StatusOK, response)
}

func uploadFileIDFromResponse(response any) string {
	payload, ok := response.(map[string]any)
	if !ok {
		return ""
	}
	data, ok := payload["data"].(map[string]any)
	if !ok {
		return ""
	}
	fileID, _ := data["fileId"].(string)
	return fileID
}

func (a *uploadTestAPI) handleRename(w http.ResponseWriter, r *http.Request) {
	body := decodeTestBody(a.t, r)
	fileID, _ := body["fileId"].(string)
	newName, _ := body["newName"].(string)
	a.mu.Lock()
	item, ok := a.entries[fileID]
	if ok {
		item["fileName"] = newName
	}
	a.renameCalls = append(a.renameCalls, uploadRenameCall{FileID: fileID, NewName: newName})
	a.mu.Unlock()
	if !ok {
		writeTestJSON(a.t, w, http.StatusOK, map[string]any{"code": 404, "msg": "file not found"})
		return
	}
	writeTestJSON(a.t, w, http.StatusOK, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
}

func (a *uploadTestAPI) handleDelete(w http.ResponseWriter, r *http.Request) {
	body := decodeTestBody(a.t, r)
	rawIDs, _ := body["fileIds"].([]any)
	ids := make([]string, 0, len(rawIDs))
	a.mu.Lock()
	for _, rawID := range rawIDs {
		id, _ := rawID.(string)
		if id == "" {
			continue
		}
		ids = append(ids, id)
		delete(a.entries, id)
	}
	a.deleteCalls = append(a.deleteCalls, ids)
	a.mu.Unlock()
	writeTestJSON(a.t, w, http.StatusOK, map[string]any{
		"code": 0,
		"msg":  "success",
		"data": map[string]any{"taskId": ""},
	})
}

func (a *uploadTestAPI) snapshot() (entries map[string]map[string]any, renames []uploadRenameCall, deletes [][]string, tokenBodies, waitBodies []map[string]any, listCalls int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entries = make(map[string]map[string]any, len(a.entries))
	for id, item := range a.entries {
		copied := make(map[string]any, len(item))
		for key, value := range item {
			copied[key] = value
		}
		entries[id] = copied
	}
	renames = append([]uploadRenameCall(nil), a.renameCalls...)
	for _, ids := range a.deleteCalls {
		deletes = append(deletes, append([]string(nil), ids...))
	}
	tokenBodies = append([]map[string]any(nil), a.tokenBodies...)
	waitBodies = append([]map[string]any(nil), a.waitBodies...)
	listCalls = a.listCalls
	return
}

func uploadTaskResult(fileID string) map[string]any {
	return map[string]any{
		"code": 0,
		"msg":  "success",
		"data": map[string]any{"fileId": fileID},
	}
}

func uploadTokenResult(taskID string, data map[string]any) map[string]any {
	if data == nil {
		data = make(map[string]any)
	}
	data["taskId"] = taskID
	return map[string]any{
		"code": 0,
		"msg":  "success",
		"data": data,
	}
}

func newUploadClient(t *testing.T, api *uploadTestAPI, opts Options) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(api.handle))
	t.Cleanup(srv.Close)
	if opts.RootFolderID == "" {
		opts.RootFolderID = "root"
	}
	return newTestClient(t, srv, opts)
}

type recordingOSSUploader struct {
	mu sync.Mutex

	calls       int
	creds       ossCredentials
	objectPath  string
	size        int64
	partSize    int64
	concurrency int

	err      error
	runHooks bool
}

func (u *recordingOSSUploader) Upload(
	ctx context.Context,
	creds ossCredentials,
	objectPath string,
	r io.ReaderAt,
	size, partSize int64,
	concurrency int,
	beforePart func(context.Context, int) error,
	progress func(int64),
) error {
	u.mu.Lock()
	u.calls++
	u.creds = creds
	u.objectPath = objectPath
	u.size = size
	u.partSize = partSize
	u.concurrency = concurrency
	runHooks := u.runHooks
	err := u.err
	u.mu.Unlock()

	if runHooks && size > 0 && beforePart != nil {
		if err := beforePart(ctx, uploadPartInt(size)); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	if runHooks && size > 0 && progress != nil {
		progress(size)
	}
	return nil
}

func (u *recordingOSSUploader) capture() (calls int, creds ossCredentials, objectPath string, size, partSize int64, concurrency int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls, u.creds, u.objectPath, u.size, u.partSize, u.concurrency
}

type recordingUploadSource struct {
	*bytes.Reader
	throttleCalls int
	throttleSizes []int
	progress      []int64
}

func (s *recordingUploadSource) UnthrottledReaderAt() io.ReaderAt {
	return s.Reader
}

func (s *recordingUploadSource) ThrottleBytes(_ context.Context, n int) error {
	s.throttleCalls++
	s.throttleSizes = append(s.throttleSizes, n)
	return nil
}

func (s *recordingUploadSource) ReportProgress(delta int64) {
	s.progress = append(s.progress, delta)
}

func testMD5(content []byte) string {
	sum := md5.Sum(content)
	return hex.EncodeToString(sum[:])
}

func TestPutInstantUploadSkipsOSS(t *testing.T) {
	content := []byte("instant upload content")
	api := newUploadTestAPI(t)
	api.tokenResponse = map[string]any{
		"code": 156,
		"msg":  "秒传成功",
		"data": map[string]any{"taskId": "instant-task"},
	}
	api.waitResponses = []any{uploadTaskResult("instant-file")}
	client := newUploadClient(t, api, Options{})
	uploader := &recordingOSSUploader{}
	client.uploader = uploader

	modTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.FixedZone("CST", 8*3600))
	entry, err := client.Put(context.Background(), "/instant.txt", bytes.NewReader(content), int64(len(content)), modTime)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if calls, _, _, _, _, _ := uploader.capture(); calls != 0 {
		t.Fatalf("OSS uploader calls = %d, want 0", calls)
	}
	if entry.RemoteID != "instant-file" || entry.ParentID != "root" ||
		entry.Name != "instant.txt" || entry.RelPath != "instant.txt" ||
		entry.IsDir || entry.Size != int64(len(content)) ||
		!entry.ModTime.Equal(time.Unix(1700000100, 0).UTC()) ||
		entry.ModTime.Equal(modTime.UTC()) {
		t.Fatalf("unexpected entry: %+v", entry)
	}

	_, _, _, tokenBodies, waitBodies, listCalls := api.snapshot()
	if listCalls == 0 {
		t.Fatal("expected a parent directory listing")
	}
	if len(tokenBodies) != 1 {
		t.Fatalf("token calls = %d, want 1", len(tokenBodies))
	}
	if got := tokenBodies[0]["capacity"]; got != float64(2) {
		t.Fatalf("capacity = %v, want 2", got)
	}
	res, _ := tokenBodies[0]["res"].(map[string]any)
	if got := res["md5"]; got != testMD5(content) {
		t.Fatalf("md5 = %v, want %s", got, testMD5(content))
	}
	if got := res["fileSize"]; got != float64(len(content)) {
		t.Fatalf("fileSize = %v, want %d", got, len(content))
	}
	if len(waitBodies) != 1 || waitBodies[0]["taskId"] != "instant-task" {
		t.Fatalf("unexpected wait bodies: %+v", waitBodies)
	}
}

func TestPutUploadsViaFakeOSS(t *testing.T) {
	content := []byte("normal OSS upload")
	api := newUploadTestAPI(t)
	api.tokenResponse = uploadTokenResult("upload-task", map[string]any{
		"objectPath":   "objects/one",
		"bucketName":   "bucket-one",
		"endPoint":     "oss-cn-hangzhou.aliyuncs.com",
		"fullEndPoint": "https://bucket-one.oss-cn-hangzhou.aliyuncs.com",
		"creds": map[string]any{
			"accessKeyID":     "ak-nested",
			"secretAccessKey": "sk-nested",
			"sessionToken":    "st-nested",
		},
	})
	api.waitResponses = []any{uploadTaskResult("uploaded-file")}
	client := newUploadClient(t, api, Options{})
	uploader := &recordingOSSUploader{}
	client.uploader = uploader

	modTime := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	entry, err := client.Put(context.Background(), "/upload.bin", bytes.NewReader(content), int64(len(content)), modTime)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if entry.RemoteID != "uploaded-file" || entry.Size != int64(len(content)) ||
		!entry.ModTime.Equal(time.Unix(1700000100, 0).UTC()) {
		t.Fatalf("unexpected entry: %+v", entry)
	}

	calls, creds, objectPath, size, partSize, concurrency := uploader.capture()
	if calls != 1 {
		t.Fatalf("uploader calls = %d, want 1", calls)
	}
	if creds.Endpoint != "https://oss-cn-hangzhou.aliyuncs.com" ||
		creds.BucketName != "bucket-one" ||
		creds.AccessKeyID != "ak-nested" ||
		creds.SecretAccessKey != "sk-nested" ||
		creds.SessionToken != "st-nested" {
		t.Fatalf("unexpected credentials: %+v", creds)
	}
	if objectPath != "objects/one" || creds.ObjectPath != objectPath {
		t.Fatalf("object path = %q / %q", objectPath, creds.ObjectPath)
	}
	if size != int64(len(content)) {
		t.Fatalf("upload size = %d, want %d", size, len(content))
	}
	if partSize != minUploadPartSize {
		t.Fatalf("part size = %d, want %d", partSize, minUploadPartSize)
	}
	if concurrency != defaultUploadConcurrency {
		t.Fatalf("concurrency = %d, want %d", concurrency, defaultUploadConcurrency)
	}
}

func TestPutEmptyFileUsesFlatCredentials(t *testing.T) {
	api := newUploadTestAPI(t)
	api.tokenResponse = uploadTokenResult("empty-task", map[string]any{
		"objectPath":      "objects/empty",
		"bucketName":      "empty-bucket",
		"endPoint":        "oss-cn-shanghai.aliyuncs.com",
		"accessKeyID":     "ak-flat",
		"secretAccessKey": "sk-flat",
		"sessionToken":    "st-flat",
	})
	api.waitResponses = []any{uploadTaskResult("empty-file")}
	client := newUploadClient(t, api, Options{})
	uploader := &recordingOSSUploader{runHooks: true}
	client.uploader = uploader

	entry, err := client.Put(context.Background(), "empty.txt", bytes.NewReader(nil), 0, time.Time{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if entry.Size != 0 || entry.ModTime.IsZero() || entry.RemoteID != "empty-file" {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	calls, creds, objectPath, size, _, _ := uploader.capture()
	if calls != 1 || size != 0 || objectPath != "objects/empty" {
		t.Fatalf("unexpected upload call: calls=%d size=%d object=%q", calls, size, objectPath)
	}
	if creds.AccessKeyID != "ak-flat" || creds.SecretAccessKey != "sk-flat" ||
		creds.SessionToken != "st-flat" || creds.Endpoint != "https://oss-cn-shanghai.aliyuncs.com" {
		t.Fatalf("unexpected credentials: %+v", creds)
	}
	_, _, _, tokenBodies, _, _ := api.snapshot()
	res, _ := tokenBodies[0]["res"].(map[string]any)
	if res["fileSize"] != float64(0) || res["md5"] != "d41d8cd98f00b204e9800998ecf8427e" {
		t.Fatalf("unexpected empty-file token body: %+v", tokenBodies[0])
	}
}

func TestPutReplacesExistingFile(t *testing.T) {
	api := newUploadTestAPI(t)
	api.addFile("old-file", "replace.txt", 3)
	api.tokenResponse = uploadTokenResult("replace-task", map[string]any{
		"objectPath":      "objects/replace",
		"bucketName":      "bucket",
		"endPoint":        "oss.example.com",
		"accessKeyID":     "ak",
		"secretAccessKey": "sk",
	})
	api.waitResponses = []any{uploadTaskResult("new-file")}
	client := newUploadClient(t, api, Options{})
	uploader := &recordingOSSUploader{}
	client.uploader = uploader

	content := []byte("new replacement content")
	entry, err := client.Put(context.Background(), "replace.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if entry.RemoteID != "new-file" {
		t.Fatalf("entry = %+v", entry)
	}
	entries, renames, deletes, _, _, _ := api.snapshot()
	if len(renames) != 1 {
		t.Fatalf("rename calls = %+v, want 1", renames)
	}
	if renames[0].FileID != "old-file" ||
		!strings.HasPrefix(renames[0].NewName, uploadHiddenPrefix) ||
		len(renames[0].NewName) > maxUploadTempNameLen {
		t.Fatalf("unexpected staging rename: %+v", renames[0])
	}
	if len(deletes) != 1 || len(deletes[0]) != 1 || deletes[0][0] != "old-file" {
		t.Fatalf("delete calls = %+v, want old-file", deletes)
	}
	if _, ok := entries["old-file"]; ok {
		t.Fatalf("old file still present: %+v", entries)
	}
}

func TestPutRollsBackOnUploadFailure(t *testing.T) {
	api := newUploadTestAPI(t)
	api.addFile("old-file", "rollback.txt", 4)
	api.tokenResponse = uploadTokenResult("rollback-task", map[string]any{
		"objectPath":      "objects/rollback",
		"bucketName":      "bucket",
		"endPoint":        "oss.example.com",
		"accessKeyID":     "ak",
		"secretAccessKey": "sk",
	})
	client := newUploadClient(t, api, Options{})
	uploadErr := errors.New("fake OSS failure")
	client.uploader = &recordingOSSUploader{err: uploadErr}

	content := []byte("rollback content")
	_, err := client.Put(context.Background(), "rollback.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
	if !errors.Is(err, uploadErr) {
		t.Fatalf("Put error = %v, want %v", err, uploadErr)
	}
	entries, renames, deletes, _, waitBodies, _ := api.snapshot()
	if len(renames) != 2 {
		t.Fatalf("rename calls = %+v, want stage and restore", renames)
	}
	if renames[0].FileID != "old-file" || !strings.HasPrefix(renames[0].NewName, uploadHiddenPrefix) {
		t.Fatalf("unexpected staging rename: %+v", renames[0])
	}
	if renames[1].FileID != "old-file" || renames[1].NewName != "rollback.txt" {
		t.Fatalf("unexpected restore rename: %+v", renames[1])
	}
	if len(deletes) != 0 {
		t.Fatalf("delete calls = %+v, want none", deletes)
	}
	if len(waitBodies) != 0 {
		t.Fatalf("wait calls = %+v, want none", waitBodies)
	}
	item, ok := entries["old-file"]
	if !ok || item["fileName"] != "rollback.txt" {
		t.Fatalf("old file was not restored: %+v", entries)
	}
}

func TestPutRollsBackOnWaitFailure(t *testing.T) {
	api := newUploadTestAPI(t)
	api.addFile("old-file", "wait-fail.txt", 4)
	api.tokenResponse = uploadTokenResult("wait-fail-task", map[string]any{
		"objectPath":      "objects/wait-fail",
		"bucketName":      "bucket",
		"endPoint":        "oss.example.com",
		"accessKeyID":     "ak",
		"secretAccessKey": "sk",
	})
	api.waitResponses = []any{map[string]any{
		"code": 999,
		"msg":  "verification failed",
		"data": nil,
	}}
	client := newUploadClient(t, api, Options{})
	client.uploader = &recordingOSSUploader{}

	content := []byte("wait rollback content")
	_, err := client.Put(context.Background(), "wait-fail.txt", bytes.NewReader(content), int64(len(content)), time.Time{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 999 || apiErr.Operation != "get upload task info" {
		t.Fatalf("Put error = %T %v, want upload task APIError", err, err)
	}
	entries, renames, deletes, _, waitBodies, _ := api.snapshot()
	if len(waitBodies) != 1 {
		t.Fatalf("wait calls = %d, want 1", len(waitBodies))
	}
	if len(renames) != 2 || renames[1].NewName != "wait-fail.txt" {
		t.Fatalf("rollback renames = %+v", renames)
	}
	if len(deletes) != 0 {
		t.Fatalf("delete calls = %+v, want none", deletes)
	}
	item, ok := entries["old-file"]
	if !ok || item["fileName"] != "wait-fail.txt" {
		t.Fatalf("old file was not restored: %+v", entries)
	}
}

func TestPutComputesMD5WithUploadSource(t *testing.T) {
	content := []byte("upload source md5 content")
	api := newUploadTestAPI(t)
	api.tokenResponse = uploadTokenResult("md5-task", map[string]any{
		"objectPath":      "objects/md5",
		"bucketName":      "bucket",
		"endPoint":        "oss.example.com",
		"accessKeyID":     "ak",
		"secretAccessKey": "sk",
	})
	api.waitResponses = []any{uploadTaskResult("md5-file")}
	client := newUploadClient(t, api, Options{})
	uploader := &recordingOSSUploader{runHooks: true}
	client.uploader = uploader
	source := &recordingUploadSource{Reader: bytes.NewReader(content)}

	entry, err := client.Put(context.Background(), "md5.txt", source, -1, time.Time{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if entry.Size != int64(len(content)) {
		t.Fatalf("entry size = %d, want %d", entry.Size, len(content))
	}
	_, _, _, tokenBodies, _, _ := api.snapshot()
	res, _ := tokenBodies[0]["res"].(map[string]any)
	if res["md5"] != testMD5(content) {
		t.Fatalf("md5 = %v, want %s", res["md5"], testMD5(content))
	}
	if res["fileSize"] != float64(len(content)) {
		t.Fatalf("fileSize = %v, want %d", res["fileSize"], len(content))
	}
	if source.throttleCalls != 1 || len(source.throttleSizes) != 1 || source.throttleSizes[0] != len(content) {
		t.Fatalf("throttle calls = %d %v, want one full-size call", source.throttleCalls, source.throttleSizes)
	}
	if len(source.progress) != 1 || source.progress[0] != int64(len(content)) {
		t.Fatalf("progress calls = %v, want one full-size call", source.progress)
	}
}

func TestPutClampsUploadParameters(t *testing.T) {
	content := bytes.Repeat([]byte("x"), 2*int(minUploadPartSize))
	api := newUploadTestAPI(t)
	api.tokenResponse = uploadTokenResult("params-task", map[string]any{
		"objectPath":      "objects/params",
		"bucketName":      "bucket",
		"endPoint":        "oss.example.com",
		"accessKeyID":     "ak",
		"secretAccessKey": "sk",
	})
	api.waitResponses = []any{uploadTaskResult("params-file")}
	client := newUploadClient(t, api, Options{})
	client.uploadConcurrency = 20
	client.uploadPartSize = 512 << 10
	uploader := &recordingOSSUploader{}
	client.uploader = uploader

	_, err := client.Put(context.Background(), "params.bin", bytes.NewReader(content), int64(len(content)), time.Time{})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	_, _, _, size, partSize, concurrency := uploader.capture()
	if size != int64(len(content)) {
		t.Fatalf("size = %d, want %d", size, len(content))
	}
	if partSize != minUploadPartSize {
		t.Fatalf("part size = %d, want clamp to %d", partSize, minUploadPartSize)
	}
	if concurrency != maxUploadConcurrency {
		t.Fatalf("concurrency = %d, want clamp to %d", concurrency, maxUploadConcurrency)
	}
}

func TestResolveUploadPartSizeKeepsPartCountWithinLimit(t *testing.T) {
	tests := []struct {
		name       string
		configured int64
		size       int64
		wantMin    int64
	}{
		{name: "default empty", configured: 0, size: 0, wantMin: minUploadPartSize},
		{name: "exact part limit", configured: minUploadPartSize, size: minUploadPartSize * maxUploadParts, wantMin: minUploadPartSize},
		{name: "grow for part limit", configured: minUploadPartSize, size: minUploadPartSize*maxUploadParts + 1, wantMin: minUploadPartSize + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			partSize := resolveUploadPartSize(tt.configured, tt.size)
			if partSize < minUploadPartSize || partSize < tt.wantMin {
				t.Fatalf("part size = %d, want >= %d", partSize, tt.wantMin)
			}
			if tt.size > 0 {
				parts := tt.size / partSize
				if tt.size%partSize != 0 {
					parts++
				}
				if parts > maxUploadParts {
					t.Fatalf("parts = %d, want <= %d", parts, maxUploadParts)
				}
			}
		})
	}
}

func TestEffectiveUploadConcurrency(t *testing.T) {
	if got := effectiveUploadConcurrency(0); got != defaultUploadConcurrency {
		t.Fatalf("default concurrency = %d", got)
	}
	if got := effectiveUploadConcurrency(5); got != 5 {
		t.Fatalf("configured concurrency = %d", got)
	}
	if got := effectiveUploadConcurrency(20); got != maxUploadConcurrency {
		t.Fatalf("max concurrency = %d", got)
	}
}

func TestUploadHelperErrors(t *testing.T) {
	if _, err := normalizeUploadEndpoint("", "", ""); err == nil {
		t.Fatal("expected missing bucket error")
	}
	if _, err := normalizeUploadEndpoint("http://", "", "bucket"); err == nil {
		t.Fatal("expected invalid endpoint error")
	}
	if _, err := uploadCredentialsFromToken(uploadTokenData{}); err == nil {
		t.Fatal("expected incomplete credentials error")
	}
	if !isUploadAlreadyDoneMsg("文件上传已完成") || !isUploadAlreadyDoneMsg("秒传成功") {
		t.Fatal("expected instant-upload messages to be recognized")
	}
	if isUploadAlreadyDoneMsg("") {
		t.Fatal("empty message must not be treated as instant upload")
	}
	if _, err := computeUploadMD5(context.Background(), bytes.NewReader(nil), -1); err == nil {
		t.Fatal("expected unknown-size MD5 error")
	}
}

func TestPutRejectsDirectoryAndInvalidPaths(t *testing.T) {
	api := newUploadTestAPI(t)
	api.mu.Lock()
	api.entries["dir"] = testFile("dir", "root", "dir.txt", 0, 2)
	api.mu.Unlock()
	client := newUploadClient(t, api, Options{})
	client.uploader = &recordingOSSUploader{}

	if _, err := client.Put(context.Background(), "dir.txt", bytes.NewReader([]byte("x")), 1, time.Time{}); err == nil {
		t.Fatal("expected directory overwrite error")
	}
	if _, err := client.Put(context.Background(), "/", bytes.NewReader(nil), 0, time.Time{}); err == nil {
		t.Fatal("expected empty path error")
	}
	if _, err := client.Put(context.Background(), `bad\path.txt`, bytes.NewReader(nil), 0, time.Time{}); err == nil {
		t.Fatal("expected invalid path error")
	}
	if _, err := client.Put(context.Background(), "file.txt", nil, 0, time.Time{}); err == nil {
		t.Fatal("expected nil reader error")
	}
}
