package system

import "golang.org/x/sys/unix"

// DiskUsage reports the size of the filesystem holding path and how much of it is used, as the host sees it
// (Gobia: the panel's admin overview shows a node's real storage next to what is allocated).
func DiskUsage(path string) (total int64, used int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	size := int64(st.Bsize)
	total = int64(st.Blocks) * size
	used = total - int64(st.Bfree)*size

	return total, used, nil
}
