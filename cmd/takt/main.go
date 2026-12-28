package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
	"takt.now/takt/extensions/herdr/desktop"
	"takt.now/takt/internal/config"
	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/install"
	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/link"
	mcpserver "takt.now/takt/internal/mcp"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/sysinstall"
	"takt.now/takt/internal/worker"
)

func main() {
	args := os.Args[1:]
	for len(args) > 0 && (args[0] == "-v" || args[0] == "--verbose") {
		verbose, args = true, args[1:]
	}
	if len(args) == 0 {
		writeTopHelp(os.Stdout, false)
		os.Exit(exitUsage)
	}
	sub := args[0]
	args = args[1:]
	switch {
	case isHelpFlag(sub):
		sub = "help"
	case sub == "--version":
		sub = "version"
	}
	if sub == "help" {
		runHelp(args)
		return
	}
	cmd, _ := lookupCommand([]string{sub})
	if cmd == nil {
		unknownCommand(sub)
	}
	// Help never acts: takt <command> -h prints its help, whatever the
	// command does, before anything reaches the coordinator.
	if c, rest := lookupCommand(append([]string{sub}, args...)); c != nil && helpAsked(c, rest) {
		writeHelp(os.Stdout, c)
		return
	}
	if !cmd.passthrough {
		args = stripVerbose(args)
	}
	if runtime.GOOS == "windows" {
		// A window or service started before Git for Windows was
		// installed still finds it (gitship.FindGit).
		gitship.FindGit()
	}
	stateDir := os.Getenv("TAKT_STATE_DIR")
	coord.UseForWindowsImages(stateDir)
	coord.SaySkew = sayOncePerSession

	switch sub {
	case "worker":
		os.Exit(worker.RunCLI(args))
	case "serve":
		runServe(stateDir, args)
	case "init":
		runProjectInit(args)
	case "setup":
		runMachineSetup(args)
	case "uninstall":
		runUninstall(args)
	case "agents": // hidden: a system install teaches the person's agents as them
		runAgents(args)
	case "system":
		runSystem(args)
	case "install-wizard": // hidden: what the one-line installers run once takt is installed
		runWizard(args)
	case "approve", "deny":
		runApprove(stateDir, sub, args)
	case "config":
		runConfig(args)
	case "machines": // hidden: takt status lists the machines too
		noArgs("machines", args)
		runMachines(stateDir)
	case "capabilities":
		runCapabilities(stateDir, args)
	case "accounts":
		runAccounts(args)
	case "panel":
		runPanel(stateDir, args)
	case "sessions":
		runSessions(args)
	case "herdr":
		runHerdr(args)
	case "join":
		runJoinHost(stateDir, args)
	case "join-command":
		runJoinCommand(stateDir, args)
	case "sleep":
		name := oneArg("sleep", args, "name the machine to put to sleep")
		if err := coord.NewClient(stateDir).Sleep(context.Background(), name); err != nil {
			fatal(machineErr(name, err))
		}
		fmt.Printf("takt: %s is going to sleep. takt wake %s brings it back.\n", name, name)
	case "wake":
		name := oneArg("wake", args, "name the machine to wake")
		fmt.Printf("takt: waking %s…\n", name)
		took, err := coord.NewClient(stateDir).Wake(context.Background(), name)
		if err != nil {
			fatal(machineErr(name, err))
		}
		fmt.Printf("takt: %s is awake (%s)\n", name, took.Round(time.Second))
	case "stop-using", "use-again": // hidden: takt machine set <machine> --jobs off|on's old names
		if len(args) > 1 {
			fatal(usageErr(sub, "give at most one machine (none means this one, on a joined machine)"))
		}
		name := ""
		if len(args) == 1 {
			name = args[0]
		}
		runStopUsing(stateDir, name, sub == "stop-using")
	case "fleet":
		runFleet(stateDir, args)
	case "machine":
		runMachineSet(stateDir, args)
	case "remove":
		name := oneArg("remove", args, "name the machine to remove")
		client := coord.NewClient(stateDir)
		machineOS := ""
		if ms, err := client.Machines(context.Background()); err == nil {
			for _, m := range ms {
				if m.Name == name {
					machineOS = m.OS
				}
			}
		}
		if err := client.RemoveMachine(context.Background(), name); err != nil {
			fatal(machineErr(name, err))
		}
		fmt.Println(removedMachineText(name, machineOS))
	case "submit": // hidden: takt run --detach's old name, which agents and scripts use
		runSubmit(stateDir, "submit", args, false)
	case "run":
		runSubmit(stateDir, "run", args, true)
	case "wait":
		runWait(stateDir, args)
	case "artifacts":
		id := oneArg("artifacts", args, "give the job's ID")
		client := coord.NewClient(stateDir)
		ctx, attended := attend(context.Background(), client, id)
		j, err := client.Wait(ctx, id)
		if err != nil {
			fatal(jobErr(id, err))
		}
		n := deliverArtifacts(ctx, client, j)
		attended()
		if n == 0 {
			fmt.Printf("takt: %s has no artifacts waiting (written already, or it made none)\n", j.ID)
		}
	case "logs":
		runLogs(stateDir, args)
	case "forward":
		runForward(stateDir, args)
	case "cancel":
		runCancel(stateDir, args)
	case "skill":
		runSkill(args)
	case "drain":
		runDrain(stateDir, args)
	case "status":
		runStatus(stateDir, args)
	case "doctor":
		runDoctor(stateDir, args)
	case "hook":
		runHook(args)
	case "gc":
		runGC(stateDir, args)
	case "protect":
		runProtect(args)
	case "agent":
		runAgent(args)
	case "mcp":
		noArgs("mcp", args)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := mcpserver.ServeStdio(ctx, stateDir, sessionKey()); err != nil {
			fatal(err)
		}
	case mcpserver.SubmitCommand:
		// Not for people: a takt mcp server started before an update hands
		// its submits to the takt installed now.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := mcpserver.SubmitFromStdin(ctx, stateDir, os.Stdin, os.Stdout); err != nil {
			fatal(err)
		}
	case "version":
		runVersion(stateDir, args)
	default:
		unknownCommand(sub)
	}
}

// oneArg is the one argument cmd takes, or a usage error saying what it
// needs.
func oneArg(cmd string, args []string, need string) string {
	if len(args) == 1 && strings.HasPrefix(args[0], "-") {
		fatal(usageErr(cmd, fmt.Sprintf("there's no option %s", args[0])))
	}
	if len(args) != 1 {
		fatal(usageErr(cmd, need))
	}
	return args[0]
}

// noArgs stops cmd with a usage error when it was given arguments.
func noArgs(cmd string, args []string) {
	if len(args) > 0 {
		fatal(usageErr(cmd, fmt.Sprintf("takes no arguments, not %q", strings.Join(args, " "))))
	}
}

func runDrain(stateDir string, args []string) {
	fs := newFlags("drain")
	cancel := defineDrainFlags(fs)
	parseFlags("drain", fs, args)
	if fs.NArg() > 0 {
		fatal(usageErr("drain", "takes no arguments"))
	}
	if *cancel {
		if err := coord.NewClient(stateDir).CancelDrain(context.Background()); err != nil {
			fatal(err)
		}
		fmt.Println("takt: the coordinator starts jobs again")
		return
	}
	if err := coord.NewClient(stateDir).Drain(context.Background()); err != nil {
		fatal(err)
	}
	fmt.Printf("takt: drained: no job runs, and none starts until the coordinator restarts. Without a restart it starts jobs again in %s by itself; takt drain --cancel does it now\n", coord.DrainHold)
}

// secondCoordinator says why a coordinator must not start here: this
// machine's worker belongs to another machine's fleet, and a coordinator
// here would advertise itself as a fleet and run a reaper. A coordinator
// with a state directory of its own (TAKT_STATE_DIR: a test, a staged one)
// may.
func secondCoordinator(stateDir string) string {
	if stateDir != "" {
		return ""
	}
	cfg, ok, _ := worker.JoinedConfig()
	if !ok || link.IsLocalURL(cfg.URL) {
		return ""
	}
	if pin, ok := link.OwnPin(coord.DefaultStateDir()); ok && pin == cfg.Pin {
		return "" // its worker pinned this very coordinator's key: it is this machine's
	}
	return fmt.Sprintf("this machine's worker belongs to the fleet of %s, so it runs no coordinator of its own (it would advertise itself as a fleet and reap jobs). Run takt serve on that machine; to make this one a coordinator, leave that fleet first (takt remove %s there).", cfg.URL, cfg.Name)
}

