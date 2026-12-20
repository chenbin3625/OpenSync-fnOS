package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	capabilitySourceBackend = "backend"
	capabilitySourceStatic  = "driver_default"

	capabilityProbeTimeout = 15 * time.Second
)

// capabilityItem is one row of the connection capability list. The frontend
// renders items generically, so new drivers need no frontend change.
// Supported reports whether the behavior is favorable for syncing (for
// example a case-sensitive namespace or no client-side rate limit).
type capabilityItem struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	Supported bool   `json:"supported"`
	Value     string `json:"value"`
	Impact    string `json:"impact"`
}

// capabilityRecommendation is a suggested task setting derived from the
// provider capabilities. Field/Value are set only when the suggestion maps to
// a concrete task field the UI can apply directly.
type capabilityRecommendation struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Field  string `json:"field,omitempty"`
	Value  any    `json:"value,omitempty"`
}

type capabilityTaskInterval struct {
	TaskID          string `json:"task_id"`
	LocalPath       string `json:"local_path"`
	Mode            string `json:"mode"`
	ScanIntervalSec int    `json:"scan_interval_sec"`
	DeltaInterval   int    `json:"delta_interval_sec"`
}

type capabilityReport struct {
	RemoteID                string                     `json:"remote_id"`
	Driver                  string                     `json:"driver"`
	Source                  string                     `json:"source"`
	OfficialRcloneSupported bool                       `json:"official_rclone_supported"`
	ProbeError              string                     `json:"probe_error,omitempty"`
	Capabilities            provider.Capabilities      `json:"capabilities"`
	PollingIntervalSec      int                        `json:"polling_interval_sec"`
	RemoteDetectDelaySec    int                        `json:"remote_detect_delay_sec"`
	FullRescanIntervalSec   int                        `json:"full_rescan_interval_sec"`
	TaskIntervals           []capabilityTaskInterval   `json:"task_intervals"`
	Items                   []capabilityItem           `json:"items"`
	Recommendations         []capabilityRecommendation `json:"recommendations"`
}

// driverCapabilityReport describes a driver's default capabilities before a
// connection exists. It intentionally omits connection-specific task data.
type driverCapabilityReport struct {
	Driver                  string           `json:"driver"`
	Source                  string           `json:"source"`
	OfficialRcloneSupported bool             `json:"official_rclone_supported"`
	PollingIntervalSec      int              `json:"polling_interval_sec"`
	FullRescanIntervalSec   int              `json:"full_rescan_interval_sec"`
	Items                   []capabilityItem `json:"items"`
}

func (s *Server) handleDriverCapabilities(w http.ResponseWriter, r *http.Request) {
	driver, err := provider.ParseDriverType(r.PathValue("driver"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_DRIVER", err.Error())
		return
	}

	var fullRescan time.Duration
	if settings, serr := s.store.GetSettings(r.Context()); serr == nil {
		fullRescan = settings.EffectiveFullRescanInterval()
	}
	writeData(w, http.StatusOK, buildDriverCapabilityReport(driver, fullRescan))
}

func buildDriverCapabilityReport(driver provider.DriverType, fullRescan time.Duration) driverCapabilityReport {
	rem := store.Remote{Driver: string(driver)}
	caps := staticRemoteCapabilities(rem, driver)
	polling := config.DefaultPollingIntervalSec
	if caps.SupportsDelta {
		polling = config.DefaultDeltaPollingIntervalSec
	}
	rem.PollingIntervalSec = polling

	return driverCapabilityReport{
		Driver:                  string(driver),
		Source:                  capabilitySourceStatic,
		OfficialRcloneSupported: provider.OfficialRcloneSupports(driver),
		PollingIntervalSec:      polling,
		FullRescanIntervalSec:   int(fullRescan / time.Second),
		Items:                   capabilityItems(rem, driver, caps, polling, fullRescan),
	}
}

// handleRemoteCapabilities reports the storage capabilities of a connection
// and what they mean for syncing. It opens the backend to read the resolved
// capabilities (WebDAV/SFTP probe hashes and mtime support at open time) and
// falls back to the driver defaults when the backend cannot be opened.
func (s *Server) handleRemoteCapabilities(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rem, err := s.store.GetRemote(r.Context(), s.cipher, id)
	if isNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "网盘不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "REMOTE_READ_FAILED", err.Error())
		return
	}
	driver, err := provider.ParseDriverType(rem.Driver)
	if err != nil {
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_DRIVER", err.Error())
		return
	}

	caps, source, quota, probeErr := s.resolveRemoteCapabilities(r.Context(), rem, driver, r.URL.Query().Get("quota") == "true")
	if r.Context().Err() != nil {
		return
	}

	tasks, err := s.store.ListTasks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "TASKS_LIST_FAILED", err.Error())
		return
	}
	remoteTasks := make([]store.SyncTask, 0, len(tasks))
	for _, t := range tasks {
		if t.RemoteID == rem.ID {
			remoteTasks = append(remoteTasks, t)
		}
	}

	var fullRescan time.Duration
	if settings, serr := s.store.GetSettings(r.Context()); serr == nil {
		fullRescan = settings.EffectiveFullRescanInterval()
	}

	report := buildCapabilityReport(rem, driver, caps, remoteTasks, fullRescan)
	report.Source = source
	if quota != nil {
		for i := range report.Items {
			if report.Items[i].Key == quota.Key {
				report.Items[i] = *quota
				break
			}
		}
	}
	if probeErr != nil {
		report.ProbeError = probeErr.Error()
	}
	writeData(w, http.StatusOK, report)
}

