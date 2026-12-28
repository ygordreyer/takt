package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// Exit codes. takt run, takt wait and takt logs -f exit with their job's
// own code instead; Takt's own failures there print a line that starts
// with "takt:" on stderr.
const (
	exitOK          = 0
	exitFailed      = 1   // the command failed
	exitUsage       = 2   // the command line is wrong
	exitNotFound    = 3   // no such job, machine or join code
	exitUnreachable = 4   // no coordinator answered, or this machine is in no fleet
	exitInterrupted = 130 // Ctrl-C
	// takt run and takt wait, printing to no terminal: the job is still
	// queued and only a person can end its wait.
	exitNeedsPerson = 75
)

// verbose is -v or --verbose: takt says more, the coordinator's own error
// details included.
var verbose bool

// command is one of takt's commands: what its help says, and the flags it
// parses. Its help, takt help, and the CLI reference in the docs all come
// from here, so they can't drift apart.
type command struct {
	name     string // as typed after takt: "run", "machine set"
	group    string // where takt help lists it; "" lists it under takt help --all only
	summary  string // its line in takt help
	about    string // the first line of its help
	details  string // how it behaves: paragraphs, separated by a blank line
	examples []string
	usage    []string
	// flags defines the command's flags on fs, exactly as the command
	// parses them.
	flags func(fs *flag.FlagSet)
	// options groups the flags by the question they answer: "name ARG"
	// entries, ARG the placeholder its help shows.
	options []optionGroup
	// internal are flags that work but stay out of its help: Takt's own
	// tools and older names set them.
	internal []string
	// passthrough commands take a command or arguments of their own after
	// their flags: -h and --help count only before it.
	passthrough bool
}

type optionGroup struct {
	title string
	flags []string
}

// commandGroups is the order takt help lists its groups in.
var commandGroups = []string{"Jobs", "Machines", "Setup", "Agents", "Service"}

// lookupCommand finds the command args name, the longest match first
// ("machine set" before "machine"), and returns the arguments after it.
func lookupCommand(args []string) (*command, []string) {
	for n := min(len(args), 2); n > 0; n-- {
		name := strings.Join(args[:n], " ")
		for _, c := range commands {
			if c.name == name {
				return c, args[n:]
			}
		}
	}
	return nil, args
}

// children are the commands under c ("machine set" under "machine").
func (c *command) children() []*command {
	var out []*command
	for _, k := range commands {
		if strings.HasPrefix(k.name, c.name+" ") {
			out = append(out, k)
		}
	}
	return out
}

// isHelpFlag says whether a is one of the ways to ask for help.
func isHelpFlag(a string) bool {
	return a == "-h" || a == "--help" || a == "-help"
}

// helpAsked says whether args (after the command's name) ask for its help.
// It never acts: takt <command> -h prints help, whatever the command does.
func helpAsked(c *command, args []string) bool {
	if c.passthrough {
		// Only the flags before the command it runs: takt run -- ls -h
		// runs ls -h. The command's own parser catches the rest.
		for _, a := range args {
			if isHelpFlag(a) {
				return true
			}
			if a == "--" || !strings.HasPrefix(a, "-") {
				return false
			}
		}
		return false
	}
	for _, a := range args {
		if a == "--" {
			return false
		}
		if isHelpFlag(a) {
			return true
		}
	}
	return false
}

// stripVerbose takes -v and --verbose out of args, before any --, and
// sets verbose.
func stripVerbose(args []string) []string {
	out := make([]string, 0, len(args))
	for i, a := range args {
		if a == "--" {
			return append(out, args[i:]...)
		}
		if a == "-v" || a == "--verbose" || a == "-verbose" {
			verbose = true
			continue
		}
		out = append(out, a)
	}
	return out
}

// newFlags is a flag set for c that parses quietly: parseFlags says what
// went wrong, in Takt's words.
func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// parseFlags parses args with fs for the command name. -h prints its help
// and exits 0; a flag it doesn't know is a usage error (exit 2).
func parseFlags(name string, fs *flag.FlagSet, args []string) {
	fs.BoolVar(&verbose, "v", verbose, "")
	fs.BoolVar(&verbose, "verbose", verbose, "")
	err := fs.Parse(args)
	if err == nil {
		return
	}
	if errors.Is(err, flag.ErrHelp) {
		if c, _ := lookupCommand(strings.Fields(name)); c != nil {
			writeHelp(os.Stdout, c)
		}
		os.Exit(exitOK)
	}
	msg := err.Error()
	if f, ok := strings.CutPrefix(msg, "flag provided but not defined: "); ok {
		msg = fmt.Sprintf("there's no option --%s", strings.TrimLeft(f, "-"))
	} else if f, ok := strings.CutPrefix(msg, "flag needs an argument: "); ok {
		msg = fmt.Sprintf("--%s needs a value", strings.TrimLeft(f, "-"))
	}
	fatal(usageErr(name, msg))
}

