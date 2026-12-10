package engine

import (
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestBuildAuditItemDetectsMismatchAndUnverifiable(t *testing.T) {
	base := baseFile("docs/report.txt", 4, 100, "base-hash", 1, "rid-1")
	local := &auditLocalEntry{
		RelPath:  base.RelPath,
		Size:     4,
		HashAlgo: provider.HashMD5,
		Hash:     "local-hash",
	}
	remote := remFile(base.RelPath, 4, 100, "remote-hash", "rid-1")

	item := buildAuditItem("audit", "task", base.RelPath, local, remote, base, true, false, FileSizeFilter{})
	if item.Status != AuditItemMismatch {
		t.Fatalf("mismatch status = %q, want %q", item.Status, AuditItemMismatch)
	}

	local.Hash = base.LocalHash
	remote.Hash = base.RemoteHash
	item = buildAuditItem("audit", "task", base.RelPath, local, remote, base, true, false, FileSizeFilter{})
	if item.Status != AuditItemMatch {
		t.Fatalf("match status = %q, want %q", item.Status, AuditItemMatch)
	}

	remote.Hash = ""
	remote.ETag = ""
	item = buildAuditItem("audit", "task", base.RelPath, local, remote, base, true, false, FileSizeFilter{})
	if item.Status != AuditItemUnverifiable {
		t.Fatalf("unverifiable status = %q, want %q (%s)", item.Status, AuditItemUnverifiable, item.Reason)
	}
}

func TestStrictHashVerificationRejectsCreateCreateFallback(t *testing.T) {
	local := locFile("same.txt", 4, 100, "", 1)
	remote := remFile("same.txt", 4, 100, "", "")
	local.HashAlgo = ""
	remote.HashAlgo = ""

	opts := defaultTestOpts()
	opts.StrictHashVerification = true
	res := ComputeDiff(nil, map[string]LocalEntry{local.RelPath: local}, map[string]RemoteEntry{remote.RelPath: remote}, opts)
	if len(res.Conflicts) != 1 || len(res.Actions) == 0 {
		t.Fatalf("strict create-create should conflict: actions=%+v conflicts=%+v updates=%+v",
			res.Actions, res.Conflicts, res.BaselineUpdates)
	}

	opts.StrictHashVerification = false
	res = ComputeDiff(nil, map[string]LocalEntry{local.RelPath: local}, map[string]RemoteEntry{remote.RelPath: remote}, opts)
	if len(res.Conflicts) != 0 || len(res.Actions) != 0 || len(res.BaselineUpdates) != 1 {
		t.Fatalf("legacy fallback should converge: actions=%+v conflicts=%+v updates=%+v",
			res.Actions, res.Conflicts, res.BaselineUpdates)
	}
}
