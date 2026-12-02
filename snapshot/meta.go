// Package snapshot implements the storage, validation and host plumbing for CRIU based server snapshots.
//
// A snapshot is a CRIU image of an initialised Minecraft server (taken inside its own container, see
// environment/docker/snapshot.go) plus the server directory exactly as it was at that moment. Restoring it
// resurrects the process instead of booting it. It is only valid on the host (kernel, CPU features, CRIU build,
// container image) that created it, which Validate checks before every restore.
package snapshot

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Meta is stored next to every snapshot as meta.json.
type Meta struct {
	ID         string    `json:"id"`
	ServerUUID string    `json:"server_uuid"`
	CreatedAt  time.Time `json:"created_at"`

	// Identity of the host and software the image is bound to.
	Identity

	JvmUID         int      `json:"jvm_uid"`
	RestoreCaps    []string `json:"restore_caps"`
	StartupHash    string   `json:"startup_hash"`
	ImgBytes       int64    `json:"img_bytes"`
	VolManifest    string   `json:"vol_manifest"`
	VolBytes       int64    `json:"vol_bytes"`
	BuildSeconds   float64  `json:"build_seconds"`
	DumpSeconds    float64  `json:"dump_seconds"`
	ConsoleFIFO    bool     `json:"console_fifo"`
	WarmJoins      int      `json:"warm_joins"`
	ContainerImage string   `json:"container_image"`
	ContainerPort  int      `json:"container_port"`
	// MemoryLimit is the container memory limit (bytes, 0 = none) the server had when the snapshot was built and RSSBytes the
	// resident size of the server process at the dump. A restore under a smaller limit would be OOM-killed.
	MemoryLimit int64 `json:"memory_limit"`
	RSSBytes    int64 `json:"rss_bytes"`

	// Hygiene lists what the pre-build scan found in the server directory: credentials, private keys, installation ids (locations and key
	// names only). Whatever is listed here is inside the image and shared by every clone restored from it.
	Hygiene []Finding `json:"hygiene,omitempty"`

	// ImgFiles is the per-file size and SHA-256 of the CRIU image taken right after the dump. CRIU has no integrity check of its own: a flipped bit
	// in a pages image restores silently into a corrupted process, and an edited image is code execution inside the restored server.
	ImgFiles []ImgFile `json:"img_files,omitempty"`
}

// Identity is everything a CRIU image depends on besides the files.
type Identity struct {
	Kernel        string `json:"kernel"`
	CPUModel      string `json:"cpu_model"`
	CPUFlagsSHA   string `json:"cpu_flags_sha"`
	DockerImageID string `json:"docker_image_id"`
	CRIUVersion   string `json:"criu_version"`
}

// CurrentIdentity reads the identity of this host. criuBin is the CRIU wrapper of the bundle, imageID the id of
// the container image the server runs in.
func CurrentIdentity(criuBin, imageID string) (Identity, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return Identity{}, err
	}
	id := Identity{Kernel: unix.ByteSliceToString(u.Release[:]), DockerImageID: imageID}
	id.CPUModel, id.CPUFlagsSHA = cpuIdentity("/proc/cpuinfo")
	out, err := exec.Command(criuBin, "--version").CombinedOutput()
	if err != nil {
		return id, fmt.Errorf("snapshot: cannot run %s --version: %w", criuBin, err)
	}
	id.CRIUVersion = strings.Join(strings.Fields(string(out)), " ")
	return id, nil
}

// cpuIdentity returns the CPU model name and a short hash of its feature flags: an image dumped on a CPU
// with more instruction set extensions than the restore host has must not be restored there.
func cpuIdentity(path string) (model, flagsSHA string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch {
		case k == "model name" && model == "":
			model = v
		case (k == "flags" || k == "Features") && flagsSHA == "":
			sum := sha256.Sum256([]byte(v))
			flagsSHA = hex.EncodeToString(sum[:])[:16]
		}
		if model != "" && flagsSHA != "" {
			break
		}
	}
	return model, flagsSHA
}

// Mismatches lists the reasons this snapshot cannot be restored on a host with the identity now. An empty list
// means the identity matches.
func (m Meta) Mismatches(now Identity) []string {
	var bad []string
	cmp := func(name, want, got string) {
		if want != got {
			bad = append(bad, fmt.Sprintf("%s differs: snapshot %q, host %q", name, want, got))
		}
	}
	cmp("kernel", m.Kernel, now.Kernel)
	cmp("cpu model", m.CPUModel, now.CPUModel)
	cmp("cpu flags", m.CPUFlagsSHA, now.CPUFlagsSHA)
	cmp("container image", m.DockerImageID, now.DockerImageID)
	cmp("criu", m.CRIUVersion, now.CRIUVersion)
	return bad
}
