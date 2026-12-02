package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/go-connections/nat"
	"golang.org/x/sys/unix"
)

// ConsoleMountPoint is where the console FIFO directory is mounted in snapshot and restore containers.
const ConsoleMountPoint = "/gobia/console"

// PrepareConsole (re)creates dir with a fresh console FIFO "stdin" owned by uid. It runs as root in Wings, before the
// container starts, because the container's PID 1 has no CAP_DAC_OVERRIDE.
func PrepareConsole(dir string, uid int) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	fifo := filepath.Join(dir, "stdin")
	_ = os.Remove(fifo)
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		return err
	}
	return os.Chown(fifo, uid, uid)
}

// Label values marking containers created by the snapshot feature.
const (
	labelRestore = "gobia.restore"
	labelBuilder = "gobia.snapshot-builder"
)

// RestoreSupportCaps are the capabilities the restore entry script itself needs besides CRIU: SETUID/SETGID for `setpriv --reuid` (console bridge, fallback start),
// KILL for the signal forwarding that remains after the re-exec. Verified with a real restore under --cap-drop ALL.
var RestoreSupportCaps = []string{"SETUID", "SETGID", "KILL"}

// RestorePlan describes how the next container of this server is created so that it resurrects a CRIU snapshot
// instead of booting the server. It is set by the server layer right before a start, only after the snapshot
// passed validation and the node policy allowed it, and cleared (nil) for ordinary starts.
type RestorePlan struct {
	ImgDir      string // snapshot image directory, mounted read-only at /img
	BundleDir   string // CRIU bundle, mounted read-only at /opt/criu
	ScriptsDir  string // Wings-written entrypoints, mounted read-only at /opt/gobia
	ConsoleDir  string // fresh directory holding the console FIFO "stdin" (owned by the JVM uid), mounted read-write at /gobia/console
	SnapPort    int    // the port the snapshotted server listens on inside its container
	JvmUID      int    // unprivileged uid of the server JVM (also used for the cold-start fallback)
	TimeoutSecs int    // restore watchdog
	Nonce       string // per-start secret the supervisor prints with its markers, so the server's own output cannot fake them
	// Caps are the capabilities the restore needs (CHECKPOINT_RESTORE, SYS_PTRACE, SYS_ADMIN, NET_ADMIN, SYS_TIME). They are
	// granted to this container only; the restored JVM keeps the empty set it was dumped with.
	Caps []string
}

// SetRestorePlan selects restore (non-nil) or ordinary (nil) container creation for the next start.
func (e *Environment) SetRestorePlan(p *RestorePlan) {
	e.mu.Lock()
	e.restorePlan = p
	e.mu.Unlock()
}

func (e *Environment) currentRestorePlan() *RestorePlan {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.restorePlan
}

// fallbackCommand returns what the image would run for a normal start (its entrypoint and cmd), used when a
// restore fails: the container then starts the server the ordinary way, as the unprivileged uid.
func (e *Environment) fallbackCommand(ctx context.Context, image string) (string, error) {
	img, err := e.client.ImageInspect(ctx, image)
	if err != nil {
		return "", err
	}
	if img.Config == nil {
		return "", fmt.Errorf("image %s has no config", image)
	}
	parts := append(append([]string{}, img.Config.Entrypoint...), img.Config.Cmd...)
	if len(parts) == 0 {
		return "", fmt.Errorf("image %s has neither entrypoint nor cmd", image)
	}
	for i, p := range parts {
		parts[i] = shellQuote(p)
	}
	return strings.Join(parts, " "), nil
}

