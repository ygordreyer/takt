package worker

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"

	"takt.now/takt/internal/joblog"
)

// A project's prepare step (takt.yml prepare, takt.toml [prepare]) runs
// before its job where the job runs. When it fails the job stops there, and
// its failure is "prepare failed (exit N)", never the command's: every
// runner prints that line, and RunExec reads it back from the job's output
// (prepareWatch), so the runners that hand a whole script to a shell, a
// container or a VM need no other channel to say so.

// prepareFailedLine is what a runner prints when the prepare step fails.
func prepareFailedLine(code int) string { return fmt.Sprintf("takt: prepare failed (exit %d)", code) }

// posixPrepared is a POSIX shell script that runs prepare, stopping at its
// first failing command (set -e, in a subshell of its own so the job's
// command runs without it), and the job's command only if prepare passed.
// The subshell stands alone rather than left of ||, where set -e would be
// ignored and a failing line in the middle of prepare would go unnoticed.
// What prepare prints stands between joblog's marks, so it is no output of
// the job's; both its streams go to stdout, where the marks are, as a
// container's stdout and stderr reach the log in no order between them.
func posixPrepared(prepare, command string) string {
	if prepare == "" {
		return command
	}
	return "printf '" + shellMark(joblog.PrepareStart) + "'\n" +
		"(\nset -e\n" + prepare + "\n) 2>&1\nrc=$?\n" +
		"if [ \"$rc\" -ne 0 ]; then echo \"takt: prepare failed (exit $rc)\"; exit \"$rc\"; fi\n" +
		"printf '" + shellMark(joblog.PrepareEnd) + "'\n" +
		command
}

// shellMark is one of joblog's marks in the format of a shell's printf.
func shellMark(mark string) string {
	return strings.NewReplacer("\\", `\\`, "\x1b", `\033`).Replace(mark)
}

// prepareWatch passes a job's output through and notes the exit code of a
// "takt: prepare failed (exit N)" line in it.
type prepareWatch struct {
	w    io.Writer
	line []byte // the current line, up to 256 bytes of it
	code int
	seen bool
}

func (p *prepareWatch) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	for _, c := range b[:n] {
		if c == '\n' {
			p.check()
			p.line = p.line[:0]
			continue
		}
		if len(p.line) < 256 {
			p.line = append(p.line, c)
		}
	}
	return n, err
}

func (p *prepareWatch) check() {
	l := bytes.TrimRight(joblog.Strip(p.line), "\r ")
	const prefix = "takt: prepare failed (exit "
	if !bytes.HasPrefix(l, []byte(prefix)) || !bytes.HasSuffix(l, []byte(")")) {
		return
	}
	if code, err := strconv.Atoi(string(l[len(prefix) : len(l)-1])); err == nil {
		p.code, p.seen = code, true
	}
}

// verdict makes res a prepare failure when the job ended with the code its
// prepare step failed with.
func (p *prepareWatch) verdict(res ExecResult) ExecResult {
	p.check() // a last line without a newline
	if p.seen && res.ExitCode != 0 && res.ExitCode == p.code && res.InfraError == "" && res.FailReason == "" {
		res.FailReason = fmt.Sprintf("prepare failed (exit %d)", p.code)
	}
	return res
}
