package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

type capsOnlyBackend struct {
	provider.Backend
	caps provider.Capabilities
}

func (b capsOnlyBackend) Capabilities() provider.Capabilities { return b.caps }
func (b capsOnlyBackend) Close() error                        { return nil }

func decodeCapabilityReport(t *testing.T, rec *httptest.ResponseRecorder) capabilityReport {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data capabilityReport `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	return resp.Data
}

func decodeDriverCapabilityReport(t *testing.T, rec *httptest.ResponseRecorder) driverCapabilityReport {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("driver capabilities status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data driverCapabilityReport `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode driver capabilities: %v", err)
	}
	return resp.Data
}

func capabilityItemByKey(t *testing.T, report capabilityReport, key string) capabilityItem {
	t.Helper()
	for _, item := range report.Items {
		if item.Key == key {
			return item
		}
	}
	t.Fatalf("capability item %q missing from %+v", key, report.Items)
	return capabilityItem{}
}

func TestDriverCapabilitiesUseDriverDefaults(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	handler := srv.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/drivers/onedrive/capabilities", nil))
	report := decodeDriverCapabilityReport(t, rec)

	if report.Driver != string(provider.DriverOneDrive) || report.Source != capabilitySourceStatic {
		t.Fatalf("driver capabilities = %+v", report)
	}
	if report.PollingIntervalSec != 1800 {
		t.Fatalf("polling = %d, want 1800 for a delta-capable driver", report.PollingIntervalSec)
	}
	if len(report.Items) == 0 {
		t.Fatal("driver capabilities returned no items")
	}
	delta := capabilityItemByKey(t, capabilityReport{Items: report.Items}, "delta")
	if !delta.Supported {
		t.Fatalf("onedrive delta item = %+v", delta)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/drivers/unknown/capabilities", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown driver status = %d, want 400", rec.Code)
	}
}

func TestRemoteCapabilitiesReflectOpenedBackend(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	ctx := context.Background()
	backendCaps := provider.Capabilities{
		HasFileID:               false,
		SupportsServerMove:      false,
		SupportsDelta:           false,
		SupportsSetModTime:      true,
		PreferredHash:           provider.HashSHA1,
		CaseInsensitive:         true,
		DefaultConcurrency:      5,
		DefaultQPS:              1.5,
		SupportsMultipartUpload: true,
		SupportsUploadResume:    false,
	}
	factory := provider.NewFactory(nil, nil, nil)
	factory.SetS3Opener(func(context.Context, provider.S3Options) (provider.Backend, error) {
		return capsOnlyBackend{caps: backendCaps}, nil
	})
	srv.SetRuntime(factory, nil)

	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{
		ID: "rem-s3", Name: "S3", Driver: "s3", PollingIntervalSec: 900,
		Config: map[string]string{"bucket": "b", "access_key_id": "ak", "secret_access_key": "sk"},
	}); err != nil {
		t.Fatalf("create remote: %v", err)
	}
	dir := t.TempDir()
	for _, task := range []store.SyncTask{
		{ID: "t-bidi", RemoteID: "rem-s3", LocalPath: filepath.Join(dir, "a"), RemotePath: "/a", Mode: "bidirectional", Enabled: true},
		{ID: "t-down", RemoteID: "rem-s3", LocalPath: filepath.Join(dir, "b"), RemotePath: "/b", Mode: "download_only", ScanIntervalSec: 2400, Enabled: true},
		{ID: "t-up", RemoteID: "rem-s3", LocalPath: filepath.Join(dir, "c"), RemotePath: "/c", Mode: "upload_only", ScanIntervalSec: 86400, Enabled: true},
	} {
		if err := srv.store.CreateTask(ctx, task); err != nil {
			t.Fatalf("create task %s: %v", task.ID, err)
		}
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/rem-s3/capabilities", nil))
	report := decodeCapabilityReport(t, rec)

	if report.Source != capabilitySourceBackend || report.ProbeError != "" {
		t.Fatalf("source = %q probe error = %q, want opened backend", report.Source, report.ProbeError)
	}
	if report.Capabilities != backendCaps {
		t.Fatalf("capabilities = %+v, want backend caps %+v", report.Capabilities, backendCaps)
	}
	// Upload-only tasks do not discover remote changes; the slowest discovering
	// task (download_only override 2400s) bounds the delay.
	if report.PollingIntervalSec != 900 || report.RemoteDetectDelaySec != 2400 {
		t.Fatalf("polling = %d delay = %d, want 900/2400", report.PollingIntervalSec, report.RemoteDetectDelaySec)
	}
	if len(report.TaskIntervals) != 3 {
		t.Fatalf("task intervals = %+v", report.TaskIntervals)
	}

	delta := capabilityItemByKey(t, report, "delta")
	if delta.Supported || !strings.Contains(delta.Impact, "远端变更最长 40 分钟后才能发现") {
		t.Fatalf("delta item = %+v", delta)
	}
	hashItem := capabilityItemByKey(t, report, "hash")
	if !hashItem.Supported || hashItem.Value != "SHA1" {
		t.Fatalf("hash item = %+v", hashItem)
	}
	for key, want := range map[string]bool{
		"server_move":      false,
		"set_mod_time":     true,
		"multipart_upload": true,
		"upload_resume":    false,
		"case_insensitive": false,
	} {
		if got := capabilityItemByKey(t, report, key).Supported; got != want {
			t.Fatalf("%s supported = %v, want %v", key, got, want)
		}
	}

	recs := map[string]capabilityRecommendation{}
	for _, rec := range report.Recommendations {
		recs[rec.Key] = rec
	}
	if c := recs["concurrency"]; c.Field != "concurrency" || c.Value != float64(5) {
		t.Fatalf("concurrency recommendation = %+v", c)
	}
	for _, key := range []string{"upload_only_watch", "avoid_rename", "bandwidth_schedule", "case_conflict"} {
		if _, ok := recs[key]; !ok {
			t.Fatalf("missing recommendation %q in %+v", key, report.Recommendations)
		}
	}
	if _, ok := recs["conflict_keep_both"]; ok {
		t.Fatalf("hash-capable connection should not recommend keep_both: %+v", report.Recommendations)
	}
}

