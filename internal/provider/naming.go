package provider

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// NamingRules describes the file-name constraints of one storage driver.
//
// Rules are used by the sync engine before it writes anything to a remote, so
// a name that the cloud will reject can be skipped with a readable report
// instead of failing halfway through a run.
//
// Official sources for the drivers with documented restrictions:
//   - OneDrive: https://support.microsoft.com/en-us/office/invalid-file-names-and-file-types-in-onedrive-and-sharepoint-64883a5d-228e-48f5-b3d2-eb39e07630fa
//     Invalid characters: " * : < > ? / \ |. Names can't start/end with a
//     space; reserved device names, .lock, desktop.ini, names starting with
//     ~$ and names containing _vti_ are rejected. Microsoft also states the
//     encoded file path (including file name) must not exceed 400 characters
//     and a single name must not exceed 255 characters.
//   - Google Drive: https://developers.google.com/drive/api/reference/rest/v3/files
//     The Drive v3 API does not publish a forbidden-character table. The only
//     character that cannot be part of a name is '/' (it is the path
//     separator), so other printable characters are accepted. The 255
//     character ceiling is the boundary enforced by Drive for desktop and the
//     local sync clients; we apply it proactively to avoid a name that the
//     API accepts but the client cannot materialise.
//   - WebDAV: https://www.rfc-editor.org/rfc/rfc4918
//     RFC 4918 leaves name legality to the URI namespace/backing filesystem.
//     The conservative profile below matches the Windows-backed servers
//     (IIS/SMB/SharePoint gateways) most NAS WebDAV mounts rely on.
//   - S3: https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-keys.html
//     Any UTF-8 character is legal; an object key may not exceed 1024 bytes
//     and period-only path segments ("."/"..") should be avoided.
//   - 123云盘: https://123yunpan.yuque.com/org-wiki-123yunpan-muaork/cr6ced/de0et33ct3uhdfqs
//     Upload docs: name must be shorter than 256 characters and may not
//     contain " \ / : * ? | > <.
//   - 夸克/UC: the open-platform API docs are not publicly indexed. The
//     provider itself only accepts names without / and \ (see
//     internal/provider/quark/client.go isSafeEntryName). We additionally
//     apply the common Windows-interoperability set that the Quark client
//     reports as "文件名包含特殊符号", keeping the precheck conservative.
type NamingRules struct {
	Driver DriverType

	// InvalidChars lists runes that may not appear in a path component.
	InvalidChars string
	// ControlChars rejects C0/C1 control characters.
	ControlChars bool
	// LeadingSpaceDisallowed rejects names beginning with a space.
	LeadingSpaceDisallowed bool
	// TrailingSpaceDisallowed rejects names ending with a space.
	TrailingSpaceDisallowed bool
	// TrailingPeriodDisallowed rejects names ending with a period.
	TrailingPeriodDisallowed bool
	// AllSpaceDisallowed rejects names made up entirely of spaces.
	AllSpaceDisallowed bool
	// ReservedNames are rejected case-insensitively as the full component.
	ReservedNames []string
	// ReservedBaseNames are rejected case-insensitively when they equal the
	// component before the first dot (Windows device-name semantics).
	ReservedBaseNames []string
	// ForbiddenSubstrings are rejected case-insensitively anywhere in a name.
	ForbiddenSubstrings []string
	// ForbiddenPrefixes are rejected case-insensitively as a name prefix.
	ForbiddenPrefixes []string

	// MaxComponentRunes limits one path component. Zero means unlimited.
	MaxComponentRunes int
	// MaxPathRunes limits the whole target path in characters. Zero means unlimited.
	MaxPathRunes int
	// MaxPathBytes limits the whole target path in UTF-8 bytes. Zero means unlimited.
	MaxPathBytes int
	// ForbidPeriodOnlySegments rejects "." and ".." path segments.
	ForbidPeriodOnlySegments bool
	// CaseInsensitive reports whether two names differing only by case collide.
	CaseInsensitive bool

	// Source is a human-readable reference for the rules above.
	Source string
}

// NamingViolation is one reason a path component or full path cannot be
// represented on a driver. Reason is already user-facing (Chinese) so API and
// log output can be rendered without a second translation table.
type NamingViolation struct {
	Kind      string `json:"kind"`
	Component string `json:"component"`
	Reason    string `json:"reason"`
}

