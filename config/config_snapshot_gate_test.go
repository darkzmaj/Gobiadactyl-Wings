package config

import (
	"testing"

	"github.com/creasty/defaults"
)

func TestSnapshotNeedsBothSwitches(t *testing.T) {
	var c SnapshotConfiguration
	if err := defaults.Set(&c); err != nil {
		t.Fatal(err)
	}
	c.Servers = []SnapshotServer{{UUID: "a"}}
	if c.Enabled || c.AcceptHostRootRisk || c.Active() {
		t.Fatal("snapshots must be off by default")
	}
	c.Enabled = true
	if _, ok := c.ServerPolicy("a"); ok {
		t.Fatal("enabled without the risk acknowledgement must stay off")
	}
	c.AcceptHostRootRisk = true
	if _, ok := c.ServerPolicy("a"); !ok {
		t.Fatal("both switches on: the listed server is allowed")
	}
	if _, ok := c.ServerPolicy("b"); ok {
		t.Fatal("an unlisted server is never allowed")
	}
}
