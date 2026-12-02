package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/internal/mcprobe"
	"github.com/pterodactyl/wings/snapshot"
)

// buildLimit serialises snapshot builds on a node: a build runs a whole extra server plus CRIU.
var buildLimit = make(chan struct{}, 1)

// BuildOptions parameterises BuildSnapshot.
type BuildOptions struct {
	Store      *snapshot.Store
	Cfg        config.SnapshotConfiguration
	ServerUUID string
	ServerDir  string // the live server directory; the server MUST be offline (the caller holds the power lock)
	JvmUID     int
	Log        func(format string, args ...any)
}

// BuilderCaps are what the dump needs, on top of `--cap-drop ALL` (the builder gets exactly this list; Wings' ordinary drop list would leave CHOWN and
// KILL in place). DAC_READ_SEARCH lets CRIU resolve inotify/fanotify handles of plugins; SYS_RESOURCE lets it read the rlimits of the unprivileged JVM;
// SETPCAP/SETUID/SETGID are for the entry script's `setpriv` (uid switch, empty bounding set); SYS_PTRACE/CHECKPOINT_RESTORE are kept because dumping a process
// of another uid needs them (a same-uid sandbox hides that). KILL: criu kills the dumped tree afterwards; without it a dump of the uid-988 JVM hangs forever
// (found on the WSL2 host, Phase 9). NET_ADMIN: criu's network lock (iptables) fails intermittently without it ("Could not process rule"). SYS_TIME was not needed. docker.snapshot.builder_caps overrides the list.
// They exist only in the short-lived builder container, never in a restore.
var BuilderCaps = []string{"CHECKPOINT_RESTORE", "SYS_PTRACE", "SYS_ADMIN", "SYS_RESOURCE", "DAC_READ_SEARCH", "SETPCAP", "SETUID", "SETGID", "KILL", "NET_ADMIN"}

// RestoreCaps are the capabilities of a restore container (granted to its PID 1 only).
// DAC_OVERRIDE and FOWNER are on top of the five CRIU needs in principle: Wings drops them from every server container,
// but CRIU recreates deleted-but-open files ("ghost" files such as JNA's temp libraries) inside directories that belong
// to the server uid. Only PID 1 of the restore container has them, only until the restore finished (restore-entry.sh then
// re-executes itself with an empty capability set except CAP_KILL).
// CHECKPOINT_RESTORE and SYS_PTRACE are not needed on the tested kernel (6.18, CRIU 4.2: removing either, or both, still restores; every
// other entry is needed, see docs/CRIU.md "Capability minimisation"). docker.snapshot.restore_caps can add them back for other kernels.
// CHOWN: CRIU re-creates deleted-but-open files ("ghost" files, e.g. the JNA temp library) and chowns them to the uid they had; found on the WSL2 host (Phase 9)
// with the uid-988 JVM, a root-owned sandbox never hit it.
var RestoreCaps = []string{"SYS_ADMIN", "NET_ADMIN", "SYS_TIME", "SETPCAP", "DAC_OVERRIDE", "FOWNER", "SYS_CHROOT", "CHOWN"}

// builderCapList is the capability set of the builder: the node override when given, the built-in set otherwise.
func builderCapList(cfg config.SnapshotConfiguration) []string {
	if len(cfg.BuilderCaps) > 0 {
		return append([]string{}, cfg.BuilderCaps...)
	}
	return append([]string{}, BuilderCaps...)
}

// BuilderSupportCaps are the capabilities of the builder container when criu runs from the host (BuilderDump "host"): only what the entry script
// needs to drop the game JVM to its unprivileged uid and apply its seccomp filter.
var BuilderSupportCaps = []string{"SETPCAP", "SETUID", "SETGID"}

// HostDumpCaps is the bounding set of the host-side criu process in "host" mode.
var HostDumpCaps = []string{"CHECKPOINT_RESTORE", "SYS_PTRACE", "SYS_ADMIN", "SYS_RESOURCE", "DAC_READ_SEARCH", "KILL", "NET_ADMIN"}

