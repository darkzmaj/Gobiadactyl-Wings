package server

import "testing"

func TestDaemonPrefix(t *testing.T) {
	cases := []struct{ text, color, want string }{
		{"[Gobia INFO]", "1;94", "\x1b[1;94m[Gobia INFO]\x1b[0m"},
		{"[Gobia INFO]", "33", "\x1b[33m[Gobia INFO]\x1b[0m"},
		// anything that is not a plain SGR list falls back to the default colour
		{"[Gobia INFO]", "1m\x1b[2J", "\x1b[1;94m[Gobia INFO]\x1b[0m"},
		{"[Gobia INFO]", "", "\x1b[1;94m[Gobia INFO]\x1b[0m"},
		// control characters in the text are dropped, so the prefix cannot carry escape codes
		{"[Gobia\x1b[31m INFO]", "1;94", "\x1b[1;94m[Gobia[31m INFO]\x1b[0m"},
	}
	for _, c := range cases {
		if got := daemonPrefix(c.text, c.color); got != c.want {
			t.Errorf("daemonPrefix(%q, %q) = %q, want %q", c.text, c.color, got, c.want)
		}
	}
}
