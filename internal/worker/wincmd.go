package worker

import (
	"io"
	"strings"
	"sync"

	"takt.now/takt/internal/program"
)

// lockedWriter serializes writes from several goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// winCommandLine turns a job's command into a cmd.exe command line. `takt
// run -- cargo build --release` arrives as single-quoted words for a POSIX
// shell; those are re-quoted the Windows way. A command given as one string
// (`takt run -- "cargo build && cargo test"`, or over MCP) goes as it is,
// but for redirects to /dev/null, which become NUL (see nulRedirects).
func winCommandLine(command string) string {
	argv, ok := program.SplitQuoted(command)
	if !ok {
		return nulRedirects(command)
	}
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = winQuoteArg(a)
	}
	return strings.Join(q, " ")
}

// cmdExeLine is the command line that runs cmdline under cmd.exe, as
// `cmd /c` would: /s takes the outer quotes off and leaves everything
// between them, quotes, redirects and %VARS% included, to cmd.exe as written.
func cmdExeLine(cmdline string) string {
	return `cmd.exe /d /s /c "` + cmdline + `"`
}

// nulRedirects turns redirects to /dev/null (`>/dev/null`, `2>/dev/null`,
// `>> /dev/null`) outside double quotes into redirects to NUL. cmd.exe reads
// /dev/null as \dev\null on the current drive, so such a command fails at
// once with "The system cannot find the path specified." It is a POSIX habit
// in commands meant for Windows, and some shells and agent harnesses
// rewrite a `>NUL` typed in a command to `>/dev/null` before Takt ever sees
// it, so a redirect written for cmd.exe arrives in the POSIX spelling.
func nulRedirects(s string) string {
	const devNull = "/dev/null"
	var b strings.Builder
	quoted := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		b.WriteByte(c)
		switch {
		case c == '"':
			quoted = !quoted
		case c == '>' && !quoted:
			j := i + 1
			if j < len(s) && s[j] == '>' {
				b.WriteByte('>')
				j++
			}
			k := j
			for k < len(s) && (s[k] == ' ' || s[k] == '\t') {
				k++
			}
			end := k + len(devNull)
			if strings.HasPrefix(s[k:], devNull) && (end == len(s) || strings.IndexByte(" \t&|<>)", s[end]) >= 0) {
				b.WriteString(s[j:k])
				b.WriteString("NUL")
				i = end - 1
			} else {
				i = j - 1
			}
		}
	}
	return b.String()
}

// winQuoteArg quotes one argument for a Windows command line: the C
// runtime's rules for quotes and backslashes, and quotes around anything
// cmd.exe would read as its own.
func winQuoteArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"&|<>^()%!,;=") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, c := range s {
		switch c {
		case '\\':
			slashes++
			continue
		case '"':
			b.WriteString(strings.Repeat(`\`, 2*slashes+1))
		default:
			b.WriteString(strings.Repeat(`\`, slashes))
		}
		slashes = 0
		b.WriteRune(c)
	}
	b.WriteString(strings.Repeat(`\`, 2*slashes))
	b.WriteByte('"')
	return b.String()
}