func runServe(stateDir string, args []string) {
	fs := newFlags("serve")
	o := defineServeFlags(fs)
	parseFlags("serve", fs, args)
	webAddr, linkAddr := o.web, o.link

	if why := secondCoordinator(stateDir); why != "" {
		fmt.Fprintln(os.Stderr, "takt serve: "+why)
		os.Exit(sysinstall.ExitRemoved) // the service manager doesn't start it again
	}
	c, err := coord.New(coord.Config{StateDir: stateDir})
	if err != nil {
		fatal(err)
	}
	defer c.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *webAddr != "" {
		go func() {
			if err := c.ServeWeb(ctx, *webAddr); err != nil {
				fmt.Fprintf(os.Stderr, "takt web dashboard (%s): %v\n", *webAddr, err)
			}
		}()
		fmt.Printf("takt live dashboard on http://%s\n", *webAddr)
	}
	if *linkAddr != "" {
		go func() {
			if err := c.ServeLink(ctx, *linkAddr); err != nil {
				fmt.Fprintf(os.Stderr, "takt worker links (%s): %v\n", *linkAddr, err)
			}
		}()
		fmt.Printf("takt workers dial in on %s\n", *linkAddr)
		// The installer's wizard finds this coordinator on the local network.
		go c.AdvertiseOnLAN(ctx)
		c.StartTunnels(ctx) // reverse SSH tunnels to machines that can't reach this one
		if home, err := os.UserHomeDir(); err == nil {
			install.RefreshSkills(home) // an update brings its own skill
			if err := desktop.Ensure(home); err != nil {
				fmt.Fprintln(os.Stderr, "takt: Herdr desktop:", err)
			}
		}
	}
	go c.CollectRegistryGarbage(ctx)
	fmt.Printf("takt coordinator listening on %s\n", coord.SocketPath(stateDir))
	if err := c.ServeUnix(ctx); err != nil {
		fatal(err)
	}
}

func runMachineSetup(args []string) {
	fs := newFlags("setup")
	o := defineSetupFlags(fs)
	parseFlags("setup", fs, args)
	noArgs("setup", fs.Args())
	perUser, noAgents, cache, move, asCoordinator, whole := o.perUser, o.noAgents, o.cache, o.move, o.asCoordinator, o.whole
	if *o.dryRun {
		setupDryRun(*perUser, *whole, *asCoordinator, *noAgents)
		return
	}
	_, systemInstalled := paths.SystemInstall()
	if *perUser && systemInstalled && runtime.GOOS == "darwin" {
		moveToUser(*noAgents, args) // back from the system install, keeping the worker
		return
	}
	if !*perUser && sysinstall.Supported() == nil && (runtime.GOOS != "darwin" || *whole || systemInstalled) {
		systemSetup(*noAgents, *asCoordinator, *cache, move, args)
		return
	}
	if runtime.GOOS == "darwin" && !*perUser {
		fmt.Println("takt: setting Takt up for you on this Mac (per user), so trusted macOS jobs can run directly as you; takt setup --whole-machine runs it from boot instead, for Linux container jobs only")
	}
	ensureCommandLineTools(os.Stdout, hasTTY())
	exe, _ := os.Executable()
	if _, err := install.InitWith(exe, !*noAgents); err != nil {
		fatal(err)
	}
	if runtime.GOOS == "windows" {
		if *perUser {
			setupWindows(filepath.Dir(exe))
		} else {
			setupWindowsSystem(exe)
		}
		return
	}
	if !worker.HasServiceManager() && !coordinatorRuns(coord.DefaultStateDir()) {
		fmt.Println("\nThis machine has no systemd user manager (a container, say), so nothing starts the coordinator: run takt serve, keep it running, then run takt setup again.")
		return
	}
	if err := joinOwnWorker(coord.DefaultStateDir()); err != nil {
		fmt.Fprintf(os.Stderr, "takt: this machine's worker didn't join: %v (run takt setup again once the coordinator is up)\n", err)
		return
	}
	if hint := worker.ContainersSetupHint(); hint != "" {
		fmt.Println(hint)
	}
	fmt.Println("\nJoin your other machines: takt join <host> over SSH, or run the installer there (curl -fsSL https://takt.now/install | sh) and approve it here.")
}

// setupWindows says how to start Takt's services on Windows, where takt.exe
// registers no Scheduled Task itself (install/windows.go): first the
// coordinator's, then, once it runs, this machine's worker's.
func setupWindows(dir string) {
	stateDir := coord.DefaultStateDir()
	if !coordinatorRuns(stateDir) {
		fmt.Printf("\nStart the coordinator at each logon: in PowerShell (not as administrator), run\n\n  %s\n\nthen run takt setup again, and this machine runs jobs too.\n", install.WindowsCoordinatorTask(dir))
		return
	}
	if err := joinOwnWorker(stateDir); err != nil {
		fmt.Fprintf(os.Stderr, "takt: this machine's worker didn't join: %v\n", err)
		return
	}
	fmt.Println("\nWhat this machine's jobs and VMs need:")
	worker.PrepareWindows(os.Stdout)
	fmt.Printf("\nRun this machine's worker at each logon: in PowerShell (not as administrator), run\n\n  %s\n", install.WindowsWorkerTask(dir))
}

// deprecatedSubmitArgs turns --kind, --name's old spelling, into --name,
// with a note, in the flags before the command.
func deprecatedSubmitArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i, a := range args {
		if a == "--" {
			return append(out, args[i:]...)
		}
		switch {
		case a == "--fail-fast" || a == "-fail-fast" || a == "--fail-fast=true" || a == "--exclusive" || a == "-exclusive":
			// Gone flags scripts still pass: a --group now fails fast by
			// itself, and --exclusive did nothing for a while. Dropped
			// quietly so the scripts keep working.
			continue
		case a == "--kind" || a == "-kind":
			a = "--name"
		case strings.HasPrefix(a, "--kind=") || strings.HasPrefix(a, "-kind="):
			a = "--name=" + a[strings.Index(a, "=")+1:]
		default:
			out = append(out, a)
			continue
		}
		fmt.Fprintln(os.Stderr, "takt: --kind is now --name; it still works for now")
		out = append(out, a)
	}
	return out
}

// runConfig is `takt config migrate`: it writes the project's takt.yml from
// its takt.toml, and leaves takt.toml for the person to delete.
func runConfig(args []string) {
	if len(args) != 1 || args[0] != "migrate" {
		fatal(usageErr("config", "the one config command is migrate"))
	}
	wd, _ := os.Getwd()
	_, dir, err := config.FindAndLoad(wd)
	if err != nil {
		fatal(err)
	}
	if dir == "" {
		dir = wd
	}
	if _, err := os.Stat(filepath.Join(dir, "takt.toml")); err != nil {
		fatal(fmt.Errorf("no takt.toml in %s: nothing to migrate", dir))
	}
	path, err := config.MigrateTOML(dir)
	if err != nil {
		fatal(err)
	}
	fmt.Printf("takt: wrote %s from takt.toml; check it, then delete takt.toml\n", path)
}

