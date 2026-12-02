package snapshot

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T, quota int64) *Store {
	t.Helper()
	s, err := NewStore(filepath.Join(t.TempDir(), "snaps"), quota)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const testServer = "11111111-2222-3333-4444-555555555555"

// makeSnapshot lays out img/ and vol/ the way the builder does and commits it.
func makeSnapshot(t *testing.T, s *Store, ident Identity) Meta {
	t.Helper()
	id, dir, err := s.Create(testServer, 0)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "img", "pages-1.img"), []byte("0123456789"), 0o600))
	must(os.MkdirAll(filepath.Join(dir, "vol", "plugins"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "vol", "server.properties"), []byte("a=b\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "vol", "plugins", "x.jar"), []byte("jar"), 0o644))
	must(os.MkdirAll(filepath.Join(dir, "vol", "logs"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "vol", "logs", "latest.log"), []byte("noise"), 0o644))
	manifest, vb, err := Manifest(filepath.Join(dir, "vol"))
	must(err)
	imgBytes, _ := DirBytes(filepath.Join(dir, "img"))
	m := Meta{ID: id, ServerUUID: testServer, CreatedAt: time.Now().UTC(), Identity: ident, ImgBytes: imgBytes, VolManifest: manifest, VolBytes: vb}
	must(s.Commit(m))
	return m
}

var testIdent = Identity{Kernel: "6.18", CPUModel: "cpu", CPUFlagsSHA: "abc", DockerImageID: "sha256:img", CRIUVersion: "Version: 4.2"}

func TestStoreRootIsPrivate(t *testing.T) {
	s := newTestStore(t, 0)
	st, err := os.Stat(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("snapshot root is %v, images contain process memory and must be 0700", st.Mode().Perm())
	}
}

func TestDirRejectsTraversal(t *testing.T) {
	s := newTestStore(t, 0)
	for _, c := range [][2]string{{"..", "0123456789abcdef"}, {testServer, "../../etc"}, {"a/b", "0123456789abcdef"}, {testServer, "XYZ"}, {"", "0123456789abcdef"}} {
		if d, err := s.Dir(c[0], c[1]); err == nil {
			t.Errorf("Dir(%q,%q) = %q, want an error", c[0], c[1], d)
		}
	}
	if _, err := s.Dir(testServer, "0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
}

func TestCommitGetListNewestFirst(t *testing.T) {
	s := newTestStore(t, 0)
	a := makeSnapshot(t, s, testIdent)
	time.Sleep(10 * time.Millisecond)
	b := makeSnapshot(t, s, testIdent)
	got, err := s.Get(testServer, a.ID)
	if err != nil || got.ID != a.ID {
		t.Fatalf("Get: %v %v", got.ID, err)
	}
	list, err := s.List(testServer)
	if err != nil || len(list) != 2 || list[0].ID != b.ID {
		t.Fatalf("List order wrong: %v %v", list, err)
	}
	if _, err := s.Get(testServer, "ffffffffffffffff"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestUncommittedSnapshotIsInvisible(t *testing.T) {
	s := newTestStore(t, 0)
	if _, _, err := s.Create(testServer, 0); err != nil { // a build that crashed before Commit
		t.Fatal(err)
	}
	if l, _ := s.List(testServer); len(l) != 0 {
		t.Fatalf("a snapshot without meta.json must not be listed, got %d", len(l))
	}
}

func TestQuota(t *testing.T) {
	s := newTestStore(t, 100)
	if _, _, err := s.Create(testServer, 60); err != nil {
		t.Fatal(err)
	}
	// 60 bytes are only *expected*; usage counts what exists. Fill the store, then ask for more.
	id, dir, err := s.Create(testServer, 10)
	if err != nil {
		t.Fatal(err)
	}
	_ = id
	if err := os.WriteFile(filepath.Join(dir, "img", "pages-1.img"), make([]byte, 95), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Create(testServer, 10); !errors.Is(err, ErrQuota) {
		t.Fatalf("want ErrQuota, got %v", err)
	}
}

func TestPruneKeepsNewest(t *testing.T) {
	s := newTestStore(t, 0)
	var ids []string
	for i := 0; i < 4; i++ {
		ids = append(ids, makeSnapshot(t, s, testIdent).ID)
		time.Sleep(5 * time.Millisecond)
	}
	removed, err := s.Prune(testServer, 2)
	if err != nil || len(removed) != 2 {
		t.Fatalf("Prune removed %v, %v", removed, err)
	}
	left, _ := s.List(testServer)
	if len(left) != 2 || left[0].ID != ids[3] || left[1].ID != ids[2] {
		t.Fatalf("wrong snapshots kept: %+v", left)
	}
}

func TestManifestIgnoresLogsAndDetectsChanges(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	d1, _, _ := Manifest(root)
	_ = os.MkdirAll(filepath.Join(root, "logs"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "logs", "x.log"), []byte("whatever"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "srv.log"), []byte("whatever"), 0o644)
	if d2, _, _ := Manifest(root); d2 != d1 {
		t.Fatal("logs must not change the manifest")
	}
	_ = os.WriteFile(filepath.Join(root, "a"), []byte("12"), 0o644)
	if d3, _, _ := Manifest(root); d3 == d1 {
		t.Fatal("a size change must change the manifest")
	}
}

func TestValidate(t *testing.T) {
	s := newTestStore(t, 0)
	m := makeSnapshot(t, s, testIdent)
	if bad := s.Validate(m, testIdent); len(bad) != 0 {
		t.Fatalf("fresh snapshot must validate, got %v", bad)
	}
	other := testIdent
	other.Kernel = "6.19"
	other.CPUFlagsSHA = "zzz"
	if bad := s.Validate(m, other); len(bad) != 2 {
		t.Fatalf("kernel and cpu flags changed, want 2 reasons, got %v", bad)
	}
	other = testIdent
	other.DockerImageID = "sha256:new"
	if bad := m.Mismatches(other); len(bad) != 1 || !strings.Contains(bad[0], "container image") {
		t.Fatalf("a new image must invalidate the snapshot: %v", bad)
	}
	dir, _ := s.Dir(testServer, m.ID)
	// truncated image
	_ = os.WriteFile(filepath.Join(dir, "img", "pages-1.img"), []byte("01"), 0o600)
	if bad := s.ValidateQuick(m); len(bad) == 0 {
		t.Fatal("a truncated image must fail the quick validation")
	}
	_ = os.WriteFile(filepath.Join(dir, "img", "pages-1.img"), []byte("0123456789"), 0o600)
	if bad := s.ValidateQuick(m); len(bad) != 0 {
		t.Fatalf("restored image should validate: %v", bad)
	}
	// modified volume: only the full validation notices
	_ = os.WriteFile(filepath.Join(dir, "vol", "plugins", "x.jar"), []byte("jar!"), 0o644)
	if bad := s.Validate(m, testIdent); len(bad) == 0 || !strings.Contains(bad[0], "volume") {
		t.Fatalf("a changed plugin jar must fail the full validation: %v", bad)
	}
}

func TestDeleteRemovesEverything(t *testing.T) {
	s := newTestStore(t, 0)
	m := makeSnapshot(t, s, testIdent)
	if err := s.Delete(testServer, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(testServer, m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("snapshot still there: %v", err)
	}
	if err := s.Delete(testServer, m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestInstallScripts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "scripts")
	if err := InstallScripts(dir); err != nil {
		t.Fatal(err)
	}
	for _, n := range ScriptNames {
		st, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o555 {
			t.Errorf("%s is %v, want 0555 (read-only entrypoint)", n, st.Mode().Perm())
		}
		b, _ := os.ReadFile(filepath.Join(dir, n))
		if strings.HasSuffix(n, ".sh") && !strings.HasPrefix(string(b), "#!/bin/sh") {
			t.Errorf("%s has no shebang", n)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "restore-entry.sh"))
	for _, want := range []string{"GOBIA-RESTORED", "--bounding-set=-all,+kill", "--no-new-privs"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("restore-entry.sh lost %q", want)
		}
	}
	b, _ = os.ReadFile(filepath.Join(dir, "source-entry.sh"))
	if !strings.Contains(string(b), `[ -n "$GOBIA_JVM_UID" ]`) {
		t.Error("source-entry.sh must refuse to run the JVM without an unprivileged uid")
	}
}

func TestVerifyImgDetectsSameSizeCorruptionAndTampering(t *testing.T) {
	dir := t.TempDir()
	small := bytes.Repeat([]byte{7}, 1000)
	big := bytes.Repeat([]byte{9}, QuickHashLimit+10)
	for n, b := range map[string][]byte{"core-1.img": small, "pages-1.img": big} {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := HashImg(dir)
	if err != nil || len(want) != 2 {
		t.Fatalf("HashImg: %v %v", want, err)
	}
	if bad := VerifyImg(dir, want, true); len(bad) != 0 {
		t.Fatalf("intact image reported: %v", bad)
	}
	if bad := VerifyImg(dir, nil, true); bad != nil {
		t.Fatal("snapshots without a manifest must not be refused")
	}
	// flip one byte of the big file, same size: only the full check sees it
	big[5000] ^= 0xff
	_ = os.WriteFile(filepath.Join(dir, "pages-1.img"), big, 0o600)
	if bad := VerifyImg(dir, want, false); len(bad) != 0 {
		t.Fatalf("quick check should not hash the large image: %v", bad)
	}
	if bad := VerifyImg(dir, want, true); len(bad) != 1 || !strings.Contains(bad[0], "pages-1.img") {
		t.Fatalf("full check: %v", bad)
	}
	// metadata image: same-size edit is caught by the quick check
	small[3] ^= 1
	_ = os.WriteFile(filepath.Join(dir, "core-1.img"), small, 0o600)
	if bad := VerifyImg(dir, want, false); len(bad) != 1 || !strings.Contains(bad[0], "core-1.img") {
		t.Fatalf("quick check on metadata image: %v", bad)
	}
	// planted extra file and missing file
	_ = os.WriteFile(filepath.Join(dir, "evil.img"), []byte("x"), 0o600)
	_ = os.Remove(filepath.Join(dir, "pages-1.img"))
	bad := VerifyImg(dir, want, false)
	if len(bad) < 3 {
		t.Fatalf("expected core mismatch, missing pages and extra file, got %v", bad)
	}
}
