package api

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

var diagnosticLogLevel = regexp.MustCompile(`^time=\S+ level=(DEBUG|INFO|WARN|ERROR)(?: |$)`)

// Retain structured diagnostics and omit arbitrary provider text, filter rules,
// configuration maps, and log messages, which can contain unlabeled secrets.
func shareDiagnostics(system map[string]any, fnosInfo fnos.EnvSnapshot, db *store.DBStats, settings *config.AppSettings,
	remotes []store.Remote, tasks []store.SyncTask, runs []store.SyncRun, conflicts []store.ConflictRecord, logs []store.TransferLog, tail string) string {
	aliases := make(map[string]string)
	alias := func(kind, value string) string {
		if value == "" {
			return ""
		}
		key := kind + "\x00" + value
		if aliases[key] == "" {
			aliases[key] = fmt.Sprintf("%s-%d", kind, len(aliases)+1)
		}
		return aliases[key]
	}
	pathAlias := func(value string) string {
		if value == "" {
			return ""
		}
		return alias("path", filepath.ToSlash(filepath.Clean(value)))
	}
	hidden := func(value string) string {
		if value != "" {
			return "[已隐藏]"
		}
		return ""
	}
	fnosInfo.AppName, fnosInfo.RunUsername, fnosInfo.AccessiblePathsRaw = "", "", ""
	fnosInfo.AppDest, fnosInfo.PkgVar, fnosInfo.PkgEtc = pathAlias(fnosInfo.AppDest), pathAlias(fnosInfo.PkgVar), pathAlias(fnosInfo.PkgEtc)
	for i := range fnosInfo.AuthorizedRoots {
		fnosInfo.AuthorizedRoots[i] = pathAlias(fnosInfo.AuthorizedRoots[i])
	}
	db.Path = pathAlias(db.Path)
	system["fnos"], system["db"] = fnosInfo, *db
	settings.ProxyURL = hidden(settings.ProxyURL)
	settings.CategoryExtensions = nil
	for i := range remotes {
		r := &remotes[i]
		r.ID, r.Name = alias("remote", r.ID), alias("connection", r.Name)
		r.Config, r.CryptConfig = nil, nil
		r.ProxyURL, r.LastError = hidden(r.ProxyURL), hidden(r.LastError)
	}
	for i := range tasks {
		t := &tasks[i]
		t.ID, t.RemoteID = alias("task", t.ID), alias("remote", t.RemoteID)
		t.LocalPath, t.RemotePath = pathAlias(t.LocalPath), pathAlias(t.RemotePath)
		t.IgnoreRules, t.LastError = nil, hidden(t.LastError)
	}
	for i := range runs {
		r := &runs[i]
		r.ID, r.TaskID = alias("run", r.ID), alias("task", r.TaskID)
		r.ErrorSummary, r.LocalScanReason = hidden(r.ErrorSummary), hidden(r.LocalScanReason)
	}
	for i := range conflicts {
		c := &conflicts[i]
		c.ID, c.TaskID, c.RunID = alias("conflict", c.ID), alias("task", c.TaskID), alias("run", c.RunID)
		c.RelPath, c.ConflictCopyPath = pathAlias(c.RelPath), pathAlias(c.ConflictCopyPath)
		c.LocalMetaJSON, c.RemoteMetaJSON = "{}", "{}"
		c.Reason, c.Suggestion = hidden(c.Reason), hidden(c.Suggestion)
	}
	for i := range logs {
		l := &logs[i]
		l.TaskID, l.RunID = alias("task", l.TaskID), alias("run", l.RunID)
		l.RelPath, l.TargetPath, l.ErrorMsg = pathAlias(l.RelPath), pathAlias(l.TargetPath), hidden(l.ErrorMsg)
	}
	counts := make(map[string]int)
	for line := range strings.SplitSeq(tail, "\n") {
		if match := diagnosticLogLevel.FindStringSubmatch(line); match != nil {
			counts[match[1]]++
		}
	}
	return fmt.Sprintf("分享模式日志级别统计\nDEBUG %d\nINFO %d\nWARN %d\nERROR %d\n", counts["DEBUG"], counts["INFO"], counts["WARN"], counts["ERROR"])
}
