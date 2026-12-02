package snapshot

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Store keeps snapshots below Root as <root>/<server uuid>/<snapshot id>/{img,vol,meta.json}.
//
//	img/        CRIU image files (pages-*.img ...), mounted read-only into the restore container
//	vol/        the server directory exactly as of the dump. It is the immutable lower layer of every restore:
//	            it is never written again after the build, which is what keeps inode numbers stable
//	meta.json   Meta
type Store struct {
	Root string
	// QuotaBytes bounds the total size of all snapshots (0 = unlimited).
	QuotaBytes int64
	mu         sync.Mutex
}

var (
	idPattern   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	uuidPattern = regexp.MustCompile(`^[0-9a-fA-F-]{8,64}$`)

	// ErrQuota is returned when a new snapshot would exceed the configured storage quota.
	ErrQuota = errors.New("snapshot: storage quota exceeded")
	// ErrNotFound is returned for unknown snapshots.
	ErrNotFound = errors.New("snapshot: not found")
)

// NewStore prepares the storage root. The directory is created 0700: images contain process memory.
func NewStore(root string, quotaBytes int64) (*Store, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return nil, err
	}
	return &Store{Root: root, QuotaBytes: quotaBytes}, nil
}

// NewID returns a random snapshot id.
func NewID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Store) serverDir(server string) (string, error) {
	if !uuidPattern.MatchString(server) {
		return "", fmt.Errorf("snapshot: invalid server id %q", server)
	}
	return filepath.Join(s.Root, server), nil
}

// Dir returns the directory of one snapshot, validating both path components so a request can never escape Root.
func (s *Store) Dir(server, id string) (string, error) {
	sd, err := s.serverDir(server)
	if err != nil {
		return "", err
	}
	if !idPattern.MatchString(id) {
		return "", fmt.Errorf("snapshot: invalid snapshot id %q", id)
	}
	return filepath.Join(sd, id), nil
}

// Create makes the (empty) directory skeleton of a new snapshot after checking the quota against `expect`
// bytes. The caller fills img/ and vol/ and finishes with Commit.
func (s *Store) Create(server string, expect int64) (id, dir string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.QuotaBytes > 0 {
		used, uerr := s.usageLocked()
		if uerr != nil {
			return "", "", uerr
		}
		if used+expect > s.QuotaBytes {
			return "", "", fmt.Errorf("%w: %d used + %d needed > %d", ErrQuota, used, expect, s.QuotaBytes)
		}
	}
	if id, err = NewID(); err != nil {
		return "", "", err
	}
	if dir, err = s.Dir(server, id); err != nil {
		return "", "", err
	}
	if err = os.MkdirAll(filepath.Join(dir, "img"), 0o700); err != nil {
		return "", "", err
	}
	return id, dir, nil
}

// Commit writes meta.json atomically; a snapshot without meta.json does not exist for List/Get.
func (s *Store) Commit(m Meta) error {
	dir, err := s.Dir(m.ServerUUID, m.ID)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".meta.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "meta.json"))
}

// Get loads one snapshot's metadata.
func (s *Store) Get(server, id string) (Meta, error) {
	dir, err := s.Dir(server, id)
	if err != nil {
		return Meta{}, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return Meta{}, ErrNotFound
	} else if err != nil {
		return Meta{}, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return Meta{}, fmt.Errorf("snapshot: corrupt meta.json: %w", err)
	}
	if m.ID != id || m.ServerUUID != server {
		return Meta{}, fmt.Errorf("snapshot: meta.json of %s/%s names %s/%s", server, id, m.ServerUUID, m.ID)
	}
	return m, nil
}

// List returns a server's committed snapshots, newest first.
func (s *Store) List(server string) ([]Meta, error) {
	sd, err := s.serverDir(server)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(sd)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var out []Meta
	for _, e := range ents {
		if !e.IsDir() || !idPattern.MatchString(e.Name()) {
			continue
		}
		if m, err := s.Get(server, e.Name()); err == nil {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// Delete removes a snapshot. It refuses while a mount point lies below the snapshot directory.
func (s *Store) Delete(server, id string) error {
	dir, err := s.Dir(server, id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	if mounted, err := InUse(dir); err != nil {
		return err
	} else if mounted {
		return fmt.Errorf("snapshot: %s/%s is in use (a mount or overlay layer refers to it)", server, id)
	}
	return os.RemoveAll(dir)
}

// Prune deletes all but the newest `keep` snapshots of a server and returns the ids removed.
func (s *Store) Prune(server string, keep int) ([]string, error) {
	all, err := s.List(server)
	if err != nil {
		return nil, err
	}
	var removed []string
	for i, m := range all {
		if i < keep {
			continue
		}
		if err := s.Delete(server, m.ID); err == nil {
			removed = append(removed, m.ID)
		}
	}
	return removed, nil
}

// Usage is the total size in bytes of everything stored.
func (s *Store) Usage() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usageLocked()
}

func (s *Store) usageLocked() (int64, error) {
	return DirBytes(s.Root)
}

// DirBytes sums the sizes of the regular files below root.
func DirBytes(root string) (int64, error) {
	var n int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n, err
}

// Manifest hashes (relative path, size) of every non-directory entry below root, ignoring logs. CRIU refuses to
// restore if a file the process had open has a different size, so a changed manifest means the volume is no
// longer the one the image was taken with.
func Manifest(root string) (digest string, bytes int64, err error) {
	h := sha256.New()
	var entries []string
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "logs/") || rel == "srv.log" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entries = append(entries, fmt.Sprintf("%s\x00%d\n", rel, info.Size()))
		if info.Mode().IsRegular() {
			bytes += info.Size()
		}
		return nil
	})
	if walkErr != nil {
		return "", 0, walkErr
	}
	sort.Strings(entries)
	for _, e := range entries {
		h.Write([]byte(e))
	}
	return hex.EncodeToString(h.Sum(nil)), bytes, nil
}

