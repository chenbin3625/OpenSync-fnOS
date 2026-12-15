package api

import "net/http"

func (s *Server) handleTaskTransferCapacity(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "CAPACITY_UNAVAILABLE", "同步运行时尚未就绪")
		return
	}
	id := r.PathValue("id")
	runtime, err := s.store.GetTaskRuntime(r.Context(), id)
	if err != nil {
		writeTrashTaskError(w, err)
		return
	}
	root, _, err := s.openTaskTrashRoot(r.Context(), runtime)
	if err != nil {
		writeError(w, http.StatusForbidden, "CAPACITY_PATH_UNAVAILABLE", err.Error())
		return
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		writeError(w, http.StatusForbidden, "CAPACITY_PATH_UNAVAILABLE", err.Error())
		return
	}
	defer dir.Close()
	writeData(w, http.StatusOK, s.scheduler.TaskTransferCapacity(r.Context(), id, dir))
}
