package system

import "testing"

func TestDiskUsage(t *testing.T) {
	total, used, err := DiskUsage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if total <= 0 || used < 0 || used > total {
		t.Fatalf("implausible disk usage: total %d, used %d", total, used)
	}
	if _, _, err := DiskUsage("/does/not/exist"); err == nil {
		t.Fatal("expected an error for a missing path")
	}
}
