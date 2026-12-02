package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/environment/docker"
	"github.com/pterodactyl/wings/snapshot"
)

// Restore modes accepted by the power API (`restore` parameter of the start action).
const (
	RestoreAuto  = "auto"  // restore when a valid snapshot exists and the node policy allows it, otherwise start normally
	RestoreForce = "force" // like auto, but refuse to start (instead of starting normally) when a restore is not possible
	RestoreNever = "never" // always start normally
)

// snapshotRuntime is the per-server transient state of the feature. It lives outside the Server struct so the
// feature stays one self-contained file.
type snapshotRuntime struct {
	mode      atomic.Value // string
	restoring atomic.Bool  // the current start is a restore
	building  atomic.Bool
	lastWhy   atomic.Value // string: why the last start was not a restore

	startedAt atomic.Int64 // unix nanoseconds when the current restore start was prepared
	nonce     atomic.Value // string: the current restore start's marker nonce

	restores  atomic.Int64
	failures  atomic.Int64 // restores that failed inside the container (criu error, watchdog)
	fallbacks atomic.Int64 // failed restores that ended in a normal cold start
	lastMs    atomic.Int64 // wall time from start request to "restore complete" of the last successful restore
}

// snapshotSource returns the server whose snapshots this server uses (itself unless the node policy names a source).
func (s *Server) snapshotSource() (string, bool) {
	pol, ok := s.SnapshotPolicy()
	if !ok {
		return "", false
	}
	if pol.Source != "" {
		return pol.Source, true
	}
	return s.ID(), true
}

var (
	snapRuntime sync.Map // server id -> *snapshotRuntime

	snapStoreOnce sync.Once
	snapStore     *snapshot.Store
	snapStoreErr  error

	// restoreSlots bounds simultaneous restores on the node: each one is a CPU burst.
	restoreSlotsOnce sync.Once
	restoreSlots     chan struct{}

	identityMu    sync.Mutex
	identityCache struct {
		image string
		at    time.Time
		id    snapshot.Identity
	}
)

func (s *Server) snap() *snapshotRuntime {
	v, _ := snapRuntime.LoadOrStore(s.ID(), &snapshotRuntime{})
	return v.(*snapshotRuntime)
}

// SnapshotPolicy returns the node-level policy entry for this server. Servers not listed (or all servers while the
// feature is disabled) can neither build nor restore snapshots, whatever the Panel or the server owner configure.
func (s *Server) SnapshotPolicy() (config.SnapshotServer, bool) {
	return config.Get().Docker.Snapshot.ServerPolicy(s.ID())
}

// SnapshotStore opens the snapshot store (once) and installs the container entrypoints.
func SnapshotStore() (*snapshot.Store, error) {
	snapStoreOnce.Do(func() {
		c := config.Get().Docker.Snapshot
		if snapStore, snapStoreErr = snapshot.NewStore(c.Root, c.QuotaMB<<20); snapStoreErr != nil {
			return
		}
		snapStoreErr = snapshot.InstallScripts(c.ScriptsDir)
	})
	return snapStore, snapStoreErr
}

func (s *Server) dockerEnv() (*docker.Environment, error) {
	e, ok := s.Environment.(*docker.Environment)
	if !ok {
		return nil, errors.New("snapshots need the Docker environment")
	}
	return e, nil
}

func (s *Server) jvmUID() int {
	if u := config.Get().Docker.Snapshot.JvmUID; u > 0 {
		return u
	}
	return config.Get().System.User.Uid
}

// SetRestoreMode sets how the next start treats snapshots (auto, force or never).
func (s *Server) SetRestoreMode(mode string) error {
	switch mode {
	case "", RestoreAuto:
		mode = RestoreAuto
	case RestoreForce, RestoreNever:
	default:
		return fmt.Errorf("unknown restore mode %q", mode)
	}
	s.snap().mode.Store(mode)
	return nil
}

func (s *Server) restoreMode() string {
	if v, ok := s.snap().mode.Load().(string); ok && v != "" {
		return v
	}
	return RestoreAuto
}

