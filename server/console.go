package server

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/system"
)

// consolePrefix is the coloured prefix of Wings' own console lines, built once from the configuration so no line has to
// copy the configuration.
var consolePrefix string
var consolePrefixSync sync.Once

// sgrCode accepts an ANSI SGR parameter list ("1;94") and nothing else, so the configured colour cannot inject other escapes.
var sgrCode = regexp.MustCompile(`^[0-9]{1,3}(;[0-9]{1,3}){0,4}$`)

// daemonPrefix renders the console prefix: the configured text (control characters removed) in the configured colour.
func daemonPrefix(text, color string) string {
	text = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, text)
	if !sgrCode.MatchString(color) {
		color = "1;94"
	}
	return "\x1b[" + color + "m" + text + "\x1b[0m"
}

// PublishConsoleOutputFromDaemon sends output to the server console formatted
// to appear correctly as being sent from Wings.
func (s *Server) PublishConsoleOutputFromDaemon(data string) {
	consolePrefixSync.Do(func() {
		c := config.Get()
		consolePrefix = daemonPrefix(c.ConsolePrefix, c.ConsolePrefixColor)
	})
	s.Events().Publish(ConsoleOutputEvent, consolePrefix+" "+data)
}

// Throttler returns the throttler instance for the server or creates a new one.
func (s *Server) Throttler() *ConsoleThrottle {
	s.throttleOnce.Do(func() {
		throttles := config.Get().Throttles
		period := time.Duration(throttles.Period) * time.Millisecond

		s.throttler = newConsoleThrottle(throttles.Lines, period)
		s.throttler.strike = func() {
			s.PublishConsoleOutputFromDaemon("Server is outputting console data too quickly -- throttling...")
		}
	})
	return s.throttler
}

type ConsoleThrottle struct {
	limit  *system.Rate
	lock   *system.Locker
	strike func()
}

func newConsoleThrottle(lines uint64, period time.Duration) *ConsoleThrottle {
	return &ConsoleThrottle{
		limit: system.NewRate(lines, period),
		lock:  system.NewLocker(),
	}
}

// Allow checks if the console is allowed to process more output data, or if too
// much has already been sent over the line. If there is too much output the
// strike callback function is triggered, but only if it has not already been
// triggered at this point in the process.
//
// If output is allowed, the lock on the throttler is released and the next time
// it is triggered the strike function will be re-executed.
func (ct *ConsoleThrottle) Allow() bool {
	if !ct.limit.Try() {
		if err := ct.lock.Acquire(); err == nil {
			if ct.strike != nil {
				ct.strike()
			}
		}
		return false
	}
	ct.lock.Release()
	return true
}

// Reset resets the console throttler internal rate limiter and overage counter.
func (ct *ConsoleThrottle) Reset() {
	ct.limit.Reset()
}
