package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"takt.now/takt/internal/paths"
)

// Capabilities are what this machine runs besides containers, as the
// coordinator set them (takt machine set, or the machine's menu on the
// dashboard): Windows VMs, and on a Mac macOS VMs and the Linux VM its
// container jobs run in. The coordinator sends them each time the worker
// connects and when someone changes one; the worker keeps them in a file,
// since the probe, the image keepers and the image build run in processes
// of their own. nil is not decided yet: the machine does what it did before
// the settings (see windowsVMsOn); a Mac runs macOS jobs directly, and a Windows
// machine runs no Linux VM (WSL 2) until someone turns it on.
type Capabilities struct {
	NativeMac  bool  `json:"-"` // reset a previous setting to native
	WindowsVMs *bool `json:"windows_vms,omitempty"`
	MacOSVMs   *bool `json:"macos_vms,omitempty"`
	LinuxVM    *bool `json:"linux_vm,omitempty"`
}

// Args are caps as `takt worker capabilities` takes them.
func (c Capabilities) Args() []string {
	var out []string
	if c.NativeMac {
		out = append(out, "macos_vms=native")
	}
	for _, kv := range []struct {
		key string
		on  *bool
	}{{"windows_vms", c.WindowsVMs}, {"macos_vms", c.MacOSVMs}, {"linux_vm", c.LinuxVM}} {
		if kv.on != nil {
			out = append(out, kv.key+"="+onOff(*kv.on))
		}
	}
	return out
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// capabilitiesPath is the file the settings live in. It is in the cache
// directory, with the Windows image it governs: wiping the cache takes
// both, and the coordinator sends the settings again when the worker
// connects.
func capabilitiesPath() string { return filepath.Join(paths.CacheDir(), "capabilities.json") }

func readCapabilities() Capabilities {
	var c Capabilities
	if paths.Standalone() != "" {
		return Capabilities{WindowsVMs: new(bool)} // it sets no VM up, whatever the coordinator asks
	}
	raw, err := os.ReadFile(capabilitiesPath())
	if !os.IsNotExist(err) && (err != nil || json.Unmarshal(raw, &c) != nil) {
		// An unreadable setting must never move a VM job into the login account.
		off := false
		return Capabilities{MacOSVMs: &off}
	}
	return c
}

func writeCapabilities(c Capabilities) error {
	p := capabilitiesPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(c, "", "  ")
	tmp := fmt.Sprintf("%s.%d.tmp", p, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// windowsVMsOn says whether this machine's Windows VMs are on, as the
// coordinator decided. Until it has (no settings file yet, or one that
// can't be read), the machine does what it did before the settings: it
// keeps the image it has and runs Windows VMs when it can, and its probe
// says so, which is what the coordinator decides from. Taking a missing
// decision for off once deleted a coordinator's own image at its start.
// TAKT_WINDOWS_VMS=off keeps them off whatever the coordinator says (tests
// run on machines that may have them on). A Windows machine never ran
// Windows VMs before the settings, so until it is told it runs none: a
// Windows job's own VM, which never is, among them.
func windowsVMsOn() bool {
	if os.Getenv("TAKT_WINDOWS_VMS") == "off" {
		return false
	}
	c := readCapabilities()
	if c.WindowsVMs == nil {
		return runtime.GOOS != "windows"
	}
	return *c.WindowsVMs
}

// windowsVMsAsked says whether this machine's Windows VMs are on because
// the coordinator said so (someone turned them on, or it kept the image it
// had), not only by default before it decided.
func windowsVMsAsked() bool {
	c := readCapabilities()
	return c.WindowsVMs != nil && *c.WindowsVMs
}

// macOSVMsOn says whether this Mac runs macOS jobs in VMs: only when enabled.
func macOSVMsOn() bool {
	return macOSVMsWanted() && macOSVMsBlocked() == "" && vmsUnsupported() == ""
}

// macOSVMsWanted says whether someone left this Mac's macOS VMs on (they
// may still be unable to run: macOSVMsBlocked).
func macOSVMsWanted() bool {
	c := readCapabilities()
	return c.MacOSVMs != nil && *c.MacOSVMs
}

// A fresh worker never starts downloading a Linux guest before joining.
func linuxVMOn() bool {
	c := readCapabilities()
	return c.LinuxVM != nil && *c.LinuxVM
}

// ApplyCapabilities keeps caps and acts on them, saying what it did. With
// Windows VMs off it stops an image build or download and deletes this
// machine's Windows image; running jobs' VMs finish first. What a Mac
// turned off it stops downloading. The probe is computed again, so the
// coordinator sees what the machine now offers.
func ApplyCapabilities(caps Capabilities) []string {
	if paths.Standalone() != "" {
		return []string{"a standalone worker runs no VMs, so nothing changed"}
	}
	old := readCapabilities()
	var lines []string
	if err := writeCapabilities(caps); err != nil {
		return []string{"couldn't keep the settings: " + err.Error()}
	}
	if strings.Join(old.Args(), " ") != strings.Join(caps.Args(), " ") {
		expireStaticProbe() // the probe would offer the old set until it is taken again
		lines = append(lines, "settings: "+strings.Join(caps.Args(), " "))
	}
	// Only an explicit off from the coordinator deletes anything; a setting
	// it didn't send leaves the image alone.
	if caps.WindowsVMs != nil && !*caps.WindowsVMs {
		lines = append(lines, removeWindowsImage()...)
	}
	// Turned on: ask for the image now (a pull from the coordinator's
	// registry, or the build) rather than at the keeper's next round.
	if caps.WindowsVMs != nil && *caps.WindowsVMs && (old.WindowsVMs == nil || !*old.WindowsVMs) {
		kickWindowsImage()
	}
	return lines
}

// applyCapabilityArgs applies "key=on|off" settings (Capabilities.Args) over
// the stored ones, and returns what it did, a line each.
func applyCapabilityArgs(args []string) ([]string, error) {
	caps := readCapabilities()
	for _, a := range args {
		if a == "macos_vms=native" {
			caps.MacOSVMs = nil
			continue
		}
		key, val, ok := strings.Cut(a, "=")
		if !ok || (val != "on" && val != "off") {
			return nil, fmt.Errorf("%q: want windows_vms, macos_vms or linux_vm =on|off", a)
		}
		on := val == "on"
		switch key {
		case "windows_vms":
			caps.WindowsVMs = &on
		case "macos_vms":
			caps.MacOSVMs = &on
		case "linux_vm":
			caps.LinuxVM = &on
		default:
			return nil, fmt.Errorf("%q: want windows_vms, macos_vms or linux_vm =on|off", a)
		}
	}
	return ApplyCapabilities(caps), nil
}
