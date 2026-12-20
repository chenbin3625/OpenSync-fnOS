package provider

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/compression"
)

// Crypt export modes.
const (
	// CryptExportModeRemote connects official rclone straight to the cloud
	// drive. Cloud credentials are left as placeholders for the user.
	CryptExportModeRemote = "remote"
	// CryptExportModeLocal decrypts a ciphertext directory that was already
	// downloaded to the local disk with rclone's local backend.
	CryptExportModeLocal = "local"

	// CryptExportLocalDir is the directory, relative to where rclone runs, that
	// local mode expects the downloaded ciphertext to live under.
	CryptExportLocalDir = "opensync-encrypted"
)

// CryptExportTask is one sync task whose remote directory carries a crypt
// (and optionally compress) layer.
type CryptExportTask struct {
	LocalPath          string
	RemotePath         string
	CompressionEnabled bool
	CompressionMode    string
	CompressionLevel   int
}

// CryptExportRequest describes an encrypted connection to export.
type CryptExportRequest struct {
	RemoteID    string
	RemoteName  string
	Driver      DriverType
	Config      map[string]string
	CryptConfig map[string]string
	Tasks       []CryptExportTask
	Mode        string
	GeneratedAt time.Time
}

// CryptExportEntry names the rclone remote a user opens for one task.
type CryptExportEntry struct {
	Remote             string `json:"remote"`
	LocalPath          string `json:"local_path,omitempty"`
	RemotePath         string `json:"remote_path"`
	CompressionEnabled bool   `json:"compression_enabled"`
	CompressionMode    string `json:"compression_mode,omitempty"`
}

// CryptExport is a ready-to-use rclone.conf fragment.
type CryptExport struct {
	Mode       string             `json:"mode"`
	BaseRemote string             `json:"base_remote"`
	Entries    []CryptExportEntry `json:"entries"`
	Config     string             `json:"config"`
}

// OfficialRcloneSupports reports whether upstream rclone ships a backend that
// can read driver's storage layout directly.
func OfficialRcloneSupports(driver DriverType) bool {
	_, ok := officialRcloneType(driver)
	return ok
}

func officialRcloneType(driver DriverType) (string, bool) {
	switch driver {
	case DriverWebDAV, DriverSFTP, DriverSMB, DriverS3, DriverOneDrive,
		DriverDropbox, DriverMega, DriverPCloud, DriverICloudDrive,
		DriverBox, DriverAzureBlob, DriverSeafile:
		return string(driver), true
	case DriverGDrive:
		return "drive", true
	default:
		return "", false
	}
}