// runUninstall removes Takt from this machine; on a Windows system install
// it runs the PowerShell that does as an administrator, as the installer
// ran the one that set it up.
func runUninstall(args []string) {
	if _, ok := paths.SystemInstall(); ok && runtime.GOOS != "windows" {
		systemUninstall(args)
		return
	}
	exe, _ := os.Executable()
	if _, ok := paths.SystemInstall(); ok && runtime.GOOS == "windows" {
		keep := false
		for _, a := range args {
			switch strings.TrimLeft(a, "-") {
			case "keep-account":
				keep = true
			case "remove-account":
				keep = false
			default:
				fatal(usageErr("uninstall", fmt.Sprintf("takes --keep-account or --remove-account, not %q", a)))
			}
		}
		uninstallWindowsSystem(exe, keep)
		return
	}
	if len(args) > 0 {
		fatal(usageErr("uninstall", fmt.Sprintf("takes no arguments here, not %q (--keep-account and --remove-account are for Takt set up for the whole machine)", strings.Join(args, " "))))
	}
	if runtime.GOOS == "windows" {
		home, _ := os.UserHomeDir()
		gone, agentNotes := install.RemoveUserIntegrations(home) // the agents' MCP servers: takt.exe can take those back itself
		for _, g := range gone {
			fmt.Println("takt: removed " + g)
		}
		for _, n := range agentNotes {
			fmt.Println("takt: " + n)
		}
		fmt.Printf("In PowerShell (not as administrator), run this to remove Takt from this machine:\n\n  %s\n\n", install.WindowsUninstallLine(os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA"), home))
		fmt.Println("It removes Takt's Scheduled Tasks, files and Linux VM (its WSL distro). Windows features Takt's setup turned on (the Hypervisor Platform, the Virtual Machine Platform, WSL), Git for Windows and QEMU stay, as other programs may use them; turn them off in Windows Features, or uninstall them in Settings, if nothing else needs them.")
		fmt.Println("A coordinator forgets a machine with takt remove <machine>; this one goes offline until then.")
		return
	}
	stateDir := coord.DefaultStateDir()
	in, _ := findInstalled(stateDir)
	cfg, joined := worker.JoinedTo() // read before it goes, to tell its coordinator after
	joined = joined && !in.coordinator && !coordinatorHere(cfg)
	removed, notes, err := install.Uninstall(exe, func() bool { return coordinatorRuns(stateDir) })
	if err != nil {
		fatal(err)
	}
	for _, p := range removed {
		fmt.Println("takt: removed " + p)
	}
	for _, n := range notes {
		fmt.Println("takt: " + n)
	}
	var leaveErr error
	if joined {
		leaveErr = worker.LeaveFleet(cfg)
	}
	kept := ""
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		kept = real
	}
	if line := stillOnPath(kept); line != "" {
		fmt.Println(line)
	}
	fmt.Println(goneLine(cfg, joined, leaveErr))
}

// removedMachineText says what takt remove did, and what the machine's
// worker removes and keeps when it next connects.
func removedMachineText(name, machineOS string) string {
	head := fmt.Sprintf("takt: removed %s. Its worker uninstalls itself when it next connects", name)
	switch machineOS {
	case "windows":
		return head + ": its Scheduled Task, files, programs and Linux VM (its WSL distro). The Windows features, Git and QEMU stay, as other programs may use them."
	case "darwin":
		return head + ": its service, Takt's files and caches. Tart and its VM images in ~/.tart stay, the Linux VM with the images Takt built in it among them: rm -rf ~/.tart on " + name + " removes them."
	}
	return head + ": its service, Takt's slices, files and caches, and the containers, images and volumes Takt made in Docker. The base images Takt's builds pulled and Docker's build cache stay, as other projects may use them: docker image prune -a and docker builder prune on " + name + " remove what nothing uses."
}

// nameHint says how a join line picks the machine's name. A replacement line
// already carries one, and a second flag overrides it with a name the token
// is not bound to, so its name has to stay.
func nameHint(flag string, replace bool) string {
	if replace {
		return "the line already ends with " + flag + " and the machine's name, which must stay, since the token joins only under that name"
	}
	return "add " + flag + " <name> at its end to choose the machine's name"
}

// rootJoinFollowUp is what the person runs as themselves after a root join:
// the join sets up no agents, and takt skill install adds none of the
// launchers a per-user join would. takt doctor reads files, so it confirms the
// install; only a started agent shows whether the launcher runs.
const rootJoinFollowUp = "After the join, run takt skill install and then takt herdr setup as yourself, so the coding agents are set up in your home and not root's and get the launchers that give each of them its own scratch folder and protection. A Nix update leaves those launchers naming the Takt they were installed from, so run takt herdr setup again after each one, and when takt skill status shows Takt's MCP server outdated or broken, point its command at the Takt the update installed, in the file the status names. Open a new interactive shell and start an agent as usual: takt doctor confirms the install, and takt sessions shows the agent protected"

// runJoinCommand prints the lines that join a machine.
func runJoinCommand(stateDir string, args []string) {
	fs := newFlags("join-command")
	o := defineJoinCommandFlags(fs)
	parseFlags("join-command", fs, args)
	noArgs("join-command", fs.Args())
	windowsOnly, notUsed, host := o.windows, o.notUsed, o.host
	opts := coord.JoinOptions{NotUsed: *notUsed, Host: *host, Name: *o.replace, Replace: *o.replace != ""}
	lines, hosts, err := coord.NewClient(stateDir).JoinCommand(context.Background(), opts)
	if err != nil {
		fatal(err)
	}
	if opts.Replace {
		// The line's token joins as that machine only: the line says so.
		lines.Sh += " --name " + opts.Name
		if lines.Installed != "" {
			lines.Installed += " --name " + opts.Name
		}
		if lines.InstalledRoot != "" {
			lines.InstalledRoot += " --name " + opts.Name
		}
		if lines.PowerShell != "" {
			lines.PowerShell += " -Name " + opts.Name
		}
		fmt.Fprintf(os.Stderr, "The machine that runs this joins as %s, with its settings, and the machine that has that name now stops being part of the fleet.\n", opts.Name)
	}
	notUsedNote := "It joins with Run jobs here off: Takt sends it no fleet job until you turn that on (takt machine set <name> --jobs on, or Run jobs here in its ⋯ menu). Meanwhile takt run --machine <name> from the coordinator's machine runs a test job there."
	if *windowsOnly {
		// Only the line on stdout, so it can be passed on as it is.
		if lines.PowerShell == "" {
			fatal(fmt.Errorf("this coordinator has no Windows join line yet (update it)"))
		}
		fmt.Fprintln(os.Stderr, "Run this in PowerShell on the Windows machine (from cmd or over SSH: powershell -NoProfile -Command \"<line>\"); "+nameHint("-Name", opts.Replace)+". The token works once.")
		if *notUsed {
			fmt.Fprintln(os.Stderr, notUsedNote)
		}
		fmt.Println(lines.PowerShell)
		return
	}
	fmt.Println("Run this on a Linux or macOS machine to join it (or: ssh <host> '<line>'); " + nameHint("--name", opts.Replace) + ". The token works once.")
	fmt.Println()
	fmt.Println(lines.Sh)
	if lines.Installed != "" {
		fmt.Println()
		fmt.Println("Or, where takt is installed already (a package, such as Nix's), join with it instead of the installer, as the user the worker runs for; " + nameHint("--name", opts.Replace) + ":")
		fmt.Println()
		fmt.Println(lines.Installed)
	}
	if lines.InstalledRoot != "" {
		fmt.Println()
		fmt.Println("If takt here is installed for the whole machine (NixOS, a Mac with wholeMachine), join as root instead. Write the token above into a file only you can read, from an editor rather than a command line, so it reaches neither sudo's log nor a process list, and put its path in place of FILE. " + rootJoinFollowUp + ":")
		fmt.Println()
		fmt.Println(lines.InstalledRoot)
	}
	if lines.PowerShell != "" {
		fmt.Println()
		fmt.Println("Or on a Windows machine, in PowerShell (from cmd or over SSH: powershell -NoProfile -Command \"<line>\"), with the same token; " + nameHint("-Name", opts.Replace) + ":")
		fmt.Println()
		fmt.Println(lines.PowerShell)
	}
	if code, err := coord.NewClient(stateDir).JoinCode(context.Background(), opts); err == nil && code != "" {
		fmt.Println()
		fmt.Println("Or install with the one-line installer there and paste this join code when it asks (it works once):")
		fmt.Println()
		fmt.Println(code)
	}
	if *notUsed {
		fmt.Println()
		fmt.Println(notUsedNote)
	}
	if len(hosts) > 1 {
		fmt.Println()
		fmt.Printf("If %s doesn't reach this machine from there, replace it with %s, or print the line again with --host <address>. The worker tries every address.\n", hosts[0], strings.Join(hosts[1:], " or "))
	}
}

// runApprove lets the machine asking to join with code in (takt approve),
// or turns it away (takt deny); with no code it lists those asking.
func runApprove(stateDir, sub string, args []string) {
	fs := newFlags(sub)
	asJSON := new(bool)
	if sub == "approve" {
		asJSON = defineJSONFlag(fs)
	}
	parseFlags(sub, fs, args)
	args = fs.Args()
	client := coord.NewClient(stateDir)
	if len(args) == 0 && sub == "approve" {
		ps, err := client.PendingPairs(context.Background())
		if err != nil {
			fatal(err)
		}
		if *asJSON {
			if ps == nil {
				ps = []coord.PairRequest{}
			}
			printJSON(ps)
			return
		}
		if len(ps) == 0 {
			fmt.Println("takt: no machine is asking to join")
			return
		}
		for _, p := range ps {
			fmt.Printf("  %s  %s (%s/%s, from %s), asked %s ago\n", p.Code, p.Machine, p.OS, p.Arch, p.From, time.Since(p.At).Round(time.Second))
		}
		fmt.Println("Approve one only if that machine shows the same code: takt approve <code>")
		return
	}
	if len(args) != 1 {
		fatal(usageErr(sub, "give one join code"))
	}
	p, err := client.DecidePair(context.Background(), args[0], sub == "approve")
	if err != nil {
		fatal(pairErr(args[0], err))
	}
	if sub == "approve" {
		fmt.Printf("takt: %s may join; its installer finishes by itself\n", p.Machine)
	} else {
		fmt.Printf("takt: %s may not join\n", p.Machine)
	}
}

// runHereWithoutCoordinator says whether takt run may run a job in place
// after its submit failed with err: only when no coordinator answered at
// all, never when one refused it (its reason is the answer), and never
// when the job names another machine with --machine or asks for another
// operating system. A portable job runs in place too, in the checkout as
// it is: the work gets done, and a git hook never blocks a commit because
// the fleet is away.
func runHereWithoutCoordinator(err error, j model.Job, here []string) bool {
	if otherOS(j, runtime.GOOS) {
		return false
	}
	pin := j.PinMachine
	if !coord.Unreachable(err) || errors.Is(err, coord.ErrNotJoined) {
		return false
	}
	if pin == "" {
		return true
	}
	for _, n := range here {
		if n != "" && n == pin {
			return true
		}
	}
	return false
}

// otherOS says whether j asks for an operating system other than goos
// (--feature darwin, a Windows job): it can't run in place here.
func otherOS(j model.Job, goos string) bool {
	if j.WindowsJob() && goos != "windows" {
		return true
	}
	for _, f := range j.Needs.Features {
		if (f == "darwin" || f == "windows" || f == "linux") && f != goos {
			return true
		}
	}
	return false
}

// runsHereLine is what takt run says when no coordinator answered and the
// job runs here instead: which coordinator, once, and the memory cap when
// there is one. The dial errors and URLs come only with -v.
func runsHereLine(err error, memMB int, verbose bool) string {
	line := "takt: " + coord.UnreachablePlain(err) + ", so this job runs here"
	if memMB > 0 {
		line += ", under a " + gb(memMB) + " memory cap"
	}
	line += "."
	if verbose {
		line += "\ntakt: " + err.Error()
	}
	return line
}

// thisMachineNames are the names this machine may go by in its fleet.
func thisMachineNames() []string {
	names := []string{worker.DefaultMachineName()}
	if cfg, ok, _ := worker.JoinedConfig(); ok {
		names = append(names, cfg.Name)
	}
	return names
}

// coordinatorRuns says whether a coordinator answers on this machine.
func coordinatorRuns(stateDir string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := coord.NewClient(stateDir).Status(ctx)
	return err == nil
}

// joinOwnWorker joins this machine's worker to the coordinator just set up,
// over loopback, so this machine runs jobs like every other.
func joinOwnWorker(stateDir string) error {
	return joinOwnWorkerAs(stateDir, worker.DefaultMachineName())
}

// joinOwnWorkerAs is joinOwnWorker under name.
func joinOwnWorkerAs(stateDir, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := coord.NewClient(stateDir)
	for {
		cfg, err := client.JoinSelf(ctx, name)
		if err == nil {
			return worker.Join(cfg)
		}
		select {
		case <-ctx.Done():
			return err // the service is still starting, or isn't running
		case <-time.After(time.Second):
		}
	}
}

func runMachines(stateDir string) {
	ms, err := coord.NewClient(stateDir).Machines(context.Background())
	if err != nil {
		fatal(err)
	}
	for _, m := range ms {
		label := displayMachineName(m)
		state := machineStateLine(m)
		desk := ""
		if m.InteractiveMode() {
			desk = "  interactive"
			if m.InteractiveKeepCores != 0 || m.InteractiveKeepMemMB != 0 {
				desk += " (keeps " + keepWords(m) + ")"
			}
		}
		if m.AutoSleep && m.AutoSleepAfterSec != 0 {
			desk += "  sleeps after " + model.IdleWords(m.SleepsAfter()) + " idle"
		}
		if !m.MaySubmit() {
			desk += "  not trusted"
		}
		fmt.Printf("%-18s %-20s %s/%-6s %2d cores  %5d/%5d MB avail%s  features=%s\n",
			label, state, m.OS, m.Arch, m.Cores, m.MemAvailMB, m.MemTotalMB, desk, strings.Join(m.Features, ","))
		for _, r := range m.Readiness {
			line := "    · " + r.What + ": " + r.Detail
			if r.Fix != "" {
				line += " (fix: " + r.Fix + ")"
			}
			fmt.Println(line)
		}
	}
}

func runSubmit(stateDir, sub string, args []string, block bool) {
	fs := newFlags(sub)
	o := defineRunFlags(fs)
	prioStr, cores, mem, gpuMem, features, here := o.priority, o.cores, o.mem, o.gpuMem, o.features, o.here
	jobName, cwd, groupID, noCache, canary := o.name, o.cwd, o.group, o.noCache, o.canary
	timeoutSec, detach, fromHook := o.timeout, o.detach, o.fromHook
	// Testing one machine (a new one, before it takes fleet jobs; Takt's
	// own canary) needs a job sent there by name (--machine). Everything
	// else asks for what it needs, so the whole fleet shares the work.
	pinMachine := o.machine
	args = deprecatedSubmitArgs(args)
	parseFlags(sub, fs, args)
	artifacts, envSpecs, withDirs := o.artifacts, o.env, o.with
	if *detach {
		block = false
	}
	if block && (*o.asJSON || *o.quiet) {
		fatal(usageErr(sub, "--json and -q go with --detach"))
	}
	rerun, err := model.ParseRerun(*o.rerun)
	if err != nil {
		fatal(usageErr(sub, "--"+err.Error()))
	}
	labels, err := model.ParseLabels(o.labels...)
	if err != nil {
		fatal(usageErr(sub, "--"+err.Error()))
	}
	seats, err := model.ParseSeats(o.seats...)
	if err != nil {
		fatal(usageErr(sub, "--"+err.Error()))
	}
	memMB := 0
	if *mem != "" {
		var ok bool
		if memMB, ok = config.ParseMemMB(*mem); !ok {
			fatal(usageErr(sub, fmt.Sprintf("--mem %q: give a size like 512M or 4G", *mem)))
		}
	}
	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	cmdParts := fs.Args()
	if *cwd == "" {
		*cwd, _ = os.Getwd()
	} else {
		if dir, ok := worker.WindowsServiceHere(); !ok || !*here || *cwd != dir {
			if st, err := os.Stat(*cwd); err != nil || !st.IsDir() {
				fatal(fmt.Errorf("working directory does not exist: %s", *cwd))
			}
		}
	}
	forwards := parseForwards(sub, o.forward)
	named, err := namedJob(*cwd, args, cmdParts)
	if err != nil {
		fatal(err)
	}
	if len(cmdParts) == 0 {
		fatal(usageErr(sub, fmt.Sprintf("give the command to run after --%s", jobsHint(*cwd))))
	}
	if named != nil && !setFlags["priority"] && named.Priority != "" {
		*prioStr = named.Priority
	}
	prio, err := model.ParsePriority(*prioStr)
	if err != nil {
		fatal(err)
	}
	var featList []string
	if *features != "" {
		for _, f := range strings.Split(*features, ",") {
			f = strings.TrimSpace(f)
			switch {
			case f == "":
			case strings.HasPrefix(f, "on:"):
				fatal(coord.ErrPinnedToMachine)
			case f == "local":
				fmt.Fprintln(os.Stderr, "takt: --feature local is now --here; it still works for now")
				*here = true
			default:
				featList = append(featList, f)
			}
		}
	}

	commandStr := joinCommandArgs(cmdParts)
	resolvedEnv := resolveEnvFlags(envSpecs)
	project := coord.ProjectOf(*cwd)
	jobReq := model.Job{
		Isolation:    *o.isolation,
		Rerun:        rerun,
		Labels:       labels,
		Seats:        seats,
		Command:      commandStr,
		WorkDir:      *cwd,
		Env:          resolvedEnv,
		Kind:         *jobName,
		Here:         *here,
		PinMachine:   *pinMachine,
		Project:      project,
		RequestedBy:  requester(),
		Priority:     prio,
		GroupID:      *groupID,
		Canary:       *canary,
		NoCache:      *noCache,
		TimeoutSec:   *timeoutSec,
		Artifacts:    artifacts,
		ForwardPorts: jobsPorts(forwards),
		WithDirs:     withDirs, // relative ones are from WorkDir
		Detached:     !block,
		SubmitterPID: os.Getpid(),
		Needs: model.Needs{
			Cores:    *cores,
			MemMB:    memMB,
			GPUMemMB: *gpuMem,
			Features: featList,
		},
	}
	if named != nil {
		// takt run <name>: the takt.yml job, with any flags given winning.
		jobReq.Command = ""
		if !setFlags["timeout"] {
			jobReq.TimeoutSec = 0
		}
		named.Apply(&jobReq)
		if jobReq.TimeoutSec == 0 {
			jobReq.TimeoutSec = *timeoutSec
		}
	}
	// The plain gpu (a flag or takt.yml's runs-on) still means cuda; say so once.
	var aliased bool
	if jobReq.Needs.Features, aliased = model.CanonicalFeatures(jobReq.Needs.Features); aliased {
		fmt.Fprintln(os.Stderr, model.GPUAliasNote)
	}

	if err := jobReq.ResolveExecution(); err != nil {
		fatal(err)
	}
	// Inside a Takt job already (a script that sends its steps to Takt,
	// run as a job itself): run it in that job, when it asks for nothing
	// that job may lack (runsInOuterJob); else it is a job of its own.
	if id := insideJob(); id != "" && runsInOuterJob(jobReq, block) {
		if code := runInJob(id, jobReq.Command, *cwd, jobReq.Env, jobReq.TimeoutSec, os.Stdout, os.Stderr); code != 0 {
			os.Exit(code)
		}
		return
	}

	// Ship the git repo to any eligible worker, to run in the project's own
	// container (its Dockerfile, devcontainer or takt.yml image) or a macOS VM.
	client := coord.NewClient(stateDir)
	if hint := coord.HereHint(jobReq); hint != "" && *fromHook == "" {
		fmt.Fprintln(os.Stderr, "takt: "+hint)
	}
	// runInPlace runs the job here under a scope with the same memory cap,
	// and says so, when no coordinator answered: the work still gets done.
	runInPlace := func(err error) {
		if len(jobReq.Seats) > 0 {
			fatal(fmt.Errorf("%w; and it can't run here meanwhile: only the coordinator knows whether a seat is free", err))
		}
		if why := worker.LabelsRefused(jobReq.Labels); why != "" {
			fatal(fmt.Errorf("%w; and it can't run here meanwhile: this machine %s", err, why))
		}
		fmt.Fprintln(os.Stderr, runsHereLine(err, jobReq.Needs.MemMB, verbose))
		res := worker.Exec(context.Background(), worker.ExecRequest{
			JobID:      fmt.Sprintf("local-%d", time.Now().Unix()),
			Command:    jobReq.Command,
			WorkDir:    *cwd,
			Env:        jobReq.Env,
			Cores:      jobReq.Needs.Cores,
			MemMB:      jobReq.Needs.MemMB,
			Priority:   prio,
			TimeoutSec: jobReq.TimeoutSec,
		}, joblog.Apart(os.Stdout, os.Stderr))
		if res.FailReason != "" {
			fmt.Fprintln(os.Stderr, "takt: "+worker.CapStopped(res.FailReason))
		}
		if res.ExitCode != 0 {
			os.Exit(res.ExitCode)
		}
	}
	if len(forwards) > 0 {
		jobReq.NoCache = true // a run of its own, whose ports are its own
	}
	if !jobReq.Here {
		if err := client.Ship(context.Background(), &jobReq); err != nil {
			if block && runHereWithoutCoordinator(err, jobReq, thisMachineNames()) {
				runInPlace(err)
				return
			}
			fatal(err)
		}
	}
	if len(forwards) > 0 && jobReq.Container != nil {
		fatal(errors.New("this job runs in its project's container, and --forward reaches only native jobs: add --isolation native"))
	}
	// A --here job Takt's worker here can't run (a Windows service account
	// in the person's folder) is refused now, not lost on the worker.
	if jobReq.Here {
		if msg := worker.HereRefused(jobReq.WorkDir); msg != "" {
			fatal(errors.New(msg))
		}
	}
	// A --here job runs on this machine as this person: it gets this
	// session's display, bus and compositor, so a job that needs them finds them.
	jobReq.TakeHereSession(os.LookupEnv)

	submitCtx, sigs, submitted := context.Background(), (*stopSignals)(nil), func() {}
	if block && jobReq.Rerun != model.RerunAlways {
		sigs = catchStopSignals()
		submitCtx, submitted = sigs.duringSubmit()
	}
	submitCtx, attended := attend(submitCtx, client, "")
	j, err := client.Submit(submitCtx, jobReq)
	attended()
	submitted()
	var unanswered *coord.SubmitUnansweredError
	if errors.As(err, &unanswered) {
		exitUnknown(unanswered.JobID, "the coordinator stopped answering as it took it")
	}
	if err != nil {
		sigs.exitIfCaught()
		if block && runHereWithoutCoordinator(err, jobReq, thisMachineNames()) {
			runInPlace(err)
			return
		}
		fatal(err)
	}
	// The job's id before anything else: an agent that ran this in the
	// background reads it from its output, and waits with it. A command
	// the hook moved here says so, with the id, instead.
	if *fromHook != "" {
		fmt.Fprintln(os.Stderr, fromHookLine(j.ID))
	} else {
		fmt.Fprintln(os.Stderr, submittedLine(j, block))
	}
	if j.SizingHint != "" {
		fmt.Fprintf(os.Stderr, "takt: hint: %s\n", j.SizingHint)
	}
	if j.AttachedTo != "" {
		// It runs nothing of its own: say whose run it shares, so its
		// submitter knows where its result and artifacts come from.
		fmt.Fprintf(os.Stderr, "takt: %s (--no-cache runs it afresh)\n", j.Reason)
	}
	if !block {
		mcpserver.NotifyDetached(sessionKey(), j.ID)
		switch {
		case *o.asJSON:
			printJSON(j)
		case *o.quiet:
			fmt.Println(j.ID)
		default:
			fmt.Printf("%s %s\n", j.ID, j.Shown())
		}
		return
	}
	stopSaying := sayWhyItWaits(stateDir, j.ID, noOneWatches(), j.RunsOnce())
	stopCtrlC := cancelOnSignal(stateDir, j, sigs)
	stopForward := forwardWhile(stateDir, j.ID, forwards)
	client = coord.NewClient(stateDir)
	ctx, attended := attend(context.Background(), client, j.ID)
	done, err := client.Wait(ctx, j.ID)
	var gone *coord.GoneError
	if errors.As(err, &gone) {
		stopSaying()
		fatal(waitGone(j.ID, gone)) // before stopCtrlC, which takes the job for over
	}
	stopCtrlC()
	stopSaying()
	stopForward()
	if err != nil {
		fatal(err)
	}
	if done.Withdrawn && coord.CallerGone(done.Reason) {
		fmt.Fprintf(os.Stderr, "takt: the coordinator heard nothing from here for too long and took %s out of the queue (exit %d). It never started and never will, so you can run it again.\n", done.ID, exitNeedsPerson)
		os.Exit(exitNeedsPerson)
	}
	var logs string
	if askAgain(ctx, done.ID, "output", "takt logs "+done.ID, func() (err error) {
		logs, err = client.MarkedLogs(ctx, done.ID)
		return err
	}) == nil {
		_ = joblog.Split(logs, os.Stdout, os.Stderr)
	}
	deliverArtifacts(ctx, client, done)
	attended()
	detail := fmt.Sprintf("exit %d", done.ExitCode)
	if done.State != model.StateDone && done.Reason != "" && done.Reason != detail {
		detail = done.Reason
	}
	if usage := done.UsageSummary(); usage != "" {
		fmt.Fprintf(os.Stderr, "takt: %s %s (%s; %s)\n", done.ID, done.State, detail, usage)
	} else if done.Machine == "" {
		fmt.Fprintf(os.Stderr, "takt: %s %s (%s)\n", done.ID, done.State, detail)
	} else {
		fmt.Fprintf(os.Stderr, "takt: %s %s on %s in %.1fs (%s)\n",
			done.ID, done.State, done.Where(), ranSeconds(done), detail)
	}
	printResultNotes(os.Stderr, done)
	if done.State != model.StateDone {
		if done.ExitCode != 0 {
			os.Exit(done.ExitCode)
		}
		os.Exit(1)
	}
}

// submittedLine is what takt run says first, on stderr, once its job is
// in: its id and how to wait for it from elsewhere. A detached submit's
// stdout stays "<id> <state>" for scripts.
func submittedLine(j model.Job, block bool) string {
	line := fmt.Sprintf("takt: job %s %s", j.ID, j.Shown())
	if j.Kind != "" {
		line += fmt.Sprintf(" (%s)", j.Kind)
	}
	if block {
		return line + fmt.Sprintf("; waiting here. Elsewhere: takt wait %s, or takt logs %s --until <regex>", j.ID, j.ID)
	}
	return line + fmt.Sprintf("; takt wait %s for its result, or takt logs %s --until <regex>", j.ID, j.ID)
}

// deliverArtifacts writes the artifacts the coordinator kept for j into
// its checkout, as the person running this (a system install's service
// never writes into a home), and says what it wrote; it returns how many.
func deliverArtifacts(ctx context.Context, client *coord.Client, j model.Job) int {
	var written []string
	err := askAgain(ctx, j.ID, "files", "takt artifacts "+j.ID, func() (err error) {
		written, err = client.DeliverArtifacts(ctx, j)
		return err
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "takt: warning collecting artifacts: %v\n", err)
	}
	if len(written) > 0 {
		fmt.Fprintf(os.Stderr, "takt: collected %d artifact(s): %s\n", len(written), strings.Join(written, ", "))
	}
	return len(written)
}

// askAgain asks for what of job id, which is over, until the coordinator
// answers or stays away for long, and says so when it has to wait.
func askAgain(ctx context.Context, id, what, fetch string, ask func() error) error {
	waited := false
	limit, _ := coord.GoneAfter()
	err := coord.AskAgain(ctx, limit, ask, func(err error) {
		waited = true
		saidAway.Store(true)
		fmt.Fprintf(os.Stderr, "takt: %s is over, and its %s didn't arrive (%v); asking again\n", id, what, err)
	})
	var gone *coord.GoneError
	if err != nil && (waited || errors.As(err, &gone)) {
		fmt.Fprintf(os.Stderr, "takt: gave up on %s's %s: %s brings them later\n", id, what, fetch)
	}
	return err
}

// sayWhyItWaits tells, on stderr, why job id still waits in the queue after
// a few seconds, and again whenever that changes, until stop is called: a
// takt run that waits says so rather than going quiet.
//
// A wait that only a person can end is different when no one watches: an
// agent that ran this, often behind a pipe that holds the line above back,
// would wait out its whole timeout. With handBack, after handBackAfter of
// such a wait the command says so and exits exitNeedsPerson; the job stays
// queued. With once, a job that may run only once, it is taken out of the
// queue first, so that exit means it never runs.
func sayWhyItWaits(stateDir, id string, handBack, once bool) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		said := ""
		var stuck stuckWait
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			st, err := coord.NewClient(stateDir).Status(ctx)
			if err != nil {
				stuck.unknown()
				continue
			}
			needsPerson := false
			for _, q := range st.Queued {
				if q.ID != id || q.WaitReason == "" || ctx.Err() != nil {
					continue
				}
				if q.WaitReason != said {
					said = q.WaitReason
					fmt.Fprintf(os.Stderr, "takt: %s waits: %s\n", id, said)
				}
				needsPerson = q.WaitNeedsPerson
			}
			if stuck.long(needsPerson, time.Now()) && handBack && ctx.Err() == nil {
				if once && !giveUp(stateDir, id, said) {
					stuck.unknown() // it is on a machine now: follow it
					continue
				}
				if !once {
					fmt.Fprint(os.Stderr, handBackText(id, said))
				}
				os.Exit(exitNeedsPerson)
			}
		}
	}()
	return func() {
		cancel()
		<-done // it may be giving up, and says how that ended
	}
}

