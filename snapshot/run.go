//go:build linux

package snapshot

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// MountRun makes target (the server directory of instance runKey) a fresh view of the snapshot: the immutable <snapDir>/vol as the lower
// layer, an empty private upper layer on top. Files therefore keep the inode numbers they had at dump time, and
// "reset to the snapshot" is the cost of one mount. Whatever the previous run wrote lives in its own upper layer, which is
// deleted in the background once the new mount is in place. The directory that was at target before the first mount is
// untouched and reappears when the overlay is unmounted.
func MountRun(snapDir, runKey, target string) error {
	if mounted, err := IsMountpoint(target); err != nil {
		return err
	} else if mounted {
		if err := Unmount(target); err != nil {
			// open handles (an SFTP session, a file download) keep the mount busy: detach lazily, they keep their old view
			if lerr := unix.Unmount(target, unix.MNT_DETACH); lerr != nil {
				return fmt.Errorf("snapshot: cannot unmount the previous run at %s: %v / %v", target, err, lerr)
			}
		}
	}
	run := filepath.Join(snapDir, "run", runKey) // one directory per instance: several servers can share a snapshot
	if err := os.MkdirAll(run, 0o700); err != nil {
		return err
	}
	stamp := fmt.Sprintf("%d", time.Now().UnixNano())
	up, work := filepath.Join(run, "up-"+stamp), filepath.Join(run, "work-"+stamp)
	if err := MountOverlay(target, filepath.Join(snapDir, "vol"), up, work); err != nil {
		_ = os.RemoveAll(up)
		_ = os.RemoveAll(work)
		return err
	}
	go func() { // old runs are garbage now; never touch the current pair
		ents, _ := os.ReadDir(run)
		for _, e := range ents {
			n := e.Name()
			if (strings.HasPrefix(n, "up-") || strings.HasPrefix(n, "work-")) && !strings.HasSuffix(n, stamp) {
				if inUse, _ := InUse(filepath.Join(run, n)); !inUse {
					_ = os.RemoveAll(filepath.Join(run, n))
				}
			}
		}
	}()
	return nil
}

// UnmountRun detaches the snapshot view from target if one is mounted there.
func UnmountRun(target string) error {
	mounted, err := IsMountpoint(target)
	if err != nil || !mounted {
		return err
	}
	if err := Unmount(target); err != nil {
		return unix.Unmount(target, unix.MNT_DETACH)
	}
	return nil
}