const (
	windowsInvalidNameChars  = `\/:*?"<>|`
	oneDriveInvalidNameChars = `"*:<>?\/|`
	unixInvalidNameChars     = `/\`
)

var (
	windowsReservedBaseNames = []string{
		"CON", "PRN", "AUX", "NUL",
		"COM0", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT0", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
	}
	oneDriveReservedNames       = []string{".lock", "desktop.ini"}
	oneDriveForbiddenSubstrings = []string{"_vti_"}
	oneDriveForbiddenPrefixes   = []string{"~$"}
)

func asciiLowerIfNeeded(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			return strings.ToLower(s)
		}
	}
	return s
}

// NamingRulesFor returns the naming rules for driver. Every recognized driver
// has an entry; unknown drivers fall back to a minimal POSIX-safe profile.
func NamingRulesFor(driver DriverType) NamingRules {
	switch driver {
	case DriverOneDrive:
		return NamingRules{
			Driver:                   driver,
			InvalidChars:             oneDriveInvalidNameChars,
			ControlChars:             true,
			LeadingSpaceDisallowed:   true,
			TrailingSpaceDisallowed:  true,
			TrailingPeriodDisallowed: true,
			ReservedNames:            oneDriveReservedNames,
			ReservedBaseNames:        windowsReservedBaseNames,
			ForbiddenSubstrings:      oneDriveForbiddenSubstrings,
			ForbiddenPrefixes:        oneDriveForbiddenPrefixes,
			MaxComponentRunes:        255,
			MaxPathRunes:             400,
			CaseInsensitive:          true,
			Source:                   "Microsoft OneDrive/SharePoint 命名限制（官方文档）",
		}
	case DriverGDrive:
		return NamingRules{
			Driver:            driver,
			InvalidChars:      "/",
			ControlChars:      true,
			MaxComponentRunes: 255,
			CaseInsensitive:   false,
			Source:            "Google Drive API v3 files.name（/ 为路径分隔符；255 字符为客户端同步边界）",
		}
	case DriverWebDAV:
		return NamingRules{
			Driver:                   driver,
			InvalidChars:             windowsInvalidNameChars,
			ControlChars:             true,
			TrailingSpaceDisallowed:  true,
			TrailingPeriodDisallowed: true,
			ReservedBaseNames:        windowsReservedBaseNames,
			MaxComponentRunes:        255,
			CaseInsensitive:          false,
			Source:                   "RFC 4918 + Windows 兼容 WebDAV 服务端保守规则",
		}
	case DriverS3:
		return NamingRules{
			Driver:                   driver,
			ControlChars:             true,
			MaxPathBytes:             1024,
			ForbidPeriodOnlySegments: true,
			CaseInsensitive:          false,
			Source:                   "AWS S3 Object key naming guidelines（任意 UTF-8，key ≤ 1024 字节）",
		}
	case DriverBox:
		return NamingRules{
			Driver:                  driver,
			InvalidChars:            `\/`,
			ControlChars:            true,
			TrailingSpaceDisallowed: true,
			MaxComponentRunes:       255,
			CaseInsensitive:         true,
			Source:                  "Box 命名限制（/ 与 \\ 不可用，名称 ≤255 字符，大小写不敏感）",
		}
	case DriverAzureBlob:
		return NamingRules{
			Driver:                   driver,
			ControlChars:             true,
			MaxPathRunes:             1024,
			ForbidPeriodOnlySegments: true,
			CaseInsensitive:          false,
			Source:                   "Azure Blob 命名规则（任意 UTF-8，blob 名称 ≤1024 字符）",
		}
	case DriverPan123:
		return NamingRules{
			Driver:             driver,
			InvalidChars:       `"\/:*?|><`,
			ControlChars:       true,
			AllSpaceDisallowed: true,
			MaxComponentRunes:  255,
			CaseInsensitive:    false,
			Source:             "123云盘开放平台上传文档（名称 <256 字符）",
		}
	case DriverQuark, DriverUC:
		return NamingRules{
			Driver:            driver,
			InvalidChars:      windowsInvalidNameChars,
			ControlChars:      true,
			MaxComponentRunes: 255,
			CaseInsensitive:   false,
			Source:            "夸克/UC 开放平台未公开字符清单；按客户端实测特殊符号与通用 Windows 兼容规则保守处理",
		}
	case DriverSMB:
		return NamingRules{
			Driver:                   driver,
			InvalidChars:             windowsInvalidNameChars,
			ControlChars:             true,
			LeadingSpaceDisallowed:   true,
			TrailingSpaceDisallowed:  true,
			TrailingPeriodDisallowed: true,
			ReservedBaseNames:        windowsReservedBaseNames,
			MaxComponentRunes:        255,
			CaseInsensitive:          true,
			Source:                   "SMB/NTFS 命名规则",
		}
	case DriverDropbox, DriverMega, DriverICloudDrive:
		return NamingRules{
			Driver:            driver,
			InvalidChars:      "/",
			ControlChars:      true,
			MaxComponentRunes: 255,
			CaseInsensitive:   true,
			Source:            "云盘通用规则（/ 为路径分隔符，名称 ≤255 字符，大小写不敏感）",
		}
	case DriverSFTP, DriverPCloud, DriverSeafile:
		return NamingRules{
			Driver:            driver,
			InvalidChars:      unixInvalidNameChars,
			ControlChars:      true,
			MaxComponentRunes: 255,
			CaseInsensitive:   false,
			Source:            "POSIX 文件系统命名规则",
		}
	case DriverCloud189, DriverCloud139, DriverWopan, DriverPan115,
		DriverAliyunDrive, DriverBaiduPan, DriverCtFile, DriverHuaweiDrive,
		DriverWPS, DriverXunlei, DriverGuangYaPan, DriverPikPak:
		return NamingRules{
			Driver:            driver,
			InvalidChars:      windowsInvalidNameChars,
			ControlChars:      true,
			MaxComponentRunes: 255,
			CaseInsensitive:   false,
			Source:            "国内网盘通用命名规则（Windows 保留字符集合）",
		}
	default:
		return NamingRules{
			Driver:            driver,
			InvalidChars:      unixInvalidNameChars,
			ControlChars:      true,
			MaxComponentRunes: 255,
			CaseInsensitive:   false,
			Source:            "通用 POSIX 命名规则",
		}
	}
}

