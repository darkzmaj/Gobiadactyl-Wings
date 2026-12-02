package config

import "runtime"

// SnapshotConfiguration controls the experimental CRIU snapshot/restore feature. It is OFF unless a node
// administrator enables it here: nothing a server owner can change through the Panel (egg variables, startup
// command, files) switches it on. The capabilities a restore needs are powerful (see docs/CRIU.md), so only the
// servers listed in Servers can ever build or restore a snapshot.
type SnapshotConfiguration struct {
	// Enabled is the master switch. Default false.
	Enabled bool `default:"false" json:"enabled" yaml:"enabled"`

	// AcceptHostRootRisk must also be true for anything to happen. A restore runs CRIU as root with SYS_ADMIN, NET_ADMIN and SYS_TIME and
	// no user namespace, and a build runs an unconfined container: only for servers whose files nobody but the node administrator can
	// change (no subusers, no SFTP or file manager access, no third-party plugins). Never enable it for customer servers.
	AcceptHostRootRisk bool `default:"false" json:"accept_host_root_risk" yaml:"accept_host_root_risk"`

	// Servers lists the servers allowed to use snapshots. Only disposable servers (lobbies, minigame instances)
	// belong here: every restore starts from the snapshot's state and discards what the previous run changed.
	Servers []SnapshotServer `json:"servers" yaml:"servers"`

	// BundleDir holds the CRIU >= 4 userland bundle (criu wrapper + libraries), mounted read-only into containers.
	BundleDir string `default:"/opt/gobia-criu" json:"bundle_dir" yaml:"bundle_dir"`

	// Root is where snapshots are stored. Images contain process memory (tokens, keys): the directory is created
	// 0700 and must only be readable by root.
	Root string `default:"/var/lib/pterodactyl/snapshots" json:"root" yaml:"root"`

	// ScriptsDir is where Wings writes the (embedded) container entrypoints, read-only mounted into containers.
	ScriptsDir string `default:"/var/lib/pterodactyl/snapshots/.scripts" json:"scripts_dir" yaml:"scripts_dir"`

	// QuotaMB bounds the total size of all stored snapshots; a build that would exceed it is refused.
	QuotaMB int64 `default:"20480" json:"quota_mb" yaml:"quota_mb"`

	// RestoreTimeoutSeconds is the watchdog for `criu restore` inside the container (a damaged image can make
	// CRIU spin instead of failing). On expiry the container falls back to a normal start.
	RestoreTimeoutSeconds int `default:"15" json:"restore_timeout_seconds" yaml:"restore_timeout_seconds"`

	// MaxParallelRestores bounds simultaneous restores on this node (a restore is a CPU burst). 0 (default) = automatic: half of the CPUs, at
	// least 1 and at most 4. Measured on 4 cores: 1 or 2 restores at once take 0.9 s each, 4 at once 2.4 to 4.0 s, so more parallelism than
	// cores/2 only delays every restore.
	MaxParallelRestores int `default:"0" json:"max_parallel_restores" yaml:"max_parallel_restores"`

	// PrewarmIntervalMinutes: Wings reads the images and volumes of the newest snapshot of every listed builder server into the page cache at start
	// and then every this many minutes (cheap when they are still cached), so a restore does not wait for the disk after an idle period. Measured
	// with a 1 GB image: restore to first status reply 2.6 s median (up to 11.7 s) with a cold cache against 1.4 s warm. 0 disables.
	PrewarmIntervalMinutes int `default:"30" json:"prewarm_interval_minutes" yaml:"prewarm_interval_minutes"`

	// ImageVerification is how much of the CRIU image is hashed before every restore: "quick" (default) re-hashes the small metadata images (a
	// few MB: registers, mappings, descriptors) and checks the size of every file; "full" also hashes the multi-hundred-MB memory pages
	// (about 2 s per GB), which is the only way to notice a bit flip in memory contents. `GET .../snapshots?verify=1` always does the full check.
	ImageVerification string `default:"quick" json:"image_verification" yaml:"image_verification"`

	// JvmUID is the unprivileged uid the server JVM runs as inside snapshot and restore containers; it keeps
	// an empty capability set. Default: the Wings system user.
	JvmUID int `default:"0" json:"jvm_uid" yaml:"jvm_uid"`

	// WarmJoins is how many bot logins the builder performs before dumping, so the first real player does not
	// pay first-join class loading.
	WarmJoins int `default:"2" json:"warm_joins" yaml:"warm_joins"`

	// BuilderMemoryHeadroomMB is added to the server's memory limit for the build only: criu runs inside the same cgroup and
	// its page cache and buffers on top of a full JVM otherwise let the kernel OOM-kill the server mid-dump (observed).
	BuilderMemoryHeadroomMB int `default:"1024" json:"builder_memory_headroom_mb" yaml:"builder_memory_headroom_mb"`

	// JvmSeccomp applies Docker's default seccomp profile (for a process without capabilities) to the game JVM inside the builder, and
	// through the image to every restored server. Disable only to debug; the builder container itself runs without a profile.
	JvmSeccomp bool `default:"true" json:"jvm_seccomp" yaml:"jvm_seccomp"`

	// DumpSettleSeconds is how long the builder waits after the warm-up logins before it dumps. CRIU aborts ("pagemap-cache BUG") when a JVM
	// thread (JIT, GC) changes the memory map while the dump reads it; a longer settle time makes that less likely.
	DumpSettleSeconds int `default:"3" json:"dump_settle_seconds" yaml:"dump_settle_seconds"`

	// BuilderStartTimeoutSeconds bounds how long a build waits for the source server to become ready.
	BuilderStartTimeoutSeconds int `default:"180" json:"builder_start_timeout_seconds" yaml:"builder_start_timeout_seconds"`

	// RestoreCaps overrides the capabilities granted to the restore container's PID 1. Empty = the built-in set (see docs/CRIU.md).
	// Removing a capability the restore needs makes restores fail and fall back to normal starts; this knob exists so a node
	// administrator can verify which capabilities a given kernel really needs, and tighten the set.
	RestoreCaps []string `json:"restore_caps" yaml:"restore_caps"`

	// BuilderDump selects who runs `criu dump` during a build. "exec" (default, the behaviour verified on the development host) runs it inside the
	// builder container, which therefore needs seccomp=unconfined and CAP_SYS_ADMIN, SYS_PTRACE, SYS_RESOURCE, DAC_READ_SEARCH and CHECKPOINT_RESTORE.
	// "host" runs it from the Wings process, which joins the builder's namespaces with nsenter (needs nsenter and setpriv on the host) and is itself
	// restricted to those five capabilities: the builder container then keeps Docker's default seccomp profile and only SETPCAP/SETUID/SETGID, the
	// same weight as an ordinary server container. Validated in the cloud sandbox (cgroup v1); not yet on cgroup v2 / WSL2 hardware.
	BuilderDump string `default:"exec" json:"builder_dump" yaml:"builder_dump"`

	// BuilderCaps overrides the capabilities of the builder container (everything else is dropped). Empty = the built-in set (docker.BuilderCaps).
	BuilderCaps []string `json:"builder_caps" yaml:"builder_caps"`

	// UseOverlay makes a restore mount the snapshot's immutable volume as the lower layer of an overlayfs on the
	// server directory (instant reset, original inode numbers). Needs root and CAP_SYS_ADMIN.
	UseOverlay bool `default:"true" json:"use_overlay" yaml:"use_overlay"`

	// SecretPolicy controls what a build does when the server directory contains credentials or private keys (see snapshot.ScanVolume): the whole
	// JVM heap, secrets included, is stored in the image and shared by every clone. "warn" (default) records the findings (names and locations,
	// never values) in the snapshot's metadata and the log; "refuse" fails the build while a high-severity finding remains after SecretAllowlist.
	SecretPolicy string `default:"warn" json:"secret_policy" yaml:"secret_policy"`

	// SecretAllowlist lists findings accepted by the administrator: "path" or "path:key" entries (glob on the path relative to the server directory).
	SecretAllowlist []string `json:"secret_allowlist" yaml:"secret_allowlist"`

	// BuilderNetwork is the network of the builder container. "internal" (default) attaches it to a Wings-managed Docker network created with
	// Internal=true: no route to the outside, so a plugin cannot exfiltrate anything during the build and the snapshot cannot capture
	// state that depends on the Internet. "server" uses the network of the server's ordinary container (the behaviour before this option existed).
	// Any other value is the name of an existing Docker network.
	BuilderNetwork string `default:"internal" json:"builder_network" yaml:"builder_network"`
}