// Validate returns the reasons this snapshot must not be restored now; an empty slice means it is usable.
// It checks the host identity, that the image directory is complete and unchanged in size, and that the
// immutable volume still matches the recorded manifest.
func (s *Store) Validate(m Meta, now Identity) []string {
	bad := m.Mismatches(now)
	dir, err := s.Dir(m.ServerUUID, m.ID)
	if err != nil {
		return append(bad, err.Error())
	}
	img := filepath.Join(dir, "img")
	if n, err := DirBytes(img); err != nil || n == 0 {
		bad = append(bad, "image directory missing or empty")
	} else if m.ImgBytes != 0 && n != m.ImgBytes {
		bad = append(bad, fmt.Sprintf("image size %d differs from the recorded %d (truncated or modified)", n, m.ImgBytes))
	}
	bad = append(bad, VerifyImg(img, m.ImgFiles, true)...)
	if m.VolManifest != "" {
		if d, _, err := Manifest(filepath.Join(dir, "vol")); err != nil {
			bad = append(bad, "volume unreadable: "+err.Error())
		} else if d != m.VolManifest {
			bad = append(bad, "volume differs from the recorded file manifest")
		}
	}
	return bad
}

// ValidateQuick is the check done before every restore: the image directory must still have the recorded size and the
// immutable volume must exist. (Validate additionally re-hashes the volume manifest.) Host identity is compared
// separately with Meta.Mismatches.
func (s *Store) ValidateQuick(m Meta) []string {
	dir, err := s.Dir(m.ServerUUID, m.ID)
	if err != nil {
		return []string{err.Error()}
	}
	var bad []string
	if n, err := DirBytes(filepath.Join(dir, "img")); err != nil || n == 0 {
		bad = append(bad, "image directory missing or empty")
	} else if m.ImgBytes != 0 && n != m.ImgBytes {
		bad = append(bad, fmt.Sprintf("image size %d differs from the recorded %d", n, m.ImgBytes))
	}
	bad = append(bad, VerifyImg(filepath.Join(dir, "img"), m.ImgFiles, false)...)
	if st, err := os.Stat(filepath.Join(dir, "vol")); err != nil || !st.IsDir() {
		bad = append(bad, "snapshot volume missing")
	}
	return bad
}

// ImgFile is one file of a CRIU image directory.
type ImgFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// QuickHashLimit is the largest image file ValidateQuick re-hashes before every restore: the metadata images (a few MB in total) are the ones that
// define registers, mappings and file descriptors. The large pages images are only size-checked there and hashed by the full Validate.
const QuickHashLimit = 8 << 20

// HashImg returns the manifest of the image directory dir (top level files only, which is all CRIU writes).
func HashImg(dir string) ([]ImgFile, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []ImgFile
	for _, e := range ents {
		if !e.Type().IsRegular() {
			continue
		}
		f, err := hashFile(filepath.Join(dir, e.Name()), -1)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func hashFile(path string, _ int64) (ImgFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return ImgFile{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return ImgFile{}, err
	}
	return ImgFile{Name: filepath.Base(path), Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// VerifyImg compares dir with the recorded manifest and returns what differs. With full=false only files up to QuickHashLimit are re-hashed (sizes
// are checked for all); with full=true everything is. dump.log is ignored on the extra-file check (it is rewritten by diagnostics).
func VerifyImg(dir string, want []ImgFile, full bool) []string {
	if len(want) == 0 {
		return nil // snapshot created before manifests existed
	}
	var bad []string
	seen := map[string]bool{}
	for _, w := range want {
		seen[w.Name] = true
		p := filepath.Join(dir, w.Name)
		st, err := os.Lstat(p)
		switch {
		case err != nil:
			bad = append(bad, "image file "+w.Name+" is missing")
		case !st.Mode().IsRegular():
			bad = append(bad, "image file "+w.Name+" is not a regular file")
		case st.Size() != w.Size:
			bad = append(bad, fmt.Sprintf("image file %s has size %d, recorded %d", w.Name, st.Size(), w.Size))
		case full || w.Size <= QuickHashLimit:
			if got, herr := hashFile(p, w.Size); herr != nil {
				bad = append(bad, "image file "+w.Name+" is unreadable: "+herr.Error())
			} else if got.SHA256 != w.SHA256 {
				bad = append(bad, "image file "+w.Name+" does not match its recorded SHA-256 (corrupted or modified)")
			}
		}
	}
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			if !seen[e.Name()] && e.Name() != "dump.log" && e.Name() != "restore.log" {
				bad = append(bad, "unexpected file "+e.Name()+" in the image directory")
			}
		}
	}
	return bad
}