// usageError is a command line takt can't act on.
type usageError struct {
	cmd, msg string
}

func (e usageError) Error() string { return e.msg }

// usageErr says the command line of cmd is wrong, and why.
func usageErr(cmd, msg string) error { return usageError{cmd: cmd, msg: msg} }

// notFoundError is a job, machine or join code the coordinator doesn't
// have.
type notFoundError struct{ msg string }

func (e notFoundError) Error() string { return e.msg }

// noAnswerError is a call that no coordinator answered in time.
type noAnswerError struct{ msg string }

func (e noAnswerError) Error() string { return e.msg }

// isNotFound says whether the coordinator's err says it has no such job,
// machine or join code.
func isNotFound(err error) bool {
	if skew := (*coord.SkewError)(nil); errors.As(err, &skew) {
		return false // an older coordinator without the route: it says to update
	}
	var refused *coord.RefusedError
	msg := err.Error()
	if errors.As(err, &refused) {
		msg = refused.Msg
	}
	return msg == "not found" || strings.HasSuffix(msg, " not found") ||
		strings.HasPrefix(msg, "no machine named ") || strings.HasPrefix(msg, "no machine is waiting to join")
}

// jobErr is err from asking about job id, in plain words when there is no
// such job.
func jobErr(id string, err error) error {
	if err != nil && isNotFound(err) {
		return wrapNotFound(fmt.Sprintf("there's no job %s. takt status lists your recent jobs.", id), err)
	}
	return waitGone(id, err)
}

// machineErr is err from asking about machine name, in plain words when
// there is no such machine: it names the machines there are.
func machineErr(name string, err error) error {
	if err == nil || !isNotFound(err) {
		return err
	}
	msg := fmt.Sprintf("there's no machine called %q. takt status lists your machines.", name)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if ms, lerr := coord.NewClient(os.Getenv("TAKT_STATE_DIR")).Machines(ctx); lerr == nil && len(ms) > 0 {
		names := make([]string, len(ms))
		for i, m := range ms {
			names[i] = m.Name
		}
		sort.Strings(names)
		msg = fmt.Sprintf("there's no machine called %q. Your machines: %s.", name, strings.Join(names, ", "))
	}
	return wrapNotFound(msg, err)
}

// pairErr is err from deciding on join code code, in plain words when no
// machine waits with it.
func pairErr(code string, err error) error {
	if err != nil && isNotFound(err) {
		return wrapNotFound(fmt.Sprintf("no machine is waiting to join with code %s. takt approve lists the codes waiting.", code), err)
	}
	return err
}

// wrapped keeps the coordinator's own error behind a plain one, for -v.
type wrapped struct {
	error
	detail error
}

func (w wrapped) Unwrap() error { return w.error }

func wrapNotFound(msg string, detail error) error {
	return wrapped{error: notFoundError{msg: msg}, detail: detail}
}

// explain is err in plain words, with the exit code it means.
func explain(err error) (msg string, code int) {
	var usage usageError
	var notFound notFoundError
	var noAnswer noAnswerError
	var skew *coord.SkewError
	var refused *coord.RefusedError
	var gone waitGoneError
	switch {
	case errors.As(err, &gone):
		return gone.Error(), model.ExitJobInterrupted
	case errors.As(err, &usage):
		return usage.msg, exitUsage
	case errors.As(err, &notFound):
		return notFound.msg, exitNotFound
	case errors.As(err, &noAnswer):
		return noAnswer.msg, exitUnreachable
	case errors.Is(err, coord.ErrNotJoined):
		return err.Error(), exitUnreachable
	case errors.As(err, &skew):
		return err.Error(), exitFailed
	case errors.As(err, &refused):
		// The coordinator's answer, without the call it answered.
		return strings.Replace(err.Error(), refused.Error(), refused.Msg, 1), exitFailed
	case coord.Unreachable(err):
		return "can't reach the coordinator. takt doctor says why, and -v shows the details.", exitUnreachable
	}
	return err.Error(), exitFailed
}

