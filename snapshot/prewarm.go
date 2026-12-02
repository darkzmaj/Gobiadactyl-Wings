package snapshot

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Prewarm reads every file below dir once (the CRIU image and the immutable volume of a snapshot) so that the next restore finds them in the page
// cache. Measured on the cloud sandbox with a 1 GB image: a restore after the cache was dropped needed a median of 2.6 s (1.9 to 11.7 s) to answer
// a status ping against 1.4 s warm; reading the files first costs 1.0 to 1.3 s of sequential I/O off the critical path and brings the restore
// back to 1.45 to 1.6 s. It returns the number of bytes read and stops early when ctx is cancelled.
func Prewarm(ctx context.Context, dir string) (int64, error) {
	var total int64
	buf := make([]byte, 1<<20)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if !d.Type().IsRegular() {
			return nil
		}
		f, oerr := os.Open(p)
		if oerr != nil {
			return nil
		}
		defer f.Close()
		for {
			n, rerr := f.Read(buf)
			total += int64(n)
			if rerr == io.EOF || rerr != nil {
				break
			}
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
		}
		return nil
	})
	return total, err
}
