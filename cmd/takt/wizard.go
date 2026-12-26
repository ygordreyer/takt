package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/discover"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/install"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/power"
	"takt.now/takt/internal/sysinstall"
	"takt.now/takt/internal/worker"
)

// The installer's wizard: what `curl -fsSL https://takt.now/install | sh`
// (and install.ps1) run once takt is installed, on the terminal. It finds a
// coordinator on the local network or the tailnet and offers to join its
// fleet (the coordinator approves the machine by a short code), or starts
// a new fleet on this machine. The machine's
// name is asked only when the fleet has one by that name, and the rest
// takes defaults that flags change (--jobs, --interactive, --auto-sleep,
// --no-agents), as takt machine set does later. It says each step once, as
// a ✓ line, and ends with what to run next. Flags and TAKT_ variables
// answer it for agents and scripts: --join <code>, --coordinator, --yes,
// --name.
//
// On Linux Takt runs for the whole machine (internal/sysinstall): its
// services start at boot as an account of their own, with no one logged
// in, and the wizard runs itself again under sudo for it without asking
// first (the installer has just used sudo for the package). A Mac installs
// for the person, since macOS VMs run only from a login; --whole-machine
// runs it from boot, for Linux container jobs only. On Windows the
// PowerShell it writes asks for one User Account Control prompt, after it
// lists what that sets up; --user (TAKT_USER=1) keeps a per-user install
// there.
//
// takt.exe registers no Scheduled Task itself (install/windows.go): on
// Windows the wizard writes the PowerShell its installer runs (--script),
// and a new fleet takes two steps, the coordinator's task first, then
// --continue for this machine's worker; exit code 10 asks for the second.

const wizardContinue = 10

type wizard struct {
	in       *bufio.Reader
	out      io.Writer
	st       style // how its lines look: colour on a terminal
	yes      bool
	name     string
	fleet    string // join the found fleet by this name or address
	script   string // Windows: where to write the PowerShell the installer runs
	scripted bool   // something was written there: it runs after this wizard ends
	system   bool   // Takt runs for the whole machine (sysinstall)
	person   string // who runs the installer (Unix: under sudo or pkexec, sysinstall.InvokingUser)
	answers  struct {
		jobs, autoSleep, interactive, agents string // "on", "off" or "" to ask
	}
	teach  bool   // teach this machine's coding agents (skill + MCP)
	agents string // what they got, for the summary

	firstRan    bool // the first job ran here and ended well
	firstFailed bool // the first job ran here and failed (not skipped)

	// On Windows, what setup left: Git for Windows didn't install (jobs
	// can't get their code), or Windows must restart for what it turned on.
	winGitMissing, winRestart bool
	// winWSLMissing: WSL itself isn't installed (only its stub, or its
	// features waiting for the restart), so it may need its own installer.
	winWSLMissing bool
	// winPublic names the networks Windows calls Public here, where the
	// fleet's other machines can't reach a coordinator on this machine.
	winPublic     []string
	windowsScript bool // tests: write the closing as on Windows
	// windowsServicesUp: Takt's Windows services run already (a new fleet's
	// second step, after the administrator step), so a first job can run.
	windowsServicesUp bool
}

func runWizard(args []string) {
	fs := flag.NewFlagSet("install-wizard", flag.ExitOnError)
	join := fs.String("join", os.Getenv("TAKT_JOIN"), "Join with this join code (takt join-command prints one)")
	newFleet := fs.Bool("coordinator", os.Getenv("TAKT_COORDINATOR") == "1", "Start a new fleet on this machine")
	yes := fs.Bool("yes", os.Getenv("TAKT_YES") == "1", "Take the defaults; ask nothing")
	name := fs.String("name", os.Getenv("TAKT_NAME"), "This machine's name in the fleet")
	fleet := fs.String("fleet", os.Getenv("TAKT_FLEET"), "Join the fleet found on the network with this coordinator name or address")
	jobs := fs.String("jobs", "", "on or off: run the fleet's jobs here")
	autoSleep := fs.String("auto-sleep", "", "on or off: sleep this machine when idle")
	interactive := fs.String("interactive", "", "on or off: someone uses this machine, keep it responsive")
	noAgents := fs.Bool("no-agents", os.Getenv("TAKT_NO_AGENTS") == "1", "Don't install Takt's skill and MCP server for this machine's coding agents")
	script := fs.String("script", "", "Windows: write the PowerShell that registers Takt's tasks here")
	cont := fs.Bool("continue", false, "Windows: the second step of a new fleet, once its coordinator runs")
	perUser := fs.Bool("user", os.Getenv("TAKT_USER") == "1", "Install for you alone (no administrator; it runs from your login, or lingering on Linux)")
	whole := fs.Bool("whole-machine", os.Getenv("TAKT_WHOLE_MACHINE") == "1", "On a Mac: install for the whole machine, from boot, for Linux container jobs only (a Mac installs for you by default: macOS VMs run only from a login)")
	dryRun := fs.Bool("dry-run", false, "Say what the installer would set up here, and change nothing")
	elevated := fs.Bool("system", false, "") // the wizard again, under sudo, for the whole machine
	from := fs.String("from", "", "")        // the version the installer replaced, when it replaced one
	_ = fs.Parse(args)
	w := &wizard{in: bufio.NewReader(os.Stdin), out: os.Stdout, st: styleFor(os.Stdout), yes: *yes, name: *name, script: *script, fleet: *fleet}
	w.answers.jobs, w.answers.autoSleep, w.answers.interactive = *jobs, *autoSleep, *interactive
	if *noAgents {
		w.answers.agents = "off"
	}
	role := roleUnknown
	switch {
	case *newFleet:
		role = roleNew
	case *join != "" || *fleet != "":
		role = roleJoin
	}
	if *dryRun {
		w.dryRun(role, *perUser, *whole)
		return
	}
	if *script != "" {
		_ = os.Remove(*script)
	}
	if *cont {
		w.loadAnswers() // asked in the first step, before its administrator prompt
	}
	// Run again where Takt runs already, the installer updates it.
	if !*cont && !*elevated && role == roleUnknown {
		if in, ok := findInstalled(coord.DefaultStateDir()); ok {
			w.update(in, *from)
			w.sayPath()
			return
		}
	}
	if !*cont {
		w.system = w.wholeMachine(*perUser, *elevated, *whole, args, role)
	} else {
		_, w.system = paths.SystemInstall()
	}
	stateDir := coord.DefaultStateDir()
	switch {
	case *cont:
		w.finishNewFleet(stateDir)
	case *join != "":
		w.joinWithCode(*join)
	case *newFleet:
		w.startNewFleet(stateDir)
	default:
		w.choose(stateDir)
	}
	w.sayPath()
}

