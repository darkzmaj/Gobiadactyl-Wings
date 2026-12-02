package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/go-connections/nat"
)

func baseSpec() (*container.Config, *container.HostConfig) {
	conf := &container.Config{
		User: "988:988", Image: "ghcr.io/pterodactyl/yolks:java_25", Entrypoint: []string{"/__cacert_entrypoint.sh"}, Cmd: []string{"/bin/bash", "/entrypoint.sh"},
		Env: []string{"SERVER_PORT=25570"}, Labels: map[string]string{"Service": "Pterodactyl"},
		ExposedPorts: nat.PortSet{"25570/tcp": {}, "25570/udp": {}},
	}
	host := &container.HostConfig{
		PortBindings:   nat.PortMap{"25570/tcp": {{HostIP: "172.18.0.1", HostPort: "25570"}}, "25570/udp": {{HostIP: "172.18.0.1", HostPort: "25570"}}},
		Mounts:         []mount.Mount{{Type: mount.TypeBind, Source: "/srv/vol", Target: "/home/container"}},
		ReadonlyRootfs: true, SecurityOpt: []string{"no-new-privileges"}, CapDrop: []string{"net_raw"},
	}
	return conf, host
}

func TestApplyRestoreShape(t *testing.T) {
	conf, host := baseSpec()
	rp := &RestorePlan{ConsoleDir: "/c", ImgDir: "/snap/img", BundleDir: "/opt/criu", ScriptsDir: "/scripts", SnapPort: 25565, JvmUID: 988, TimeoutSecs: 15, Caps: RestoreCaps}
	if err := applyRestore(conf, host, rp, 25570, "/__cacert_entrypoint.sh /bin/bash /entrypoint.sh"); err != nil {
		t.Fatal(err)
	}
	if conf.User != "0:0" || len(conf.Entrypoint) != 1 || conf.Entrypoint[0] != "/opt/gobia/restore-entry.sh" || conf.Cmd != nil {
		t.Fatalf("entrypoint/user wrong: %+v", conf)
	}
	if conf.Labels[labelRestore] != "1" {
		t.Fatal("restore containers must be labelled so Stop can recognise them")
	}
	var ro = map[string]bool{}
	for _, m := range host.Mounts {
		ro[m.Target] = m.ReadOnly
	}
	for _, tgt := range []string{"/img", "/opt/criu", "/opt/gobia"} {
		if r, ok := ro[tgt]; !ok || !r {
			t.Errorf("%s must be mounted read-only (present=%v readonly=%v)", tgt, ok, r)
		}
	}
	if r, ok := ro[ConsoleMountPoint]; !ok || r {
		t.Errorf("%s (the console FIFO directory) must be mounted read-write", ConsoleMountPoint)
	}
	if ro["/home/container"] {
		t.Error("the server volume stays read-write")
	}
	// isolation settings of an ordinary server container are untouched
	if !host.ReadonlyRootfs || len(host.SecurityOpt) != 1 || host.SecurityOpt[0] != "no-new-privileges" || len(host.CapDrop) != 1 || host.CapDrop[0] != "ALL" {
		t.Fatalf("restore weakened the container isolation: %+v", host)
	}
	if want := strings.Join(append(append([]string{}, RestoreCaps...), RestoreSupportCaps...), ","); strings.Join(host.CapAdd, ",") != want {
		t.Fatalf("caps %v, want %s", host.CapAdd, want)
	}
	for _, c := range host.CapAdd {
		if c == "SYS_RESOURCE" || c == "DAC_READ_SEARCH" {
			t.Errorf("%s belongs to the builder only", c)
		}
	}
	// the current allocation (25570) is published to the port the snapshot listens on (25565)
	if _, ok := host.PortBindings["25565/tcp"]; !ok || len(host.PortBindings) != 2 {
		t.Fatalf("port bindings not remapped: %+v", host.PortBindings)
	}
	if host.PortBindings["25565/udp"][0].HostPort != "25570" {
		t.Fatalf("host port must stay the allocation: %+v", host.PortBindings)
	}
	if _, ok := conf.ExposedPorts["25565/tcp"]; !ok {
		t.Fatal("exposed ports not remapped")
	}
	env := strings.Join(conf.Env, "\n")
	for _, want := range []string{"GOBIA_JVM_UID=988", "GOBIA_RESTORE_TIMEOUT=15", "GOBIA_FALLBACK_CMD=/__cacert_entrypoint.sh /bin/bash /entrypoint.sh"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s", want)
		}
	}
}