// handBackAfter is how long a job may wait on a person before a takt run
// or takt wait that no one watches stops waiting for it.
const handBackAfter = 30 * time.Second

// stuckWait counts how long a job has waited on a person without a break.
// A time nobody asked in, because the coordinator didn't answer or this
// computer slept, says nothing about the job.
type stuckWait struct{ since, last time.Time }

func (s *stuckWait) unknown() { *s = stuckWait{} }

func (s *stuckWait) long(needsPerson bool, now time.Time) bool {
	if !needsPerson {
		s.unknown()
		return false
	}
	// Round drops the clock that stands still while the computer sleeps.
	if s.since.IsZero() || now.Round(0).Sub(s.last.Round(0)) >= handBackAfter {
		s.since = now
	}
	s.last = now
	return now.Sub(s.since) >= handBackAfter
}

// noOneWatches says this command prints to no terminal: an agent or a
// script ran it. A person who only redirects stdout still reads stderr.
func noOneWatches() bool {
	return !term.IsTerminal(int(os.Stdout.Fd())) && !term.IsTerminal(int(os.Stderr.Fd()))
}

// handBackText is what a command that stops waiting says: why, that the
// job is still queued, and what to do next.
func handBackText(id, why string) string {
	return fmt.Sprintf("takt: %s is still queued, and only a person can end its wait: %s\n"+
		"takt: stopped waiting here (exit %d). The job stays queued and starts once that changes. Say so to the person, then takt wait %s for its result, or takt cancel %s.\n",
		id, why, exitNeedsPerson, id, id)
}

