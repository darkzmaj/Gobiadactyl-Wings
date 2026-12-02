package server

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/pterodactyl/wings/config"
)

// The quiet console (Gobia) hides routine start-up noise from the server console: the startup command echo of the yolks
// entrypoint, its "java -version" block, JVM "Picked up ..._OPTIONS" notes, image pull progress and Wings' own routine
// status lines. Nothing is lost: the container's Docker log (`docker logs <server uuid>`) keeps every line, and a server
// whose GOBIA_VERBOSE_CONSOLE variable is 1 (or a node with console_quiet: false) shows everything as before.

// quietLine matches, after ANSI codes are stripped, a line the quiet console hides.
var quietLine = regexp.MustCompile(`^(?:` +
	`container@pterodactyl~ .*` + // the entrypoint's startup command echo
	`|NOTE: Picked up (?:JDK_JAVA_OPTIONS|JAVA_TOOL_OPTIONS|_JAVA_OPTIONS):.*` +
	`|Picked up (?:JAVA_TOOL_OPTIONS|_JAVA_OPTIONS):.*` +
	`|(?:openjdk|java) version "[^"]+".*` + // the java -version block
	`|(?:OpenJDK|Java\(TM\) SE|IBM Semeru|Eclipse Temurin)[^:]* Runtime Environment.*` +
	`|(?:OpenJDK|Java HotSpot\(TM\)|Eclipse OpenJ9)[^:]* (?:Server |Client )?VM .*` +
	`)$`)

// QuietConsole reports whether routine start-up noise is hidden from this server's console. The answer is cached (it is
// asked for every console line) and read again on every start, when a changed variable takes effect anyway.
func (s *Server) QuietConsole() bool {
	switch s.quiet.Load() {
	case 1:
		return true
	case 2:
		return false
	}
	return s.refreshQuietConsole()
}

func (s *Server) refreshQuietConsole() bool {
	quiet := config.Get().ConsoleQuiet
	switch strings.ToLower(strings.TrimSpace(s.Config().EnvVars.Get("GOBIA_VERBOSE_CONSOLE"))) {
	case "1", "true", "yes", "on":
		quiet = false
	}
	if quiet {
		s.quiet.Store(1)
	} else {
		s.quiet.Store(2)
	}
	return quiet
}

// consoleLine returns the line as the console shows it, and false when the quiet console hides it. A shown startup echo
// (verbose console) carries the Gobia prompt instead of "container@pterodactyl~".
func consoleLine(line []byte, quiet bool) ([]byte, bool) {
	if !bytes.Contains(line, []byte("pterodactyl~")) && !quiet {
		return line, true
	}
	if quiet && quietLine.Match(stripAnsiRegex.ReplaceAll(bytes.TrimRight(line, "\r\n"), nil)) {
		return nil, false
	}
	return bytes.ReplaceAll(line, []byte("container@pterodactyl~"), []byte("container@gobia~")), true
}

// ConsoleHistory filters the console history (the lines sent on "send logs") the same way as live output.
func (s *Server) ConsoleHistory(lines []string) []string {
	quiet := s.QuietConsole()
	out := lines[:0]
	for _, l := range lines {
		if b, ok := consoleLine([]byte(l), quiet); ok {
			out = append(out, string(b))
		}
	}
	return out
}

// publishRoutine writes a routine Wings status line, which the quiet console leaves out.
func (s *Server) publishRoutine(data string) {
	if s.QuietConsole() {
		s.Log().Debug("console (quiet): " + data)
		return
	}
	s.PublishConsoleOutputFromDaemon(data)
}
