//go:build unix

package engine

import (
	"os"
	"path/filepath"
	"syscall"
)

// inheritParentOwner aligns a newly created file or directory inside root with
// its parent directory's UID/GID when the process runs as root (euid == 0).
// It intentionally uses Lchown only and NEVER calls Chmod, because chmod() on
// fnOS TrimACL triggers kernel trim_acl_chmod() and severs ACL inheritance.
func inheritParentOwner(root *os.Root, relPath string) {
	inheritDirectoryOwner(root, relPath, filepath.Dir(filepath.Clean(relPath)))
}

func inheritDirectoryOwner(root *os.Root, relPath, parent string) {
	if root == nil || os.Geteuid() != 0 {
		return
	}
	clean := filepath.Clean(relPath)
	if clean == "" || clean == "." {
		return
	}
	if parent == "" {
		parent = "."
	}
	pInfo, err := root.Stat(parent)
	if err != nil {
		return
	}
	st, ok := pInfo.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return
	}
	if st.Uid == 0 && st.Gid == 0 {
		return
	}
	_ = root.Lchown(clean, int(st.Uid), int(st.Gid))
}