// sayPath puts takt on the person's PATH on a Mac, last, so what to type
// in this window is the last thing they read (install.SayShellPath).
func (w *wizard) sayPath() {
	exe, _ := os.Executable()
	install.SayShellPath(w.out, exe)
}

func (w *wizard) say(format string, a ...any) { fmt.Fprintf(w.out, format+"\n", a...) }

// approvalWaitLine says how long the wizard waits for someone to approve
// this machine: the request expires then, and a person who walks to the
// coordinator to approve it needs to know how long they have.
func approvalWaitLine(wait time.Duration) string {
	n := int(wait.Round(time.Minute) / time.Minute)
	if n <= 1 {
		return "Waiting up to a minute for approval (Ctrl-C stops)..."
	}
	return fmt.Sprintf("Waiting up to %d minutes for approval (Ctrl-C stops)...", n)
}

// wholeMachine decides whether Takt runs for the whole machine here, says
// what that means before anything else, and gets an administrator for it:
// on Linux and macOS it runs this wizard again under sudo (and returns
// only when sudo isn't there), on Windows the installer's PowerShell asks
// for it later. perUser is --user; elevated says this is the wizard again,
// under sudo.
func (w *wizard) wholeMachine(perUser, elevated, whole bool, args []string, role string) bool {
	if elevated {
		w.person = sysinstall.InvokingUser()
		return true
	}
	if perUser {
		return false
	}
	if runtime.GOOS != "windows" && sysinstall.Supported() != nil {
		return false // a container, say: nothing would start a system service
	}
	if _, ok := paths.SystemInstall(); ok {
		if runtime.GOOS != "windows" && os.Geteuid() != 0 {
			w.say("takt: Takt runs for the whole machine here already")
		}
		return true
	}
	// A per-user install of this person's stays as it is: takt setup
	// moves it to the whole machine.
	if _, err := os.Stat(worker.LinkConfigPath()); err == nil {
		return false
	}
	if coordinatorRuns(coord.DefaultStateDir()) {
		return false
	}
	if runtime.GOOS == "darwin" && !whole {
		// macOS VMs, the main reason to add a Mac, run only from a login.
		return false
	}
	if runtime.GOOS == "windows" {
		// Exactly what its administrator step sets up (WSL, Git, QEMU, a
		// restart), before Windows asks.
		w.say("")
		w.plan(true, role).print(w.say, false)
		w.say("%s", userInstallHint(runtime.GOOS))
		return w.yesNo("Continue?", true, "")
	}
	if os.Geteuid() == 0 {
		w.person = sysinstall.InvokingUser()
		return true
	}
	if _, err := exec.LookPath("sudo"); err != nil {
		w.say("takt: sudo isn't installed, so Takt installs for you alone (run the installer as root to install it for the whole machine)")
		return false
	}
	asAdmin(append([]string{"install-wizard", "--system"}, args...))
	return false
}

// userInstallHint says how to install Takt for the person alone instead.
// On Windows the installer runs as irm ... | iex, which passes no flags, so
// it gives the whole line with TAKT_USER.
func userInstallHint(goos string) string {
	if goos == "windows" {
		return "To install Takt for you alone instead, with no administrator, running from your login: $env:TAKT_USER=1; irm " + worker.WindowsInstallURL + " | iex"
	}
	return "--user installs Takt for you alone instead, with no administrator, running from your login."
}

// installSystem installs Takt for the whole machine (as root, on Linux
// and macOS), with the coordinator when coordinator, and gives the person
// their agent skill. It returns the install's state directory.
func (w *wizard) installSystem(coordinator bool) string {
	exe, _ := os.Executable()
	var sys paths.System
	var res sysinstall.Result
	w.hush(func() {
		var err error
		sys, res, err = sysinstall.Install(sysinstall.Options{Coordinator: coordinator, WorkerOnly: !coordinator, Person: w.person, Exe: exe, Out: w.out})
		if err != nil {
			fatal(err)
		}
		for _, m := range res.Migrated {
			fmt.Fprintln(w.out, "takt: note: moved "+m)
		}
		setupContainersSlice(sys)
	})
	w.done("Takt runs for the whole machine from boot, as the account %s", sys.Account)
	w.sayNotes(res.Notes)
	return sys.State
}

// sayNotes says what the install did past its own step: a step done (the
// coordinator's port opened in the firewall) with a ✓, anything else
// dimmed beneath it.
func (w *wizard) sayNotes(notes []string) {
	for _, n := range notes {
		if n == "" {
			continue
		}
		text := strings.ToUpper(n[:1]) + n[1:]
		if strings.HasPrefix(n, "opened ") {
			w.done("%s", text)
			continue
		}
		w.say("  %s", w.st.dim(text))
	}
}

