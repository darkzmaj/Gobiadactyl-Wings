//go:build linux

package snapshot

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// OverlayOptions builds the mount option string. The lower layer is the snapshot's immutable volume, so files keep
// the inode numbers they had when the process was dumped (SQLite based plugins notice a changed inode).
func OverlayOptions(lower, upper, work string) string {
	// ',' and ':' are separators in the option string; refuse paths that would change its meaning.
	for _, p := range []string{lower, upper, work} {
		if strings.ContainsAny(p, ",:\\") {
			return ""
		}
	}
	return fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", lower, upper, work)
}

// MountOverlay mounts lower+upper at target. Needs CAP_SYS_ADMIN (Wings running as root on the host).
func MountOverlay(target, lower, upper, work string) error {
	opts := OverlayOptions(lower, upper, work)
	if opts == "" {
		return fmt.Errorf("snapshot: overlay paths must not contain ',' ':' or '\\'")
	}
	for _, d := range []string{upper, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := unix.Mount("overlay", target, "overlay", 0, opts); err != nil {
		return fmt.Errorf("snapshot: overlay mount on %s: %w", target, err)
	}
	return nil
}

// Unmount detaches whatever is mounted at target.
func Unmount(target string) error {
	if err := unix.Unmount(target, 0); err != nil {
		return fmt.Errorf("snapshot: unmount %s: %w", target, err)
	}
	return nil
}

// MountEntry is the part of a /proc/self/mountinfo line this package needs.
type MountEntry struct {
	Point string
	Type  string
	Opts  string // super options (for overlay: lowerdir=...,upperdir=...,workdir=...)
}

// MountEntries returns the mounts of this process' namespace.
func MountEntries() ([]MountEntry, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseMountinfo(f)
}

func parseMountinfo(f io.Reader) ([]MountEntry, error) {
	var out []MountEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if e, ok := parseMountLine(sc.Text()); ok {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

// parseMountLine reads: id parent major:minor root mountpoint opts [optional...] - fstype source superopts
func parseMountLine(line string) (MountEntry, bool) {
	f := strings.Fields(line)
	sep := -1
	for i, v := range f {
		if v == "-" {
			sep = i
			break
		}
	}
	if len(f) < 7 || sep < 6 || len(f) < sep+4 {
		return MountEntry{}, false
	}
	return MountEntry{Point: unescapeMountinfo(f[4]), Type: f[sep+1], Opts: unescapeMountinfo(f[sep+3])}, true
}

// IsMountpoint reports whether a mount exists exactly at path.
func IsMountpoint(path string) (bool, error) {
	mounts, err := MountEntries()
	if err != nil {
		return false, err
	}
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		p = path
	}
	for _, m := range mounts {
		if m.Point == p {
			return true, nil
		}
	}
	return false, nil
}

// InUse reports whether a mount lies at or below dir, or an overlay uses dir (or something below it) as a layer.
func InUse(dir string) (bool, error) {
	mounts, err := MountEntries()
	if err != nil {
		return false, err
	}
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		d = dir
	}
	for _, m := range mounts {
		if m.Point == d || strings.HasPrefix(m.Point, d+"/") {
			return true, nil
		}
		if m.Type == "overlay" && strings.Contains(m.Opts, d+"/") {
			return true, nil
		}
	}
	return false, nil
}

func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			var v int
			if _, err := fmt.Sscanf(s[i+1:i+4], "%03o", &v); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