// hostDumpArgv builds the command that dumps jvmPID from the host: it joins the mount, uts, ipc, net and pid namespaces of the builder
// container (initPID), drops every capability but caps, and runs criu with criuArgs. The tracer is therefore not seccomp-filtered
// (the kernel refuses PTRACE_O_SUSPEND_SECCOMP to a filtered tracer), while the container it works on needs no dump privilege at all.
func hostDumpArgv(initPID int, caps, criuArgs []string) []string {
	var keep []string
	for _, c := range caps {
		keep = append(keep, "+"+strings.ToLower(c))
	}
	argv := []string{"nsenter", "-t", strconv.Itoa(initPID), "-m", "-u", "-i", "-n", "-p", "--",
		"setpriv", "--bounding-set=-all," + strings.Join(keep, ","), "--inh-caps=-all", "/opt/criu/criu"}
	return append(argv, criuArgs...)
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// BuildSnapshot starts a copy of the server in a dedicated builder container, waits until it answers a Minecraft status
// ping and accepts bot logins, checkpoints it with CRIU and records the snapshot. The live server directory is only read.
func (e *Environment) BuildSnapshot(ctx context.Context, o BuildOptions) (meta snapshot.Meta, err error) {
	select {
	case buildLimit <- struct{}{}:
		defer func() { <-buildLimit }()
	case <-ctx.Done():
		return meta, ctx.Err()
	}
	logf := o.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	t0 := time.Now()
	if o.JvmUID <= 0 {
		return meta, fmt.Errorf("snapshot: refusing to build with the JVM uid %d (must be an unprivileged uid; the restore would refuse it as well)", o.JvmUID)
	}
	if e.currentRestorePlan() != nil {
		return meta, errors.New("snapshot: a restore plan is active; build from an ordinary container spec")
	}
	props, rerr := snapshot.ReadNoFollow(filepath.Join(o.ServerDir, "server.properties"))
	if rerr != nil && !os.IsNotExist(rerr) {
		return meta, fmt.Errorf("snapshot: cannot read server.properties (a symlink is not accepted): %w", rerr)
	}
	for _, l := range strings.Split(string(props), "\n") {
		if strings.EqualFold(strings.TrimSpace(l), "enable-rcon=true") {
			return meta, errors.New("snapshot: refusing to snapshot a server with RCON enabled: its password would be shared by every clone")
		}
	}
	hygiene, herr := snapshot.ScanVolume(o.ServerDir)
	if herr != nil {
		return meta, errors.Wrap(herr, "snapshot: cannot scan the server directory for secrets")
	}
	hygiene = snapshot.Allowed(hygiene, o.Cfg.SecretAllowlist)
	for _, f := range hygiene {
		logf("hygiene: %s %s: %s %s (value not logged; it will be inside the snapshot image and shared by every clone)", f.Severity, f.Kind, f.File, f.Key)
	}
	if high := snapshot.High(hygiene); len(high) > 0 && strings.EqualFold(o.Cfg.SecretPolicy, "refuse") {
		return meta, fmt.Errorf("snapshot: %d credential/private-key finding(s) in the server directory (first: %s %s) and docker.snapshot.secret_policy is \"refuse\"; remove them, make them per-instance, or allow-list them", len(high), high[0].File, high[0].Key)
	}
	conf, host, err := e.containerSpec(ctx)
	if err != nil {
		return meta, err
	}
	image := conf.Image
	img, err := e.client.ImageInspect(ctx, image)
	if err != nil {
		return meta, errors.Wrap(err, "snapshot: image is not present locally; start the server once first")
	}
	criuBin := filepath.Join(o.Cfg.BundleDir, "criu")
	ident, err := snapshot.CurrentIdentity(criuBin, img.ID)
	if err != nil {
		return meta, err
	}
	if !strings.Contains(ident.CRIUVersion, "Version: 4") {
		return meta, fmt.Errorf("snapshot: CRIU 4.x is required, found %q", ident.CRIUVersion)
	}
	srvBytes, _ := snapshot.DirBytes(o.ServerDir)
	id, dir, err := o.Store.Create(o.ServerUUID, srvBytes+host.Memory)
	if err != nil {
		return meta, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	vol, imgDir := filepath.Join(dir, "vol"), filepath.Join(dir, "img")
	logf("copying server directory to %s", vol)
	if out, cerr := exec.CommandContext(ctx, "cp", "-a", "--reflink=auto", "-T", "--", o.ServerDir, vol).CombinedOutput(); cerr != nil {
		return meta, fmt.Errorf("snapshot: copy of the server directory failed: %w: %s", cerr, out)
	}
	if err = prepareVolume(vol, o.JvmUID); err != nil {
		return meta, err
	}

	// the image directory is root-only: the game JVM (an unprivileged uid) must not be able to alter the checkpoint while it is being written
	if err = os.MkdirAll(imgDir, 0o700); err != nil {
		return meta, err
	}
	if err = os.Chmod(imgDir, 0o700); err != nil {
		return meta, err
	}

	port, _ := strconv.Atoi(envValue(conf.Env, "SERVER_PORT"))
	if port == 0 {
		return meta, errors.New("snapshot: SERVER_PORT is not set for this server")
	}

	// ---- builder container
	bconf := *conf
	bconf.User = "0:0"
	bconf.Entrypoint = []string{"/opt/gobia/source-entry.sh"}
	bconf.Cmd = nil
	bconf.Hostname = "snapshot-" + id
	bconf.Env = append(append([]string{}, conf.Env...), "GOBIA_JVM_UID="+strconv.Itoa(o.JvmUID), "GOBIA_PID_BASE=400", "GOBIA_JVM_SECCOMP="+boolDigit(o.Cfg.JvmSeccomp))
	bconf.Labels = map[string]string{labelBuilder: "1", "gobia.snapshot-server": o.ServerUUID}
	bconf.ExposedPorts = nil
	bhost := *host
	bhost.PortBindings = nil
	if extra := int64(o.Cfg.BuilderMemoryHeadroomMB) * 1024 * 1024; extra > 0 && bhost.Memory > 0 {
		bhost.Memory += extra
		if bhost.MemorySwap > 0 {
			bhost.MemorySwap += extra
		}
	}
	bhost.Mounts = nil
	for _, m := range host.Mounts {
		if m.Target == "/home/container" {
			m.Source = vol
		}
		bhost.Mounts = append(bhost.Mounts, m)
	}
	consoleDir := filepath.Join(dir, "console")
	if err = PrepareConsole(consoleDir, o.JvmUID); err != nil {
		return meta, err
	}
	if ist, ierr := NewInstanceState(o.ServerUUID, id, port, "builder"); ierr != nil {
		return meta, ierr
	} else if err = WriteInstanceState(consoleDir, o.JvmUID, ist); err != nil {
		return meta, err
	}
	bhost.Mounts = append(bhost.Mounts,
		mount.Mount{Type: mount.TypeBind, Source: consoleDir, Target: ConsoleMountPoint},
		mount.Mount{Type: mount.TypeBind, Source: imgDir, Target: "/img"},
		mount.Mount{Type: mount.TypeBind, Source: o.Cfg.BundleDir, Target: "/opt/criu", ReadOnly: true},
		mount.Mount{Type: mount.TypeBind, Source: o.Cfg.ScriptsDir, Target: "/opt/gobia", ReadOnly: true},
	)
	if nm, nerr := e.builderNetworkMode(ctx, o.Cfg.BuilderNetwork, host.NetworkMode); nerr != nil {
		return meta, nerr
	} else {
		bhost.NetworkMode = nm
	}
	hostDump := strings.EqualFold(o.Cfg.BuilderDump, "host")
	bhost.CapDrop = []string{"ALL"}
	if hostDump {
		for _, tool := range []string{"nsenter", "setpriv"} {
			if _, lerr := exec.LookPath(tool); lerr != nil {
				return meta, fmt.Errorf("snapshot: builder_dump \"host\" needs %s on the node: %w", tool, lerr)
			}
		}
		bhost.CapAdd = append([]string{}, BuilderSupportCaps...)
		bhost.SecurityOpt = nil // Docker's default seccomp profile stays in force
	} else {
		bhost.CapAdd = builderCapList(o.Cfg)
		// CRIU's parasite injection uses syscalls the default seccomp profile blocks. The builder runs an admin-vetted
		// template only, and the JVM inside it drops every capability and sets no-new-privs.
		bhost.SecurityOpt = []string{"seccomp=unconfined"}
	}
	name := "gobia-snap-" + id
	created, err := e.client.ContainerCreate(ctx, &bconf, &bhost, nil, nil, name)
	if err != nil {
		return meta, errors.Wrap(err, "snapshot: cannot create the builder container")
	}
	defer func() {
		_ = e.client.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	}()
	if err = e.client.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return meta, errors.Wrap(err, "snapshot: cannot start the builder container")
	}
	insp, err := e.client.ContainerInspect(ctx, created.ID)
	if err != nil {
		return meta, err
	}
	ip := ""
	for _, n := range insp.NetworkSettings.Networks {
		if n.IPAddress != "" {
			ip = n.IPAddress
			break
		}
	}
	if ip == "" {
		return meta, errors.New("snapshot: builder container has no IP address")
	}
	addr := fmt.Sprintf("%s:%d", ip, port)
	logf("waiting for the source server at %s", addr)
	if _, err = mcprobe.WaitStatus(addr, time.Now().Add(time.Duration(o.Cfg.BuilderStartTimeoutSeconds)*time.Second), 50*time.Millisecond); err != nil {
		return meta, err
	}
	for i := 0; i < o.Cfg.WarmJoins; i++ {
		if i > 0 {
			time.Sleep(4500 * time.Millisecond) // Paper refuses a second login from one address within 4 s (connection-throttle)
		}
		if _, err = mcprobe.Join(addr, fmt.Sprintf("warmup%d", i), "", mcprobe.DefaultProtocol, 30*time.Second, 2*time.Second); err != nil {
			return meta, errors.Wrap(err, "snapshot: warm-up join failed")
		}
	}
	time.Sleep(time.Duration(o.Cfg.DumpSettleSeconds) * time.Second) // let the join-triggered work (chunk loading, saves, GC, JIT) settle before the dump

	code, out, err := e.execAs(ctx, created.ID, "0", "cat", "/tmp/jpid")
	if err != nil || code != 0 {
		return meta, fmt.Errorf("snapshot: cannot read the server pid (rc=%d): %v %s", code, err, out)
	}
	jpid := strings.TrimSpace(out)
	var rss int64
	if _, o, _ := e.execAs(ctx, created.ID, "0", "sh", "-c", "awk '/^VmRSS:/{print $2}' /proc/"+jpid+"/status"); o != "" {
		kb, _ := strconv.ParseInt(strings.TrimSpace(o), 10, 64)
		rss = kb * 1024
	}
	// The builder got extra memory so criu can run next to a full JVM; the restored server will not have it. A server that
	// already uses (nearly) its whole limit would be OOM-killed when restored, so refuse to produce such a snapshot.
	if host.Memory > 0 && rss > host.Memory/100*92 {
		return meta, fmt.Errorf("snapshot: the server uses %d MB resident but its memory limit is %d MB; it could not be restored within that limit. Raise the server's memory limit or reduce its plugins, then rebuild", rss>>20, host.Memory>>20)
	}
	logf("dumping pid %s", jpid)
	d0 := time.Now()
	criuArgs := []string{"dump", "-t", jpid, "-D", "/img", "--tcp-close", "--file-locks", "--shell-job", "-v2", "-o", "dump.log"}
	if hostDump {
		code, out, err = 0, "", nil
		if insp.State == nil || insp.State.Pid <= 0 {
			err = errors.New("the builder container has no init pid")
		} else {
			argv := hostDumpArgv(insp.State.Pid, HostDumpCaps, criuArgs)
			var b []byte
			b, err = exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
			out = string(b)
			if err != nil {
				code = 1
			}
		}
	} else {
		code, out, err = e.execAs(ctx, created.ID, "0", append([]string{"/opt/criu/criu"}, criuArgs...)...)
	}
	if err != nil || code != 0 {
		tail := ""
		if lb, rerr := os.ReadFile(filepath.Join(imgDir, "dump.log")); rerr == nil {
			var errs []string
			for _, l := range strings.Split(string(lb), "\n") {
				if strings.Contains(l, "Error") {
					errs = append(errs, l)
				}
			}
			if len(errs) > 5 {
				errs = errs[len(errs)-5:]
			}
			tail = strings.Join(errs, "\n")
		}
		keepDumpLog(imgDir)
		return meta, fmt.Errorf("snapshot: criu dump failed (rc=%d): %v %s %s", code, err, out, tail)
	}
	dumpSecs := time.Since(d0).Seconds()
	_ = e.client.ContainerRemove(ctx, created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})

	// Images contain process memory: make them readable by root only even if the store directory were ever exposed.
	// The directory was writable inside the builder: accept only directories and regular files (no links, devices or FIFOs, which a
	// process in the builder could plant to redirect this walk or the later restore), and never follow anything.
	if err = sealImageDir(imgDir); err != nil {
		return meta, err
	}
	imgBytes, _ := snapshot.DirBytes(imgDir)
	if imgBytes == 0 {
		return meta, errors.New("snapshot: criu produced no image")
	}
	imgFiles, err := snapshot.HashImg(imgDir)
	if err != nil {
		return meta, err
	}
	manifest, volBytes, err := snapshot.Manifest(vol)
	if err != nil {
		return meta, err
	}
	meta = snapshot.Meta{
		ID: id, ServerUUID: o.ServerUUID, CreatedAt: time.Now().UTC(), Identity: ident,
		JvmUID: o.JvmUID, RestoreCaps: RestoreCaps, StartupHash: hashString(envValue(conf.Env, "STARTUP")),
		ImgBytes: imgBytes, VolManifest: manifest, VolBytes: volBytes, BuildSeconds: time.Since(t0).Seconds(), DumpSeconds: dumpSecs,
		ConsoleFIFO: true, WarmJoins: o.Cfg.WarmJoins, ContainerImage: image, ContainerPort: port,
		MemoryLimit: host.Memory, RSSBytes: rss, Hygiene: hygiene, ImgFiles: imgFiles,
	}
	if err = o.Store.Commit(meta); err != nil {
		return snapshot.Meta{}, err
	}
	logf("snapshot %s ready: image %d MB, dump %.1fs, build %.1fs", id, imgBytes>>20, dumpSecs, meta.BuildSeconds)
	return meta, nil
}

