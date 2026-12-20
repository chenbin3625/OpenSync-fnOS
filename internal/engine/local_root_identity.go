package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// ErrLocalRootReplaced reports that the opened local directory is not the one
// the task was bound to.
var ErrLocalRootReplaced = errors.New("本地同步根目录已更换，请恢复原目录或修改任务的本地目录")

const (
	// rootRemapSamplePerDevice bounds how many baseline entries are re-statted
	// per stored device number when proving that only st_dev was renumbered.
	rootRemapSamplePerDevice = 64
	// rootRemapMaxDevices bounds how many distinct stored device numbers
	// (the root plus nested subvolumes or mounts) are examined.
	rootRemapMaxDevices = 16
)

// LocalRootBinding is the persisted identity of a task's local sync root.
// Fsid is the statfs filesystem id; on Btrfs and ext4 it is derived from the
// filesystem UUID (and subvolume id), so it survives reboots even when the
// kernel hands out a different anonymous st_dev.
type LocalRootBinding struct {
	Dev, Ino, Fsid uint64
}

func (spec TaskSpec) localRootBinding() LocalRootBinding {
	return LocalRootBinding{Dev: spec.LocalRootDev, Ino: spec.LocalRootIno, Fsid: spec.LocalRootFsid}
}

// LocalRootRebindStore is an optional StateStore extension that rewrites the
// device numbers recorded for a task after the kernel renumbered its devices.
// devMap maps every stored device number to its current value and must be
// applied atomically so swapped numbers are not mixed up.
type LocalRootRebindStore interface {
	RebindTaskLocalRoot(ctx context.Context, taskID string, rootIno, oldRootDev, newRootDev, rootFsid uint64, devMap map[uint64]uint64) error
}

// ReconcileLocalRoot verifies that root is the directory bound to taskID and
// returns its current identity. Btrfs subvolumes (and some other filesystems)
// get anonymous device numbers that can change across reboots; when only the
// device number differs and the filesystem id or the baseline entries prove the
// directory is unchanged, the stored device numbers are migrated in place.
func ReconcileLocalRoot(ctx context.Context, st StateStore, taskID string, bound LocalRootBinding, root *os.Root) (LocalRootBinding, error) {
	return reconcileOrVerifyLocalRoot(ctx, st, taskID, bound, root, true)
}

// VerifyLocalRoot performs the same root identity verification as
// ReconcileLocalRoot without mutating persisted device bindings.
func VerifyLocalRoot(ctx context.Context, st StateStore, taskID string, bound LocalRootBinding, root *os.Root) (LocalRootBinding, error) {
	return reconcileOrVerifyLocalRoot(ctx, st, taskID, bound, root, false)
}

func reconcileOrVerifyLocalRoot(ctx context.Context, st StateStore, taskID string, bound LocalRootBinding, root *os.Root, rebind bool) (LocalRootBinding, error) {
	info, err := root.Stat(".")
	if err != nil {
		return LocalRootBinding{}, fmt.Errorf("stat local sync root: %w", err)
	}
	var cur LocalRootBinding
	cur.Dev, cur.Ino = extractDevIno(info)
	cur.Fsid = localRootFsid(root)
	if bound.Ino == 0 || (bound.Ino == cur.Ino && bound.Dev == cur.Dev) {
		return cur, nil
	}
	if cur.Ino == 0 || bound.Ino != cur.Ino {
		return cur, ErrLocalRootReplaced
	}
	rebinder, ok := st.(LocalRootRebindStore)
	if !ok {
		return cur, ErrLocalRootReplaced
	}
	baseline, err := st.LoadBaseline(ctx, taskID)
	if err != nil {
		return cur, fmt.Errorf("load baseline: %w", err)
	}
	devMap, proven := inferLocalDeviceRemap(root, baseline, bound.Dev, cur.Dev)
	if bound.Fsid != 0 && bound.Fsid == cur.Fsid {
		proven = true
	}
	if !proven {
		return cur, ErrLocalRootReplaced
	}
	if !rebind {
		return cur, nil
	}
	devMap[bound.Dev] = cur.Dev
	if err := rebinder.RebindTaskLocalRoot(ctx, taskID, cur.Ino, bound.Dev, cur.Dev, cur.Fsid, devMap); err != nil {
		return cur, fmt.Errorf("rebind local sync root: %w", err)
	}
	slog.Warn("local sync root device number changed; migrated stored identities",
		"task_id", taskID, "old_dev", bound.Dev, "new_dev", cur.Dev, "ino", cur.Ino, "remapped_devices", len(devMap))
	return cur, nil
}

// inferLocalDeviceRemap re-stats a sample of baseline entries for each stored
// device number and reports which current device each one now maps to. The
// root device is proven only when most sampled entries under it still exist
// with their recorded inode on newRootDev.
func inferLocalDeviceRemap(root *os.Root, baseline map[string]BaselineEntry, oldRootDev, newRootDev uint64) (map[uint64]uint64, bool) {
	groups := make(map[uint64][]BaselineEntry)
	for _, b := range baseline {
		if b.LocalIno == 0 || b.RelPath == "" || b.RelPath == "." {
			continue
		}
		g, exists := groups[b.LocalDev]
		if !exists && len(groups) >= rootRemapMaxDevices {
			continue
		}
		if len(g) < rootRemapSamplePerDevice {
			groups[b.LocalDev] = append(g, b)
		}
	}
	devMap := make(map[uint64]uint64)
	// Without any recorded entries nothing can be planned from a missing local
	// file, so the renumbered root is accepted as is.
	proven := len(baseline) == 0
	for oldDev, sample := range groups {
		votes := make(map[uint64]int)
		for _, b := range sample {
			info, err := root.Lstat(filepath.FromSlash(b.RelPath))
			if err != nil || info.IsDir() != (b.EntryType == EntryDir) || (!info.IsDir() && !info.Mode().IsRegular()) {
				continue
			}
			if dev, ino := extractDevIno(info); ino == b.LocalIno {
				votes[dev]++
			}
		}
		var best uint64
		bestVotes := 0
		for dev, n := range votes {
			if n > bestVotes {
				best, bestVotes = dev, n
			}
		}
		// A majority of the sample must still be the same inodes at the same
		// paths, so a replaced or mostly emptied directory is never mistaken
		// for a renumbered one.
		if bestVotes == 0 || bestVotes*2 < len(sample) {
			continue
		}
		if oldDev == oldRootDev {
			if best != newRootDev {
				continue
			}
			proven = true
		}
		if best != oldDev {
			devMap[oldDev] = best
		}
	}
	return devMap, proven
}