// ranSeconds is how long j ran, 0 when it never started (it failed before
// it ran, or ended attached to a job that did).
func ranSeconds(j model.Job) float64 {
	if j.StartedAt.IsZero() || j.EndedAt.Before(j.StartedAt) {
		return 0
	}
	return j.EndedAt.Sub(j.StartedAt).Seconds()
}

func runWait(stateDir string, args []string) {
	fs := newFlags("wait")
	asJSON := defineJSONFlag(fs)
	parseFlags("wait", fs, args)
	id := oneArg("wait", fs.Args(), "give the job's ID")
	stopSaying := sayWhyItWaits(stateDir, id, noOneWatches(), false)
	client := coord.NewClient(stateDir)
	ctx, attended := attend(context.Background(), client, id)
	j, err := client.Wait(ctx, id)
	stopSaying()
	if err != nil {
		fatal(jobErr(id, err))
	}
	deliverArtifacts(ctx, client, j)
	attended()
	if *asJSON {
		printJSON(waitResult{Job: j, Outcome: jobOutcome(j), Execution: j.Execution()})
		os.Exit(jobExit(j))
	}
	if usage := j.UsageSummary(); usage != "" {
		fmt.Printf("%s %s exit=%d (%s) %s\n", j.ID, j.State, j.ExitCode, usage, j.Reason)
	} else {
		fmt.Printf("%s %s on %s exit=%d duration=%.1fs peak_mem=%dMB %s\n",
			j.ID, j.State, j.Where(), j.ExitCode, ranSeconds(j), j.PeakMemMB, j.Reason)
	}
	printResultNotes(os.Stdout, j)
	os.Exit(jobExit(j))
}

