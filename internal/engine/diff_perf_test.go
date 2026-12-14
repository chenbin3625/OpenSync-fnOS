package engine

import (
	"fmt"
	"testing"
)

func BenchmarkComputeDiffSameLevelDirectoryDeletes(b *testing.B) {
	for _, count := range []int{1000, 4000, 8000} {
		baseline := make(map[string]BaselineEntry, count)
		remote := make(map[string]RemoteEntry, count)
		for i := 0; i < count; i++ {
			name := fmt.Sprintf("dir-%05d", i)
			baseline[name] = BaselineEntry{RelPath: name, EntryType: EntryDir, RemoteID: name}
			remote[name] = RemoteEntry{RelPath: name, EntryType: EntryDir, RemoteID: name}
		}
		for _, caseInsensitive := range []bool{false, true} {
			b.Run(fmt.Sprintf("dirs_%d/case_insensitive=%t", count, caseInsensitive), func(b *testing.B) {
				opts := defaultTestOpts()
				opts.Caps.CaseInsensitive = caseInsensitive
				opts.BypassMassDeleteGuard = true
				b.ReportAllocs()
				for b.Loop() {
					res := ComputeDiff(baseline, nil, remote, opts)
					if len(res.Actions) != count {
						b.Fatalf("got %d actions for %d deleted directories", len(res.Actions), count)
					}
				}
			})
		}
	}
}
