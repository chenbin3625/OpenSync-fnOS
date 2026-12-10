package store

import (
	"context"
	"slices"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
)

func TestTaskExcludedCategoriesPersistAndResetScanState(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-cat", "task-cat")

	task, err := st.GetTask(ctx, "task-cat")
	if err != nil {
		t.Fatal(err)
	}
	if task.ExcludedCategories == nil || len(task.ExcludedCategories) != 0 {
		t.Fatalf("default excluded categories = %#v, want empty slice", task.ExcludedCategories)
	}
	if err := st.UpdateTaskCursor(ctx, "task-cat", "cursor-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.BatchUpdateBaseline(ctx, "task-cat", []TreeBaselineRow{{RelPath: "a.mp4", EntryType: "file"}}, nil); err != nil {
		t.Fatal(err)
	}

	task.ExcludedCategories = []string{"video", "image", "video"}
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	rt, err := st.GetTaskRuntime(ctx, "task-cat")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rt.Task.ExcludedCategories, []string{"image", "video"}) {
		t.Fatalf("excluded categories = %v", rt.Task.ExcludedCategories)
	}
	if rt.RemoteCursor != "" {
		t.Fatalf("cursor not reset after category change: %q", rt.RemoteCursor)
	}
	base, err := st.LoadBaseline(ctx, "task-cat")
	if err != nil || len(base) != 1 {
		t.Fatalf("baseline must be kept so hidden files are not re-transferred: %v err=%v", base, err)
	}
	tasks, err := st.ListTasks(ctx)
	if err != nil || len(tasks) != 1 || !slices.Equal(tasks[0].ExcludedCategories, []string{"image", "video"}) {
		t.Fatalf("ListTasks categories = %+v err=%v", tasks, err)
	}

	task.ExcludedCategories = []string{"music"}
	if err := st.UpdateTask(ctx, task); err == nil {
		t.Fatalf("unknown category accepted")
	}
}

func TestSaveSettingsAndResetTasks(t *testing.T) {
	ctx := context.Background()
	st, cipher := openTestStore(t)
	seedRemoteAndTask(t, st, cipher, "remote-set", "task-set")
	if err := st.UpdateTaskCursor(ctx, "task-set", "cursor-1"); err != nil {
		t.Fatal(err)
	}

	settings := config.DefaultAppSettings()
	settings.CategoryExtensions = map[string][]string{"video": {"ts"}, "bogus": {"x"}}
	if err := st.SaveSettingsAndResetTasks(ctx, settings, []string{"task-set", "missing"}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.CategoryExtensions) != 1 || !slices.Equal(got.CategoryExtensions["video"], []string{"ts"}) {
		t.Fatalf("category extensions = %v", got.CategoryExtensions)
	}
	rt, err := st.GetTaskRuntime(ctx, "task-set")
	if err != nil || rt.RemoteCursor != "" {
		t.Fatalf("task scan state not reset: cursor=%q err=%v", rt.RemoteCursor, err)
	}
}
