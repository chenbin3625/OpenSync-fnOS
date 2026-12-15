package store

import (
	"errors"
	"testing"
)

func TestRebindTaskLocalRootRemapsSwappedDevices(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-rebind", "task-rebind")
	if err := s.BindTaskLocalRoot(ctx, task.ID, 57, 257, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.BatchUpdateBaseline(ctx, task.ID, []TreeBaselineRow{
		{RelPath: "a.txt", EntryType: "file", LocalDev: 57, LocalIno: 1000},
		{RelPath: "sub/b.txt", EntryType: "file", LocalDev: 55, LocalIno: 2000},
		{RelPath: "other.txt", EntryType: "file", LocalDev: 99, LocalIno: 3000},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceLocalTree(ctx, task.ID, 1, []TreeLocalRow{
		{RelPath: "a.txt", EntryType: "file", Dev: 57, Ino: 1000},
		{RelPath: "sub/b.txt", EntryType: "file", Dev: 55, Ino: 2000},
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, status string }{{"conf-open", "open"}, {"conf-done", "resolved"}} {
		if _, err := s.writeDB.ExecContext(ctx, `
			INSERT INTO conflicts(id, task_id, run_id, rel_path, conflict_type, resolution_applied,
				local_meta_json, remote_meta_json, status, created_at, file_versions_json)
			VALUES(?, ?, 'run', 'a.txt', 'both_modified', 'keep_both_rename_local', '{"dev":57,"ino":1000,"present":true}', '{}', ?, 1,
				'{"copy":{"local_dev":57,"local_ino":1000},"main":{"local_dev":55,"local_ino":2000}}')`,
			c.id, task.ID, c.status); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.RebindTaskLocalRoot(ctx, task.ID, 257, 57, 55, 0xabc, map[uint64]uint64{57: 55, 55: 57}); err != nil {
		t.Fatal(err)
	}
	rt, err := s.GetTaskRuntime(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rt.LocalRootDev != 55 || rt.LocalRootIno != 257 || rt.LocalRootFsid != 0xabc {
		t.Fatalf("root binding = %d/%d/%x", rt.LocalRootDev, rt.LocalRootIno, rt.LocalRootFsid)
	}
	baseline, err := s.LoadBaseline(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if baseline["a.txt"].LocalDev != 55 || baseline["sub/b.txt"].LocalDev != 57 || baseline["other.txt"].LocalDev != 99 {
		t.Fatalf("baseline devs = %d %d %d", baseline["a.txt"].LocalDev, baseline["sub/b.txt"].LocalDev, baseline["other.txt"].LocalDev)
	}
	var aDev, bDev int64
	if err := s.readDB.QueryRowContext(ctx, `SELECT
		(SELECT dev FROM tree_local WHERE task_id = ? AND rel_path = 'a.txt'),
		(SELECT dev FROM tree_local WHERE task_id = ? AND rel_path = 'sub/b.txt')`, task.ID, task.ID).Scan(&aDev, &bDev); err != nil {
		t.Fatal(err)
	}
	if aDev != 55 || bDev != 57 {
		t.Fatalf("tree_local devs = %d %d", aDev, bDev)
	}
	check := func(id string, wantMeta, wantCopy, wantMain int64) {
		t.Helper()
		var meta, copyDev, mainDev int64
		if err := s.readDB.QueryRowContext(ctx, `SELECT json_extract(local_meta_json, '$.dev'),
			json_extract(file_versions_json, '$.copy.local_dev'), json_extract(file_versions_json, '$.main.local_dev')
			FROM conflicts WHERE id = ?`, id).Scan(&meta, &copyDev, &mainDev); err != nil {
			t.Fatal(err)
		}
		if meta != wantMeta || copyDev != wantCopy || mainDev != wantMain {
			t.Fatalf("conflict %s devs = %d %d %d", id, meta, copyDev, mainDev)
		}
	}
	check("conf-open", 55, 55, 57)
	check("conf-done", 57, 57, 55)

	// Repeating the same migration is a no-op; a different stale binding conflicts.
	if err := s.RebindTaskLocalRoot(ctx, task.ID, 257, 57, 55, 0xabc, map[uint64]uint64{57: 55}); err != nil {
		t.Fatalf("repeat rebind: %v", err)
	}
	if baseline, _ := s.LoadBaseline(ctx, task.ID); baseline["a.txt"].LocalDev != 55 {
		t.Fatalf("repeat rebind remapped again: %d", baseline["a.txt"].LocalDev)
	}
	if err := s.RebindTaskLocalRoot(ctx, task.ID, 257, 40, 41, 0, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale rebind err = %v", err)
	}
}

func TestBindTaskLocalRootBackfillsFsid(t *testing.T) {
	ctx := t.Context()
	s, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, s, cipher, "remote-fsid", "task-fsid")
	if err := s.BindTaskLocalRoot(ctx, task.ID, 57, 257, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.BindTaskLocalRoot(ctx, task.ID, 57, 257, 0x1234); err != nil {
		t.Fatal(err)
	}
	if err := s.BindTaskLocalRoot(ctx, task.ID, 58, 257, 0x1234); !errors.Is(err, ErrConflict) {
		t.Fatalf("rebinding another device err = %v", err)
	}
	rt, err := s.GetTaskRuntime(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rt.LocalRootDev != 57 || rt.LocalRootFsid != 0x1234 {
		t.Fatalf("binding = %d/%x", rt.LocalRootDev, rt.LocalRootFsid)
	}
}
