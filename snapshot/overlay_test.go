//go:build linux

package snapshot

import (
	"strings"
	"testing"
)

func TestOverlayOptions(t *testing.T) {
	if got := OverlayOptions("/l", "/u", "/w"); got != "lowerdir=/l,upperdir=/u,workdir=/w" {
		t.Fatalf("got %q", got)
	}
	for _, bad := range []string{"/a,b", "/a:b", `/a\b`} {
		if OverlayOptions(bad, "/u", "/w") != "" || OverlayOptions("/l", bad, "/w") != "" || OverlayOptions("/l", "/u", bad) != "" {
			t.Errorf("path %q would change the meaning of the option string and must be refused", bad)
		}
	}
}

func TestParseMountLine(t *testing.T) {
	line := `3711 41 0:176 / /srv/wings/lib/volumes/aaaa rw,relatime shared:1500 - overlay overlay rw,lowerdir=/var/lib/pterodactyl/snapshots/s/id/vol,upperdir=/x/up,workdir=/x/work`
	m, ok := parseMountLine(line)
	if !ok || m.Point != "/srv/wings/lib/volumes/aaaa" || m.Type != "overlay" || !strings.Contains(m.Opts, "lowerdir=/var/lib/pterodactyl/snapshots/s/id/vol") {
		t.Fatalf("parsed %+v ok=%v", m, ok)
	}
	if _, ok := parseMountLine("garbage"); ok {
		t.Fatal("garbage must not parse")
	}
	// a mount point with a space is octal-escaped by the kernel
	m, _ = parseMountLine(`1 2 0:1 / /srv/my\040dir rw - tmpfs tmpfs rw`)
	if m.Point != "/srv/my dir" {
		t.Fatalf("octal escape not decoded: %q", m.Point)
	}
}
