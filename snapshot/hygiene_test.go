package snapshot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScanVolumeFindsCredentialsAndNeverReturnsValues(t *testing.T) {
	d := t.TempDir()
	write(t, d, "plugins/LuckPerms/config.yml", "storage-method: mysql\ndata:\n  address: db:3306\n  username: lp\n  password: s3cr3t-Value!\n  pool-settings:\n    maximum-pool-size: 10\n")
	write(t, d, "plugins/Foo/config.yml", "api-key: \"abcd1234efgh\"\ntoken: ${FOO_TOKEN}\npassword: changeme\nmotd: hello\n")
	write(t, d, "server.properties", "rcon.password=hunter2xyz\nmanagement-server-secret=abcdefghij0123\nmanagement-server-enabled=true\nmotd=x\nonline-mode=false\n")
	write(t, d, "plugins/Quoted/config.yml", "mineskin_api_key: '' # The API key for the MineSkin API\nother-token: 'tok3n-abcdef' # trailing comment\n")
	write(t, d, "plugins/SkinsRestorer/locales/repository/locale_de.json", `{"skinsrestorer.error_ms_api_key_invalid": "Der API Key ist ungueltig bitte pruefen"}`)
	write(t, d, "config/paper-global.yml", "proxies:\n  velocity:\n    secret: ''\n    enabled: true\n")
	write(t, d, "forwarding.secret", "abcdefghijkl")
	write(t, d, "plugins/bStats/config.yml", "enabled: true\nserverUuid: 3a2f1c7e-0000-4c4c-9c9c-123456789abc\nlogFailedRequests: false\n")
	write(t, d, "ssl/server.pem", "-----BEGIN PRIVATE KEY-----")
	write(t, d, "world/level.yml", "password: should-not-be-scanned-in-world")
	fs, err := ScanVolume(d)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range fs {
		got[f.File+":"+f.Key] = f.Kind + "/" + f.Severity
		if strings.Contains(f.Key+f.File+f.Kind, "s3cr3t") || strings.Contains(f.Key, "hunter2") {
			t.Fatalf("a secret value leaked into a finding: %+v", f)
		}
	}
	want := map[string]string{
		"plugins/LuckPerms/config.yml:password":      "credential/high",
		"plugins/Foo/config.yml:api-key":             "credential/high",
		"server.properties:management-server-secret": "credential/high",
		"plugins/Quoted/config.yml:other-token":      "credential/high",
		"forwarding.secret:forwarding.secret":        "forwarding-secret/info",
		"plugins/bStats/config.yml:serverUuid":       "installation-id/info",
		"ssl/server.pem:server.pem":                  "private-key/high",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("missing or wrong finding %s: want %s got %q (all: %v)", k, v, got[k], got)
		}
	}
	for _, bad := range []string{"plugins/Foo/config.yml:token", "plugins/Foo/config.yml:password", "config/paper-global.yml:secret", "world/level.yml:password", "server.properties:rcon.password", "plugins/Quoted/config.yml:mineskin_api_key", "plugins/SkinsRestorer/locales/repository/locale_de.json:skinsrestorer.error_ms_api_key_invalid"} {
		if _, ok := got[bad]; ok {
			t.Errorf("false positive reported: %s", bad)
		}
	}
	if len(High(fs)) != 5 {
		t.Errorf("High() = %d findings, want 5", len(High(fs)))
	}
}

func TestAllowListMatchesPathAndKey(t *testing.T) {
	fs := []Finding{{File: "plugins/A/config.yml", Key: "password", Severity: SeverityHigh}, {File: "plugins/B/config.yml", Key: "password", Severity: SeverityHigh}, {File: "x.yml", Key: "token", Severity: SeverityHigh}}
	out := Allowed(fs, []string{"plugins/A/config.yml:password", "x.yml"})
	if len(out) != 1 || out[0].File != "plugins/B/config.yml" {
		t.Fatalf("allow list wrong: %+v", out)
	}
	if got := Allowed(fs, nil); len(got) != 3 {
		t.Fatal("empty allow list must keep everything")
	}
}

func TestRealValuePlaceholders(t *testing.T) {
	for v, want := range map[string]bool{"": false, "none": false, "true": false, "${X}": false, "{{secret}}": false, "%env%": false, "abc": false, "changeme": false, "s3cr3t!": true, "0123456789": true} {
		if realValue(v) != want {
			t.Errorf("realValue(%q) = %v", v, !want)
		}
	}
}

// TestScanRealDirectory prints the findings of a real server directory: GOBIA_SCAN_DIR=/path go test ./snapshot -run RealDirectory -v
func TestScanRealDirectory(t *testing.T) {
	dir := os.Getenv("GOBIA_SCAN_DIR")
	if dir == "" {
		t.Skip("GOBIA_SCAN_DIR not set")
	}
	fs, err := ScanVolume(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		t.Logf("%-5s %-17s %s:%d %s", f.Severity, f.Kind, f.File, f.Line, f.Key)
	}
	t.Logf("%d findings, %d high", len(fs), len(High(fs)))
}
