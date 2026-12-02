package snapshot

import (
	"bufio"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// A snapshot image contains the whole JVM heap: every secret the server had loaded at dump time is in it, and every clone
// restored from the snapshot shares it. ScanVolume looks at the server directory BEFORE a build for the things that must not
// be shared between instances, so the node administrator learns about them (or the build is refused) instead of discovering
// them in a clone. It reports locations and key names only: VALUES ARE NEVER RETURNED, STORED OR LOGGED.

// Severity of a finding.
const (
	SeverityHigh = "high" // a credential or private key: sharing it between clones is a vulnerability
	SeverityInfo = "info" // shared by design or an identifier: clones will be indistinguishable to the remote service
)

// Finding is one location in the server directory.
type Finding struct {
	File     string `json:"file"`     // relative to the scanned directory
	Line     int    `json:"line"`     // 0 for whole-file findings
	Key      string `json:"key"`      // the configuration key (never its value)
	Kind     string `json:"kind"`     // credential | private-key | forwarding-secret | installation-id
	Severity string `json:"severity"` // SeverityHigh | SeverityInfo
}

var (
	secretKey = regexp.MustCompile(`(?i)(password|passwd|passphrase|secret|token|api[-_ ]?key|private[-_ ]?key|access[-_ ]?key|credential|auth[-_ ]?key)`)
	// ids that name an installation to a remote service (telemetry, license checks)
	installKey = regexp.MustCompile(`(?i)^(server[-_]?uuid|server[-_]?id|instance[-_]?id|install(ation)?[-_]?id|anonymous[-_]?id|machine[-_]?id|license([-_]?key)?)$`)
	// a line "key: value", "key=value" or `"key": "value"`
	kvLine = regexp.MustCompile(`^\s*["']?([A-Za-z0-9_.\- ]+?)["']?\s*[:=]\s*(.*?)\s*,?\s*$`)

	scanExt = map[string]bool{".yml": true, ".yaml": true, ".properties": true, ".toml": true, ".json": true, ".conf": true, ".cfg": true, ".ini": true, ".txt": true, ".env": true, ".secret": true}
	keyExt  = map[string]bool{".pem": true, ".key": true, ".p12": true, ".pfx": true, ".jks": true, ".keystore": true, ".der": true}
	keyName = map[string]bool{"id_rsa": true, "id_ed25519": true, "id_ecdsa": true, "id_dsa": true}
	// directories that hold bulk data or code, not configuration
	skipDir = map[string]bool{"world": true, "world_nether": true, "world_the_end": true, "logs": true, "cache": true, "libraries": true, "versions": true, ".tmp": true, ".cache": true, "crash-reports": true, "libs": true,
		"locales": true, "locale": true, "lang": true, "languages": true, "translations": true, "i18n": true}
	// values that are obviously not secrets
	placeholder = map[string]bool{"": true, "''": true, `""`: true, "none": true, "null": true, "false": true, "true": true, "changeme": true, "change-me": true, "change_me": true,
		"password": true, "your-password": true, "yourpassword": true, "example": true, "todo": true, "disabled": true, "default": true, "[]": true, "{}": true, "~": true}
)

const maxScanBytes = 1 << 20

// ScanVolume walks dir and returns the findings, sorted by file then line. Unreadable files are skipped.
func ScanVolume(dir string) ([]Finding, error) {
	var out []Finding
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return nil
		}
		if d.IsDir() {
			if rel != "." && skipDir[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		name := strings.ToLower(d.Name())
		ext := filepath.Ext(name)
		switch {
		case keyExt[ext] || keyName[name]:
			out = append(out, Finding{File: rel, Key: d.Name(), Kind: "private-key", Severity: SeverityHigh})
			return nil
		case name == "forwarding.secret" || name == "velocity.secret":
			if fi, ierr := d.Info(); ierr == nil && fi.Size() > 0 {
				out = append(out, Finding{File: rel, Key: d.Name(), Kind: "forwarding-secret", Severity: SeverityInfo})
			}
			return nil
		}
		if !scanExt[ext] && name != ".env" {
			return nil
		}
		if fi, ierr := d.Info(); ierr != nil || fi.Size() > maxScanBytes {
			return nil
		}
		if strings.HasPrefix(name, "locale") || strings.HasPrefix(name, "messages_") {
			return nil // translation tables mention words like "api_key" in sentences
		}
		out = append(out, scanFile(p, rel)...)
		return nil
	})
	out = dropInactiveServerProps(dir, out)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out, err
}

