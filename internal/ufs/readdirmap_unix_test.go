//go:build unix

package ufs

import (
	"os"
	"path/filepath"
	"testing"
)

// An entry that disappears between the directory read and the stat of that entry (a concurrent delete or
// rename in the same directory) must be left out of the listing, not fail it.
func TestReadDirMapSkipsEntriesRemovedDuringListing(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a", "gone", "z"} {
		if err := os.WriteFile(filepath.Join(root, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unixFS, err := NewUnixFS(root, false)
	if err != nil {
		t.Fatal(err)
	}

	first := true
	names, err := ReadDirMap(unixFS, "/", func(e DirEntry) (string, error) {
		if first { // remove every other entry before it is stat'ed, whatever order they are read in
			first = false
			for _, n := range []string{"a", "gone", "z"} {
				if n != e.Name() {
					if err := os.Remove(filepath.Join(root, n)); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		info, err := e.Info()
		if err != nil {
			return "", err
		}
		return info.Name(), nil
	})
	if err != nil {
		t.Fatalf("listing failed because entries vanished: %v", err)
	}
	if len(names) != 1 {
		t.Fatalf("got %v, want only the entry that still exists", names)
	}
}