func driverHasDynamicCapabilities(driver provider.DriverType) bool {
	switch driver {
	case provider.DriverWebDAV, provider.DriverSFTP, provider.DriverS3,
		provider.DriverPCloud, provider.DriverBox, provider.DriverAzureBlob, provider.DriverSeafile:
		return true
	default:
		return false
	}
}

func (s *Server) resolveRemoteCapabilities(ctx context.Context, rem store.Remote, driver provider.DriverType, probeQuota bool) (provider.Capabilities, string, *capabilityItem, error) {
	static := staticRemoteCapabilities(rem, driver)
	if s.factory == nil || (!probeQuota && !rem.CryptEnabled && !driverHasDynamicCapabilities(driver)) {
		return static, capabilitySourceStatic, nil, nil
	}
	proxyURL, _, err := s.remoteProxySnapshot(ctx, rem)
	if err != nil {
		return static, capabilitySourceStatic, nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, capabilityProbeTimeout)
	defer cancel()
	backend, err := s.openRemoteBackendWithProxy(probeCtx, rem, "", &proxyURL)
	if err != nil {
		return static, capabilitySourceStatic, nil, err
	}
	defer backend.Close()
	var quota *capabilityItem
	if probeQuota {
		quota = &capabilityItem{Key: "quota", Label: "空间配额", Value: "未知", Impact: "当前连接未返回可用空间。"}
		if src, ok := backend.(provider.FreeSpaceProvider); ok {
			_, err := src.FreeSpace(probeCtx)
			switch {
			case err == nil:
				quota.Value, quota.Impact, quota.Supported = "可查询", "实测可读取可用空间。", true
			case errors.Is(err, provider.ErrUnsupported):
				quota.Value, quota.Impact = "未提供", "当前连接未提供可用空间读数。"
			}
		}
	}
	return backend.Capabilities(), capabilitySourceBackend, quota, nil
}

// staticRemoteCapabilities mirrors what Factory.Open would resolve without
// any network access.
func staticRemoteCapabilities(rem store.Remote, driver provider.DriverType) provider.Capabilities {
	caps := provider.StaticCapabilities(driver, rem.CryptEnabled, false, rem.RateLimitQPS)
	caps.DefaultConcurrency = provider.DefaultRemoteConcurrency(driver, rem.Config)
	return caps
}