func TestApplyRestoreRefusesRootJVM(t *testing.T) {
	for _, uid := range []int{0, -1} {
		conf, host := baseSpec()
		if err := applyRestore(conf, host, &RestorePlan{JvmUID: uid}, 25570, "x"); err == nil {
			t.Fatalf("uid %d must be refused: the server JVM must never run as root", uid)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{"plain": "plain", "/bin/bash": "/bin/bash", "a b": "'a b'", "it's": `'it'\''s'`, "": "''"} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInstanceStateIsFreshPrivateAndAtomic(t *testing.T) {
	a, err := NewInstanceState("srv", "snap1", 25565, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewInstanceState("srv", "snap1", 25565, "")
	if a.RestoreID == b.RestoreID || a.Seed == b.Seed || len(a.RestoreID) != 32 || len(a.Seed) != 64 {
		t.Fatalf("restore id and seed must be fresh 128/256-bit values: %+v %+v", a, b)
	}
	if c, _ := NewInstanceState("srv", "snap1", 25565, "builder"); c.RestoreID != "builder" {
		t.Fatal("the builder state carries the fixed id \"builder\"")
	}
	dir := t.TempDir()
	if err := WriteInstanceState(dir, os.Getuid(), a); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, InstanceFile))
	if err != nil || fi.Mode().Perm() != 0o400 {
		t.Fatalf("instance.json must exist with mode 0400: %v %v", fi, err)
	}
	if err := WriteInstanceState(dir, os.Getuid(), b); err != nil { // overwriting an existing 0400 file must work (rename)
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, InstanceFile))
	if !strings.Contains(string(raw), b.RestoreID) || strings.Contains(string(raw), a.RestoreID) {
		t.Fatal("the second write must replace the first")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("no temp file may remain: %v", ents)
	}
}

func TestRestoreAndBuilderDropEverythingFirst(t *testing.T) {
	conf, host := baseSpec()
	rp := &RestorePlan{ConsoleDir: "/c", ImgDir: "/snap/img", BundleDir: "/opt/criu", ScriptsDir: "/scripts", SnapPort: 25565, JvmUID: 988, TimeoutSecs: 15, Caps: RestoreCaps}
	if err := applyRestore(conf, host, rp, 25570, "x"); err != nil {
		t.Fatal(err)
	}
	if len(host.CapDrop) != 1 || host.CapDrop[0] != "ALL" {
		t.Fatalf("a restore container must start from --cap-drop ALL, got %v", host.CapDrop)
	}
	for _, c := range host.CapAdd {
		if c == "NET_RAW" || c == "MKNOD" || c == "AUDIT_WRITE" {
			t.Errorf("unexpected capability %s", c)
		}
	}
	for _, c := range BuilderCaps {
		if c == "SYS_TIME" {
			t.Errorf("the builder does not hold %s (not needed for a dump)", c)
		}
	}
}

func TestHostDumpArgvConfinesTheTracer(t *testing.T) {
	argv := hostDumpArgv(4242, HostDumpCaps, []string{"dump", "-t", "413"})
	joined := strings.Join(argv, " ")
	for _, want := range []string{"nsenter -t 4242 -m -u -i -n -p --", "setpriv --bounding-set=-all,+checkpoint_restore,+sys_ptrace,+sys_admin,+sys_resource,+dac_read_search,+kill,+net_admin", "--inh-caps=-all", "/opt/criu/criu dump -t 413"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("%q missing from %q", want, joined)
		}
	}
	// no user namespace, no cgroup namespace join and no capability beyond the dump set
	for _, bad := range []string{" -U", " -C", "+sys_time", "+sys_module", "+dac_override"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("unexpected %q in %q", bad, joined)
		}
	}
	// the container itself carries nothing that is dangerous in host mode
	for _, c := range BuilderSupportCaps {
		if c == "SYS_ADMIN" || c == "SYS_PTRACE" || c == "NET_ADMIN" || c == "SYS_TIME" {
			t.Fatalf("builder support caps must not contain %s", c)
		}
	}
}