// dropInactiveServerProps removes findings in server.properties for features that are switched off: the RCON password is handled by the builder's
// RCON refusal, and the management server secret only matters when the management server is enabled.
func dropInactiveServerProps(dir string, in []Finding) []Finding {
	enabled := false
	if b, err := ReadNoFollow(filepath.Join(dir, "server.properties")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.EqualFold(strings.TrimSpace(l), "management-server-enabled=true") {
				enabled = true
			}
		}
	}
	var out []Finding
	for _, f := range in {
		if f.File == "server.properties" && (f.Key == "rcon.password" || (f.Key == "management-server-secret" && !enabled)) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// OpenNoFollow opens a file of a server directory for reading without following a symlink at the last component (the server owner
// can swap a checked file for a link to a host file while SFTP is open).
func OpenNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}

// ReadNoFollow is os.ReadFile through OpenNoFollow.
func ReadNoFollow(path string) ([]byte, error) {
	f, err := OpenNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func scanFile(path, rel string) []Finding {
	f, err := OpenNoFollow(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Finding
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), maxScanBytes)
	n := 0
	for sc.Scan() {
		n++
		line := sc.Text()
		if t := strings.TrimSpace(line); t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") {
			continue
		}
		m := kvLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		key, val := strings.TrimSpace(m[1]), cleanValue(m[2])
		if realValue(val) {
			switch {
			case installKey.MatchString(key):
				out = append(out, Finding{File: rel, Line: n, Key: key, Kind: "installation-id", Severity: SeverityInfo})
			case secretKey.MatchString(key):
				out = append(out, Finding{File: rel, Line: n, Key: key, Kind: "credential", Severity: SeverityHigh})
			}
		}
	}
	return out
}

// cleanValue extracts the value of a "key: value # comment" line: the quoted string if there is one, otherwise the text before a trailing comment.
func cleanValue(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) > 0 && (v[0] == '"' || v[0] == '\'') {
		if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
			return v[1 : 1+end]
		}
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = v[:i]
	}
	return strings.Trim(strings.TrimSpace(v), `"'`)
}

// realValue reports whether val looks like an actual value rather than a placeholder, a reference or a boolean.
func realValue(val string) bool {
	l := strings.ToLower(val)
	if placeholder[l] || len(val) < 4 {
		return false
	}
	if strings.HasPrefix(val, "${") || strings.HasPrefix(val, "{{") || strings.HasPrefix(val, "%") || strings.HasPrefix(val, "<") || strings.HasPrefix(val, "$") {
		return false // environment / template reference: resolved per instance
	}
	if strings.HasPrefix(val, "- ") || val == "|" || val == ">" {
		return false
	}
	return true
}

// High returns the findings that should block a build under the "refuse" policy.
func High(list []Finding) []Finding {
	var o []Finding
	for _, f := range list {
		if f.Severity == SeverityHigh {
			o = append(o, f)
		}
	}
	return o
}

// Allowed filters findings against an allow-list of "path" or "path:key" entries (glob patterns on the path, exact key, case-insensitive).
func Allowed(list []Finding, allow []string) []Finding {
	if len(allow) == 0 {
		return list
	}
	var out []Finding
next:
	for _, f := range list {
		for _, a := range allow {
			pat, key, hasKey := strings.Cut(a, ":")
			if ok, _ := filepath.Match(pat, f.File); !ok {
				continue
			}
			if !hasKey || strings.EqualFold(key, f.Key) {
				continue next
			}
		}
		out = append(out, f)
	}
	return out
}
