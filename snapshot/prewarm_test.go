package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPrewarmReadsEverythingAndHonoursCancel(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "img"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "img", "pages-1.img"), make([]byte, 3<<20+17), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "meta.json"), []byte("{}"), 0o600)
	n, err := Prewarm(context.Background(), dir)
	if err != nil || n != 3<<20+17+2 {
		t.Fatalf("read %d bytes, err %v", n, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Prewarm(ctx, dir); err == nil {
		t.Fatal("a cancelled context must stop the walk")
	}
}