func printResultNotes(w io.Writer, j model.Job) {
	if execution := j.Execution(); execution != "" {
		fmt.Fprintf(w, "takt: %s on %s\n", execution, j.Machine)
	}
	if j.SizingHint != "" {
		fmt.Fprintf(w, "takt: hint: %s\n", j.SizingHint)
	}
	for _, h := range j.FailHints {
		fmt.Fprintf(w, "takt: hint: %s\n", h)
	}
}

// waitResult is takt wait --json: the job, and how it ended in a word.
type waitResult struct {
	model.Job
	Outcome   string `json:"outcome"`
	Execution string `json:"execution,omitempty"`
}

// jobOutcome says how j ended, for scripts: passed, failed (its command
// failed), timeout, cancelled, or infra (Takt couldn't run it).
func jobOutcome(j model.Job) string {
	switch {
	case j.State == model.StateDone:
		return "passed"
	case j.State == model.StateInterrupted:
		return "interrupted"
	case j.WasteCause == "timeout":
		return "timeout"
	case j.State == model.StateCancelled || j.WasteCause == "cancelled" || j.WasteCause == "superseded" || j.WasteCause == "fail_fast":
		return "cancelled"
	case j.State == model.StateLost || j.WasteCause == "infra":
		return "infra"
	case j.State == model.StateFailed:
		return "failed"
	}
	return string(j.Shown())
}

// jobExit is the code takt exits with for j: its own, 1 when it failed
// without one.
func jobExit(j model.Job) int {
	if j.State == model.StateDone {
		return 0
	}
	if j.ExitCode != 0 {
		return j.ExitCode
	}
	return 1
}

// logsArgs is what takt logs was asked: the job, whether to follow its
// log, and the line to wait for.
type logsArgs struct {
	id     string
	follow bool
	until  string
}

func parseLogsArgs(args []string) (logsArgs, error) {
	var a logsArgs
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-f" || arg == "--follow" || arg == "-follow":
			a.follow = true
		case arg == "--until" || arg == "-until":
			if i+1 >= len(args) {
				return a, usageErr("logs", "--until needs a regular expression")
			}
			i++
			a.until = args[i]
		case strings.HasPrefix(arg, "--until="):
			a.until = strings.TrimPrefix(arg, "--until=")
		case strings.HasPrefix(arg, "-"):
			return a, usageErr("logs", "there's no option "+arg)
		case a.id == "":
			a.id = arg
		default:
			return a, usageErr("logs", "give one job ID")
		}
	}
	if a.id == "" {
		return a, usageErr("logs", "give the job's ID")
	}
	return a, nil
}

func runLogs(stateDir string, args []string) {
	a, err := parseLogsArgs(args)
	if err != nil {
		fatal(err)
	}
	client := coord.NewClient(stateDir)
	ctx, attended := attend(context.Background(), client, a.id)
	defer attended()
	switch {
	case a.until != "":
		re, err := regexp.Compile(a.until)
		if err != nil {
			fatal(usageErr("logs", fmt.Sprintf("--until %q isn't a regular expression: %v", a.until, err)))
		}
		var w, notes io.Writer // only the matching line, unless following
		if a.follow {
			w, notes = os.Stdout, os.Stderr
		}
		res, err := client.LogsUntil(ctx, a.id, re, w, notes)
		if err != nil {
			fatal(jobErr(a.id, err))
		}
		if res.Matched {
			if !a.follow {
				fmt.Println(res.Line)
			}
			return
		}
		fmt.Fprintf(os.Stderr, "takt: %s ended before a line matched %q: %s\n", a.id, a.until, endedLine(ctx, client, a.id))
		if !a.follow {
			if logs, err := client.Logs(ctx, a.id); err == nil && logs != "" {
				fmt.Fprintf(os.Stderr, "takt: the end of its log:\n%s\n", tailOf(logs, 20))
			}
		}
		os.Exit(1)
	case a.follow:
		out := joblog.NewSplitter(os.Stdout, os.Stderr)
		state, err := client.FollowLogs(ctx, a.id, out)
		_ = out.Flush()
		if err != nil {
			fatal(jobErr(a.id, err))
		}
		if state.Terminal() {
			return // it was over already: its log is all there is
		}
		j, err := client.Wait(ctx, a.id)
		if err != nil {
			fatal(jobErr(a.id, err))
		}
		if j.State != model.StateDone {
			fmt.Fprintf(os.Stderr, "takt: %s %s\n", j.ID, jobEnd(j))
			if j.ExitCode != 0 {
				os.Exit(j.ExitCode)
			}
			os.Exit(1)
		}
	default:
		logs, err := client.MarkedLogs(ctx, a.id)
		if err != nil {
			fatal(jobErr(a.id, err))
		}
		_ = joblog.Split(logs, os.Stdout, os.Stderr)
	}
}

// endedLine says how job id ended, for a wait for a log line it ended
// before.
func endedLine(ctx context.Context, client *coord.Client, id string) string {
	j, err := client.Wait(ctx, id)
	if err != nil {
		return "it is over"
	}
	return jobEnd(j)
}

// jobEnd is a job's end state in a few words: "failed (exit 2)".
func jobEnd(j model.Job) string {
	detail := fmt.Sprintf("exit %d", j.ExitCode)
	if j.State != model.StateDone && j.Reason != "" && j.Reason != detail {
		detail = j.Reason
	}
	return fmt.Sprintf("%s (%s)", j.State, detail)
}