// ValidateComponent checks one file or folder name and returns the first
// violation, or nil when the name is representable on the driver.
func (r NamingRules) ValidateComponent(name string) *NamingViolation {
	if name == "" || name == "." || name == ".." {
		return &NamingViolation{
			Kind:      "invalid_name",
			Component: name,
			Reason:    fmt.Sprintf("文件名 %q 为无效名称", name),
		}
	}
	if r.ControlChars || r.InvalidChars != "" {
		for _, ch := range name {
			if r.ControlChars && (ch < 0x20 || ch == 0x7f) {
				return &NamingViolation{
					Kind:      "control_char",
					Component: name,
					Reason:    fmt.Sprintf("文件名 %q 包含控制字符 U+%04X", name, ch),
				}
			}
			if r.InvalidChars != "" && strings.ContainsRune(r.InvalidChars, ch) {
				return &NamingViolation{
					Kind:      "invalid_char",
					Component: name,
					Reason:    fmt.Sprintf("文件名 %q 包含云盘不支持的字符 %q", name, ch),
				}
			}
		}
	}
	if r.LeadingSpaceDisallowed && strings.HasPrefix(name, " ") {
		return &NamingViolation{
			Kind:      "leading_space",
			Component: name,
			Reason:    fmt.Sprintf("文件名 %q 不能以空格开头", name),
		}
	}
	if r.TrailingSpaceDisallowed && strings.HasSuffix(name, " ") {
		return &NamingViolation{
			Kind:      "trailing_space",
			Component: name,
			Reason:    fmt.Sprintf("文件名 %q 不能以空格结尾", name),
		}
	}
	if r.TrailingPeriodDisallowed && strings.HasSuffix(name, ".") {
		return &NamingViolation{
			Kind:      "trailing_period",
			Component: name,
			Reason:    fmt.Sprintf("文件名 %q 不能以句点结尾", name),
		}
	}
	if r.AllSpaceDisallowed && strings.TrimSpace(name) == "" {
		return &NamingViolation{
			Kind:      "all_spaces",
			Component: name,
			Reason:    "文件名不能全部为空格",
		}
	}
	if len(r.ReservedNames) > 0 || len(r.ForbiddenSubstrings) > 0 || len(r.ForbiddenPrefixes) > 0 {
		lower := strings.ToLower(name)
		for _, reserved := range r.ReservedNames {
			if lower == asciiLowerIfNeeded(reserved) {
				return &NamingViolation{
					Kind:      "reserved_name",
					Component: name,
					Reason:    fmt.Sprintf("文件名 %q 是云盘保留名称", name),
				}
			}
		}
		for _, sub := range r.ForbiddenSubstrings {
			if strings.Contains(lower, asciiLowerIfNeeded(sub)) {
				return &NamingViolation{
					Kind:      "reserved_name",
					Component: name,
					Reason:    fmt.Sprintf("文件名 %q 包含云盘保留字符串 %q", name, sub),
				}
			}
		}
		for _, prefix := range r.ForbiddenPrefixes {
			if strings.HasPrefix(lower, asciiLowerIfNeeded(prefix)) {
				return &NamingViolation{
					Kind:      "reserved_name",
					Component: name,
					Reason:    fmt.Sprintf("文件名 %q 不能以 %q 开头", name, prefix),
				}
			}
		}
	}
	if len(r.ReservedBaseNames) > 0 {
		base := name
		if dot := strings.IndexByte(base, '.'); dot >= 0 {
			base = base[:dot]
		}
		isWindowsList := len(r.ReservedBaseNames) == len(windowsReservedBaseNames) && r.ReservedBaseNames[0] == windowsReservedBaseNames[0]
		if !isWindowsList || len(base) == 3 || len(base) == 4 {
			for _, reserved := range r.ReservedBaseNames {
				if len(base) == len(reserved) && strings.EqualFold(base, reserved) {
					return &NamingViolation{
						Kind:      "reserved_name",
						Component: name,
						Reason:    fmt.Sprintf("文件名 %q 使用了云盘保留名称 %q", name, reserved),
					}
				}
			}
		}
	}
	if r.MaxComponentRunes > 0 && len(name) > r.MaxComponentRunes {
		if count := utf8.RuneCountInString(name); count > r.MaxComponentRunes {
			return &NamingViolation{
				Kind:      "name_too_long",
				Component: name,
				Reason:    fmt.Sprintf("文件名长度 %d 个字符，超过云盘上限 %d", count, r.MaxComponentRunes),
			}
		}
	}
	return nil
}

