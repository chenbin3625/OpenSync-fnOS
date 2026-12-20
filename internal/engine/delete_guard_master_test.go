package engine

import (
	"fmt"
	"testing"
)

func TestDisableDeleteGuardsBypassesMassDeleteGuard(t *testing.T) {
	base := make(map[string]BaselineEntry, 100)
	remote := make(map[string]RemoteEntry, 100)
	for i := 0; i < 100; i++ {
		p := fmt.Sprintf("f%03d.txt", i)
		h := fmt.Sprintf("h%03d", i)
		rid := fmt.Sprintf("r%03d", i)
		base[p] = baseFile(p, 10, 100, h, uint64(i+1), rid)
		remote[p] = remFile(p, 10, 100, h, rid)
	}
	// All 100 files are missing locally, tripping the 50-file / 50% guard.
	opts := defaultTestOpts()
	opts.MassDeleteMinCount = 50
	opts.MassDeleteThreshold = 0.5
	res := ComputeDiff(base, map[string]LocalEntry{}, remote, opts)
	if !res.CircuitOpen {
		t.Fatal("expected mass delete guard to trip while enabled")
	}
	opts.DisableDeleteGuards = true
	res = ComputeDiff(base, map[string]LocalEntry{}, remote, opts)
	if res.CircuitOpen {
		t.Fatalf("expected master switch to disable mass delete guard, got: %s", res.CircuitReason)
	}
}

func TestDisableDeleteGuardsBypassesMirrorGuards(t *testing.T) {
	opts := defaultTestOpts()
	opts.Mode = ModeMirrorUpload
	opts.MirrorPending = true

	t.Run("first_mirror_pending_delete_and_overwrite", func(t *testing.T) {
		base := map[string]BaselineEntry{"old.txt": baseFile("old.txt", 10, 100, "h-old", 1, "r-old")}
		local := map[string]LocalEntry{"new.txt": locFile("new.txt", 10, 100, "h-new", 2)}
		remote := map[string]RemoteEntry{"old.txt": remFile("old.txt", 10, 100, "h-old", "r-old")}
		res := ComputeDiff(base, local, remote, opts)
		if !res.CircuitOpen {
			t.Fatal("expected first mirror sync guard to trip while enabled")
		}
		opts.DisableDeleteGuards = true
		res = ComputeDiff(base, local, remote, opts)
		if res.CircuitOpen {
			t.Fatalf("expected master switch to disable first mirror guard, got: %s", res.CircuitReason)
		}
	})

	t.Run("empty_mirror_source_delete", func(t *testing.T) {
		opts.MirrorPending = false
		opts.DisableDeleteGuards = false
		base := map[string]BaselineEntry{"old.txt": baseFile("old.txt", 10, 100, "h-old", 1, "r-old")}
		remote := map[string]RemoteEntry{"old.txt": remFile("old.txt", 10, 100, "h-old", "r-old")}
		res := ComputeDiff(base, map[string]LocalEntry{}, remote, opts)
		if !res.CircuitOpen {
			t.Fatal("expected empty mirror source guard to trip while enabled")
		}
		opts.DisableDeleteGuards = true
		res = ComputeDiff(base, map[string]LocalEntry{}, remote, opts)
		if res.CircuitOpen {
			t.Fatalf("expected master switch to disable empty mirror source guard, got: %s", res.CircuitReason)
		}
	})

	t.Run("mirror_exceeding_mass_and_dir_delete_thresholds", func(t *testing.T) {
		base := make(map[string]BaselineEntry, 60)
		local := map[string]LocalEntry{"keep.txt": locFile("keep.txt", 10, 100, "h-keep", 999)}
		remote := make(map[string]RemoteEntry, 61)
		base["keep.txt"] = baseFile("keep.txt", 10, 100, "h-keep", 999, "r-keep")
		remote["keep.txt"] = remFile("keep.txt", 10, 100, "h-keep", "r-keep")
		for i := 0; i < 60; i++ {
			p := fmt.Sprintf("sub/f%03d.txt", i)
			h := fmt.Sprintf("h%03d", i)
			rid := fmt.Sprintf("r%03d", i)
			base[p] = baseFile(p, 10, 100, h, uint64(i+1), rid)
			remote[p] = remFile(p, 10, 100, h, rid)
		}
		mirrorOpts := defaultTestOpts()
		mirrorOpts.Mode = ModeMirrorUpload
		mirrorOpts.MassDeleteMinCount = 50
		mirrorOpts.MassDeleteThreshold = 0.5
		mirrorOpts.DirDeleteMinCount = 10
		mirrorOpts.MirrorPending = false

		res := ComputeDiff(base, local, remote, mirrorOpts)
		if !res.CircuitOpen {
			t.Fatal("expected mirror delete guard to trip when exceeding mass/dir thresholds")
		}

		mirrorOpts.DisableDeleteGuards = true
		res = ComputeDiff(base, local, remote, mirrorOpts)
		if res.CircuitOpen {
			t.Fatalf("expected DisableDeleteGuards to bypass mirror mass/dir guards, got: %s", res.CircuitReason)
		}
	})

	t.Run("mirror_exceeding_only_dir_delete_threshold", func(t *testing.T) {
		base := make(map[string]BaselineEntry, 30)
		local := make(map[string]LocalEntry, 20)
		remote := make(map[string]RemoteEntry, 30)
		for i := 0; i < 20; i++ {
			p := fmt.Sprintf("keep/k%02d.txt", i)
			h := fmt.Sprintf("hk%02d", i)
			rid := fmt.Sprintf("rk%02d", i)
			base[p] = baseFile(p, 10, 100, h, uint64(i+1), rid)
			local[p] = locFile(p, 10, 100, h, uint64(i+1))
			remote[p] = remFile(p, 10, 100, h, rid)
		}
		for i := 0; i < 10; i++ {
			p := fmt.Sprintf("gone/g%02d.txt", i)
			h := fmt.Sprintf("hg%02d", i)
			rid := fmt.Sprintf("rg%02d", i)
			base[p] = baseFile(p, 10, 100, h, uint64(100+i), rid)
			remote[p] = remFile(p, 10, 100, h, rid)
		}
		mirrorOpts := defaultTestOpts()
		mirrorOpts.Mode = ModeMirrorUpload
		mirrorOpts.MassDeleteMinCount = 50
		mirrorOpts.MassDeleteThreshold = 0.5
		mirrorOpts.DirDeleteMinCount = 10
		mirrorOpts.MirrorPending = false

		res := ComputeDiff(base, local, remote, mirrorOpts)
		if !res.CircuitOpen {
			t.Fatal("expected mirror whole-dir delete guard to trip")
		}

		mirrorOpts.DisableDeleteGuards = true
		res = ComputeDiff(base, local, remote, mirrorOpts)
		if res.CircuitOpen {
			t.Fatalf("expected DisableDeleteGuards to bypass mirror dir guard, got: %s", res.CircuitReason)
		}
	})
}
