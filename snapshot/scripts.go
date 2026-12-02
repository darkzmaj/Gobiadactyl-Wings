package snapshot

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed scripts/restore-entry.sh scripts/source-entry.sh scripts/jvm-seccomp-amd64.bpf
var scriptFS embed.FS

// ScriptNames are the entrypoints mounted into snapshot containers.
var ScriptNames = []string{"restore-entry.sh", "source-entry.sh", "jvm-seccomp-amd64.bpf"}

// InstallScripts writes the embedded entrypoints to dir (0755 directory, 0555 files, root owned) so they can be
// bind-mounted read-only. The scripts are part of the Wings binary: a server owner cannot alter what runs as
// PID 1 with restore capabilities.
func InstallScripts(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, n := range ScriptNames {
		b, err := scriptFS.ReadFile("scripts/" + n)
		if err != nil {
			return err
		}
		p := filepath.Join(dir, n)
		tmp := p + ".tmp"
		if err := os.WriteFile(tmp, b, 0o555); err != nil {
			return fmt.Errorf("snapshot: write %s: %w", tmp, err)
		}
		if err := os.Chmod(tmp, 0o555); err != nil {
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			return err
		}
	}
	return nil
}
