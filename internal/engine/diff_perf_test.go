package engine

import (
	"fmt"
	"testing"
)

func BenchmarkComputeDiffSameLevelDirectoryDeletes(b *testing.B) {
	for _, count := range []int{1000, 4000, 8000} {
		b.Run(fmt.Sprintf("dirs_%d", count), func(b *testing.B) {
			baseline := make(map[string]BaselineEntry, count)
			remote := make(map[string]RemoteEntry, count)
			for i := 0; i < count; i++ {
				name := fmt.Sprintf("dir-%05d", i)
				baseline[name] = BaselineEntry{RelPath: name, EntryType: EntryDir, RemoteID: name}
				remote[name] = RemoteEntry{RelPath: name, EntryType: EntryDir, RemoteID: name}
			}
			opts := defaultTestOpts()
			opts.BypassMassDeleteGuard = true
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res := ComputeDiff(baseline, nil, remote, opts)
				if len(res.Actions) != count {
					b.Fatalf("got %d actions for %d deleted directories", len(res.Actions), count)
				}
			}
		})
	}
}
