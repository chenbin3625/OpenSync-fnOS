package engine

import "testing"

func TestRemoteRunQueueOrdersByPriorityThenFIFO(t *testing.T) {
	queue := &remoteRunQueue{}
	for _, tc := range []struct {
		id       string
		priority string
	}{
		{"medium-1", "medium"},
		{"low-1", "low"},
		{"high-1", "high"},
		{"medium-2", "medium"},
		{"high-2", "high"},
	} {
		enqueueRemoteRunLocked(queue, &taskRuntime{spec: TaskSpec{ID: tc.id, Priority: tc.priority}})
	}
	want := []string{"high-1", "high-2", "medium-1", "medium-2", "low-1"}
	for i, id := range want {
		if queue.waiting[i].spec.ID != id {
			t.Fatalf("queue[%d] = %s, want %s", i, queue.waiting[i].spec.ID, id)
		}
	}
}
