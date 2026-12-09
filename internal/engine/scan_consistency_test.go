package engine

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

type changingHashContext struct {
	context.Context
	calls  int
	change func()
}

func (ctx *changingHashContext) Err() error {
	ctx.calls++
	if ctx.calls == 4 {
		ctx.change()
	}
	return ctx.Context.Err()
}

func TestScanLocalLazyHashRejectsConcurrentChange(t *testing.T) {
	root := t.TempDir()
	name := writeLocalFile(t, root, "changing.txt", "before")
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &changingHashContext{Context: t.Context(), change: func() {
		if err := os.WriteFile(name, []byte("after!"), 0o600); err != nil {
			t.Fatal(err)
		}
		changedTime := info.ModTime().Add(time.Hour)
		if err := os.Chtimes(name, changedTime, changedTime); err != nil {
			t.Fatal(err)
		}
	}}
	baseline := map[string]BaselineEntry{
		"changing.txt": {EntryType: EntryFile, Size: info.Size(), LocalModTimeNs: info.ModTime().Add(-time.Hour).UnixNano()},
	}
	entries, err := ScanLocal(ctx, root, nil, baseline, provider.HashMD5)
	if err != nil {
		t.Fatal(err)
	}
	if ctx.calls < 4 {
		t.Fatal("file mutation was not exercised")
	}
	if entry := entries["changing.txt"]; entry.Hash != "" || entry.HashAlgo != "" {
		t.Fatalf("changed content hash attached to stale snapshot: %+v", entry)
	}
}

func TestDefaultIgnoreRulesSkipNASAndDownloaderTemporaryDirectories(t *testing.T) {
	matcher := NewIgnoreMatcher(DefaultIgnoreRules())
	for _, path := range []string{".@#local/file.mov", "photos/.@#local/file.mov", ".xdl-tmp/part", "downloads/.xdl-tmp/part"} {
		if !matcher.Match(path, false) {
			t.Errorf("temporary path is not ignored: %s", path)
		}
	}
	for _, path := range []string{"database.db", "database.db-wal", "logs/app.log", ".@#local", ".xdl-tmp", "photos/original.mov"} {
		if matcher.Match(path, false) {
			t.Errorf("ordinary file is ignored: %s", path)
		}
	}
}

func TestDefaultTemporaryIgnoresPreserveExistingBaseline(t *testing.T) {
	for _, name := range []string{"photos/.@#local/part", "downloads/.xdl-tmp/part"} {
		for _, sides := range []struct {
			name   string
			local  bool
			remote bool
		}{
			{name: "both absent"},
			{name: "only local", local: true},
			{name: "only remote", remote: true},
			{name: "both present", local: true, remote: true},
		} {
			t.Run(name+"/"+sides.name, func(t *testing.T) {
				baseline := map[string]BaselineEntry{name: baseFile(name, 10, 100, "old", 1, "remote")}
				local := make(map[string]LocalEntry)
				remote := make(map[string]RemoteEntry)
				if sides.local {
					local[name] = locFile(name, 20, 200, "changed", 1)
				}
				if sides.remote {
					remote[name] = remFile(name, 30, 300, "other", "remote")
				}
				result := ComputeDiff(baseline, local, remote, defaultTestOpts())
				if len(result.Actions)+len(result.Conflicts)+len(result.BaselineDeletes)+len(result.BaselineUpdates) != 0 {
					t.Fatalf("ignored temporary path changed data or baseline: %+v", result)
				}
			})
		}
	}
}