// ask asks a question with a default, which --yes or an empty answer takes.
func (w *wizard) ask(q, def string) string {
	if w.yes {
		return def
	}
	fmt.Fprintf(w.out, "%s [%s]: ", q, def)
	line, err := w.in.ReadString('\n')
	if err != nil && line == "" {
		w.say("")
		return def
	}
	if line = strings.TrimSpace(line); line == "" {
		return def
	}
	return line
}

func (w *wizard) yesNo(q string, def bool, preset string) bool {
	switch preset {
	case "on":
		return true
	case "off":
		return false
	}
	d := "y/N"
	if def {
		d = "Y/n"
	}
	a := strings.ToLower(w.ask(q, d))
	if a == strings.ToLower(d) {
		return def
	}
	return strings.HasPrefix(a, "y")
}

var badNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

func cleanName(s string) string {
	s = strings.Trim(badNameChars.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 63 {
		s = s[:63]
	}
	if s == "" || s == "local" {
		s = "machine"
	}
	return s
}

// machineName is this machine's name in the fleet: --name, else its host
// name. It is asked only when the fleet has a machine of that name
// (renameIfTaken).
func (w *wizard) machineName() string {
	if w.name != "" {
		return cleanName(w.name)
	}
	return cleanName(worker.DefaultMachineName())
}

// renameIfTaken asks for another name when err says the fleet has a
// machine called name already; "" when it can't ask (--yes), or err is
// something else.
func (w *wizard) renameIfTaken(err error, name, fleet string) string {
	if err == nil || !strings.Contains(err.Error(), "is in the fleet already") || w.yes {
		return ""
	}
	w.say("%s's fleet has a machine called %s already.", fleet, name)
	for {
		if next := cleanName(w.ask("This machine's name", name+"-2")); next != name {
			return next
		}
	}
}

// offer is a coordinator the wizard found.
type offer struct {
	name, addr, pin, via string
}

// choose finds coordinators and asks what to do.
func (w *wizard) choose(stateDir string) {
	if coordinatorRuns(stateDir) {
		w.say("takt: this machine runs a coordinator already: takt status shows its fleet")
		return
	}
	if _, err := os.Stat(worker.LinkConfigPath()); err == nil {
		w.say("takt: this machine is in a fleet already (%s); takt status shows it", worker.LinkConfigPath())
		return
	}
	fmt.Fprint(w.out, "Looking for a fleet on your network and tailnet... ")
	offers := findCoordinators(3 * time.Second)
	w.say("%s", foundLine(offers))
	if w.fleet != "" {
		var picked []offer
		for _, o := range offers {
			host, _, _ := net.SplitHostPort(o.addr)
			if o.name == w.fleet || o.addr == w.fleet || host == w.fleet {
				picked = append(picked, o)
			}
		}
		if len(picked) == 0 {
			// Not heard on this network (multicast blocked, another subnet):
			// ask the name itself.
			addr := w.fleet
			if _, _, err := net.SplitHostPort(addr); err != nil {
				addr = net.JoinHostPort(strings.Trim(addr, "[]"), "7743")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			pin, name, err := probeCoordinator(ctx, addr)
			cancel()
			debugDiscover("asked %s directly: name %q, err %v", addr, name, err)
			if err == nil {
				picked = append(picked, offer{name: name, addr: addr, pin: pin, via: "its address"})
			}
		}
		if len(picked) != 1 {
			var names []string
			for _, o := range offers {
				names = append(names, o.name+" ("+o.addr+")")
			}
			if len(names) == 0 {
				names = []string{"none"}
			}
			fatal(fmt.Errorf("found no single fleet named %s here (found: %s)", w.fleet, strings.Join(names, ", ")))
		}
		w.joinByApproval(picked[0])
		return
	}
	type option struct {
		label string
		run   func()
	}
	var opts []option
	for _, o := range offers {
		o := o
		opts = append(opts, option{fmt.Sprintf("Join %s's fleet %s", o.name, w.st.dim("("+o.addr+", "+o.via+")")), func() { w.joinByApproval(o) }})
	}
	opts = append(opts,
		option{"Start a new fleet here", func() { w.startNewFleet(stateDir) }},
		option{"Join with a code " + w.st.dim("(takt join-command prints one in the fleet)"), func() {
			w.joinWithCode(w.ask("Join code", ""))
		}})
	if w.yes {
		switch len(offers) {
		case 0:
			opts[0].run()
		case 1:
			opts[0].run()
		default:
			fatal(errors.New("found several fleets: say which with --fleet <name>, or --join <code>, or start a new one with --coordinator"))
		}
		return
	}
	for i, o := range opts {
		w.say("  %d) %s", i+1, o.label)
	}
	for {
		a := w.ask("Choose", "1")
		n, err := strconv.Atoi(a)
		if err == nil && n >= 1 && n <= len(opts) {
			opts[n-1].run()
			return
		}
		w.say("Type a number from 1 to %d.", len(opts))
	}
}

// foundLine ends "Looking for a fleet...": what it found.
func foundLine(offers []offer) string {
	switch len(offers) {
	case 0:
		return "none found."
	case 1:
		return "found one on " + offers[0].name + "."
	}
	names := make([]string, len(offers))
	for i, o := range offers {
		names[i] = o.name
	}
	return fmt.Sprintf("found %d, on %s.", len(offers), andList(names))
}

// findCoordinators browses the local network (DNS-SD) and the tailnet's
// peers for coordinators, and reads each one's key over TLS.
func findCoordinators(wait time.Duration) []offer {
	// The browse takes wait; each probe after it gets its own time, so a
	// busy coordinator isn't dropped for the time the browse used.
	ctx, cancel := context.WithTimeout(context.Background(), wait+time.Second)
	defer cancel()
	probe := func(addr string) (string, string, error) {
		pctx, pcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer pcancel()
		return probeCoordinator(pctx, addr)
	}
	var mu sync.Mutex
	var out []offer
	seen := map[string]bool{}
	add := func(o offer) {
		mu.Lock()
		defer mu.Unlock()
		if seen[o.pin] {
			return
		}
		seen[o.pin] = true
		out = append(out, o)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		found, err := discover.Browse(ctx, wait)
		debugDiscover("browse: %d answers (%v)", len(found), err)
		var pw sync.WaitGroup
		for _, f := range found {
			f := f
			pw.Add(1)
			go func() {
				defer pw.Done()
				for _, a := range f.Addrs {
					addr := net.JoinHostPort(a, strconv.Itoa(f.Port))
					pin, name, err := probe(addr)
					debugDiscover("%s at %s: name %q, err %v, pin matches %v", f.Name, addr, name, err, f.TXT["pin"] == "" || f.TXT["pin"] == pin)
					if err != nil || (f.TXT["pin"] != "" && f.TXT["pin"] != pin) {
						continue // not the coordinator it said it was
					}
					add(offer{name: name, addr: addr, pin: pin, via: "this network"})
					return
				}
			}()
		}
		pw.Wait()
	}()
	for _, ip := range tailnetPeers(ctx) {
		ip := ip
		wg.Add(1)
		go func() {
			defer wg.Done()
			addr := net.JoinHostPort(ip, "7743")
			if pin, name, err := probe(addr); err == nil {
				add(offer{name: name, addr: addr, pin: pin, via: "tailnet"})
			}
		}()
	}
	wg.Wait()
	return out
}

// debugDiscover says what discovery saw, with TAKT_DEBUG_DISCOVER=1.
func debugDiscover(format string, a ...any) {
	if os.Getenv("TAKT_DEBUG_DISCOVER") == "1" {
		fmt.Fprintf(os.Stderr, "takt discover: "+format+"\n", a...)
	}
}

// probeCoordinator reads addr's key pin over TLS and its name.
func probeCoordinator(ctx context.Context, addr string) (pin, name string, err error) {
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 2 * time.Second}, Config: &tls.Config{InsecureSkipVerify: true}} // the pin is read here, then checked on every call
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", "", err
	}
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	conn.Close()
	if len(certs) == 0 {
		return "", "", errors.New("no certificate")
	}
	pin = link.PinOf(certs[0])
	var info struct{ Name string }
	if err := pinnedJSON(ctx, pin, "GET", "https://"+addr+"/discover", nil, &info); err != nil {
		return "", "", err
	}
	return pin, info.Name, nil
}