func TestRemoteCapabilitiesFallBackToDriverDefaults(t *testing.T) {
	srv, _ := setupTestServer(t, true)
	ctx := context.Background()
	for _, rem := range []store.Remote{
		{ID: "rem-od", Name: "OD", Driver: "onedrive", PollingIntervalSec: 120},
		{ID: "rem-od-crypt", Name: "OD crypt", Driver: "onedrive", CryptEnabled: true, PollingIntervalSec: 1800},
		{ID: "rem-quark", Name: "Quark", Driver: "quark", PollingIntervalSec: 1800},
	} {
		if err := srv.store.CreateRemote(ctx, srv.cipher, rem); err != nil {
			t.Fatalf("create remote %s: %v", rem.ID, err)
		}
	}
	handler := srv.Handler()
	get := func(id string) capabilityReport {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/"+id+"/capabilities", nil))
		return decodeCapabilityReport(t, rec)
	}

	od := get("rem-od")
	if od.Source != capabilitySourceStatic || od.Capabilities != provider.DefaultCapabilities(provider.DriverOneDrive) {
		t.Fatalf("onedrive report = %+v", od)
	}
	if d := capabilityItemByKey(t, od, "delta"); !d.Supported || !strings.Contains(d.Impact, "每 2 分钟拉取一次增量变更") {
		t.Fatalf("onedrive delta item = %+v", d)
	}

	crypt := get("rem-od-crypt")
	if crypt.Capabilities.SupportsDelta || crypt.Capabilities.PreferredHash != provider.HashNone {
		t.Fatalf("crypt caps = %+v", crypt.Capabilities)
	}
	if d := capabilityItemByKey(t, crypt, "delta"); d.Supported || !strings.Contains(d.Impact, "启用数据加密后不使用 Delta") ||
		!strings.Contains(d.Impact, "远端变更最长 30 分钟后才能发现") {
		t.Fatalf("crypt delta item = %+v", d)
	}

	quark := get("rem-quark")
	if r := capabilityItemByKey(t, quark, "upload_resume"); !r.Supported {
		t.Fatalf("quark resume item = %+v", r)
	}
	if r := capabilityItemByKey(t, quark, "rate_limit"); r.Value != "2 次/秒" {
		t.Fatalf("quark rate item = %+v", r)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/remotes/missing/capabilities", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing remote status = %d", rec.Code)
	}
}