// tailOf is the last n lines of s.
func tailOf(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

func runCancel(stateDir string, args []string) {
	fs := newFlags("cancel")
	ifQueued := defineCancelFlags(fs)
	parseFlags("cancel", fs, args)
	id := oneArg("cancel", fs.Args(), "give the job's ID, after any option")
	client := coord.NewClient(stateDir)
	if *ifQueued {
		ctx, cancel := context.WithTimeout(context.Background(), giveUpWait)
		defer cancel()
		left, err := cancelQueued(ctx, client, id)
		if err != nil {
			fatal(err)
		}
		if left != "" {
			fmt.Fprintf(os.Stderr, "takt: left %s alone (exit %d): %s\n", id, model.ExitJobInterrupted, left)
			os.Exit(model.ExitJobInterrupted)
		}
		fmt.Printf("cancelled %s: it was in the queue and won't run\n", id)
		return
	}
	ctx, attended := attend(context.Background(), client, id)
	defer attended()
	if err := client.Cancel(ctx, id); err != nil {
		fatal(jobErr(id, err))
	}
	fmt.Printf("cancelled %s\n", id)
}

// namedJob resolves `takt run <name>` to the takt.yml job of that name.
// Only a single word with no `--` before it can name a job, and only one
// the project's takt.yml defines: anything else runs as a command, exactly
// as it always has, so `takt run make` still runs make.
func namedJob(cwd string, args, rest []string) (*config.Job, error) {
	if len(rest) != 1 || !config.IsJobName(rest[0]) {
		return nil, nil
	}
	if i := len(args) - len(rest) - 1; i >= 0 && args[i] == "--" {
		return nil, nil
	}
	cfg, _, err := config.FindAndLoad(cwd)
	if err != nil {
		// A broken takt.yml stops `takt run test` here rather than running a
		// command called test.
		return nil, err
	}
	if j, ok := cfg.Job(rest[0]); ok {
		return &j, nil
	}
	if names := cfg.JobNames(); len(names) > 0 {
		fmt.Fprintf(os.Stderr, "takt: %s is not a job in takt.yml (%s), so it runs as a command\n", rest[0], strings.Join(names, ", "))
	}
	return nil, nil
}

// jobsHint names the takt.yml jobs for a usage error, when there are any.
func jobsHint(cwd string) string {
	cfg, _, _ := config.FindAndLoad(cwd)
	if names := cfg.JobNames(); len(names) > 0 {
		return " (or name a takt.yml job: " + strings.Join(names, ", ") + ")"
	}
	return ""
}

// displayMachineName names a machine, marking the coordinator's own.
func displayMachineName(m model.Machine) string {
	if m.Coordinator {
		return m.Name + " (coordinator)"
	}
	return m.Name
}

// joinCommandArgs preserves argv boundaries when multiple arguments are passed after `--`
// (e.g. `takt run -- bash -lc "cd /foo && test"`), while keeping a single string argument
// as a shell command (`takt run -- 'echo a && echo b'`).
func joinCommandArgs(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

// resolveEnvFlags turns repeatable --env NAME or --env NAME=VALUE flags into K=V pairs.
// Never forwards the whole environment; unset bare NAMEs are omitted.
func resolveEnvFlags(specs []string) []string {
	if len(specs) == 0 {
		return nil
	}
	var out []string
	for _, spec := range specs {
		if strings.Contains(spec, "=") {
			out = append(out, spec)
		} else if val, ok := os.LookupEnv(spec); ok {
			out = append(out, spec+"="+val)
		}
	}
	return out
}

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// runCapabilities prints what the fleet can run, for people or (--json)
// for scripts and agents.
func runCapabilities(stateDir string, args []string) {
	fs := newFlags("capabilities")
	asJSON := defineJSONFlag(fs)
	parseFlags("capabilities", fs, args)
	noArgs("capabilities", fs.Args())
	caps, err := coord.NewClient(stateDir).Capabilities(context.Background())
	if err != nil {
		fatal(err)
	}
	if *asJSON {
		printJSON(caps)
		return
	}
	fmt.Print(coord.FormatCapabilities(caps))
}

func runMachineSet(stateDir string, args []string) {
	if len(args) >= 1 && args[0] == "setup-interactive" {
		os.Exit(worker.RunSetupInteractive(args[1:]))
	}
	if len(args) >= 1 && args[0] == "drain" {
		runMachineDrain(stateDir, args[1:])
		return
	}
	if len(args) >= 1 && args[0] == "check" {
		name := oneArg("machine check", args[1:], "name the machine to check")
		ms, err := coord.NewClient(stateDir).CheckAgain(context.Background(), name)
		if err != nil {
			fatal(machineErr(name, err))
		}
		if ms.SleepWhyNot != "" {
			fmt.Printf("takt: %s can't auto-sleep: %s\n", displayMachineName(ms.Machine), ms.SleepWhyNot)
			return
		}
		after := ""
		if ms.AutoSleepAfterSec != 0 {
			after = ", after " + model.IdleWords(ms.SleepsAfter()) + " idle"
		}
		fmt.Printf("takt: %s can auto-sleep%s\n", displayMachineName(ms.Machine), after)
		return
	}
	if len(args) == 0 || args[0] != "set" {
		fatal(usageErr("machine", "say what to do: set, drain, check or setup-interactive"))
	}
	if len(args) < 2 {
		fatal(usageErr("machine set", "name the machine and what to turn on or off"))
	}
	// No machine: this one, for --jobs on a joined machine.
	name, rest := args[1], args[2:]
	if strings.HasPrefix(name, "-") {
		name, rest = "", args[1:]
	}
	fs := newFlags("machine set")
	o := defineMachineSetFlags(fs)
	parseFlags("machine set", fs, rest)
	noArgs("machine set", fs.Args())
	for _, l := range *o.seatLocks {
		if _, _, err := model.ParseSeatLock(l); err != nil {
			fatal(usageErr("machine set", "--seat-lock: "+err.Error()))
		}
	}
	powerFlags, acceptSet := 0, false
	fs.Visit(func(f *flag.Flag) {
		acceptSet = acceptSet || f.Name == "accept-labels"
		if f.Name == "wake-command" || f.Name == "sleep-command" {
			powerFlags++
		}
	})
	if powerFlags > 0 && (powerFlags != 2 || name == "" || (*o.wakeCommand == "") != (*o.sleepCommand == "")) {
		fatal(usageErr("machine set", "name a worker and set both --wake-command and --sleep-command, or clear both"))
	}
	auto, jobs, interactive, windows, macos, linuxVM := o.auto, o.jobs, o.interactive, o.windows, o.macos, o.linuxVM
	caps := []struct{ flag, key, label, v string }{
		{"--windows", "windows_vms", "Windows VMs", *windows},
		{"--macos", "macos_vms", "macOS VMs", *macos},
		{"--linux-vm", "linux_vm", "the Linux VM for containers", *linuxVM},
	}
	submit := o.submit
	vals := map[string]string{"--auto-sleep": *auto, "--jobs": *jobs, "--interactive": *interactive, "--trusted": *submit}
	for _, c := range caps {
		vals[c.flag] = c.v
	}
	set := false
	for flagName, v := range vals {
		if flagName == "--macos" && v == "native" {
			set = true
			continue
		}
		if v != "" && v != "on" && v != "off" {
			fatal(usageErr("machine set", flagName+" takes on or off"))
		}
		set = set || v != ""
	}
	values, err := parseMachineValues(*o.autoAfter, *o.keepCores, *o.keepMem)
	if err != nil {
		fatal(usageErr("machine set", err.Error()))
	}
	accept, err := model.ParseLabels(*o.acceptLabels)
	if err != nil {
		fatal(usageErr("machine set", "--accept-labels: "+err.Error()))
	}
	if !set && !values.any() && powerFlags == 0 && !acceptSet && len(*o.seatLocks) == 0 {
		fatal(usageErr("machine set", "say what to turn on or off"))
	}
	if name == "" && (acceptSet || len(*o.seatLocks) > 0 || values.any() || *auto != "" || *interactive != "" || *windows != "" || *macos != "" || *linuxVM != "" || *submit != "") {
		fatal(usageErr("machine set", "name the machine: takt machine set MACHINE ..."))
	}
	client := coord.NewClient(stateDir)
	if acceptSet {
		if err := client.SetAcceptLabels(context.Background(), name, accept); err != nil {
			fatal(machineErr(name, err))
		}
		if len(accept) == 0 {
			fmt.Printf("takt: %s accepts every job\n", name)
		} else {
			fmt.Printf("takt: %s accepts only jobs labelled %s\n", name, strings.Join(accept, ", "))
		}
	}
	if len(*o.seatLocks) > 0 {
		if err := client.SetSeatLocks(context.Background(), name, *o.seatLocks); err != nil {
			fatal(machineErr(name, err))
		}
		for _, l := range *o.seatLocks {
			if seat, folder, _ := model.ParseSeatLock(l); folder == "" {
				fmt.Printf("takt: the %s seat has no lock folder on %s\n", seat, name)
			} else {
				fmt.Printf("takt: a job that holds the %s seat on %s also holds %s there\n", seat, name, folder)
			}
		}
	}
	if powerFlags == 2 {
		if err := client.SetPowerCommands(context.Background(), name, *o.wakeCommand, *o.sleepCommand); err != nil {
			fatal(machineErr(name, err))
		}
		if *o.wakeCommand == "" {
			fmt.Printf("takt: cleared power commands and disabled auto-sleep for %s\n", name)
		} else {
			fmt.Printf("takt: configured overflow and enabled auto-sleep for %s\n", name)
		}
	}
	// machine reads it again, for what it keeps and when it sleeps now.
	machine := func() model.Machine {
		ms, _ := client.Machines(context.Background())
		for _, m := range ms {
			if m.Name == name {
				return m
			}
		}
		return model.Machine{Name: name}
	}
	// The values go before their switches, so what the switch says is current.
	if values.after != nil {
		if err := client.SetAutoSleepAfter(context.Background(), name, *values.after); err != nil {
			fatal(machineErr(name, err))
		}
		m := machine()
		line := fmt.Sprintf("takt: %s sleeps after %s idle", name, model.IdleWords(m.SleepsAfter()))
		if !m.AutoSleep && *auto != "on" {
			line += fmt.Sprintf(", once auto-sleep is on (takt machine set %s --auto-sleep on)", name)
		}
		fmt.Println(line)
	}
	if values.cores != nil || values.memMB != nil {
		if err := client.SetInteractiveKeep(context.Background(), name, values.cores, values.memMB); err != nil {
			fatal(machineErr(name, err))
		}
		if m := machine(); *interactive == "" {
			line := fmt.Sprintf("takt: Interactive mode keeps %s free on %s", keepWords(m), name)
			if !m.InteractiveMode() {
				line += fmt.Sprintf(", once it is on (takt machine set %s --interactive on)", name)
			}
			fmt.Println(line)
		}
	}
	if *auto != "" {
		if err := client.SetAutoSleep(context.Background(), name, *auto == "on"); err != nil {
			fatal(machineErr(name, err))
		}
		fmt.Printf("takt: auto-sleep %s for %s\n", *auto, name)
	}
	if *interactive != "" {
		said, err := client.SetInteractive(context.Background(), name, *interactive == "on")
		if err != nil {
			fatal(machineErr(name, err))
		}
		if len(said) == 0 {
			said = []string{"the coordinator is too old to say what that changed for the jobs already running"}
		}
		if *interactive == "on" {
			fmt.Printf("takt: %s is in Interactive mode. Takt keeps %s free for you there, and starts jobs at the lowest priority.\n", name, keepWords(machine()))
		} else {
			fmt.Printf("takt: Interactive mode is off for %s. Jobs start at normal priority there and may use all of it.\n", name)
		}
		for _, line := range said {
			fmt.Println("takt:", line)
		}
	}
	for _, c := range caps {
		if c.v == "" {
			continue
		}
		if c.flag == "--macos" && c.v == "native" {
			c.key, c.label, c.v = "macos_native", "native macOS jobs", "on"
		}
		if err := coord.NewClient(stateDir).SetCapability(context.Background(), name, c.key, c.v == "on"); err != nil {
			fatal(machineErr(name, err))
		}
		fmt.Printf("takt: %s %s for %s\n", c.label, c.v, name)
		if c.key == "windows_vms" && c.v == "off" {
			fmt.Printf("takt: %s stops any Windows image build or download and deletes its Windows image\n", name)
		}
	}
	if *submit != "" {
		if err := client.SetSubmit(context.Background(), name, *submit == "on"); err != nil {
			fatal(machineErr(name, err))
		}
		if *submit == "on" {
			fmt.Printf("takt: %s is trusted: commands there may use and change the whole fleet.\n", name)
		} else {
			fmt.Printf("takt: %s is no longer trusted: commands there can't send jobs to other machines, cancel others' jobs, sleep and wake other machines, change their settings, or add and remove machines. New jobs automatically stay on %s with the requested isolation. Commands can still read status and wait on their own jobs.\n", name, name)
		}
	}
	if *jobs != "" {
		runStopUsing(stateDir, name, *jobs == "off")
	}
}

// machineValues are the values takt machine set takes beside its switches:
// nil where the flag wasn't given, 0 for default (Takt's own again).
type machineValues struct {
	after        *time.Duration
	cores, memMB *int
}

func (v machineValues) any() bool { return v.after != nil || v.cores != nil || v.memMB != nil }

// parseMachineValues reads --auto-sleep-after (5m, 1h30m), --interactive-cores
// (a count) and --interactive-mem (8G, 512M); each also takes default. The
// coordinator checks them against the machine's size.
func parseMachineValues(after, cores, mem string) (machineValues, error) {
	var v machineValues
	zero := 0
	if after != "" {
		var d time.Duration
		if after != "default" {
			var err error
			if d, err = time.ParseDuration(after); err != nil || d < model.MinAutoSleepAfter || d > model.MaxAutoSleepAfter {
				return v, fmt.Errorf("--auto-sleep-after takes a time from 1m to 24h, such as 5m or 1h, or default")
			}
		}
		v.after = &d
	}
	if cores != "" {
		v.cores = &zero
		if cores != "default" {
			n, err := strconv.Atoi(cores)
			if err != nil || n < 1 {
				return v, fmt.Errorf("--interactive-cores takes a number of cores, 1 or more, or default")
			}
			v.cores = &n
		}
	}
	if mem != "" {
		v.memMB = &zero
		if mem != "default" {
			mb, ok := config.ParseMemMB(mem)
			if !ok {
				return v, fmt.Errorf("--interactive-mem takes a size such as 8G or 512M, or default")
			}
			v.memMB = &mb
		}
	}
	return v, nil
}

// keepWords is what Interactive mode keeps on m: "2 cores and 4 GB".
func keepWords(m model.Machine) string {
	cores := sched.KeepCores(m)
	unit := "cores"
	if cores == 1 {
		unit = "core"
	}
	return fmt.Sprintf("%d %s and %s", cores, unit, sched.GB(sched.KeepMemMB(m)))
}

// runMachineDrain drains a machine, or ends its drain (--cancel).
func runMachineDrain(stateDir string, args []string) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fatal(usageErr("machine drain", "name the machine to drain"))
	}
	name := args[0]
	fs := newFlags("machine drain")
	o := defineMachineDrainFlags(fs)
	parseFlags("machine drain", fs, args[1:])
	noArgs("machine drain", fs.Args())
	if *o.remove && *o.cancel {
		fatal(usageErr("machine drain", "give --remove or --cancel, not both"))
	}
	res, err := coord.NewClient(stateDir).DrainMachine(context.Background(), name, !*o.cancel, *o.remove)
	if err != nil {
		fatal(machineErr(name, err))
	}
	m := res.Machine
	label := displayMachineName(m)
	running := "nothing runs there"
	if res.Running == 1 {
		running = "the 1 job running there finishes"
	} else if res.Running > 1 {
		running = fmt.Sprintf("the %d jobs running there finish", res.Running)
	}
	switch {
	case *o.cancel && m.Paused():
		fmt.Printf("takt: %s is no longer draining, and its jobs are still off. takt machine set %s --jobs on lets it run jobs again\n", label, m.Name)
	case *o.cancel:
		fmt.Printf("takt: %s is no longer draining; it takes jobs\n", label)
	case m.RemoveWhenDrained && res.Running == 0:
		fmt.Printf("takt: %s runs nothing, so Takt removes it from the fleet, as takt remove does\n", label)
	case m.RemoveWhenDrained:
		fmt.Printf("takt: draining %s: it takes no new job, %s, and then Takt removes it from the fleet, as takt remove does. takt machine drain %s --cancel keeps it\n", label, running, m.Name)
	default:
		fmt.Printf("takt: draining %s since %s: it takes no new job, and %s. takt machine drain %s --cancel lets it take jobs again\n",
			label, sched.SinceClock(m.DrainingSince, time.Now()), running, m.Name)
	}
}

