package worker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"takt.now/takt/extensions/herdr/desktop"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/install"
	"takt.now/takt/internal/launchd"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/protect"
	"takt.now/takt/internal/sysinstall"
)

const serviceName = "takt-worker"
const launchdLabel = "now.takt.worker"

// LinkConfigPath is where a joined machine keeps its worker config.
func LinkConfigPath() string { return linkConfigPath() }

// localNetworkMarker is there while macOS keeps this machine's worker off
// the local network (link.LocalNetworkBlocked), beside its config.
func localNetworkMarker() string {
	return filepath.Join(filepath.Dir(linkConfigPath()), "local-network-blocked")
}

// LocalNetworkNote says what to do when macOS keeps this machine's worker
// off the local network, and "" when it doesn't.
func LocalNetworkNote() string {
	if _, err := os.Stat(localNetworkMarker()); err != nil {
		return ""
	}
	return "macOS keeps takt off the local network: " + link.LocalNetworkFix + ". takt status lists this machine once it connects."
}

func linkConfigPath() string {
	if d := paths.Standalone(); d != "" {
		return filepath.Join(d, "worker.json")
	}
	if sys, ok := paths.SystemInstall(); ok {
		// A system install's worker config is beside its key: the account's,
		// readable by Takt's group (a person's CLI reaches the coordinator with it).
		return filepath.Join(sys.State, "worker.json")
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "takt", "worker.json")
}

func loadLinkConfig() (link.WorkerConfig, error) {
	var cfg link.WorkerConfig
	data, err := os.ReadFile(linkConfigPath())
	if err != nil {
		return cfg, fmt.Errorf("this machine hasn't joined Takt (no %s): run the line from takt join-command", linkConfigPath())
	}
	err = json.Unmarshal(data, &cfg)
	return cfg, err
}

// ErrNotInGroup is JoinedConfig's error for a session that can't read the
// worker's config because it isn't in Takt's group yet.
var ErrNotInGroup = errors.New("this session isn't in Takt's group yet")

type notInGroupError struct{ msg string }

func (e notInGroupError) Error() string        { return e.msg }
func (e notInGroupError) Is(target error) bool { return target == ErrNotInGroup }

// JoinedConfig returns this machine's worker config when it has joined a
// fleet: the CLI and MCP on a machine that isn't the coordinator reach the
// coordinator with it. ok is false when the machine never joined.
func JoinedConfig() (cfg link.WorkerConfig, ok bool, err error) {
	data, err := os.ReadFile(linkConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return cfg, false, nil
	}
	if errors.Is(err, os.ErrPermission) {
		if sys, ok := paths.SystemInstall(); ok {
			// Usually the person was just added (the installer, a join):
			// their sessions get the group from their next login.
			return cfg, false, notInGroupError{fmt.Sprintf("Takt is set up here, but this session isn't in Takt's group %s yet: log out and back in, or run newgrp %s in this terminal, to use it. If you aren't one of Takt's people here, an administrator adds you with sudo takt system add-user $USER", sys.Account, sys.Account)}
		}
	}
	if err != nil {
		return cfg, false, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, false, fmt.Errorf("%s: %w", linkConfigPath(), err)
	}
	return cfg, cfg.Token != "" && cfg.Pin != "" && len(cfg.Addresses()) > 0 && cfg.Addresses()[0] != "", nil
}

func defaultMachineName() string {
	h, _ := os.Hostname()
	h = strings.ToLower(strings.TrimSuffix(h, ".local"))
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

// runJoin writes the link config and installs and starts the worker service.
func runJoin(args []string) int {
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	url := fs.String("url", "", "Coordinator URL, e.g. https://workstation.local:7743")
	urls := fs.String("urls", "", "Every address the coordinator answers at, comma-separated, best first")
	token := fs.String("token", "", "Join token from takt join-command")
	tokenFile := fs.String("token-file", "", "Read the join token from this file, and remove the file")
	pin := fs.String("pin", "", "Coordinator key pin, sha256//…")
	name := fs.String("name", defaultMachineName(), "This machine's name in Takt")
	noAgents := fs.Bool("no-agents", false, "Don't install Takt's skill and MCP server for this machine's coding agents")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *tokenFile != "" {
		tok, err := ReadTokenFile(*tokenFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "takt worker join:", err)
			return 1
		}
		*token = tok
	}
	if *url == "" || *token == "" || *pin == "" {
		fmt.Fprintln(os.Stderr, "takt worker join: --url, --token and --pin are required; use the line from takt join-command")
		return 2
	}
	cfg := link.WorkerConfig{URL: *url, URLs: workerURLs(*url, *urls), Token: *token, Pin: *pin, Name: *name}
	if err := Join(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "takt worker join:", err)
		return 1
	}
	if !*noAgents {
		TeachAgents(os.Stdout)
	}
	if hint := ContainersSetupHint(); hint != "" {
		fmt.Println(hint)
	}
	exe, _ := os.Executable()
	install.SayShellPath(os.Stdout, exe) // a Mac: the join line put takt in ~/.local/bin
	return 0
}

