package store

import (
	"context"
	"testing"
)

func TestTaskNormalizeNFCPersistenceAndRawRelPath(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-nfc", "task-nfc")

	task, err := st.GetTask(ctx, "task-nfc")
	if err != nil {
		t.Fatal(err)
	}
	if task.NormalizeNFC {
		t.Fatalf("default normalize_nfc = true, want false")
	}

	if err := st.UpdateTaskCursor(ctx, "task-nfc", "cursor-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.BatchUpdateBaseline(ctx, "task-nfc", []TreeBaselineRow{{
		RelPath:   "caf\u00e9.txt",
		EntryType: "file",
		Size:      4,
	}}, nil); err != nil {
		t.Fatal(err)
	}

	task.NormalizeNFC = true
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	rt, err := st.GetTaskRuntime(ctx, "task-nfc")
	if err != nil {
		t.Fatal(err)
	}
	if !rt.Task.NormalizeNFC {
		t.Fatalf("normalize_nfc after UpdateTask = false, want true")
	}
	if rt.RemoteCursor != "" {
		t.Fatalf("expected UpdateTask toggling normalize_nfc to reset cursor, got %q", rt.RemoteCursor)
	}
	base, err := st.LoadBaseline(ctx, "task-nfc")
	if err != nil || len(base) != 1 {
		t.Fatalf("expected baseline preserved across normalize_nfc toggle, got len=%d err=%v", len(base), err)
	}

	if err := st.ReplaceLocalTree(ctx, "task-nfc", 1, []TreeLocalRow{{
		RelPath:    "caf\u00e9.txt",
		RawRelPath: "cafe\u0301.txt",
		EntryType:  "file",
		Size:       4,
	}}); err != nil {
		t.Fatal(err)
	}
	locTree, err := st.LoadLocalTree(ctx, "task-nfc")
	if err != nil {
		t.Fatal(err)
	}
	if got := locTree["caf\u00e9.txt"].RawRelPath; got != "cafe\u0301.txt" {
		t.Fatalf("local raw_rel_path = %q, want %q", got, "cafe\u0301.txt")
	}

	if err := st.ReplaceRemoteTree(ctx, "task-nfc", 1, []TreeRemoteRow{{
		RelPath:    "dir_\u00e9/caf\u00e9.txt",
		RawRelPath: "dir_e\u0301/cafe\u0301.txt",
		EntryType:  "file",
		Size:       4,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyRemoteDelta(ctx, "task-nfc", 2, []TreeRemoteRow{{
		RelPath:    "dir_\u00e9",
		RawRelPath: "dir_e\u0301",
		EntryType:  "dir",
	}}, nil); err != nil {
		t.Fatal(err)
	}
	remTree, err := st.LoadRemoteTree(ctx, "task-nfc")
	if err != nil {
		t.Fatal(err)
	}
	if got := remTree["dir_\u00e9/caf\u00e9.txt"].RawRelPath; got != "dir_e\u0301/cafe\u0301.txt" {
		t.Fatalf("remote file raw_rel_path = %q", got)
	}
	if got := remTree["dir_\u00e9"].RawRelPath; got != "dir_e\u0301" {
		t.Fatalf("remote dir raw_rel_path = %q", got)
	}
}