// ListSnapshots returns this server's snapshots, newest first.
func (s *Server) ListSnapshots() ([]snapshot.Meta, error) {
	if _, ok := s.SnapshotPolicy(); !ok {
		return nil, errors.New("snapshots are not enabled for this server on this node")
	}
	st, err := SnapshotStore()
	if err != nil {
		return nil, err
	}
	src, _ := s.snapshotSource()
	return st.List(src)
}

// DeleteSnapshot removes a snapshot; if the server's directory currently shows it, the view is detached first.
func (s *Server) DeleteSnapshot(id string) error {
	if _, ok := s.SnapshotPolicy(); !ok {
		return errors.New("snapshots are not enabled for this server on this node")
	}
	st, err := SnapshotStore()
	if err != nil {
		return err
	}
	if src, _ := s.snapshotSource(); src != s.ID() {
		return errors.New("this server restores from another server's snapshots; delete them there")
	}
	if s.powerLock.IsLocked() || s.Environment.State() != environment.ProcessOfflineState {
		return errors.New("stop the server before deleting its snapshot")
	}
	_ = snapshot.UnmountRun(s.Filesystem().Path())
	return st.Delete(s.ID(), id)
}

// BuildSnapshot creates a snapshot of the (stopped) server. It holds the power lock for the whole build, so no start,
// stop or restart can interleave, and refuses servers that are not allowed to use snapshots.
func (s *Server) BuildSnapshot(ctx context.Context) (snapshot.Meta, error) {
	cfg := config.Get().Docker.Snapshot
	if _, ok := s.SnapshotPolicy(); !ok {
		return snapshot.Meta{}, errors.New("snapshots are not enabled for this server on this node")
	}
	if src, _ := s.snapshotSource(); src != s.ID() {
		return snapshot.Meta{}, errors.New("this server restores from another server's snapshots; build them on the source server")
	}
	if s.IsInstalling() || s.IsTransferring() || s.IsRestoring() {
		return snapshot.Meta{}, errors.New("the server is busy")
	}
	if !s.snap().building.CompareAndSwap(false, true) {
		return snapshot.Meta{}, errors.New("a snapshot build is already running for this server")
	}
	defer s.snap().building.Store(false)
	if err := s.powerLock.TryAcquire(ctx); err != nil {
		return snapshot.Meta{}, errors.Wrap(err, "could not take the power lock")
	}
	defer s.powerLock.Release()
	if s.Environment.State() != environment.ProcessOfflineState {
		return snapshot.Meta{}, errors.New("the server must be stopped to build a snapshot")
	}
	st, err := SnapshotStore()
	if err != nil {
		return snapshot.Meta{}, err
	}
	env, err := s.dockerEnv()
	if err != nil {
		return snapshot.Meta{}, err
	}
	// A previous start may have left its restore plan on the environment; the build uses an ordinary container spec.
	env.SetRestorePlan(nil)
	// The build must start from the server's real files: if a previous run left the snapshot view mounted, detach it first.
	_ = snapshot.UnmountRun(s.Filesystem().Path())
	if err := s.Sync(); err != nil {
		return snapshot.Meta{}, errors.WithMessage(err, "unable to sync server data from Panel instance")
	}
	if s.IsSuspended() {
		return snapshot.Meta{}, ErrSuspended
	}
	s.UpdateConfigurationFiles() // ports/ip in the config files are what the snapshot will contain
	if err := s.Filesystem().Chown("/"); err != nil {
		return snapshot.Meta{}, err
	}
	s.PublishConsoleOutputFromDaemon("Building a snapshot of this server, this takes a minute...")
	var meta snapshot.Meta
	// A CRIU dump of a busy JVM occasionally aborts (a thread changes the memory map while it is being frozen, seen about once in
	// ten builds). The failed attempt leaves nothing behind and the build works on a copy, so trying again is safe.
	for attempt := 1; ; attempt++ {
		meta, err = env.BuildSnapshot(ctx, docker.BuildOptions{
			Store: st, Cfg: cfg, ServerUUID: s.ID(), ServerDir: s.Filesystem().Path(), JvmUID: s.jvmUID(),
			Log: func(f string, a ...any) { s.Log().Infof("snapshot: "+f, a...) },
		})
		if err == nil || attempt >= 3 || !strings.Contains(err.Error(), "criu dump failed") {
			break
		}
		s.Log().WithError(err).Warnf("snapshot: dump failed on attempt %d, retrying", attempt)
	}
	if err != nil {
		s.Log().WithError(err).Error("snapshot build failed")
		return snapshot.Meta{}, err
	}
	_, _ = st.Prune(s.ID(), 2) // keep the newest two: the previous one is the rollback
	return meta, nil
}