// ValidatePath checks every component of relPath plus the whole-path length
// limits. remoteRoot is prepended for length accounting so a task bound to a
// deep remote directory is judged by its real target path.
func (r NamingRules) ValidatePath(remoteRoot, relPath string) []NamingViolation {
	cleanRel := strings.Trim(relPath, "/")
	var violations []NamingViolation
	for rest := cleanRel; rest != ""; {
		var segment string
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			segment, rest = rest[:slash], rest[slash+1:]
		} else {
			segment, rest = rest, ""
		}
		if r.ForbidPeriodOnlySegments && (segment == "." || segment == "..") {
			violations = append(violations, NamingViolation{
				Kind:      "period_segment",
				Component: segment,
				Reason:    "路径包含 . 或 .. 目录段",
			})
			continue
		}
		if v := r.ValidateComponent(segment); v != nil {
			violations = append(violations, *v)
		}
	}
	if r.MaxPathRunes > 0 || r.MaxPathBytes > 0 {
		cleanRoot := strings.Trim(remoteRoot, "/")
		fullLen := len(cleanRoot) + len(cleanRel)
		if cleanRoot != "" && cleanRel != "" {
			fullLen++
		}
		buildFull := func() string {
			if cleanRoot == "" {
				return cleanRel
			}
			if cleanRel == "" {
				return cleanRoot
			}
			return cleanRoot + "/" + cleanRel
		}
		if r.MaxPathRunes > 0 && fullLen > r.MaxPathRunes {
			count := utf8.RuneCountInString(cleanRoot) + utf8.RuneCountInString(cleanRel)
			if cleanRoot != "" && cleanRel != "" {
				count++
			}
			if count > r.MaxPathRunes {
				violations = append(violations, NamingViolation{
					Kind:      "path_too_long",
					Component: buildFull(),
					Reason:    fmt.Sprintf("路径长度 %d 个字符，超过云盘上限 %d", count, r.MaxPathRunes),
				})
			}
		}
		if r.MaxPathBytes > 0 && fullLen > r.MaxPathBytes {
			violations = append(violations, NamingViolation{
				Kind:      "path_too_long",
				Component: buildFull(),
				Reason:    fmt.Sprintf("路径长度 %d 字节，超过云盘上限 %d 字节", fullLen, r.MaxPathBytes),
			})
		}
	}
	return violations
}