// fatal says what went wrong, in plain words, and exits with the code it
// means. -v adds the details: the coordinator's call and its answer.
func fatal(err error) {
	msg, code := explain(err)
	var usage usageError
	if errors.As(err, &usage) && usage.cmd != "" {
		fmt.Fprintf(os.Stderr, "takt %s: %s\n", usage.cmd, msg)
		if c, _ := lookupCommand(strings.Fields(usage.cmd)); c != nil && len(c.usage) > 0 {
			fmt.Fprintln(os.Stderr, "Usage:")
			for _, u := range c.usage {
				fmt.Fprintln(os.Stderr, "  "+u)
			}
		}
		fmt.Fprintf(os.Stderr, "Run takt help %s for more.\n", usage.cmd)
		os.Exit(code)
	}
	fmt.Fprintln(os.Stderr, "takt: "+msg)
	if verbose {
		detail := err
		var w wrapped
		if errors.As(err, &w) {
			detail = w.detail
		}
		if d := detail.Error(); d != msg {
			fmt.Fprintln(os.Stderr, "takt: details: "+d)
		}
	}
	os.Exit(code)
}

// unknownCommand says there is no command name, suggests the nearest one,
// and exits 2.
func unknownCommand(name string) {
	fmt.Fprintf(os.Stderr, "takt: there's no command %q.", name)
	if s := suggest(name); s != "" {
		fmt.Fprintf(os.Stderr, " Did you mean takt %s?", s)
	}
	fmt.Fprintln(os.Stderr, "\nRun takt help for every command.")
	os.Exit(exitUsage)
}

// suggest is the visible command nearest to name, "" when none is near.
func suggest(name string) string {
	best, bestD := "", 3
	for _, c := range commands {
		if c.group == "" || strings.Contains(c.name, " ") {
			continue
		}
		d := editDistance(name, c.name)
		if strings.HasPrefix(c.name, name) && len(name) >= 3 {
			d = 1
		}
		if d < bestD {
			best, bestD = c.name, d
		}
	}
	return best
}

// editDistance is the Damerau-Levenshtein distance (adjacent swaps count
// once) between a and b.
func editDistance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

// runHelp is takt help [COMMAND | --all | --reference].
func runHelp(args []string) {
	switch {
	case len(args) == 0:
		writeTopHelp(os.Stdout, false)
		return
	case len(args) == 1 && args[0] == "--all":
		writeTopHelp(os.Stdout, true)
		return
	case len(args) == 1 && args[0] == "--reference":
		writeReference(os.Stdout)
		return
	case len(args) == 1 && args[0] == "exit-codes":
		fmt.Print(exitCodesText)
		return
	case slices.ContainsFunc(args, isHelpFlag):
		// takt help run -h is takt help run; takt help -h, help's own.
		if args = slices.DeleteFunc(slices.Clone(args), isHelpFlag); len(args) == 0 {
			args = []string{"help"}
		}
	}
	c, rest := lookupCommand(args)
	if c == nil || len(rest) > 0 {
		fmt.Fprintf(os.Stderr, "takt: there's no command %q.", strings.Join(args, " "))
		if s := suggest(args[0]); s != "" {
			fmt.Fprintf(os.Stderr, " Did you mean takt help %s?", s)
		}
		fmt.Fprintln(os.Stderr, "\nRun takt help for every command.")
		os.Exit(exitUsage)
	}
	writeHelp(os.Stdout, c)
}

const topIntro = "Takt runs your coding agents' builds and tests on every computer you own."

// writeTopHelp is takt help: the commands people type, by group, and with
// all, the plumbing too.
func writeTopHelp(w io.Writer, all bool) {
	fmt.Fprintln(w, topIntro)
	width := 0
	for _, c := range commands {
		if !strings.Contains(c.name, " ") && (all || c.group != "") {
			width = max(width, len(c.name))
		}
	}
	groups := commandGroups
	if all {
		groups = append(append([]string{}, groups...), "")
	}
	for _, g := range groups {
		title := g
		if g == "" {
			title = "Plumbing (Takt's services, installers and older names run these)"
		}
		fmt.Fprintf(w, "\n%s:\n", title)
		for _, c := range commands {
			if c.group != g || strings.Contains(c.name, " ") {
				continue
			}
			fmt.Fprintf(w, "  %-*s  %s\n", width, c.name, c.summary)
		}
	}
	fmt.Fprintln(w, "\nRun takt help COMMAND for details, or takt help --all for every command.")
	fmt.Fprintln(w, "Docs: https://takt.now")
}

// writeHelp is c's help: what it does, how it behaves, examples, usage,
// then its options grouped by the question they answer.
func writeHelp(w io.Writer, c *command) {
	fmt.Fprintln(w, c.about)
	if c.details != "" {
		for _, p := range strings.Split(c.details, "\n\n") {
			fmt.Fprintln(w)
			fmt.Fprintln(w, wrap(p, 76, ""))
		}
	}
	fmt.Fprint(w, helpBody(c))
}