// currentIdentity caches the host identity for a few seconds: reading it runs `criu --version`.
func (s *Server) currentIdentity(env *docker.Environment, imageID string) (snapshot.Identity, error) {
	identityMu.Lock()
	defer identityMu.Unlock()
	// The cache must not hide a bundle that disappeared in the meantime (Docker could not start the restore container).
	if _, err := os.Stat(config.Get().Docker.Snapshot.BundleDir + "/criu"); err != nil {
		identityCache.at = time.Time{}
		return snapshot.Identity{}, errors.Wrap(err, "snapshot: the CRIU bundle is not available")
	}
	if identityCache.image == imageID && time.Since(identityCache.at) < 30*time.Second {
		return identityCache.id, nil
	}
	id, err := snapshot.CurrentIdentity(config.Get().Docker.Snapshot.BundleDir+"/criu", imageID)
	if err != nil {
		return id, err
	}
	identityCache.image, identityCache.at, identityCache.id = imageID, time.Now(), id
	return id, nil
}

// prepareRestore decides whether the start that is about to happen is a restore. It returns true when the environment
// has been given a restore plan (and the server directory switched to the snapshot view); false means "start normally",
// with the reason logged and kept for the status API. In RestoreForce mode a refusal becomes an error.
func (s *Server) prepareRestore(ctx context.Context) (bool, error) {
	rt := s.snap()
	rt.restoring.Store(false)
	mode := s.restoreMode()
	rt.mode.Store(RestoreAuto) // the mode applies to exactly one start
	cfg := config.Get().Docker.Snapshot
	env, derr := s.dockerEnv()
	if derr == nil {
		env.SetRestorePlan(nil)
	}
	why := func(format string, a ...any) (bool, error) {
		m := fmt.Sprintf(format, a...)
		rt.lastWhy.Store(m)
		if mode == RestoreForce {
			return false, errors.New("snapshot restore refused: " + m)
		}
		if mode != RestoreNever {
			s.Log().Info("snapshot: starting normally: " + m)
		}
		return false, nil
	}
	pol, ok := s.SnapshotPolicy()
	if !ok || mode == RestoreNever {
		return false, nil
	}
	if !pol.Ephemeral {
		return why("this server is not marked ephemeral in the node configuration")
	}
	if derr != nil {
		return why("%v", derr)
	}
	st, err := SnapshotStore()
	if err != nil {
		return why("snapshot store unavailable: %v", err)
	}
	src, _ := s.snapshotSource()
	list, err := st.List(src)
	if err != nil || len(list) == 0 {
		return why("no snapshot exists")
	}
	meta := list[0]
	if meta.JvmUID != s.jvmUID() {
		return why("snapshot %s was built for jvm uid %d, the node now uses %d", meta.ID, meta.JvmUID, s.jvmUID())
	}
	if meta.StartupHash != "" && meta.StartupHash != env.StartupHash() {
		return why("the server's startup command changed since snapshot %s was built", meta.ID)
	}
	if lim := s.Environment.Config().Limits().BoundedMemoryLimit(); meta.MemoryLimit > 0 && lim > 0 && lim < meta.MemoryLimit {
		return why("the memory limit (%d MB) is below the %d MB snapshot %s was built with", lim>>20, meta.MemoryLimit>>20, meta.ID)
	}
	img, err := env.ImageID(ctx)
	if err != nil {
		return why("cannot inspect the container image: %v", err)
	}
	now, err := s.currentIdentity(env, img)
	if err != nil {
		return why("%v", err)
	}
	if bad := meta.Mismatches(now); len(bad) > 0 {
		return why("snapshot %s is not valid on this host: %s", meta.ID, bad[0])
	}
	if bad := st.ValidateQuick(meta); len(bad) > 0 {
		return why("snapshot %s failed validation: %s", meta.ID, bad[0])
	}
	if strings.EqualFold(cfg.ImageVerification, "full") {
		if dir, derr := st.Dir(meta.ServerUUID, meta.ID); derr != nil {
			return why("snapshot %s: %v", meta.ID, derr)
		} else if bad := snapshot.VerifyImg(filepath.Join(dir, "img"), meta.ImgFiles, true); len(bad) > 0 {
			return why("snapshot %s failed the full image check: %s", meta.ID, bad[0])
		}
	}
	if !cfg.UseOverlay {
		return why("overlay volumes are disabled; restore needs them")
	}
	// bounded concurrency: a restore is a burst of CPU
	restoreSlotsOnce.Do(func() {
		n := cfg.EffectiveParallelRestores()
		restoreSlots = make(chan struct{}, n)
	})
	select {
	case restoreSlots <- struct{}{}:
	case <-time.After(30 * time.Second):
		return why("too many restores are running")
	case <-ctx.Done():
		return false, ctx.Err()
	}
	released := false
	release := func() {
		if !released {
			released = true
			<-restoreSlots
		}
	}
	dir, _ := st.Dir(src, meta.ID)
	if err := snapshot.MountRun(dir, s.ID(), s.Filesystem().Path()); err != nil {
		release()
		return why("cannot mount the snapshot volume: %v", err)
	}
	consoleDir := filepath.Join(cfg.Root, ".console", s.ID())
	if err := docker.PrepareConsole(consoleDir, meta.JvmUID); err != nil {
		release()
		return why("cannot prepare the console pipe: %v", err)
	}
	if ist, ierr := docker.NewInstanceState(s.ID(), meta.ID, meta.ContainerPort, ""); ierr != nil {
		release()
		return why("cannot create the per-instance state: %v", ierr)
	} else if werr := docker.WriteInstanceState(consoleDir, meta.JvmUID, ist); werr != nil {
		release()
		return why("cannot write the per-instance state: %v", werr)
	}
	nonce, nerr := markerNonce()
	if nerr != nil {
		release()
		return why("cannot create the restore marker nonce: %v", nerr)
	}
	env.SetRestorePlan(&docker.RestorePlan{
		ConsoleDir: consoleDir, ImgDir: dir + "/img", BundleDir: cfg.BundleDir, ScriptsDir: cfg.ScriptsDir, SnapPort: meta.ContainerPort,
		JvmUID: meta.JvmUID, TimeoutSecs: cfg.RestoreTimeoutSeconds, Caps: restoreCaps(cfg), Nonce: nonce,
	})
	rt.nonce.Store(nonce)
	rt.restoring.Store(true)
	rt.startedAt.Store(time.Now().UnixNano())
	rt.lastWhy.Store("")
	s.Log().WithField("snapshot", meta.ID).Info("snapshot: restoring instead of booting")
	// give the slot back once the server is up or the restore had every chance to finish
	go func() {
		defer release()
		deadline := time.Now().Add(time.Duration(cfg.RestoreTimeoutSeconds+60) * time.Second)
		for time.Now().Before(deadline) {
			if s.Environment.State() != environment.ProcessStartingState {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	return true, nil
}

// SnapshotStatus is what the status endpoint returns.
type SnapshotStatus struct {
	Enabled       bool            `json:"enabled"`
	Ephemeral     bool            `json:"ephemeral"`
	Mode          string          `json:"mode"`
	Building      bool            `json:"building"`
	Restoring     bool            `json:"restoring"`
	NotRestoredBy string          `json:"not_restored_because,omitempty"`
	Source        string          `json:"source,omitempty"`
	Restores      int64           `json:"restores"`
	Failures      int64           `json:"restore_failures"`
	Fallbacks     int64           `json:"cold_start_fallbacks"`
	LastRestoreMs int64           `json:"last_restore_ms"`
	Snapshots     []snapshot.Meta `json:"snapshots"`
	// Validation is only filled when requested (?verify=1): per snapshot id, the reasons it would not be restored on this host
	// now (host identity, image size, immutable volume manifest). An empty list means valid.
	Validation map[string][]string `json:"validation,omitempty"`
}

// SnapshotStatus reports the node policy and the stored snapshots for this server.
func (s *Server) SnapshotStatus(verify bool) SnapshotStatus {
	pol, ok := s.SnapshotPolicy()
	out := SnapshotStatus{Enabled: ok, Ephemeral: ok && pol.Ephemeral, Mode: s.restoreMode(),
		Building: s.snap().building.Load(), Restoring: s.snap().restoring.Load(),
		Restores: s.snap().restores.Load(), Failures: s.snap().failures.Load(), Fallbacks: s.snap().fallbacks.Load(),
		LastRestoreMs: s.snap().lastMs.Load()}
	if src, _ := s.snapshotSource(); ok && src != s.ID() {
		out.Source = src
	}
	if why, _ := s.snap().lastWhy.Load().(string); why != "" {
		out.NotRestoredBy = why
	}
	if ok {
		if l, err := s.ListSnapshots(); err == nil {
			out.Snapshots = l
			if verify {
				out.Validation = s.verifySnapshots(l)
			}
		}
	}
	return out
}

// onRestoreMarker reacts to the markers the restore entrypoint prints. It only acts during a start that really is a
// restore, so console output of an ordinary server can never trigger it:
//
//	GOBIA-RESTORED       CRIU resurrected the server: move to the running state, record the restore time
//	GOBIA-RESTORE-FAILED CRIU failed inside the container (counted; the container falls back to a normal start or exits)
//	GOBIA-FALLBACK       the container is starting the server the ordinary way
func (s *Server) onRestoreMarker(line []byte) {
	rt := s.snap()
	if !rt.restoring.Load() || s.Environment.State() != environment.ProcessStartingState {
		return
	}
	nonce, _ := rt.nonce.Load().(string)
	if nonce == "" {
		return
	}
	switch {
	case containsMarker(line, "GOBIA-RESTORED "+nonce):
		ms := time.Since(time.Unix(0, rt.startedAt.Load())).Milliseconds()
		rt.lastMs.Store(ms)
		rt.restores.Add(1)
		s.Log().WithField("restore_ms", ms).Info("snapshot: restore complete, server is running")
		s.Environment.SetState(environment.ProcessRunningState)
	case containsMarker(line, "GOBIA-RESTORE-FAILED "+nonce):
		rt.failures.Add(1)
		s.Log().Warn("snapshot: the restore failed inside the container; see the console for the CRIU error")
	case containsMarker(line, "GOBIA-FALLBACK "+nonce):
		rt.fallbacks.Add(1)
		rt.restoring.Store(false) // from here on the ordinary done-line detection applies
		s.Log().Warn("snapshot: falling back to a normal start")
	}
}

// markerNonce is a random per-start secret: the restored server cannot read the supervisor's environment, so it cannot print it.
func markerNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func containsMarker(b []byte, marker string) bool {
	n := len(marker)
	for i := 0; i+n <= len(b); i++ {
		if string(b[i:i+n]) == marker {
			return true
		}
	}
	return false
}

var _ = log.Fields{}

// verifySnapshots runs the full validation (including the volume manifest) for each snapshot against the current host.
func (s *Server) verifySnapshots(list []snapshot.Meta) map[string][]string {
	out := map[string][]string{}
	st, err := SnapshotStore()
	env, derr := s.dockerEnv()
	if err != nil || derr != nil {
		return out
	}
	img, err := env.ImageID(context.Background())
	if err != nil {
		for _, m := range list {
			out[m.ID] = []string{"cannot inspect the container image: " + err.Error()}
		}
		return out
	}
	now, err := s.currentIdentity(env, img)
	if err != nil {
		for _, m := range list {
			out[m.ID] = []string{err.Error()}
		}
		return out
	}
	for _, m := range list {
		out[m.ID] = st.Validate(m, now)
	}
	return out
}

// restoreCaps is the capability set for a restore container: the node override when given, the built-in set otherwise.
func restoreCaps(cfg config.SnapshotConfiguration) []string {
	if len(cfg.RestoreCaps) > 0 {
		return cfg.RestoreCaps
	}
	return docker.RestoreCaps
}