// BuilderNetworkName is the Wings-managed internal network used by builders when docker.snapshot.builder_network is "internal".
const BuilderNetworkName = "gobia_snapshot_builder"

// builderNetworkMode resolves docker.snapshot.builder_network to the network mode of the builder container and, for "internal", creates the
// network on first use. An internal Docker network has no gateway to the outside; the host (Wings) still reaches the containers on it, which is
// all the build needs (readiness probe and warm-up logins connect to the builder's IP).
func (e *Environment) builderNetworkMode(ctx context.Context, mode string, serverMode container.NetworkMode) (container.NetworkMode, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "server":
		return serverMode, nil
	case "", "internal":
		if _, err := e.client.NetworkInspect(ctx, BuilderNetworkName, network.InspectOptions{}); err != nil {
			if !cerrdefs.IsNotFound(err) {
				return "", errors.Wrap(err, "snapshot: cannot inspect the builder network")
			}
			if _, err := e.client.NetworkCreate(ctx, BuilderNetworkName, network.CreateOptions{
				Driver: "bridge", Internal: true, Attachable: false, Labels: map[string]string{"Service": "Pterodactyl", "gobia.snapshot-builder": "1"},
			}); err != nil && !cerrdefs.IsConflict(err) {
				return "", errors.Wrap(err, "snapshot: cannot create the internal builder network")
			}
		}
		return container.NetworkMode(BuilderNetworkName), nil
	default:
		return container.NetworkMode(mode), nil
	}
}