// helpBody is everything in c's help after its prose, the same in takt
// help and the CLI reference.
func helpBody(c *command) string {
	var b strings.Builder
	if len(c.examples) > 0 {
		b.WriteString("\nExamples:\n")
		for _, e := range c.examples {
			b.WriteString("  " + e + "\n")
		}
	}
	if len(c.usage) > 0 {
		b.WriteString("\nUsage:\n")
		for _, u := range c.usage {
			b.WriteString("  " + u + "\n")
		}
	}
	if kids := c.children(); len(kids) > 0 {
		b.WriteString("\nCommands:\n")
		width := 0
		for _, k := range kids {
			width = max(width, len(k.name))
		}
		for _, k := range kids {
			fmt.Fprintf(&b, "  takt %-*s  %s\n", width, k.name, k.summary)
		}
	}
	for _, g := range c.optionGroups() {
		fmt.Fprintf(&b, "\n%s:\n", g.title)
		for _, o := range g.opts {
			writeOption(&b, o.spec, o.text)
		}
	}
	b.WriteString("\nGlobal options:\n")
	writeOption(&b, "-h, --help", "Print this help")
	writeOption(&b, "-v, --verbose", "Say more, the coordinator's own error details included")
	return b.String()
}

type renderedOption struct{ spec, text string }

type renderedGroup struct {
	title string
	opts  []renderedOption
}

// optionGroups are c's options as its help shows them: each flag its
// flags define, in the group its options name, with its placeholder.
func (c *command) optionGroups() []renderedGroup {
	if c.flags == nil {
		return nil
	}
	fs := newFlags(c.name)
	c.flags(fs)
	var out []renderedGroup
	for _, g := range c.options {
		rg := renderedGroup{title: g.title}
		for _, entry := range g.flags {
			name, arg, _ := strings.Cut(entry, " ")
			f := fs.Lookup(name)
			if f == nil {
				continue // TestHelpOptionsMatchFlags catches it
			}
			spec := "--" + name
			if len(name) == 1 {
				spec = "-" + name
			}
			if arg != "" {
				spec += " " + arg
			}
			rg.opts = append(rg.opts, renderedOption{spec: spec, text: f.Usage})
		}
		out = append(out, rg)
	}
	return out
}

const optionColumn = 22

func writeOption(b io.Writer, spec, text string) {
	pad := optionColumn - 2 - len(spec)
	if pad < 2 {
		fmt.Fprintf(b, "  %s\n%s\n", spec, wrap(text, 76, strings.Repeat(" ", optionColumn)))
		return
	}
	body := wrap(text, 76, strings.Repeat(" ", optionColumn))
	fmt.Fprintf(b, "  %s%s%s\n", spec, strings.Repeat(" ", pad), strings.TrimLeft(body, " "))
}

// wrap breaks s into lines of at most width, each starting with indent.
func wrap(s string, width int, indent string) string {
	var lines []string
	line := indent
	for _, word := range strings.Fields(s) {
		if len(line) > len(indent) && len(line)+1+len(word) > width {
			lines = append(lines, line)
			line = indent
		}
		if len(line) > len(indent) {
			line += " "
		}
		line += word
	}
	lines = append(lines, line)
	return strings.Join(lines, "\n")
}

const exitCodesText = `takt exits with:

  0    it did what was asked
  1    it failed
  2    the command line is wrong: an unknown command, option or argument
  3    there's no such job, machine or join code
  4    no coordinator answered, or this machine is in no fleet
  69   no machine that could run the job has the program its command begins
       with, so nothing was started
  75   only a person can end the job's wait (takt run and takt wait, when
       they print to no terminal). It stays queued, except in takt run
       with --rerun before-start or never: there it will not run. Also a
       job that waits for a seat that a job it runs in holds, when it
       can't have it: it never runs. And a before-start or never job
       that was taken out of the queue because the coordinator heard
       nothing from its takt run for too long
  76   the job was interrupted: its machine failed, slept or was needed, and
       its rerun policy keeps Takt from running it again; or takt run
       stopped waiting and can't tell whether it started or still will,
       as it does, like takt wait and takt logs -f, when the coordinator
       hasn't answered for 30 minutes. From takt cancel --if-queued: a
       machine has the job already, or it is over, so it was left alone
  130  you interrupted it (Ctrl-C)
  143  it was ended by SIGTERM

takt run, takt wait and takt logs -f exit with their job's own code.
When Takt itself can't run the job, they exit 1 and print a line that
starts with "takt:" on stderr. takt wait --json says which it was in its
"outcome": passed, failed, timeout, cancelled, infra or interrupted.
`
