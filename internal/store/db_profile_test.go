package store

import "testing"

func TestSQLiteMemoryProfileForDeviceSizes(t *testing.T) {
	const gib = int64(1) << 30
	cases := []struct {
		memory     int64
		writeCache int
		readCache  int
		readConns  int
		tempStore  string
	}{
		{0, -8000, -4000, 4, "MEMORY"},
		{2 * gib, -4000, -2000, 2, "FILE"},
		{4 * gib, -8000, -4000, 4, "MEMORY"},
		{16 * gib, -16000, -8000, 4, "MEMORY"},
	}
	for _, tc := range cases {
		writeCache, readCache, readConns, tempStore := sqliteMemoryProfileFor(tc.memory)
		if writeCache != tc.writeCache || readCache != tc.readCache || readConns != tc.readConns || tempStore != tc.tempStore {
			t.Errorf("sqliteMemoryProfileFor(%d) = (%d, %d, %d, %s), want (%d, %d, %d, %s)",
				tc.memory, writeCache, readCache, readConns, tempStore,
				tc.writeCache, tc.readCache, tc.readConns, tc.tempStore)
		}
	}
}