// execAs runs a command in a container as the given user and returns its exit code and combined output.
func (e *Environment) execAs(ctx context.Context, id, user string, cmd ...string) (int, string, error) {
	ex, err := e.client.ContainerExecCreate(ctx, id, container.ExecOptions{User: user, Cmd: cmd, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return -1, "", err
	}
	att, err := e.client.ContainerExecAttach(ctx, ex.ID, container.ExecAttachOptions{})
	if err != nil {
		return -1, "", err
	}
	defer att.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, att.Reader)
	insp, err := e.client.ContainerExecInspect(ctx, ex.ID)
	if err != nil {
		return -1, out.String(), err
	}
	return insp.ExitCode, out.String(), nil
}

// sealImageDir makes a freshly dumped CRIU image root-only and rejects anything in it that is not a directory or a regular file.
func sealImageDir(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0, !d.IsDir() && !d.Type().IsRegular():
			return fmt.Errorf("snapshot: unexpected entry %q in the image directory (only regular files are accepted)", p)
		case d.IsDir():
			return os.Chmod(p, 0o700)
		default:
			return os.Chmod(p, 0o600)
		}
	})
}

// prepareVolume creates, as root and before any container starts, the two things the snapshot container needs inside the
// volume: the JVM's private tmpdir, which belongs to the server uid.
// The copy comes from a server directory its owner controls, so .tmp may be a symlink to anywhere on the host: remove whatever is
// there (RemoveAll never follows a symlink) and create a fresh directory, then change its owner without following links.
func prepareVolume(vol string, uid int) error {
	tmp := filepath.Join(vol, ".tmp")
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return err
	}
	return os.Lchown(tmp, uid, uid)
}

// keepDumpLog preserves CRIU's dump log of a failed build next to the server's snapshots (the build's image directory is
// removed on failure), so the reason for the failure can still be read: <root>/<server>/last-build-failure.log.
func keepDumpLog(imgDir string) {
	b, err := os.ReadFile(filepath.Join(imgDir, "dump.log"))
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(imgDir)), "last-build-failure.log"), b, 0o600)
}

func boolDigit(v bool) string {
	if v {
		return "1"
	}
	return "0"
}