// SnapshotServer is one entry of SnapshotConfiguration.Servers.
type SnapshotServer struct {
	UUID string `json:"uuid" yaml:"uuid"`
	// Ephemeral must be true to allow restores: it acknowledges that every restore discards the server's changes.
	Ephemeral bool `json:"ephemeral" yaml:"ephemeral"`
	// Source, when set, is the uuid of another listed server whose snapshots this server restores from. Many disposable
	// instances can share one snapshot: the lower layer is immutable, each instance gets a private upper layer, console
	// pipe and published port. The source server itself builds the snapshots.
	Source string `json:"source" yaml:"source"`
}

// SnapshotServerAllowed reports the configuration entry for a server and whether it may restore snapshots.
func (c SnapshotConfiguration) ServerPolicy(uuid string) (SnapshotServer, bool) {
	if !c.Active() {
		return SnapshotServer{}, false
	}
	for _, s := range c.Servers {
		if s.UUID == uuid {
			return s, true
		}
	}
	return SnapshotServer{}, false
}

// Active reports whether the feature is switched on: both the master switch and the explicit risk acknowledgement.
func (c SnapshotConfiguration) Active() bool {
	return c.Enabled && c.AcceptHostRootRisk
}

// EffectiveParallelRestores resolves MaxParallelRestores: the configured value, or half of the CPUs (1 to 4) when it is 0.
func (c SnapshotConfiguration) EffectiveParallelRestores() int {
	if c.MaxParallelRestores > 0 {
		return c.MaxParallelRestores
	}
	n := runtime.NumCPU() / 2
	if n < 1 {
		n = 1
	}
	if n > 4 {
		n = 4
	}
	return n
}
