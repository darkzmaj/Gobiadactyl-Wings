package server

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A start of the yolks java_25 image as Docker records it.
var yolksStart = []string{
	"NOTE: Picked up JDK_JAVA_OPTIONS:  -Dterminal.jline=false",
	"openjdk version \"25.0.1\" 2025-10-21 LTS",
	"OpenJDK Runtime Environment Temurin-25.0.1+8 (build 25.0.1+8-LTS)",
	"OpenJDK 64-Bit Server VM Temurin-25.0.1+8 (build 25.0.1+8-LTS, mixed mode, sharing)",
	"\x1b[1m\x1b[33mcontainer@pterodactyl~ \x1b[0mjava -XX:MaxRAMPercentage=90 -jar server.jar --nogui",
	"Picked up JAVA_TOOL_OPTIONS: -Xss1m",
	"[17:05:01 INFO]: Starting minecraft server version 1.21.10",
	"[17:05:02 ERROR]: Could not load plugin Foo.jar",
	"Exception in thread \"main\" java.lang.OutOfMemoryError: Java heap space",
	"[17:05:03 INFO]: <Steve> my java version \"21\" works fine",
	"[17:05:09 INFO]: Done (8.1s)! For help, type \"help\"",
}

func shown(lines []string, quiet bool) []string {
	var out []string
	for _, l := range lines {
		if b, ok := consoleLine([]byte(l), quiet); ok {
			out = append(out, string(b))
		}
	}
	return out
}

func TestQuietConsoleHidesStartupNoiseOnly(t *testing.T) {
	require.Equal(t, []string{
		"[17:05:01 INFO]: Starting minecraft server version 1.21.10",
		"[17:05:02 ERROR]: Could not load plugin Foo.jar",
		"Exception in thread \"main\" java.lang.OutOfMemoryError: Java heap space",
		"[17:05:03 INFO]: <Steve> my java version \"21\" works fine",
		"[17:05:09 INFO]: Done (8.1s)! For help, type \"help\"",
	}, shown(yolksStart, true))
}

func TestVerboseConsoleShowsEverythingWithGobiaPrompt(t *testing.T) {
	out := shown(yolksStart, false)
	require.Len(t, out, len(yolksStart))
	require.Equal(t, "\x1b[1m\x1b[33mcontainer@gobia~ \x1b[0mjava -XX:MaxRAMPercentage=90 -jar server.jar --nogui", out[4])
	for _, l := range out {
		require.NotContains(t, l, "pterodactyl")
	}
}

func TestQuietConsoleKeepsLinesEndingInNewline(t *testing.T) {
	b, ok := consoleLine([]byte("openjdk version \"21.0.5\" 2024-10-15\r\n"), true)
	require.False(t, ok, string(b))
	b, ok = consoleLine([]byte("[INFO] hello\n"), true)
	require.True(t, ok)
	require.True(t, strings.HasSuffix(string(b), "\n"))
}
