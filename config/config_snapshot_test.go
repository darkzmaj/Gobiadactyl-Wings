package config

import (
	"testing"

	"github.com/creasty/defaults"
)

func TestSnapshotDisabledByDefault(t *testing.T) {
	var c SnapshotConfiguration
	if c.Enabled {
		t.Fatal("the feature must be off unless a node administrator enables it")
	}
	if _, ok := c.ServerPolicy("any"); ok {
		t.Fatal("no server may use snapshots while the feature is disabled")
	}
}

func TestSnapshotPolicyIsPerServer(t *testing.T) {
	c := SnapshotConfiguration{Enabled: true, AcceptHostRootRisk: true, Servers: []SnapshotServer{
		{UUID: "a", Ephemeral: true},
		{UUID: "b", Ephemeral: true, Source: "a"},
		{UUID: "c"}, // listed but not acknowledged as disposable
	}}
	if p, ok := c.ServerPolicy("a"); !ok || !p.Ephemeral || p.Source != "" {
		t.Fatalf("a: %+v %v", p, ok)
	}
	if p, ok := c.ServerPolicy("b"); !ok || p.Source != "a" {
		t.Fatalf("b: %+v %v", p, ok)
	}
	if p, ok := c.ServerPolicy("c"); !ok || p.Ephemeral {
		t.Fatalf("c must be listed but not ephemeral: %+v %v", p, ok)
	}
	if _, ok := c.ServerPolicy("unlisted"); ok {
		t.Fatal("an unlisted server must not get snapshot access, whatever the Panel configures")
	}
	c.Enabled = false
	if _, ok := c.ServerPolicy("a"); ok {
		t.Fatal("disabling the feature must revoke every server")
	}
}

func TestSnapshotHardeningDefaults(t *testing.T) {
	var c SnapshotConfiguration
	if err := defaults.Set(&c); err != nil {
		t.Fatal(err)
	}
	if c.Enabled {
		t.Fatal("default configuration must keep the feature disabled")
	}
	if c.BuilderNetwork != "internal" {
		t.Fatalf("builders must default to the internal (no egress) network, got %q", c.BuilderNetwork)
	}
	if c.SecretPolicy != "warn" {
		t.Fatalf("secret policy default is warn, got %q", c.SecretPolicy)
	}
	if !c.JvmSeccomp || !c.UseOverlay {
		t.Fatal("jvm seccomp and overlay clones must default to on")
	}
	if c.ImageVerification != "quick" {
		t.Fatalf("image verification default is quick, got %q", c.ImageVerification)
	}
	if n := c.EffectiveParallelRestores(); n < 1 || n > 4 {
		t.Fatalf("automatic restore parallelism must be 1..4, got %d", n)
	}
	c.MaxParallelRestores = 7
	if c.EffectiveParallelRestores() != 7 {
		t.Fatal("an explicit value must be honoured")
	}
}
