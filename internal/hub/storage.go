package hub

import (
	"io/fs"
	"path/filepath"
	"syscall"

	"ccfleet/internal/proto"
)

// dirSize returns the total size of regular files under root (recursive).
func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, de fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable entries
		}
		if de.Type().IsRegular() {
			if fi, err := de.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return total
}

// fsSpace returns free and total bytes of the filesystem holding path.
func fsSpace(path string) (free, total int64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize)
}

// storageInfo reports data-dir usage and free space on its filesystem.
func (h *Hub) storageInfo() proto.StorageInfo {
	dir := h.store.Dir
	free, total := fsSpace(dir)
	info := proto.StorageInfo{
		DataDir:    dir,
		UsedBytes:  dirSize(dir),
		FreeBytes:  free,
		TotalBytes: total,
	}
	if h.opts.LowSpaceBytes > 0 && free > 0 && free < h.opts.LowSpaceBytes {
		info.LowSpace = true
	}
	return info
}