func TestCapabilityReportMirrorTasksUseDeltaInterval(t *testing.T) {
	rem := store.Remote{ID: "rem-od", Driver: string(provider.DriverOneDrive), PollingIntervalSec: 1800}
	caps := provider.DefaultCapabilities(provider.DriverOneDrive)
	if !caps.SupportsDelta {
		t.Fatal("onedrive should support delta")
	}
	tasks := []store.SyncTask{
		{ID: "mirror-up", Mode: string(engine.ModeMirrorUpload), ScanIntervalSec: 2400, DeltaIntervalSec: 300, Enabled: true},
		{ID: "mirror-down", Mode: string(engine.ModeMirrorDownload), ScanIntervalSec: 3600, DeltaIntervalSec: 600, Enabled: true},
	}
	report := buildCapabilityReport(rem, provider.DriverOneDrive, caps, tasks, 7*24*time.Hour)
	// Mirror tasks discover remote changes through delta, so the slowest delta
	// interval (600s) bounds the delay instead of the slower scan intervals.
	if report.RemoteDetectDelaySec != 600 {
		t.Fatalf("mirror detect delay = %d, want slowest delta interval 600", report.RemoteDetectDelaySec)
	}
	if d := capabilityItemByKey(t, report, "delta"); !strings.Contains(d.Impact, "每 10 分钟拉取一次增量变更") {
		t.Fatalf("mirror delta item = %+v", d)
	}

	// Compression disables delta for that task, so its scan interval applies.
	tasks = append(tasks, store.SyncTask{
		ID: "mirror-compressed", Mode: string(engine.ModeMirrorUpload), CompressionEnabled: true,
		ScanIntervalSec: 7200, DeltaIntervalSec: 60, Enabled: true,
	})
	report = buildCapabilityReport(rem, provider.DriverOneDrive, caps, tasks, 7*24*time.Hour)
	if report.RemoteDetectDelaySec != 7200 {
		t.Fatalf("compressed mirror detect delay = %d, want scan interval 7200", report.RemoteDetectDelaySec)
	}
}

func TestCapabilityReportCoversEveryDriverWithSameKeys(t *testing.T) {
	drivers := []provider.DriverType{
		provider.DriverWebDAV, provider.DriverQuark, provider.DriverUC, provider.DriverPan123,
		provider.DriverCloud189, provider.DriverCloud139, provider.DriverWopan, provider.DriverPan115,
		provider.DriverAliyunDrive, provider.DriverBaiduPan, provider.DriverCtFile, provider.DriverHuaweiDrive,
		provider.DriverWPS, provider.DriverXunlei, provider.DriverPikPak, provider.DriverOneDrive,
		provider.DriverGDrive, provider.DriverGuangYaPan, provider.DriverDropbox, provider.DriverMega,
		provider.DriverPCloud, provider.DriverICloudDrive, provider.DriverSFTP, provider.DriverSMB, provider.DriverS3,
		provider.DriverBox, provider.DriverAzureBlob, provider.DriverSeafile,
	}
	var wantKeys []string
	for _, driver := range drivers {
		if !driver.Valid() {
			t.Fatalf("driver %q is not valid", driver)
		}
		rem := store.Remote{ID: "r", Driver: string(driver), PollingIntervalSec: 1800}
		report := buildCapabilityReport(rem, driver, staticRemoteCapabilities(rem, driver), nil, 72*time.Hour)
		keys := make([]string, 0, len(report.Items))
		for _, item := range report.Items {
			if item.Label == "" || item.Value == "" || item.Impact == "" {
				t.Fatalf("%s item %+v has empty text", driver, item)
			}
			keys = append(keys, item.Key)
		}
		if wantKeys == nil {
			wantKeys = keys
		} else if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
			t.Fatalf("%s keys = %v, want %v", driver, keys, wantKeys)
		}
		if !report.Capabilities.SupportsDelta {
			if d := capabilityItemByKey(t, report, "delta"); !strings.Contains(d.Impact, "远端变更最长 30 分钟后才能发现") ||
				!strings.Contains(d.Impact, "另每 3 天全量校对一次") {
				t.Fatalf("%s delta impact = %q", driver, d.Impact)
			}
		}
	}
}

func TestTransformCapabilitiesDropsResumeForWrappedStreams(t *testing.T) {
	base := provider.DefaultCapabilities(provider.DriverPan123)
	if !base.SupportsUploadResume || !base.SupportsMultipartUpload {
		t.Fatalf("pan123 baseline = %+v", base)
	}
	for _, tc := range []struct{ crypt, compress bool }{{true, false}, {false, true}} {
		got := provider.TransformCapabilities(base, tc.crypt, tc.compress)
		if got.SupportsUploadResume || got.SupportsDelta {
			t.Fatalf("crypt=%v compress=%v caps = %+v", tc.crypt, tc.compress, got)
		}
	}
}

func TestFormatSecondsZH(t *testing.T) {
	for sec, want := range map[int]string{30: "30 秒", 120: "2 分钟", 1800: "30 分钟", 3600: "1 小时", 259200: "3 天", 90: "1 分 30 秒"} {
		if got := formatSecondsZH(sec); got != want {
			t.Fatalf("formatSecondsZH(%d) = %q, want %q", sec, got, want)
		}
	}
}