// tailnetPeers are the tailnet's online peers' addresses, when Tailscale
// runs here.
func tailnetPeers(ctx context.Context) []string {
	cmd := exec.CommandContext(ctx, "tailscale", "status", "--json")
	raw, err := cmd.Output()
	if err != nil {
		return nil
	}
	var st struct {
		Peer map[string]struct {
			TailscaleIPs []string
			Online       bool
		}
	}
	if json.Unmarshal(raw, &st) != nil {
		return nil
	}
	var out []string
	for _, p := range st.Peer {
		if p.Online && len(p.TailscaleIPs) > 0 && len(out) < 64 {
			out = append(out, p.TailscaleIPs[0])
		}
	}
	return out
}

func pinnedJSON(ctx context.Context, pin, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second, Transport: link.PinnedTransport(pin)}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
		return errors.New(strings.TrimSpace(string(msg)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// settings asks what matters for this machine, with defaults that fit it.
// settings are this machine's settings, with nothing asked: it runs the
// fleet's jobs, sleeps only when --auto-sleep on says so, is interactive
// as Takt decides (on for laptops), and its coding agents learn Takt,
// unless flags say otherwise. takt machine set changes each later.
func (w *wizard) settings(coordinatorHere bool) (jobs, autoSleep bool, interactive *bool) {
	jobs = w.answers.jobs != "off"
	if !coordinatorHere && w.answers.autoSleep == "on" {
		if p := power.Detect(); p != nil && p.Ready() {
			autoSleep = true
		}
	}
	if a := w.answers.interactive; a == "on" || a == "off" {
		in := a == "on"
		interactive = &in
	}
	w.askTeach()
	return jobs, autoSleep, interactive
}

// askTeach decides whether to teach this machine's coding agents: yes,
// unless --no-agents says no.
func (w *wizard) askTeach() {
	w.teach = w.answers.agents != "off"
}

// teachAgents installs the skill and MCP server for this machine's coding
// agents, when the person said yes.
func (w *wizard) teachAgents() {
	if !w.teach {
		w.agents = "not set up (takt setup teaches them later)"
		return
	}
	w.hush(func() {
		if os.Geteuid() == 0 && w.person != "" && w.person != "root" {
			// The wizard under sudo for a system install: the agents are the
			// person's, in their home, with their PATH.
			w.agents = teachAgentsAs(w.person, systemProgram(), w.out)
			return
		}
		w.agents = worker.TeachAgents(w.out).Summary()
	})
	if names := agentNames(w.agents); len(names) > 0 {
		w.done("%s will use Takt from their next session", andList(names))
	}
}

// joinByApproval asks the coordinator in o to let this machine join, and
// waits for someone to approve it there by its code.
func (w *wizard) joinByApproval(o offer) {
	name := w.machineName()
	jobs, autoSleep, interactive := w.settings(false)
	ctx := context.Background()
	var id, code string
	for {
		req := coord.PairRequest{Machine: name, OS: runtime.GOOS, Arch: runtime.GOARCH, RunJobs: jobs, AutoSleep: autoSleep, Interactive: interactive}
		var err error
		if id, code, err = coord.AskToJoin(ctx, o.addr, o.pin, o.name, req); err == nil {
			break
		}
		if name = w.renameIfTaken(err, name, o.name); name == "" {
			fatal(fmt.Errorf("asking %s to join: %v", o.name, err))
		}
	}
	w.say("\nApprove %s on %s with the code %s: takt approve %s there, or its dashboard.", name, o.name, w.st.bold(code), code)
	w.say("%s", w.st.dim(approvalWaitLine(coord.PairWait)))
	deadline := time.Now().Add(coord.PairWait)
	for time.Now().Before(deadline) {
		var a struct {
			State string
			Token string
			URLs  []string
		}
		if err := pinnedJSON(ctx, o.pin, "GET", "https://"+o.addr+"/pair/"+id, nil, &a); err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		switch a.State {
		case "approved":
			cfg := link.WorkerConfig{URL: "https://" + o.addr, URLs: append([]string{"https://" + o.addr}, a.URLs...), Token: a.Token, Pin: o.pin, Name: name}
			cfg.URLs = cfg.Addresses() // the address asked at is in the coordinator's list too
			w.join(cfg, o.name)
			w.proveIt(coord.NewClient(""), name)
			w.closing(func() { w.summary(name, o.name, jobs, autoSleep, interactive) })
			return
		case "denied":
			fatal(fmt.Errorf("%s denied this machine", o.name))
		case "expired":
			fatal(errors.New("the request expired; run the installer again"))
		}
		time.Sleep(2 * time.Second)
	}
	fatal(errors.New("nobody approved it in time; run the installer again"))
}

// joinWithCode joins with a join code from takt join-command.
func (w *wizard) joinWithCode(code string) {
	cfg, err := coord.ParseJoinCode(code)
	if err != nil {
		fatal(err)
	}
	if cfg.Name == "" || w.name != "" { // a code made to replace a machine names it
		cfg.Name = w.machineName()
	}
	w.askTeach()
	fleet := coordinatorHost(cfg)
	w.join(cfg, fleet)
	w.proveIt(coord.NewClient(""), cfg.Name)
	w.closing(func() { w.summary(cfg.Name, fleet, true, false, nil) })
}

// join makes this machine a worker of cfg's coordinator.
func (w *wizard) join(cfg link.WorkerConfig, coordinator string) {
	w.sayMacNotes(cfg.Name)
	if w.system && runtime.GOOS == "windows" {
		// The installer's PowerShell, as an administrator, installs the
		// services and joins as the account (Install-TaktSystem).
		exe, _ := os.Executable()
		joinArgs := []string{"--url", cfg.URL, "--urls", strings.Join(cfg.URLs, ","), "--pin", cfg.Pin, "--token", cfg.Token, "--name", cfg.Name}
		w.writeSystemScript(install.WindowsSystemJoinLine(exe, model.BuildVersion, windowsMe(), joinArgs) + systemAccountArg())
		return
	}
	if w.system {
		w.installSystem(false)
	}
	// Before the worker starts, so the git it reports is the tools' own,
	// not the stub they replace.
	ensureCommandLineTools(w.out, hasTTY())
	var err error
	w.hush(func() { err = worker.Join(cfg) })
	if err != nil {
		fatal(err)
	}
	w.done("%s joined %s's fleet", cfg.Name, coordinator)
	w.teachAgents()
	if hint := worker.ContainersSetupHint(); hint != "" {
		w.say("%s", hint)
	}
	if runtime.GOOS == "windows" {
		w.say("\nWhat this machine's jobs and VMs need:")
		worker.PrepareWindows(w.out)
		w.windowsWorkerTask()
	}
}

// startNewFleet makes this machine the coordinator.
func (w *wizard) startNewFleet(stateDir string) {
	exe, _ := os.Executable()
	if w.name != "" {
		w.sayMacNotes(cleanName(w.name))
	} else {
		w.sayMacNotes(cleanName(worker.DefaultMachineName()))
	}
	if w.system && runtime.GOOS != "windows" {
		w.finishNewFleet(w.installSystem(true))
		return
	}
	if w.system {
		// Skills for the person; the services from the installer's
		// PowerShell, as an administrator, then --continue.
		if _, err := install.InitWith(exe, false); err != nil { // the agents come once the questions are answered
			fatal(err)
		}
		if sys, ok := paths.SystemInstall(); !ok || !coordinatorRuns(sys.State) {
			w.askBeforeContinue()
			w.writeSystemScript(install.WindowsSystemSetupLine(exe, model.BuildVersion, windowsMe()) + systemAccountArg())
			os.Exit(wizardContinue)
		}
		w.finishNewFleet(coord.DefaultStateDir())
		return
	}
	var err error
	w.hush(func() { _, err = install.InitWith(exe, false) }) // the agents come once the coordinator runs
	if err != nil {
		fatal(err)
	}
	if runtime.GOOS == "windows" {
		if !coordinatorRuns(stateDir) {
			// Installed for the person alone, nothing opens its port first.
			w.say("\nWhen the coordinator starts, Windows Firewall may ask about Takt: allow it on private networks only, so your other machines reach it.")
			w.askBeforeContinue()
			w.writeScript(install.WindowsCoordinatorTask(filepath.Dir(exe)), "worker supervise coordinator", "takt.exe status")
			os.Exit(wizardContinue) // the installer runs the script, then --continue
		}
	} else if !worker.HasServiceManager() && !coordinatorRuns(stateDir) {
		w.say("\nThis machine has no systemd user manager (a container, say), so nothing starts the coordinator: run takt serve, keep it running, then run takt setup again.")
		return
	}
	w.finishNewFleet(stateDir)
}

// finishNewFleet joins this machine's own worker to the coordinator that
// now runs here, and applies the answers.
func (w *wizard) finishNewFleet(stateDir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	for !coordinatorRuns(stateDir) && ctx.Err() == nil {
		time.Sleep(time.Second)
	}
	cancel()
	if runtime.GOOS == "windows" && !coordinatorRuns(stateDir) {
		// The installer's PowerShell step before this one didn't start it:
		// its administrator prompt was declined or timed out, or it failed.
		fatal(windowsSetupUnfinished)
	}
	name := cleanName(worker.DefaultMachineName())
	if w.name != "" {
		name = cleanName(w.name)
	}
	jobs, _, interactive := w.settings(true)
	ensureCommandLineTools(w.out, hasTTY()) // before this machine's worker joins, as join does
	if _, err := os.Stat(worker.LinkConfigPath()); w.system && err == nil {
		// Joined already: a per-user install moved in, or the Windows
		// installer joined it as the account.
		name = joinedName(name)
	} else {
		var err error
		w.hush(func() { err = joinOwnWorkerAs(stateDir, name) })
		if err != nil {
			fatal(fmt.Errorf("this machine's worker didn't join: %v (run takt setup again once the coordinator is up)", err))
		}
	}
	w.done("New fleet started: %s runs its coordinator", name)
	w.teachAgents()
	client := coord.NewClient(stateDir)
	bg := context.Background()
	if interactive != nil {
		_, _ = client.SetInteractive(bg, name, *interactive)
	}
	if !jobs {
		_, _ = client.SetPaused(bg, name, true)
	}
	if runtime.GOOS == "windows" && w.system {
		w.windowsServicesUp = true // Install-TaktSystem started them before this step
	}
	if runtime.GOOS == "windows" && !w.system {
		w.say("\nWhat this machine's jobs and VMs need:")
		worker.PrepareWindows(w.out)
		w.windowsWorkerTask()
	} else if hint := worker.ContainersSetupHint(); hint != "" && !w.system {
		w.say("%s", hint)
	}
	w.proveIt(client, name)
	w.closing(func() { w.summary(name, "", jobs, false, interactive) })
}

// askBeforeContinue keeps this machine's settings (settings: the defaults,
// or what flags said) from a new Windows fleet's first step beside the
// installer's script, for the second step (install-wizard --continue),
// which applies them; the second step's own flags are gone by then.
func (w *wizard) askBeforeContinue() {
	if w.script == "" {
		return // no second step: takt setup asks again when run once the coordinator is up
	}
	jobs, _, interactive := w.settings(true)
	a := w.answers
	// An answer that keeps the default is kept too, as "auto": kept as ""
	// it was asked again in the second step.
	a.jobs, a.agents, a.interactive = onOff(jobs), onOff(w.teach), interactiveAuto
	if interactive != nil {
		a.interactive = onOff(*interactive)
	}
	raw, _ := json.Marshal(map[string]string{"jobs": a.jobs, "interactive": a.interactive, "agents": a.agents})
	_ = os.WriteFile(answersPath(w.script), raw, 0o600)
}

// loadAnswers takes the answers askBeforeContinue kept, as if they were
// passed as flags, so the second step asks nothing again.
func (w *wizard) loadAnswers() {
	if w.script == "" {
		return
	}
	p := answersPath(w.script)
	raw, err := os.ReadFile(p)
	_ = os.Remove(p)
	var a map[string]string
	if err != nil || json.Unmarshal(raw, &a) != nil {
		return
	}
	for key, to := range map[string]*string{"jobs": &w.answers.jobs, "interactive": &w.answers.interactive, "agents": &w.answers.agents} {
		if v := a[key]; (v == "on" || v == "off" || (key == "interactive" && v == interactiveAuto)) && *to == "" {
			*to = v
		}
	}
}

// interactiveAuto is the first step's kept answer to "Do you use this
// machine yourself?" when it was the default: Takt decides (on for
// laptops), and the second step doesn't ask again.
const interactiveAuto = "auto"

// answersPath is where the first step keeps its answers for the second.
func answersPath(script string) string { return script + ".answers.json" }

// systemAccountArg names the services' account for Install-TaktSystem when
// TAKT_SYSTEM_ACCOUNT says another than takt (a machine whose own user is
// called takt).
func systemAccountArg() string {
	a := os.Getenv("TAKT_SYSTEM_ACCOUNT")
	if a == "" {
		return ""
	}
	return " -Account '" + strings.ReplaceAll(a, "'", "''") + "'"
}

// windowsMe is who runs this, as Windows names them (DOMAIN\name).
func windowsMe() string { return os.Getenv("USERDOMAIN") + `\` + os.Getenv("USERNAME") }

// joinedName is the name this machine's worker joined as, or def.
func joinedName(def string) string {
	if cfg, ok, _ := worker.JoinedConfig(); ok && cfg.Name != "" {
		return cfg.Name
	}
	return def
}

// writeSystemScript has the installer run cmd as an administrator (one
// User Account Control prompt when it isn't one); without an installer
// (--script), it prints the line to run in PowerShell as administrator.
func (w *wizard) writeSystemScript(cmd string) {
	if w.script == "" {
		w.say("\nIn PowerShell run as administrator, run:\n\n  %s\n", cmd)
		return
	}
	f, err := os.OpenFile(w.script, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fatal(err)
	}
	defer f.Close()
	_, _ = f.WriteString(install.WindowsElevated(cmd, "install Takt for the whole machine", windowsRetry))
	w.scripted = true
}

// windowsSteps are the steps a Windows machine's setup left to the person,
// first in the summary: Git for Windows when it didn't install, and the
// restart what setup turned on waits for. wslMissing says WSL itself isn't
// installed yet: its features may be on, yet WSL must still be updated in
// after the restart, by an administrator, as takt doctor then says (both
// steps, so setup and doctor agree).
func windowsSteps(gitMissing, restart, wslMissing, system bool) []string {
	var steps []string
	if gitMissing {
		steps = append(steps, "Install Git for Windows, which jobs get their code with: "+gitship.WindowsInstallCommand(system)+". Then takt doctor checks this machine again.")
	}
	if restart {
		step := "Restart Windows to finish: what setup turned on (WSL 2, Windows VMs) works after it."
		if wslMissing {
			step += " Then run wsl --update in PowerShell as administrator: WSL's installer couldn't install WSL here, and Takt can't do that step for you."
		}
		steps = append(steps, step)
	}
	return steps
}

// windowsLeft reads what a Windows machine's setup left (windowsSteps).
func (w *wizard) windowsLeft() {
	if runtime.GOOS != "windows" {
		return
	}
	w.winGitMissing = windowsGitPlan() != ""
	w.winRestart = worker.WindowsRestartPending()
	w.winWSLMissing = worker.WSLMissing()
	w.winPublic = worker.PublicNetworks()
}

// publicNetworkStep is the summary's step for a new fleet on a Windows
// machine on networks Windows calls Public, where its coordinator can't be
// reached: setup says so mid-way, and it is easy to miss there.
func publicNetworkStep(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = `"` + n + `"`
	}
	if len(names) == 1 {
		return "Windows calls the network " + quoted[0] + " Public, so your other machines can't reach this coordinator. If it is your own, make it Private: Settings, Network & internet, its properties, Private network."
	}
	return "Windows calls the networks " + andList(quoted) + " Public, so your other machines can't reach this coordinator. If they are your own, make them Private: Settings, Network & internet, each one's properties, Private network."
}

// windowsLeftPS is PowerShell that reads the same when the installer's
// PowerShell runs, after the administrator step: $takt_git, $takt_restart,
// and $takt_wsl, whether WSL itself is in (worker.WSLMissing), which the
// administrator step may have installed.
const windowsLeftPS = "$takt_git = [bool](Get-Command git -ErrorAction SilentlyContinue) -or (Test-Path (Join-Path $env:ProgramFiles 'Git\\cmd\\git.exe')) -or (Test-Path (Join-Path $env:LOCALAPPDATA 'Programs\\Git\\cmd\\git.exe'))\r\n" +
	"$takt_restart = " + worker.WindowsRebootPendingPS + "\r\n" +
	"$takt_wsl = [bool](Get-Service -Name 'WSLService', 'LxssManager' -ErrorAction SilentlyContinue) -or (Test-Path (Join-Path $env:ProgramFiles 'WSL\\wsl.exe'))\r\n"

// closing says the wizard's closing words: at once, or, when the
// installer still has PowerShell of this wizard's to run (a Windows task
// or the administrator step), at the end of it, so they come only once
// that has worked. The script stops at the first step that fails.
//
// On Windows it ends with what setup left (windowsSteps): read here, or,
// when the administrator step runs after the wizard, by the script itself,
// which picks the words for what it finds.
func (w *wizard) closing(say func()) {
	if !w.scripted {
		w.windowsLeft()
		say()
		return
	}
	render := func(git, restart, wsl bool) string {
		out := w.out
		var buf bytes.Buffer
		w.out = &buf
		w.winGitMissing, w.winRestart, w.winWSLMissing = git, restart, wsl
		say()
		w.out = out
		return closingScript(buf.String())
	}
	var s string
	if runtime.GOOS == "windows" || w.windowsScript {
		if runtime.GOOS == "windows" {
			w.winPublic = worker.PublicNetworks()
		}
		r := func(git, restart, wsl bool) string { return strings.TrimSpace(render(git, restart, wsl)) }
		s = windowsLeftPS +
			"if ($takt_git -and -not $takt_restart) { " + r(false, false, false) + " }\r\n" +
			"elseif ($takt_git -and $takt_wsl) { " + r(false, true, false) + " }\r\n" +
			"elseif ($takt_git) { " + r(false, true, true) + " }\r\n" +
			"elseif (-not $takt_restart) { " + r(true, false, false) + " }\r\n" +
			"elseif ($takt_wsl) { " + r(true, true, false) + " }\r\n" +
			"else { " + r(true, true, true) + " }\r\n"
	} else {
		s = render(false, false, false)
	}
	f, err := os.OpenFile(w.script, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fatal(err)
	}
	defer f.Close()
	_, _ = f.WriteString(s)
}

// closingScript is PowerShell that prints text. It carries the text as
// base64 of its UTF-8, since Windows PowerShell reads a script file
// without a byte order mark in the system's code page.
func closingScript(text string) string {
	return "Write-Host ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('" +
		base64.StdEncoding.EncodeToString([]byte(strings.TrimRight(text, "\n"))) + "')))\r\n"
}

// windowsRetry is how to try a Windows setup again that didn't finish.
const windowsRetry = "To try again, run the installer again: irm https://takt.now/install.ps1 | iex (or the join line you were given). To install Takt for you alone, with no administrator, run $env:TAKT_USER = '1' first."

// windowsSetupUnfinished is what the wizard's second step says when the
// administrator step it waited for didn't install anything.
var windowsSetupUnfinished = errors.New("setup didn't finish: no Takt coordinator runs on this machine yet. " + windowsRetry)

// windowsWorkerTask has the installer register this machine's worker task.
func (w *wizard) windowsWorkerTask() {
	if runtime.GOOS != "windows" || w.system {
		return
	}
	exe, _ := os.Executable()
	w.writeScript(install.WindowsWorkerTask(filepath.Dir(exe)), "worker supervise", "")
}

// writeScript writes, for the installer, the PowerShell that registers a
// task and starts it; where no one is logged on to start an at-logon task
// (over SSH), it starts what the task runs at once.
func (w *wizard) writeScript(taskLine, superviseArgs, checkCmd string) {
	if w.script == "" {
		w.say("\nIn PowerShell (not as administrator), run:\n\n  %s\n", taskLine)
		return
	}
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	args := strings.Fields(superviseArgs)
	for i := range args {
		args[i] = q(args[i])
	}
	check := "$up = $false"
	if checkCmd != "" {
		check = "& " + q(filepath.Join(dir, "takt.exe")) + " status *> $null; $up = ($LASTEXITCODE -eq 0)"
	} else {
		check = "$up = [bool](Get-CimInstance Win32_Process -Filter \"Name='takt-worker.exe'\" | Where-Object { $_.CommandLine -match 'supervise$' })"
	}
	// A task that doesn't register stops the script, and the installer
	// with it, before anything says Takt is set up.
	s := "try { & { $PSDefaultParameterValues = @{ '*:ErrorAction' = 'Stop' }; $ErrorActionPreference = 'Stop'; " + taskLine + " } } catch { throw ('takt: registering the Scheduled Task failed: ' + $_.Exception.Message + '. Takt isn''t set up yet; run takt install-wizard to try again') }" +
		"\r\nStart-Sleep -Seconds 5\r\n" + check + "\r\n" +
		"if (-not $up) { Start-Process -WindowStyle Hidden -FilePath " + q(filepath.Join(dir, "takt-worker.exe")) + " -ArgumentList " + strings.Join(args, ",") + " }\r\n"
	f, err := os.OpenFile(w.script, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fatal(err)
	}
	defer f.Close()
	_, _ = f.WriteString(s)
	w.scripted = true
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// setUpHeadline is the installer's line that says it is done: on this
// machine (name), in coordinator's fleet ("" for a new one). A first job
// that failed here means Takt isn't ready yet, whatever got installed; the
// line above it says why.
func setUpHeadline(name, coordinator string, firstFailed, gitMissing bool) string {
	switch {
	case firstFailed:
		return "Takt is installed on " + name + ", but its first job failed."
	case gitMissing:
		return "Takt is installed on " + name + ", but it isn't ready: Git for Windows didn't install."
	case coordinator == "":
		return "Takt is ready on " + name + ". Its dashboard: http://127.0.0.1:7742"
	}
	return "Takt is ready on " + name + ", in " + coordinator + "'s fleet."
}

// summary is the installer's closing: one line that says it is done, and
// what to run next. The settings it took are the defaults, or what flags
// said; takt status shows them.
func (w *wizard) summary(name, coordinator string, jobs, autoSleep bool, interactive *bool) {
	head := setUpHeadline(name, coordinator, w.firstFailed, w.winGitMissing)
	if !w.firstFailed && !w.winGitMissing {
		head = w.st.green(head)
	}
	w.say("\n%s", w.st.bold(head))
	w.sayNext(coordinator == "")
}

// nextStep is one of the summary's next steps: a command and what it does,
// or a sentence (text) for a step that isn't one command.
type nextStep struct{ cmd, what, text string }

// nextSteps are the commands the summary ends with: see the fleet, check
// this machine, add another, and teach the coding agents when the
// installer taught none (taught names those it did). codexTrust says Codex
// still waits to trust Takt's hook.
func nextSteps(taught []string, codexTrust bool) []nextStep {
	var steps []nextStep
	if codexTrust {
		steps = append(steps, nextStep{text: `In Codex, open /hooks and trust "takt hook pre-tool".`})
	}
	steps = append(steps,
		nextStep{cmd: "takt status", what: "see the fleet"},
		nextStep{cmd: "takt doctor", what: "check this machine"},
		nextStep{cmd: "takt join-command", what: "add another machine"})
	if len(taught) == 0 {
		steps = append(steps, nextStep{cmd: "takt skill install", what: "teach your coding agents to use Takt"})
	}
	return steps
}

// sayNext ends the summary with what to do next: first what setup left
// on Windows, then the commands.
func (w *wizard) sayNext(newFleet bool) {
	var agents []string
	if w.teach {
		agents = agentNames(w.agents)
	}
	trust := slices.Contains(agents, "Codex") && install.CodexHookNeedsTrust(personHome(w.person))
	var steps []nextStep
	for _, s := range windowsSteps(w.winGitMissing, w.winRestart, w.winWSLMissing, w.system) {
		steps = append(steps, nextStep{text: s})
	}
	if newFleet && len(w.winPublic) > 0 {
		steps = append(steps, nextStep{text: publicNetworkStep(w.winPublic)})
	}
	steps = append(steps, nextSteps(agents, trust)...)
	w.say("")
	w.say("%s", w.st.bold("Next:"))
	for _, s := range steps {
		if s.text != "" {
			for j, line := range wrapLines(s.text, 70) {
				lead := "    "
				if j == 0 {
					lead = "  · "
				}
				w.say("%s%s", lead, line)
			}
			continue
		}
		w.say("  %s%s  %s", w.st.bold(s.cmd), strings.Repeat(" ", max(0, 18-len(s.cmd))), w.st.dim(s.what))
	}
}