// BuildCryptExport renders the rclone crypt (and compress) sections OpenSync
// uses for req, so official rclone can list and decrypt the same data.
func BuildCryptExport(req CryptExportRequest) (CryptExport, error) {
	if !req.Driver.Valid() {
		return CryptExport{}, fmt.Errorf("unsupported storage driver: %q", req.Driver)
	}
	mode := strings.TrimSpace(req.Mode)
	switch mode {
	case "":
		mode = CryptExportModeRemote
	case CryptExportModeRemote, CryptExportModeLocal:
	default:
		return CryptExport{}, fmt.Errorf("unsupported export mode %q", req.Mode)
	}
	if mode == CryptExportModeRemote && !OfficialRcloneSupports(req.Driver) {
		mode = CryptExportModeLocal
	}
	if strings.TrimSpace(req.CryptConfig["password"]) == "" {
		return CryptExport{}, errors.New("connection has no crypt password")
	}

	base := cryptExportBaseName(req.RemoteID)
	baseValues, baseNotes := cryptExportBaseSection(req, mode)

	tasks := req.Tasks
	if len(tasks) == 0 {
		tasks = []CryptExportTask{{RemotePath: "/"}}
	}
	tasks = append([]CryptExportTask(nil), tasks...)
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].RemotePath < tasks[j].RemotePath })

	var b strings.Builder
	b.WriteString("# OpenSync rclone crypt 导出配置\n")
	fmt.Fprintf(&b, "# 连接：%s（%s）\n", oneLine(req.RemoteName), req.Driver)
	if !req.GeneratedAt.IsZero() {
		fmt.Fprintf(&b, "# 导出时间：%s\n", req.GeneratedAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("# 警告：password / password2 只是 rclone obscure 混淆，任何人都能还原出明文，请像密码一样保管本文件。\n")
	if mode == CryptExportModeLocal {
		fmt.Fprintf(&b, "# 离线解密：先把云端加密目录按原路径下载到 ./%s/ 下，再在其上级目录运行 rclone。\n", CryptExportLocalDir)
	}
	b.WriteString("# 用法见 OpenSync 文档 docs/RCLONE_CRYPT_DECRYPT.md\n\n")

	writeConfSection(&b, base, baseValues, baseNotes)

	out := CryptExport{Mode: mode, BaseRemote: base}
	for i, task := range tasks {
		root := normalizeRemotePath(task.RemotePath)
		if !ValidTaskRoot(task.RemotePath) {
			return CryptExport{}, fmt.Errorf("invalid task remote path %q", task.RemotePath)
		}
		entry := fmt.Sprintf("%s-task%d", base, i+1)
		cryptName := entry
		compressionMode, compressionLevel, err := compression.Normalize(task.CompressionEnabled, task.CompressionMode, task.CompressionLevel)
		if err != nil {
			return CryptExport{}, err
		}
		if task.CompressionEnabled {
			cryptName = entry + "-crypt"
		}
		cryptValues, err := CryptSectionValues(cryptExportTarget(base, req, mode, root), req.CryptConfig)
		if err != nil {
			return CryptExport{}, err
		}
		notes := []string{fmt.Sprintf("同步任务远端目录：/%s", root)}
		if task.LocalPath != "" {
			notes = append(notes, "本地目录："+oneLine(task.LocalPath))
		}
		if len(req.Tasks) == 0 {
			notes = append(notes, "此连接暂无同步任务：remote 指向网盘根目录，请改为任务的远端目录")
		}
		if task.CompressionEnabled {
			notes = append(notes, fmt.Sprintf("内层加密段，请使用压缩段 [%s] 访问明文", entry))
		} else {
			notes = append(notes, fmt.Sprintf("用法：rclone ls %s:", entry))
		}
		writeConfSection(&b, cryptName, cryptValues, notes)

		if task.CompressionEnabled {
			compressNotes := []string{
				fmt.Sprintf("客户端压缩 %s（先压缩再加密，读取时先解密再解压）", compression.DisplayName(compressionMode, compressionLevel)),
				fmt.Sprintf("用法：rclone ls %s:", entry),
			}
			if compressionMode == compression.ModeZstd {
				compressNotes = append(compressNotes, "zstd 模式需要 rclone v1.72.0 或更新版本")
			}
			writeConfSection(&b, entry, CompressSectionValues(cryptName+":", compressionMode, compressionLevel), compressNotes)
		}

		out.Entries = append(out.Entries, CryptExportEntry{
			Remote:             entry,
			LocalPath:          task.LocalPath,
			RemotePath:         "/" + root,
			CompressionEnabled: task.CompressionEnabled,
			CompressionMode:    compressionMode,
		})
	}
	out.Config = b.String()
	return out, nil
}

func cryptExportBaseName(remoteID string) string {
	id := strings.ToLower(sanitizeSectionName(strings.TrimSpace(remoteID)))
	if len(id) > 6 {
		id = id[len(id)-6:]
	}
	if id == "" || id == "remote" {
		return "opensync"
	}
	return "opensync-" + id
}

func cryptExportTarget(base string, req CryptExportRequest, mode, root string) string {
	if mode == CryptExportModeLocal {
		return formatRemoteSpec(base, joinRemotePath(CryptExportLocalDir, root))
	}
	if req.Driver == DriverS3 {
		bucket := strings.Trim(strings.TrimSpace(req.Config["bucket"]), "/")
		if bucket == "" {
			bucket = "<bucket>"
		}
		return formatRemoteSpec(base, joinRemotePath(bucket, root))
	}
	if req.Driver == DriverAzureBlob {
		container := strings.Trim(strings.TrimSpace(req.Config["container"]), "/")
		if container == "" {
			container = "<container>"
		}
		return formatRemoteSpec(base, joinRemotePath(container, root))
	}
	return formatRemoteSpec(base, root)
}

func joinRemotePath(prefix, root string) string {
	if root == "" {
		return prefix
	}
	return prefix + "/" + root
}

// cryptExportBaseSection returns the underlying storage section. Cloud
// credentials are never exported; secret keys become commented placeholders.
func cryptExportBaseSection(req CryptExportRequest, mode string) (map[string]string, []string) {
	if mode == CryptExportModeLocal {
		notes := []string{"官方 rclone 本地磁盘后端"}
		if !OfficialRcloneSupports(req.Driver) {
			notes = append(notes, "官方 rclone 未内置此网盘驱动，请先用网盘客户端或网页下载加密目录")
		}
		return map[string]string{"type": "local"}, notes
	}

	rcloneType, _ := officialRcloneType(req.Driver)
	cfg := req.Config
	get := func(key string) string { return strings.TrimSpace(cfg[key]) }
	vals := map[string]string{"type": rcloneType}
	copyKeys := func(keys ...string) {
		for _, k := range keys {
			if v := get(k); v != "" && !isMaskedValue(v) {
				vals[k] = v
			}
		}
	}
	notes := []string{"导出不含网盘账号凭证，请按下方注释补全后再使用"}
	placeholder := func(key, hint string) {
		notes = append(notes, fmt.Sprintf("%s = <%s>", key, hint))
	}

	switch req.Driver {
	case DriverWebDAV:
		url := get("url")
		if IsNutstoreWebDAV(req.Driver, cfg["vendor"]) {
			if url == "" {
				url = nutstoreDAVURL
			}
			notes = append(notes, "坚果云大目录分页列举在官方 rclone 中可能不完整，建议下载后用离线模式解密")
		}
		if url != "" {
			vals["url"] = url
		}
		vals["vendor"] = normalizeWebDAVVendor(cfg["vendor"])
		if vals["vendor"] == "nutstore" {
			vals["vendor"] = "other"
		}
		copyKeys("user")
		placeholder("pass", "用 rclone obscure 生成的 WebDAV 密码")
	case DriverSFTP:
		copyKeys("host", "port", "user")
		placeholder("pass", "用 rclone obscure 生成的 SSH 密码")
		placeholder("key_file", "或改用私钥文件路径")
	case DriverSMB:
		copyKeys("host", "port", "user", "domain")
		placeholder("pass", "用 rclone obscure 生成的 SMB 密码")
	case DriverS3:
		vals["provider"] = officialS3ProviderName(cfg["provider"], cfg["endpoint"])
		copyKeys("endpoint", "region", "access_key_id", "force_path_style", "list_version", "disable_http2")
		placeholder("secret_access_key", "你的 Secret Access Key")
	case DriverOneDrive:
		copyKeys("region", "drive_id", "drive_type")
		placeholder("token", `运行 rclone authorize "onedrive" 获取的 Token JSON`)
	case DriverGDrive:
		vals["scope"] = "drive"
		copyKeys("root_folder_id", "team_drive")
		placeholder("token", `运行 rclone authorize "drive" 获取的 Token JSON`)
	case DriverDropbox:
		placeholder("token", `运行 rclone authorize "dropbox" 获取的 Token JSON`)
	case DriverPCloud:
		copyKeys("hostname")
		placeholder("token", `运行 rclone authorize "pcloud" 获取的 Token JSON`)
	case DriverMega:
		copyKeys("user")
		placeholder("pass", "用 rclone obscure 生成的 MEGA 密码")
	case DriverICloudDrive:
		copyKeys("apple_id")
		notes = append(notes, "iCloud 需运行 rclone config reconnect 完成双重认证")
	case DriverBox:
		copyKeys("root_folder_id", "box_sub_type", "impersonate", "owned_by")
		placeholder("config_credentials", "Box App config.json 内容，或改用 token")
		placeholder("token", `运行 rclone authorize "box" 获取的 Token JSON`)
	case DriverAzureBlob:
		copyKeys("account", "endpoint", "tenant", "client_id", "chunk_size", "upload_concurrency", "directory_markers")
		placeholder("key", "Storage Account Key")
		placeholder("sas_url", "容器级或账户级 SAS URL")
		placeholder("connection_string", "Azure Storage Connection String")
		placeholder("client_secret", "Entra Client Secret")
	case DriverSeafile:
		copyKeys("url", "user", "library", "create_library")
		placeholder("auth_token", "Seafile 账号 auth_token")
		placeholder("library_key", "加密资料库密码（用 rclone obscure 生成）")
	}
	return vals, notes
}

// officialS3ProviderName maps OpenSync S3 presets to the provider names
// understood by official rclone. Providers without an official rclone flavor
// are exported as Other.
func officialS3ProviderName(rawProvider, rawEndpoint string) string {
	provider := NormalizeS3Provider(rawProvider)
	if provider == "" {
		if strings.TrimSpace(rawEndpoint) == "" {
			provider = "AWS"
		} else {
			provider = "Other"
		}
	}
	switch provider {
	case "AWS", "Cloudflare", "Minio", "Alibaba", "TencentCOS", "Backblaze",
		"Ceph", "SeaweedFS", "HuaweiOBS", "Other":
		return provider
	default:
		return "Other"
	}
}

func isMaskedValue(v string) bool {
	return v == "[REDACTED]" || strings.Trim(v, "*") == ""
}

func validConfKey(k string) bool {
	if k == "" {
		return false
	}
	for _, r := range k {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

var confValueReplacer = strings.NewReplacer("\r", "", "\n", "")

// writeConfSection writes an INI section. Section keys come from fixed
// whitelists; values are flattened to a single line so user-controlled text
// cannot inject extra keys or sections.
func writeConfSection(b *strings.Builder, name string, values map[string]string, notes []string) {
	for _, note := range notes {
		b.WriteString("# ")
		b.WriteString(oneLine(note))
		b.WriteByte('\n')
	}
	b.WriteByte('[')
	b.WriteString(name)
	b.WriteString("]\n")
	keys := make([]string, 0, len(values))
	for k := range values {
		if k != "type" && validConfKey(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	keys = append([]string{"type"}, keys...)
	for _, k := range keys {
		v, ok := values[k]
		if !ok {
			continue
		}
		b.WriteString(k)
		b.WriteString(" = ")
		b.WriteString(confValueReplacer.Replace(v))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
}