func buildCapabilityReport(rem store.Remote, driver provider.DriverType, caps provider.Capabilities, tasks []store.SyncTask, fullRescan time.Duration) capabilityReport {
	polling := rem.PollingIntervalSec
	if polling <= 0 {
		polling = config.DefaultPollingIntervalSec
	}
	report := capabilityReport{
		RemoteID:                rem.ID,
		Driver:                  rem.Driver,
		OfficialRcloneSupported: provider.OfficialRcloneSupports(driver),
		Capabilities:            caps,
		PollingIntervalSec:      polling,
		FullRescanIntervalSec:   int(fullRescan / time.Second),
		TaskIntervals:           []capabilityTaskInterval{},
	}

	// The worst-case remote change detection delay is the slowest cadence among
	// tasks that discover remote changes. Tasks default to the connection period.
	detectDelay := 0
	for _, t := range tasks {
		scan, delta := effectiveTaskIntervals(t.ScanIntervalSec, t.DeltaIntervalSec, rem.PollingIntervalSec)
		report.TaskIntervals = append(report.TaskIntervals, capabilityTaskInterval{
			TaskID:          t.ID,
			LocalPath:       t.LocalPath,
			Mode:            t.Mode,
			ScanIntervalSec: scan,
			DeltaInterval:   delta,
		})
		if t.Mode == string(engine.ModeUploadOnly) {
			continue
		}
		interval := scan
		if caps.SupportsDelta && !t.CompressionEnabled && !engine.SyncMode(t.Mode).IsMirror() {
			interval = delta
		}
		detectDelay = max(detectDelay, interval)
	}
	if detectDelay == 0 {
		detectDelay = polling
	}
	report.RemoteDetectDelaySec = detectDelay

	report.Items = capabilityItems(rem, driver, caps, detectDelay, fullRescan)
	report.Recommendations = capabilityRecommendations(caps)
	return report
}