func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// applyRestore turns the ordinary container spec into the restore container: PID 1 is the restore entrypoint
// (root, restore capabilities, Docker's default seccomp profile, read-only root filesystem and every other
// isolation setting of an ordinary server container unchanged), the snapshot image/bundle/scripts are added as
// read-only binds, and the published port is mapped to the port the snapshotted server listens on.
func applyRestore(conf *container.Config, host *container.HostConfig, rp *RestorePlan, defaultPort int, fallback string) error {
	if rp.JvmUID <= 0 {
		return fmt.Errorf("snapshot: refusing to restore with the JVM uid %d (must be an unprivileged uid)", rp.JvmUID)
	}
	conf.User = "0:0"
	conf.Entrypoint = []string{"/opt/gobia/restore-entry.sh"}
	conf.Cmd = nil
	conf.Env = append(conf.Env,
		"GOBIA_RESTORE_TIMEOUT="+strconv.Itoa(rp.TimeoutSecs),
		"GOBIA_JVM_UID="+strconv.Itoa(rp.JvmUID),
		"GOBIA_FALLBACK_CMD="+fallback,
		"GOBIA_MARKER_NONCE="+rp.Nonce,
	)
	conf.Labels[labelRestore] = "1"
	host.Mounts = append(host.Mounts,
		mount.Mount{Type: mount.TypeBind, Source: rp.ImgDir, Target: "/img", ReadOnly: true},
		mount.Mount{Type: mount.TypeBind, Source: rp.BundleDir, Target: "/opt/criu", ReadOnly: true},
		mount.Mount{Type: mount.TypeBind, Source: rp.ScriptsDir, Target: "/opt/gobia", ReadOnly: true},
		mount.Mount{Type: mount.TypeBind, Source: rp.ConsoleDir, Target: ConsoleMountPoint},
	)
	// Wings' ordinary container drops a fixed list and keeps Docker's remaining defaults; the restore container starts from NOTHING and gets exactly the
	// CRIU set (rp.Caps) plus what the entry script needs (uid switch for the console bridge and the cold-start fallback, signal forwarding).
	host.CapDrop = []string{"ALL"}
	host.CapAdd = append(append([]string{}, rp.Caps...), RestoreSupportCaps...)

	// The restored server listens on the port it had at snapshot time; publish the CURRENT allocation to that port.
	if rp.SnapPort > 0 && defaultPort > 0 && rp.SnapPort != defaultPort {
		exposed := nat.PortSet{}
		bindings := nat.PortMap{}
		for p, v := range host.PortBindings {
			np := p
			if p.Int() == defaultPort {
				np = nat.Port(strconv.Itoa(rp.SnapPort) + "/" + p.Proto())
			}
			bindings[np] = v
			exposed[np] = struct{}{}
		}
		host.PortBindings = bindings
		conf.ExposedPorts = exposed
	}
	return nil
}

// isRestoreContainer reports whether the server's current container was created by applyRestore. A restored server
// has no stdin to type `stop` into other than the console bridge, so it is stopped with SIGTERM, which the
// restore entrypoint forwards to the JVM (normal Minecraft shutdown and world save).
func (e *Environment) isRestoreContainer(ctx context.Context) bool {
	c, err := e.ContainerInspect(ctx)
	if err != nil || c.Config == nil {
		return false
	}
	return c.Config.Labels[labelRestore] == "1"
}

// ImageID returns the id of the container image the server runs, used as part of a snapshot's identity.
func (e *Environment) ImageID(ctx context.Context) (string, error) {
	e.mu.RLock()
	img := e.meta.Image
	e.mu.RUnlock()
	ins, err := e.client.ImageInspect(ctx, strings.TrimPrefix(img, "~"))
	if err != nil {
		return "", err
	}
	return ins.ID, nil
}

// StartupHash identifies the startup command the Panel configured; a snapshot is only valid for the command it was built with.
func (e *Environment) StartupHash() string {
	return hashString(envValue(e.Configuration.EnvironmentVariables(), "STARTUP"))
}

// InstanceFile is the name of the per-instance state file Wings writes next to the console FIFO (readable by the game JVM at
// /gobia/console/instance.json). A process restored from a snapshot has no way to learn that it was restored: everything it knows is the
// state of the moment of the dump, identical in every clone. The file is created fresh before each restore (and for the builder with
// restore_id "builder"), so software inside the server can detect "restore_id changed" and regenerate what
// must be unique: random generator seeds, session secrets, installation ids, remote connections.
const InstanceFile = "instance.json"

// InstanceState is the content of InstanceFile. Seed is 32 bytes of fresh entropy from the host's CSPRNG, hex encoded: the only secret in the file,
// readable by the JVM uid only (0400).
type InstanceState struct {
	Version    int    `json:"version"`
	ServerUUID string `json:"server_uuid"`
	SnapshotID string `json:"snapshot_id,omitempty"`
	RestoreID  string `json:"restore_id"` // "builder" while the snapshot is being built, a fresh random id on every restore
	RestoredAt string `json:"restored_at"`
	Port       int    `json:"port,omitempty"`
	Seed       string `json:"seed"`
}

// NewInstanceState fills a state with fresh entropy.
func NewInstanceState(serverUUID, snapshotID string, port int, restoreID string) (InstanceState, error) {
	b := make([]byte, 48)
	if _, err := rand.Read(b); err != nil {
		return InstanceState{}, err
	}
	if restoreID == "" {
		restoreID = hex.EncodeToString(b[:16])
	}
	return InstanceState{Version: 1, ServerUUID: serverUUID, SnapshotID: snapshotID, RestoreID: restoreID,
		RestoredAt: time.Now().UTC().Format(time.RFC3339Nano), Port: port, Seed: hex.EncodeToString(b[16:])}, nil
}

// WriteInstanceState atomically writes st to dir/InstanceFile, mode 0400, owned by uid (the JVM user). dir must exist.
func WriteInstanceState(dir string, uid int, st InstanceState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+InstanceFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o400); err != nil {
		return err
	}
	if err := os.Chown(tmp, uid, uid); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, InstanceFile))
}