// previousCredential is the token this machine holds when it joins the
// same coordinator again under the same name with another token: it shows
// the coordinator that the machine taking the name is the one that has
// it, and the worker goes back to it when the new token doesn't join.
func previousCredential(path string, cfg link.WorkerConfig) string {
	var old link.WorkerConfig
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &old) != nil || old.Pin != cfg.Pin || old.Name != cfg.Name {
		return ""
	}
	if old.Previous != "" {
		return old.Previous // the last join never linked: what came before it still stands
	}
	if old.Token == cfg.Token {
		return ""
	}
	return old.Token
}

// ReadTokenFile reads a join token from path and removes the file: the
// installer hands the token over in a file only it can read, so it is
// never among a process's arguments, which every user on the machine sees.
func ReadTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	_ = os.Remove(path)
	if err != nil {
		return "", fmt.Errorf("the join token's file: %v", err)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("the join token's file %s is empty", path)
	}
	return tok, nil
}

// Join makes this machine a worker of the coordinator cfg names: it keeps
// cfg and installs the worker service, which dials in from then on.
func Join(cfg link.WorkerConfig) error {
	data, _ := json.MarshalIndent(cfg, "", "  ")
	path := linkConfigPath()
	_ = os.Remove(path + ".next") // an earlier join's half-stored credential is not this one's
	cfg.Previous = previousCredential(path, cfg)
	data, _ = json.MarshalIndent(cfg, "", "  ")
	if sys, ok := paths.SystemInstall(); ok && runtime.GOOS != "windows" {
		// A system install: root writes the config (the installer, or takt
		// setup under sudo), the account owns it, and Takt's group reads it.
		if os.Geteuid() != 0 {
			return sysinstall.ErrNeedAdmin
		}
		tmp := path + ".new"
		if err := os.WriteFile(tmp, data, 0o640); err != nil {
			return err
		}
		if err := sysinstall.Own(sys, tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, path); err != nil {
			return err
		}
		for _, n := range sysinstall.GrantPeople(sys) { // their CLI reads it now, before group takt reaches them
			fmt.Println("takt: note: " + n)
		}
		if err := sysinstall.StartWorker(); err != nil {
			return err
		}
		fmt.Printf("takt: %s joined %s; the worker service (%s, from boot) connects on its own from now on\n", cfg.Name, cfg.URL, sys.Account)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	if service := os.Getenv(ExternalServiceEnv); service != "" {
		// A rejoin rewrites the credential under a running worker, which reads it at start.
		if err := restartExternalService(service); err != nil {
			return fmt.Errorf("%s joined %s and kept its credential, but restarting %s failed (%v): restart it to connect", cfg.Name, cfg.URL, service, err)
		}
		fmt.Printf("takt: %s joined %s; restarted %s, which connects from now on\n", cfg.Name, cfg.URL, service)
		return nil
	}
	if !HasServiceManager() {
		fmt.Printf("takt: %s joined %s. This machine has no systemd user manager (a container, say), so nothing starts its worker: run takt worker serve, and keep it running\n", cfg.Name, cfg.URL)
		return nil
	}
	if err := ensureTart(); err != nil {
		// The worker joins anyway; its card says what it lacks.
		fmt.Fprintf(os.Stderr, "takt: %v; this Mac runs no VMs until Tart is installed\n", err)
	}
	if err := installService(); err != nil {
		return err
	}
	fmt.Printf("takt: %s joined %s; the worker service connects on its own from now on\n", cfg.Name, cfg.URL)
	return nil
}

// ExternalServiceEnv, when set, names the service something other than Takt
// runs this user's takt worker serve in: a LaunchAgent label on a Mac (a
// nix-darwin agent), a systemd user unit on Linux. A join keeps the
// credential, installs no service of its own and restarts that one. That
// manager supplies the program too: a revocation still removes Takt's own
// folders, so the service must not run a takt that lives in them.
const ExternalServiceEnv = "TAKT_EXTERNAL_SERVICE"

// restartExternalService restarts the service ExternalServiceEnv names; tests replace it.
var restartExternalService = func(service string) error {
	switch runtime.GOOS {
	case "darwin":
		return launchd.Kickstart(fmt.Sprintf("gui/%d", os.Getuid()), service)
	case "linux":
		if out, err := exec.Command("systemctl", "--user", "restart", service).CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	return fmt.Errorf("%s names no service manager Takt knows on %s", ExternalServiceEnv, runtime.GOOS)
}

// HasServiceManager says whether Takt can install its services here: a
// systemd user manager on Linux, launchd on a Mac. Windows' Scheduled
// Tasks are the installer's (install.ps1), never takt.exe's.
func HasServiceManager() bool { return runtime.GOOS != "linux" || hasSystemdUser() }

// DefaultMachineName is the name a machine joins as unless told otherwise.
func DefaultMachineName() string { return defaultMachineName() }

// workerUnit is the worker's systemd user service. Its PATH covers the
// usual places a user's tools live (~/.local/bin, mise's shims), since a
// user service doesn't read the login shell's.
func workerUnit(exe, home string) string {
	return fmt.Sprintf(`# Takt's worker: it runs the jobs the coordinator sends this machine.
# Written when this machine joined a fleet. takt uninstall removes it, and
# joining again writes it anew, so change a setting in a drop-in, which stays:
#   systemctl --user edit takt-worker
# Its log: journalctl --user -u takt-worker
[Unit]
Description=Takt worker: runs jobs the coordinator sends
Documentation=`+paths.ServiceDocs+`
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=%s worker serve
Restart=always
RestartSec=3
Environment=PATH=%s/.local/bin:%s/.local/share/mise/shims:/usr/local/bin:/usr/bin:/bin

[Install]
WantedBy=default.target
`, exe, home, home)
}

// InstallService installs and starts this user's worker service (its
// config written already): a Mac moving back from the system install.
func InstallService() error { return installService() }

func installService() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "linux":
		// The slices jobs and agent sessions run in: Takt makes them itself,
		// so a bare machine needs nothing set up by hand.
		if res, err := protect.EnsureSlices(); err != nil {
			fmt.Fprintf(os.Stderr, "takt: couldn't set up the systemd slices (%v); jobs still run, without their protection\n", err)
		} else if res.Message != "" {
			fmt.Println("takt: " + res.Message)
		}
		unit := workerUnit(exe, home)
		dir := filepath.Join(home, ".config", "systemd", "user")
		if d := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(d) {
			dir = filepath.Join(d, "systemd", "user")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, serviceName+".service"), []byte(unit), 0o644); err != nil {
			return err
		}
		// Linger keeps the user's services running without a login session.
		_ = exec.Command("loginctl", "enable-linger", os.Getenv("USER")).Run()
		for _, args := range [][]string{{"daemon-reload"}, {"enable", serviceName}, {"restart", serviceName}} {
			if out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput(); err != nil {
				return fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
		}
		return nil
	case "darwin":
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Takt's worker: it runs the jobs the coordinator sends this Mac.
     Written when this Mac joined a fleet. takt uninstall removes it.
     Its log: ~/Library/Logs/takt-worker.log
     More: `+paths.ServiceDocs+` -->
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string><string>worker</string><string>serve</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Background</string>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>%s/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string></dict>
  <key>StandardOutPath</key><string>%s/Library/Logs/takt-worker.log</string>
  <key>StandardErrorPath</key><string>%s/Library/Logs/takt-worker.log</string>
</dict>
</plist>
`, launchdLabel, exe, home, home, home)
		dir := filepath.Join(home, "Library", "LaunchAgents")
		_ = os.MkdirAll(dir, 0o755)
		path := filepath.Join(dir, launchdLabel+".plist")
		if err := os.WriteFile(path, []byte(plist), 0o644); err != nil {
			return err
		}
		if err := launchd.Reload(fmt.Sprintf("gui/%d", os.Getuid()), launchdLabel, path); err != nil {
			// With FileVault, a Mac nobody has logged in to since boot has no GUI
			// session; the agent starts at the next login.
			fmt.Fprintf(os.Stderr, "takt: the worker starts at the next login on this Mac (%v)\n", err)
		}
		return nil
	case "windows":
		return installWindowsService(exe)
	}
	return fmt.Errorf("installing a worker service on %s isn't supported yet", runtime.GOOS)
}

// runServe is the worker service: it keeps the link up, updates itself to
// the coordinator's build, and uninstalls itself when removed.
func runServe() int {
	finishLinkConfig(linkConfigPath())
	cfg, err := loadLinkConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "takt worker serve:", err)
		if _, sys := paths.SystemInstall(); sys {
			return sysinstall.ExitRemoved // the service waits for a join, not a loop
		}
		return 1
	}
	exe, _ := os.Executable()
	standalone := paths.Standalone() != ""
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var goodbyeSent atomic.Bool
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			// Say goodbye while the link and the network are still up: once
			// the link is torn down, a shutting-down system may already have
			// taken the network away, or its service manager killed us.
			if systemShuttingDown() {
				sayGoodbye(cfg)
				goodbyeSent.Store(true)
			}
			stop()
		case <-ctx.Done():
		}
	}()
	if selfUpdate(ctx, cfg, exe, true) {
		return 0 // the service starts the new build
	}
	defer stopCPUCheck()
	serveOS(exe, ctx.Done())
	if home, err := os.UserHomeDir(); err == nil && !standalone {
		install.RefreshSkills(home) // an update brings its own skill
		if err := desktop.Ensure(home); err != nil {
			fmt.Fprintln(os.Stderr, "takt: Herdr desktop:", err)
		}
	}
	if runtime.GOOS == "linux" && !standalone {
		// A machine that joined before joining wrote the slices, or whose
		// slices changed in this build, gets them now.
		if res, err := protect.EnsureSlices(); err != nil {
			fmt.Fprintf(os.Stderr, "takt worker: couldn't set up the systemd slices: %v\n", err)
		} else if len(res.SlicesWritten) > 0 {
			fmt.Fprintf(os.Stderr, "takt worker: wrote %s: %s\n", strings.Join(res.SlicesWritten, ", "), res.Message)
		}
		if containersNeedSetup() {
			fmt.Fprintf(os.Stderr, "takt worker: container jobs don't yield in Interactive mode until a one-time setup; run: %s\n", setupInteractiveFix())
		}
	}
	// The weights Interactive mode set live are gone after a reboot: apply the
	// last one again now, before the coordinator sends its own.
	if !standalone {
		reapplyStoredInteractive()
	}
	go func() {
		// A deploy publishes the new build only after its canary passes;
		// check each minute so the fleet runs it soon after.
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if selfUpdate(ctx, cfg, exe, false) {
					stop()
					os.Exit(0)
				}
			}
		}
	}()
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		go func() { // the Linux VM stops when idle: a Mac's Tart VM, a Windows machine's WSL distro
			t := time.NewTicker(time.Minute)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					stopIdleLinuxVM()
				}
			}
		}()
	}
	go keepAwake(ctx)
	go watchForWake(ctx)
	go watchLid(ctx, cfg)   // a closed lid wins over jobs (a Windows laptop)
	go watchSleep(ctx, cfg) // its jobs move before the machine sleeps (Linux)
	if !standalone {
		go keepMacImages(ctx)    // a Mac downloads the VM images it runs jobs in
		go keepWindowsImage(ctx) // a KVM host builds the Windows image its Windows jobs run in
	}
	go keepDisksTidy(ctx) // hourly: what Takt keeps goes when unused for long, or its disk is short
	hello := link.Hello{Machine: cfg.Name, Version: model.BuildVersion, OS: runtime.GOOS, Arch: runtime.GOARCH, VMsByDefault: cfg.VMsByDefault}
	logf := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	// A Mac's Local Network privacy: the log says so, and a file beside the
	// worker's config tells the installer (LocalNetworkNote). This process
	// finds out afresh.
	_ = os.Remove(localNetworkMarker())
	cfg.OnLocalNetwork = func(blocked bool) {
		if !blocked {
			logf("takt worker: takt reaches the local network again")
			_ = os.Remove(localNetworkMarker())
			return
		}
		logf("takt worker: macOS keeps takt off the local network, so it can't reach the coordinator there: %s", link.LocalNetworkFix)
		_ = os.WriteFile(localNetworkMarker(), []byte(link.LocalNetworkFix+"\n"), 0o644)
	}
	saved := cfg // what the config file holds; only the link's goroutine touches it
	cfg.OnLink = func(url, coordinator string) {
		// Remember the address that worked, so the next start tries it
		// first, and the coordinator's name, for the CLI to name it by
		// when it doesn't answer.
		if coordinator == "" {
			coordinator = saved.Coordinator // an older coordinator names none
		}
		if url == saved.URL && coordinator == saved.Coordinator && saved.Previous == "" {
			return
		}
		// Linked: what this machine held before its join line is done with.
		saved.URL, saved.Coordinator, saved.Previous = url, coordinator, ""
		saved.OnLink, saved.OnLocalNetwork, saved.OnCredential = nil, nil, nil
		if data, err := json.MarshalIndent(saved, "", "  "); err == nil {
			_ = os.WriteFile(linkConfigPath(), data, 0o600)
		}
	}
	cfg.OnCredential = func(token string) error {
		// The coordinator hands a worker that connected with its join token
		// a credential of its own: it replaces the token in the config, and
		// the join token stops working once the coordinator sees this one.
		old, previous := saved.Token, saved.Previous
		saved.Token, saved.Previous = token, ""
		saved.OnLink, saved.OnLocalNetwork, saved.OnCredential = nil, nil, nil
		if err := storeLinkConfig(linkConfigPath(), saved); err != nil {
			saved.Token, saved.Previous = old, previous
			logf("takt worker: couldn't store the credential the coordinator gave this machine (%v); it keeps its join token for now", err)
			return err
		}
		replacedTokens.Store(old, token)
		logf("takt worker: stored this machine's own credential in place of its join token")
		go func() {
			now := saved
			now.Token = token
			_, _ = postToCoordinator(now, "/worker/credential", nil) // the join token ends here; else at the next dial
		}()
		return nil
	}
	logf("takt worker: %s connecting to %s", cfg.Name, strings.Join(cfg.Addresses(), ", "))
	err = link.Serve(ctx, cfg, hello, Handler(cfg.Name), logf)
	for standalone && errors.Is(err, link.ErrStuck) && ctx.Err() == nil {
		// No service manager starts a fresh worker: this one dials on.
		logf("takt worker: %v; dialing on", err)
		cfg.Token, cfg.Previous = saved.Token, saved.Previous // it may have got its own credential since
		err = link.Serve(ctx, cfg, hello, Handler(cfg.Name), logf)
	}
	if ctx.Err() != nil && !goodbyeSent.Load() && systemShuttingDown() {
		sayGoodbye(cfg)
	}
	if errors.Is(err, link.ErrStuck) {
		logf("takt worker: %v", err)
		return 1 // the service manager starts a fresh worker
	}
	if errors.Is(err, link.ErrRevoked) && standalone {
		_ = os.Remove(linkConfigPath())
		logf("takt worker: %s was removed from Takt; the next start needs a new join line. Delete %s to remove what it kept", cfg.Name, paths.Standalone())
		return 1
	}
	if errors.Is(err, link.ErrRevoked) {
		if _, sys := paths.SystemInstall(); sys {
			// The services are an administrator's to remove (sudo takt
			// uninstall, or its elevated PowerShell on Windows); the worker
			// forgets its coordinator and stays stopped: its supervisor sees
			// the config gone, and the Windows service stops cleanly.
			logf("takt worker: %s was removed from Takt; it stays stopped until it joins again (sudo takt uninstall removes Takt from this machine)", cfg.Name)
			// The coordinator's tunnel key goes now, as on a per-user
			// install: this machine left the fleet, and the key that let
			// the coordinator open a tunnel to it has no more use.
			for _, who := range removePeopleTunnelKeys() {
				logf("takt worker: removed the coordinator's tunnel key from %s's authorized_keys", who)
			}
			_ = os.Remove(linkConfigPath())
			if sys, ok := paths.SystemInstall(); ok && runtime.GOOS == "linux" {
				// A key added for root, or for a login that isn't one of
				// Takt's people, is root's to remove: the service's root
				// step does it before the next start, which then finds no
				// config and stays stopped.
				if os.WriteFile(sysinstall.LeftFleetMarker(sys), nil, 0o600) == nil {
					return 1
				}
			}
			return sysinstall.ExitRemoved
		}
		logf("takt worker: %s was removed from Takt; uninstalling", cfg.Name)
		uninstall(exe)
		return 0
	}
	return 0
}

// systemShuttingDown says whether the system, not just this service, is
// going down (launchd stops agents at logout and shutdown).
func systemShuttingDown() bool {
	if paths.Standalone() != "" {
		return false // someone stopped it: its jobs run on, and it takes them up again
	}
	switch runtime.GOOS {
	case "darwin":
		// launchd stops agents at shutdown and logout; a reinstall stops one
		// too, but reconnects within seconds, which clears the goodbye.
		return true
	case "linux":
		out, _ := exec.Command("systemctl", "is-system-running").Output()
		return strings.TrimSpace(string(out)) == "stopping"
	case "windows":
		// Windows ends the worker with a console shutdown event (a SIGTERM
		// to Go), often before the service hears of the shutdown, so the
		// worker asks Windows itself; the service says goodbye too
		// (winsvc_windows.go), and a second goodbye does no harm.
		return windowsShuttingDown()
	}
	return false
}

// sayGoodbye tells the coordinator the system is shutting down, so the
// machine shows as off (a FileVault Mac as waiting for login), not asleep
// or lost.
//
// It tries every address at once and gives up after 3 seconds: Windows
// gives a service 5 seconds at shutdown, and a .local name may no longer
// resolve by then.
func sayGoodbye(cfg link.WorkerConfig) {
	u, err := postToCoordinator(cfg, "/worker/bye", nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "takt worker: the system is shutting down; couldn't tell the coordinator: %v\n", err)
		return
	}
	fmt.Fprintf(os.Stderr, "takt worker: the system is shutting down; told the coordinator (%s)\n", u)
}

// JoinedTo is this machine's worker config when it joined a fleet, read
// before takt uninstall removes it, so it can tell the coordinator after.
func JoinedTo() (link.WorkerConfig, bool) {
	cfg, err := loadLinkConfig()
	return cfg, err == nil && cfg.Token != "" && cfg.Name != ""
}

// LeaveFleet asks cfg's coordinator to forget this machine, as takt remove
// there would: takt uninstall on a worker, once its service has stopped.
func LeaveFleet(cfg link.WorkerConfig) error {
	_, err := postToCoordinator(cfg, "/worker/leave", nil)
	return err
}

// replacedTokens maps a join token this process started with to the
// credential the coordinator gave in its place, for what still holds the
// config as it was read at start (the lid and sleep watchers, the goodbye).
var replacedTokens sync.Map

// storeLinkConfig writes cfg over the config at path, in place: the file
// keeps its owner, mode and the access a system install gave its people.
// A copy is written beside it first, so a worker that stops midway still
// finds a whole config when it starts (finishLinkConfig).
func storeLinkConfig(path string, cfg link.WorkerConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	next := path + ".next"
	if err := os.WriteFile(next, data, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err // next stays: the next start finishes it
	}
	return os.Remove(next)
}

// finishLinkConfig completes a storeLinkConfig a stopped worker left
// halfway: the copy beside the config, when it is whole, is the config.
func finishLinkConfig(path string) {
	next := path + ".next"
	data, err := os.ReadFile(next)
	if err != nil {
		return
	}
	var cfg link.WorkerConfig
	if json.Unmarshal(data, &cfg) == nil && cfg.Token != "" && cfg.Pin != "" {
		if os.WriteFile(path, data, 0o600) != nil {
			return
		}
	}
	_ = os.Remove(next)
}

// postToCoordinator POSTs body (JSON, or nothing) to path at every
// coordinator address at once, with the worker's token, and says which
// address took it. It gives up after 3 seconds: the machine may be about
// to shut down or sleep, and a .local name may no longer resolve.
func postToCoordinator(cfg link.WorkerConfig, path string, body []byte) (string, error) {
	if fresh, ok := replacedTokens.Load(cfg.Token); ok {
		cfg.Token = fresh.(string)
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: link.PinnedTransport(cfg.Pin)}
	addrs := cfg.Addresses()
	said := make(chan string, len(addrs))
	failed := make(chan error, len(addrs))
	for _, u := range addrs {
		go func(u string) {
			req, _ := http.NewRequest(http.MethodPost, strings.TrimRight(u, "/")+path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := client.Do(req)
			if err != nil {
				failed <- err
				return
			}
			resp.Body.Close()
			if resp.StatusCode >= 300 {
				failed <- fmt.Errorf("%s answered %s", u, resp.Status)
				return
			}
			said <- u
		}(u)
	}
	deadline := time.After(3500 * time.Millisecond)
	last := errors.New("no coordinator address")
	for range addrs {
		select {
		case u := <-said:
			return u, nil
		case last = <-failed:
		case <-deadline:
			return "", errors.New("the coordinator didn't answer in time")
		}
	}
	return "", last
}

// getFromCoordinator GETs path from the first of the coordinator's addresses
// that answers, as the link itself connects: a Windows VM can't resolve a
// .local name, so the first address alone isn't enough.
func getFromCoordinator(ctx context.Context, client *http.Client, cfg link.WorkerConfig, path string) (*http.Response, error) {
	var last error
	for _, u := range cfg.Addresses() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(u, "/")+path, nil)
		if err != nil {
			last = err
			continue
		}
		resp, err := client.Do(req)
		if err == nil {
			return resp, nil
		}
		last = err
	}
	if last == nil {
		last = fmt.Errorf("no coordinator address")
	}
	return nil, last
}

// uninstall removes what Takt made on this machine (removeWorkerFiles),
// then the worker service, which ends this process: stopping it first cut
// the clean-up short and left the caches behind. Jobs it started have
// already been stopped by the coordinator.
func uninstall(exe string) {
	if runtime.GOOS == "windows" {
		_ = os.Remove(linkConfigPath())
		uninstallWindowsService(exe)
		return
	}
	home, _ := os.UserHomeDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	for _, n := range removeWorkerFiles(ctx, home, exe) {
		fmt.Fprintln(os.Stderr, "takt worker: "+n)
	}
	cancel()
	if service := os.Getenv(ExternalServiceEnv); service != "" {
		// The service is its manager's: stop it, but keep it installed and enabled for a later join.
		// launchd's KeepAlive follows the credential, which is gone; a systemd unit would restart.
		if runtime.GOOS == "linux" {
			_ = exec.Command("systemctl", "--user", "stop", "--no-block", service).Run()
		}
		return
	}
	switch runtime.GOOS {
	case "linux":
		_ = os.Remove(filepath.Join(home, ".config", "systemd", "user", serviceName+".service"))
		_ = exec.Command("systemctl", "--user", "disable", serviceName).Run()
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		_ = exec.Command("systemctl", "--user", "stop", "--no-block", serviceName).Run()
	case "darwin":
		path := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
		_ = os.Remove(path)
		_ = exec.Command("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel)).Run()
	}
}

// removeWorkerFiles removes the worker's config and what Takt made here:
// the containers, images and volumes in Docker, its slices, its key,
// caches and config, and its program when it lives in home (a package
// manager's takt is the package manager's to remove). A machine that also
// runs the coordinator keeps all but the worker's config: the coordinator's
// database and registry live beside them. It returns what it kept, with
// the commands that remove it.
func removeWorkerFiles(ctx context.Context, home, exe string) (notes []string) {
	_ = os.Remove(linkConfigPath())
	if _, err := os.Stat(filepath.Join(paths.StateDir(), "takt.db")); err == nil {
		return []string{"the coordinator runs here, so its files and Takt's slices stay"}
	}
	notes = append(notes, removeTaktDocker(ctx)...)
	removeTunnelKey(home)
	_, agentNotes := install.RemoveUserIntegrations(home)
	notes = append(notes, agentNotes...)
	notes = append(notes, install.RemoveOwnDirs()...)
	if runtime.GOOS == "linux" {
		for _, u := range install.SliceUnits(home) {
			_ = os.Remove(u)
		}
		if _, err := os.Stat(containersSliceUnitPath); err == nil {
			notes = append(notes, fmt.Sprintf("the system slice and polkit rule takt machine setup-interactive made stay (root's): sudo rm -f %s %s && sudo systemctl daemon-reload", containersSliceUnitPath, containersPolkitPath))
		}
	}
	if os.Getenv(ExternalServiceEnv) != "" {
		return notes // the external service runs this program at the next join
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		if rel, err := filepath.Rel(home, real); err == nil && !strings.HasPrefix(rel, "..") && rel != "." {
			_ = os.Remove(real)
		} else {
			notes = append(notes, real+" stays: remove takt with the package manager that installed it")
		}
	}
	return notes
}

// receiveBundle fetches the git bundle on stdin into the mirror of repoID.
func receiveBundle(repoID string, stdin io.Reader) error {
	if strings.ContainsAny(repoID, "/\\") || strings.HasPrefix(repoID, ".") {
		return fmt.Errorf("bad repo id %q", repoID)
	}
	// Beside the mirror, on the cache's disk: /tmp is often memory (tmpfs),
	// and a big repository's bundle is gigabytes.
	mirror := gitship.MirrorDir("", repoID)
	if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(mirror), "receive-*.bundle")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, stdin)
	tmp.Close()
	if err != nil {
		return err
	}
	return gitship.ReceiveBundle(mirror, tmp.Name())
}

// receiveSnapshot fetches the git bundle on stdin, when there is one, into
// the mirror of repoID, then points each ref=sha of refs at its commit: the
// bundle leaves out the refs whose commits the mirror had already.
func receiveSnapshot(repoID string, refs []string, stdin io.Reader) error {
	if !gitship.ValidRepoID.MatchString(repoID) {
		return fmt.Errorf("bad repo id %q", repoID)
	}
	type pair struct{ ref, sha string }
	var set []pair
	for _, r := range refs {
		ref, sha, ok := strings.Cut(r, "=")
		if !ok || !gitship.ValidSnapRef.MatchString(ref) {
			return fmt.Errorf("bad snapshot ref %q", r)
		}
		set = append(set, pair{ref, sha})
	}
	mirror := gitship.MirrorDir("", repoID)
	if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(mirror), "receive-*.bundle")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, stdin)
	tmp.Close()
	if err != nil {
		return err
	}
	if n > 0 {
		if err := gitship.ReceiveBundle(mirror, tmp.Name()); err != nil {
			return err
		}
	}
	for _, p := range set {
		if err := gitship.SetRef(mirror, p.ref, p.sha); err != nil {
			return err
		}
	}
	return nil
}

// collectArtifacts writes a gzipped tar of the files matching patterns in
// a job's checkout (or workDir) to out.
func collectArtifacts(repoID, jobID, workDir string, patterns []string, out io.Writer) error {
	dir := workDir
	if repoID != "" && jobID != "" {
		dir = filepath.Join(paths.CacheDir(), "worktrees", repoID, jobID)
	}
	var files []string
	seen := map[string]bool{}
	add := func(p string) {
		if rel, err := filepath.Rel(dir, p); err == nil && !strings.HasPrefix(rel, "..") && !seen[rel] {
			seen[rel] = true
			files = append(files, rel)
		}
	}
	for _, p := range patterns {
		matches, _ := filepath.Glob(filepath.Join(dir, p))
		for _, m := range matches {
			st, err := os.Stat(m)
			if err != nil {
				continue
			}
			if st.Mode().IsRegular() {
				add(m)
				continue
			}
			if st.IsDir() {
				// A folder (takt.yml's "artifacts: tmp/screenshots/")
				// brings back the files in it.
				_ = filepath.WalkDir(m, func(p string, d fs.DirEntry, err error) error {
					if err == nil && d.Type().IsRegular() {
						add(p)
					}
					return nil
				})
			}
		}
	}
	if len(files) == 0 {
		return nil
	}
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	for _, rel := range files {
		if err := addArtifact(tw, dir, rel); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// addArtifact copies the file at rel in dir to tw, never held in memory: a
// job's artifact can be gigabytes. One that something still writes to goes
// as long as it was when it was opened.
func addArtifact(tw *tar.Writer, dir, rel string) error {
	f, err := os.Open(filepath.Join(dir, rel))
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: 0o644, Size: st.Size(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, f, st.Size()); err != nil {
		return fmt.Errorf("artifact %s: %w", rel, err)
	}
	return nil
}

// AgentProgram is the takt the coding agents run, for their MCP server and
// hook: this one, or on a system install the command on the PATH, which
// updates keep in place.
func AgentProgram() string {
	exe, _ := os.Executable()
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if dir, base := filepath.Split(exe); strings.EqualFold(base, "takt-worker.exe") {
		exe = filepath.Join(dir, "takt.exe") // the windowless build runs the tasks; agents run takt.exe
	}
	if sys, ok := paths.SystemInstall(); ok {
		exe = sys.Program()
	}
	return exe
}

// TeachAgents installs Takt's skill, MCP server and hook for the coding
// agents on this machine, and says which got them.
func TeachAgents(out io.Writer) install.AgentSetup {
	home, err := os.UserHomeDir()
	if err != nil {
		return install.AgentSetup{}
	}
	res, err := install.SetupAgents(home, AgentProgram())
	if err != nil {
		fmt.Fprintf(out, "takt: couldn't teach the coding agents here: %v\n", err)
		return res
	}
	fmt.Fprintf(out, "takt: coding agents: %s\n", res.Summary())
	for _, n := range res.Notes {
		fmt.Fprintf(out, "takt: %s\n", n)
	}
	return res
}

// removeTunnelKey takes out of authorized_keys the line takt join added
// for the coordinator's SSH tunnel (it ends with the takt-tunnel comment).
func removeTunnelKey(home string) {
	sysinstall.RemoveTunnelKey(home)
}