func capabilityItems(rem store.Remote, driver provider.DriverType, caps provider.Capabilities, detectDelay int, fullRescan time.Duration) []capabilityItem {
	fullRescanText := ""
	if fullRescan > 0 {
		fullRescanText = fmt.Sprintf("；另每 %s全量校对一次", formatSecondsZH(int(fullRescan/time.Second)))
	}

	var delta capabilityItem
	delta.Key, delta.Label = "delta", "远端增量（Delta）"
	delta.Supported = caps.SupportsDelta
	if caps.SupportsDelta {
		delta.Value = "支持"
		delta.Impact = fmt.Sprintf("支持 Delta：每 %s拉取一次增量变更，无需列举全部远端目录%s。启用客户端压缩的任务不使用 Delta。",
			formatSecondsZH(detectDelay), fullRescanText)
	} else {
		delta.Value = "不支持"
		reason := ""
		if rem.CryptEnabled && provider.DefaultCapabilities(driver).SupportsDelta {
			reason = "（启用数据加密后不使用 Delta）"
		}
		delta.Impact = fmt.Sprintf("不支持 Delta%s：远端变更最长 %s后才能发现，每次轮询都要列举远端目录%s。仅上传且实时监控完整的任务不轮询远端。",
			reason, formatSecondsZH(detectDelay), fullRescanText)
	}

	var hashItem capabilityItem
	hashItem.Key, hashItem.Label = "hash", "内容 Hash"
	hashItem.Supported = caps.PreferredHash != "" && caps.PreferredHash != provider.HashNone
	if hashItem.Supported {
		hashItem.Value = strings.ToUpper(string(caps.PreferredHash))
		hashItem.Impact = fmt.Sprintf("使用 %s 比对内容：大小相同但内容不同的文件能被准确识别，下载后会校验完整性。", hashItem.Value)
	} else {
		hashItem.Value = "无"
		if rem.CryptEnabled {
			hashItem.Impact = "启用数据加密后无法比对明文 Hash：只能依据大小、修改时间和 ETag 判断变更，一致性较弱。"
		} else {
			hashItem.Impact = "云盘不提供内容 Hash：只能依据大小、修改时间和 ETag 判断变更，大小和时间都相同的改动可能被漏掉。"
		}
	}

	move := capabilityItem{Key: "server_move", Label: "服务端移动 / 改名", Supported: caps.SupportsServerMove}
	if caps.SupportsServerMove {
		move.Value = "支持"
		move.Impact = "本地改名或移动会直接在云端执行，不重新上传文件内容。"
		if driver == provider.DriverAzureBlob {
			move.Impact = "Azure Blob 没有原生 Move：OpenSync 使用服务端 Copy + Delete，不重新上传文件内容；目录改名会先复制整棵子树。"
		}
	} else {
		move.Value = "不支持"
		move.Impact = "本地改名或移动会变成「重新上传 + 删除旧文件」，大目录改名会产生与目录体积相当的上传流量。"
	}

	mtime := capabilityItem{Key: "set_mod_time", Label: "保留修改时间（mtime）", Supported: caps.SupportsSetModTime}
	if caps.SupportsSetModTime {
		mtime.Value = "支持"
		mtime.Impact = "上传时写入本地修改时间，两端时间一致，可用于快速判断文件是否变化。"
	} else {
		mtime.Value = "不支持"
		mtime.Impact = "云端修改时间为上传时刻：同步引擎改用基线记录的远端时间、ETag 或 Hash 判断变化，下载到 NAS 的文件时间与原始文件不同。"
	}

	multipart := capabilityItem{Key: "multipart_upload", Label: "分片上传", Supported: caps.SupportsMultipartUpload}
	if caps.SupportsMultipartUpload {
		multipart.Value = "支持"
		multipart.Impact = "大文件按分片上传，单个请求失败只重试该分片。"
	} else {
		multipart.Value = "不支持"
		multipart.Impact = "文件以单个请求整体上传，网络中断需要整个文件重传，超大文件更容易失败。"
	}

	resume := capabilityItem{Key: "upload_resume", Label: "断点续传", Supported: caps.SupportsUploadResume}
	downloadResume := "下载中断后可从已下载部分继续（需远端提供 Hash 以校验）。"
	if rem.CryptEnabled {
		downloadResume = "下载可在远端版本和原始大小能够确认、后端支持偏移读取时续传。"
	} else if !hashItem.Supported {
		downloadResume = "下载中断后需要从头重新下载。"
	}
	if caps.SupportsUploadResume {
		resume.Value = "支持"
		resume.Impact = "支持对符合条件的大文件从已完成的上传分片继续。" + downloadResume
		if rem.CryptEnabled {
			resume.Impact = "支持为符合条件的大文件保留本地密文临时文件，重试时继续上传未完成的分片。" + downloadResume
		}
	} else {
		resume.Value = "不支持"
		resume.Impact = "上传中断后需要从头重传。" + downloadResume
	}

	caseItem := capabilityItem{Key: "case_insensitive", Label: "文件名大小写", Supported: !caps.CaseInsensitive}
	if caps.CaseInsensitive {
		caseItem.Value = "不区分"
		caseItem.Impact = "云端不区分大小写：NAS 同一目录下仅大小写不同的文件（如 a.txt 与 A.txt）会互相冲突。"
	} else {
		caseItem.Value = "区分"
		caseItem.Impact = "云端区分大小写，与 NAS 文件系统行为一致。"
	}

	rate := capabilityItem{Key: "rate_limit", Label: "接口限速", Supported: caps.DefaultQPS <= 0}
	if caps.DefaultQPS > 0 {
		rate.Value = fmt.Sprintf("%s 次/秒", formatQPS(caps.DefaultQPS))
		rate.Impact = fmt.Sprintf("请求按每秒 %s 次限速，遇到限流会自动降速；大量小文件的同步耗时主要受此限制。", formatQPS(caps.DefaultQPS))
	} else {
		rate.Value = "不限"
		rate.Impact = "未设置客户端请求限速，速度取决于带宽和云端自身的限流。"
	}

	rapid := capabilityItem{Key: "rapid_upload", Label: "秒传", Value: "不支持", Impact: "OpenSync 通过此协议上传文件内容。"}
	if caps.SupportsRapidUpload {
		rapid.Value, rapid.Impact, rapid.Supported = "驱动支持", "秒传是否命中取决于账号、文件和服务端。", true
	}
	if rem.CryptEnabled {
		rapid.Value, rapid.Impact, rapid.Supported = "不适用", "加密后的内容无法使用明文秒传。", false
	} else if strings.EqualFold(rem.Config["rapid_upload"], "false") {
		rapid.Value, rapid.Impact, rapid.Supported = "已关闭", "当前连接关闭了秒传。", false
	}
	quota := capabilityItem{Key: "quota", Label: "空间配额", Value: "未知", Impact: "对比已保存的连接时读取可用空间。"}
	return []capabilityItem{delta, hashItem, move, mtime, multipart, resume, caseItem, rate, rapid, quota}
}