// runStopUsing stops using a machine (on) or uses it again; an empty name
// is this machine.
func runStopUsing(stateDir, name string, on bool) {
	res, err := coord.NewClient(stateDir).SetPaused(context.Background(), name, on)
	if err != nil {
		fatal(machineErr(name, err))
	}
	m := res.Machine
	label := displayMachineName(m)
	if !on {
		fmt.Printf("takt: jobs on for %s again; it takes jobs\n", label)
		return
	}
	requeued := "nothing was running there"
	if res.Requeued == 1 {
		requeued = "the 1 job running there went back to the queue"
	} else if res.Requeued > 1 {
		requeued = fmt.Sprintf("the %d jobs running there went back to the queue", res.Requeued)
	}
	fmt.Printf("takt: jobs off on %s since %s: Takt runs nothing there and doesn't sleep or wake it; %s. takt machine set %s --jobs on lets it run jobs again\n",
		label, sched.SinceClock(m.PausedSince, time.Now()), requeued, m.Name)
}

// machineStateLine is a machine's state in takt status.
func machineStateLine(m model.Machine) string {
	state := model.StateReady
	if m.LidClosed {
		state = "asleep since " + sched.SinceClock(m.AsleepSince, time.Now()) + " (lid closed)"
	} else if !m.Online {
		if m.Asleep() {
			state = "asleep since " + sched.SinceClock(m.AsleepSince, time.Now())
		} else if m.Off() || m.WaitingForLogin() {
			state = sched.OffState(m, time.Now())
		} else if !m.OfflineSince.IsZero() {
			state = "offline since " + sched.SinceClock(m.OfflineSince, time.Now())
		} else {
			state = "offline"
		}
		if m.Paused() {
			state += ", jobs off"
		} else if m.Draining() {
			state += ", draining"
		}
	} else if m.Paused() {
		state = "jobs off since " + sched.SinceClock(m.PausedSince, time.Now())
	} else if m.Draining() {
		state = "draining since " + sched.SinceClock(m.DrainingSince, time.Now())
	} else if st := m.MachineState(); st != model.StateReady {
		state = st
	}
	return state
}