func capabilityRecommendations(caps provider.Capabilities) []capabilityRecommendation {
	recs := []capabilityRecommendation{}
	if caps.DefaultConcurrency > 0 {
		detail := fmt.Sprintf("该云盘推荐同时传输 %d 个文件。", caps.DefaultConcurrency)
		if caps.DefaultQPS > 0 {
			detail = fmt.Sprintf("该云盘接口限速 %s 次/秒，推荐同时传输 %d 个文件，过高的并发只会触发限流。", formatQPS(caps.DefaultQPS), caps.DefaultConcurrency)
		}
		recs = append(recs, capabilityRecommendation{
			Key:    "concurrency",
			Title:  fmt.Sprintf("并发传输数设为 %d", caps.DefaultConcurrency),
			Detail: detail,
			Field:  "concurrency",
			Value:  caps.DefaultConcurrency,
		})
	}
	if !caps.SupportsDelta {
		recs = append(recs, capabilityRecommendation{
			Key:    "upload_only_watch",
			Title:  "以 NAS 为主时优先「仅上传」并开启实时监控",
			Detail: "该云盘不支持 Delta，发现远端变更依赖定期列举目录。只需备份 NAS 时选择仅上传并保持实时监控，可免去远端轮询；需要双向同步时可在连接设置中缩短处理周期，但会增加接口调用。",
		})
	}
	if caps.PreferredHash == "" || caps.PreferredHash == provider.HashNone {
		recs = append(recs, capabilityRecommendation{
			Key:    "conflict_keep_both",
			Title:  "冲突策略优先「保留两份」",
			Detail: "该连接无法比对内容 Hash，大小和时间都相同的改动可能无法区分。保留两份可避免误覆盖；全局设置中的「严格哈希校验」可禁止仅凭大小和时间判定相同。",
			Field:  "conflict_policy",
			Value:  string(engine.ConflictKeepBothRenameLocal),
		})
	}
	if !caps.SupportsServerMove {
		recs = append(recs, capabilityRecommendation{
			Key:    "avoid_rename",
			Title:  "避免频繁改名大目录",
			Detail: "该云盘不支持服务端移动，改名会重新上传全部内容。",
		})
	}
	if !caps.SupportsUploadResume {
		recs = append(recs, capabilityRecommendation{
			Key:    "bandwidth_schedule",
			Title:  "大文件上传建议错峰或限速",
			Detail: "该连接不支持上传断点续传，中断后需要从头重传。网络不稳定时可在「计划」中安排空闲时段，或设置上传限速以减少中断。",
		})
	}
	if caps.CaseInsensitive {
		recs = append(recs, capabilityRecommendation{
			Key:    "case_conflict",
			Title:  "避免仅大小写不同的同名文件",
			Detail: "云端不区分文件名大小写，NAS 上同目录仅大小写不同的文件会产生冲突。",
		})
	}
	return recs
}

func formatQPS(qps float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", qps), "0"), ".")
}

// formatSecondsZH renders a duration in seconds as short Chinese text.
func formatSecondsZH(sec int) string {
	switch {
	case sec <= 0:
		return "0 秒"
	case sec%86400 == 0:
		return fmt.Sprintf("%d 天", sec/86400)
	case sec%3600 == 0:
		return fmt.Sprintf("%d 小时", sec/3600)
	case sec%60 == 0:
		return fmt.Sprintf("%d 分钟", sec/60)
	case sec < 60:
		return fmt.Sprintf("%d 秒", sec)
	default:
		return fmt.Sprintf("%d 分 %d 秒", sec/60, sec%60)
	}
}
