package coord

import (
	"fmt"
	"slices"
	"strings"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/program"
	"takt.now/takt/internal/sched"
)

// The fleet's capabilities say, for each thing a job can ask for, which
// machines run it now, which could after something changes (a setting, a
// machine used again or turned on, a fix someone runs), and why none ever
// can. Agents read them before submitting a job with special needs, so a
// job nothing can run is refused at submit instead of waiting forever, and
// one a setting would allow says which.

// FleetCapabilities is what takt capabilities and the MCP capabilities tool
// return.
type FleetCapabilities struct {
	// Any is a job that asks for nothing special: it runs in its project's
	// container wherever there is room.
	Any          FleetCapability   `json:"any"`
	Capabilities []FleetCapability `json:"capabilities"`
}

// FleetCapability is one thing a job can ask for (--feature), across the fleet.
type FleetCapability struct {
	Name  string `json:"name"`
	About string `json:"about"`
	// Available are the machines that run it now: online and ready, or
	// asleep and wakeable (Takt wakes them for the job).
	Available []CapabilityMachine `json:"available,omitempty"`
	// Possible are the machines that could run it once something changes.
	Possible []CapabilityRoute `json:"possible,omitempty"`
	// Unavailable says why no machine ever can; set only when Available and
	// Possible are both empty.
	Unavailable string `json:"unavailable,omitempty"`
	// OnHost are the machines that have it themselves, for a job on the
	// host (--here), where the job's image doesn't bring it (browser).
	OnHost []string `json:"on_host,omitempty"`
	// The most one job asking for it can have on any of those machines.
	MaxCores    int `json:"max_cores,omitempty"`
	MaxMemMB    int `json:"max_mem_mb,omitempty"`
	MaxGPUMemMB int `json:"max_gpu_mem_mb,omitempty"`
}

// CapabilityMachine is a machine that runs a capability now.
type CapabilityMachine struct {
	Machine string `json:"machine"`
	State   string `json:"state"` // ready, or asleep, Takt wakes it
}

// CapabilityRoute is a machine that could run a capability, and what it takes.
type CapabilityRoute struct {
	MissingTool string `json:"missing_tool,omitempty"`
	Machine     string `json:"machine"`
	Reason      string `json:"reason"`            // what keeps it from running it now
	Command     string `json:"command,omitempty"` // what a person runs to change that
	// Setting is the per-machine setting to turn on (windows, macos or
	// linux_vm). Enabling one may download a VM image.
	Setting string `json:"setting,omitempty"`
	// AskUser means the owner needs to act or approve the change.
	AskUser bool `json:"ask_user,omitempty"`
	// Soon says nothing needs doing: it is getting ready by itself (an
	// image downloading or building) and jobs wait for it.
	Soon bool `json:"soon,omitempty"`
}

// fleetFeature is a capability Takt knows, and why no machine would ever
// have it, for its unavailable reason.
type fleetFeature struct {
	name, about, never string
}

var fleetFeatures = []fleetFeature{
	{"linux", "Linux host", "no Linux machine"},
	{"mxc", "MXC process sandbox", "no worker passed the MXC isolation probe (run takt doctor --mxc on the worker)"},
	{"linux-sandbox", "Linux with MXC", "no Linux worker passed the MXC isolation probe"},
	{"linux-native", "trusted Linux checkout", "no Linux worker has TAKT_LINUX_NATIVE=1"},
	{"macos-native", "trusted macOS checkout", "no Mac is configured for native execution"},
	{"macos-vm", "a fresh macOS VM", "no Mac offers macOS VMs"},
	{"darwin", "a macOS job, native or in a VM", "no Mac with Apple silicon"},
	{"xcode", "macOS with Xcode", "no Mac with Apple silicon"},
	{"ios-simulator", "macOS with the iOS simulator", "no Mac with Apple silicon"},
	{"windows", "a Windows job, natively or in a fresh Windows VM", "no Windows machine, and no x86_64 machine to run Windows VMs (Linux with KVM, or Windows)"},
	{model.WindowsNative, "a Windows job on a Windows machine", "no Windows machine joined the fleet"},
	{"windows-vm", "a Windows job in a fresh Windows VM, as a project with takt.yml windows runs its own", "no x86_64 machine to run Windows VMs (Linux with KVM, or Windows)"},
	{"amd64", "x86_64", "no x86_64 machine"},
	{"arm64", "ARM64", "no ARM64 machine"},
	{"docker", "a Docker engine", "no machine runs Docker"},
	{"kvm", "KVM (/dev/kvm)", "no Linux machine with KVM"},
	{"browser", "a headless browser (Chromium): from the job's image on any machine that runs containers (Takt checks the image has one); for a job on the host (--here), the machine's own", "no machine runs container jobs or has a browser"},
	{"cuda", "NVIDIA CUDA", "no machine has an NVIDIA GPU"},
	{"nvenc", "NVIDIA video encoding", "no machine has an NVIDIA GPU"},
	{"vaapi", "VA-API video encoding (Intel or AMD GPU)", "no machine has a GPU with VA-API"},
	{"vulkan", "Vulkan", "no machine has a GPU with Vulkan"},
	{"opengl", "OpenGL", "no machine has a GPU with OpenGL"},
	{"rocm", "AMD ROCm", "no machine has an AMD GPU that ROCm supports"},
	{"metal", "Apple Metal on macOS", "no Mac with Apple silicon"},
}

// settingFlags are the per-machine settings an agent may change, by their
// MCP name, with the flag takt machine set takes and the coordinator's key.
var settingFlags = []struct{ name, key, flag string }{
	{"windows", "windows_vms", "--windows"},
	{"macos", "macos_vms", "--macos"},
	{"linux_vm", "linux_vm", "--linux-vm"},
}

// SettingKey is the capability key of an MCP setting name (windows, macos,
// linux_vm), or "".
func SettingKey(name string) string {
	for _, s := range settingFlags {
		if s.name == name || s.key == name {
			return s.key
		}
	}
	return ""
}

// probeJob is the job a capability view asks each machine about: a
// shipped job asking for features, in its project's container unless it
// requires macOS or Windows.
func probeJob(features []string) model.Job {
	j := model.Job{SnapshotRef: "capabilities", Needs: model.Needs{Features: features}}
	if !j.Needs.Windows() && !j.Needs.Mac() && !j.Needs.LinuxHost() && !j.Needs.Sandbox() {
		j.Container = &model.Container{}
	}
	return j
}

// withSetting is m as it would be with the setting key on: its worker then
// gets ready and advertises what the setting brings.
func withSetting(m model.Machine, key string) model.Machine {
	m.Features = slices.Clone(m.Features)
	on := true
	switch key {
	case "windows_vms":
		m.WindowsVMs = &on
		m.Features = append(m.Features, "windows", "windows-vm")
	case "macos_vms":
		m.MacOSVMs = &on
		m.Features = append(m.Features, "macos-vm", "macos-vm-xcode")
		if len(m.GPUs) > 0 {
			m.Features = append(m.Features, "metal")
		}
	case "linux_vm":
		m.LinuxVM = &on
		m.Features = append(m.Features, "linux-vm", "docker")
		if m.OS == "windows" {
			m.Features = append(m.Features, "linux") // the WSL 2 distro's
		}
		if m.Docker == nil {
			m.Docker = &model.DockerEngine{Platform: "linux/" + m.Arch}
		}
	}
	return m
}

// machineRoute says whether m runs j now (available, with its state), could
// after a change (route), or never can (neither).
func machineRoute(m model.Machine, j model.Job) (available *CapabilityMachine, route *CapabilityRoute) {
	if m.EphemeralJob != "" {
		return nil, nil
	}
	// A generic MXC capability query needs the native runner of each OS.
	if len(j.Needs.Features) == 1 && j.Needs.Sandbox() {
		switch m.OS {
		case "windows":
			j.Needs.Features = []string{"mxc", model.WindowsNative}
		case "darwin":
			j.Needs.Features = []string{"mxc", "macos-native"}
		default:
			j.Needs.Features = []string{"mxc", "linux-sandbox"}
		}
	}
	// Probe the same boundary as resolvePlatform, including when
	// considering which optional worker setting could satisfy the job.
	if j.Needs.Metal() && automaticPlatform(j) && !slices.Contains(j.Needs.Features, "macos-vm") {
		j.Needs.Features = append(slices.Clone(j.Needs.Features), "macos-vm")
	}
	n := j.Needs
	label := machineLabelFor(m)
	var r CapabilityRoute
	switch {
	case sched.RunsKind(m, j, n):
	case nativeMacSetup(m, j, &r):
	case gpuSetupRoute(m, n.Features, &r):
	case dockerSetupRoute(m, j, &r):
	default:
		// What turning one of its settings on would bring. One that is on
		// already but not advertised yet is getting ready (its image).
		found := false
		for _, s := range settingFlags {
			if !sched.RunsKind(withSetting(m, s.key), j, n) {
				continue
			}
			if why := m.CapabilityWhyNot(s.key); why != "" {
				// It can't have the setting yet: what someone does on it
				// first (an administrator's command, a restart).
				fix := m.CapabilityFix(s.key)
				if fix == "" {
					continue
				}
				found = true
				r = CapabilityRoute{Reason: "can't run " + capabilityLabel(s.key) + " yet: " + why, Command: fix, AskUser: true}
				if !m.CapabilityOn(s.key) {
					r.Command = joinCmd(fix, "takt machine set "+label+" "+s.flag+" on")
				}
				break
			}
			found = true
			if m.CapabilityOn(s.key) {
				r = CapabilityRoute{Reason: gettingReady(m, s.key), Soon: true}
			} else {
				r = CapabilityRoute{
					Reason:  capabilityLabel(s.key) + " are off",
					Command: "takt machine set " + label + " " + s.flag + " on",
					Setting: s.name,
					AskUser: true,
				}
				if s.key == "macos_vms" {
					r.Reason = "macOS VMs are off (about 71 GB with Xcode). Check host tools and MXC first"
				}
				if s.key == "linux_vm" {
					r.Reason = "its Linux VM for containers is off"
				}
			}
			break
		}
		if !found {
			return nil, nil
		}
	}
	if sched.NativeWindows(m) && !m.HasFeature("git") && r.Reason == "" {
		r = CapabilityRoute{Reason: "needs setup: Git for Windows", Command: setupFix(m, ""), AskUser: true}
	}
	// A bare native host remains available for an explicit trusted job.
	// Automatic OS jobs require a sandbox or VM on this particular machine.
	if r.Reason == "" && automaticPlatform(j) && !m.HasFeature("mxc") && !m.HasFeature("windows-vm") && !m.HasFeature("macos-vm") {
		r = CapabilityRoute{Reason: "automatic jobs need MXC or an enabled VM", Command: "run takt doctor --mxc on the worker or ask before enabling VMs", AskUser: true}
	}
	// What it is doing comes before a setting: a stopped machine runs
	// nothing whatever its settings.
	state := ""
	switch m.MachineState() {
	case model.StateMachineStopped:
		state = "jobs off"
		r.Command = joinCmd("takt machine set "+label+" --jobs on (or the dashboard's ⋯ menu → Run jobs here)", r.Command)
		r.AskUser = true
	case model.StateDraining:
		state = "draining"
		r.Command = joinCmd("takt machine drain "+label+" --cancel (or the dashboard's ⋯ menu → Run jobs here)", r.Command)
		r.AskUser = true
	case model.StateAsleep, model.StateOffline, model.StateOff:
		off := m.Off() || m.WaitingForLogin()
		if sched.WakeableForWork(m) {
			if r.Reason == "" {
				if off {
					return &CapabilityMachine{Machine: label, State: "off, Takt tries Wake-on-LAN (it may turn it on if its firmware allows)"}, nil
				}
				return &CapabilityMachine{Machine: label, State: "asleep, Takt wakes it"}, nil
			}
			break
		}
		if m.WontWake() {
			state = m.WontWakeWhy() + ": turn it on by hand"
			r.AskUser = true
		} else if off {
			state = "off: turn it on"
			if m.Off() && m.Power != nil && m.Power.Wakeable {
				state = "off: turn it on (takt wake may, if its firmware allows Wake-on-LAN from off)"
			}
			r.AskUser = true
		} else if m.Asleep() {
			state = "asleep"
			r.Command = joinCmd("takt wake "+label, r.Command)
		} else {
			state = "offline: turn it on"
			r.AskUser = true
		}
	case model.StateNeedsSetup:
		if fix := setupFix(m, ""); fix != "" && !strings.Contains(r.Command, fix) {
			state = "needs setup"
			r.Command = joinCmd(fix, r.Command)
		} else if !strings.HasPrefix(r.Reason, "needs setup") {
			state = "needs setup"
		}
		r.AskUser = true
	case model.StateGettingReady:
		state = "getting ready"
		r.Soon = r.Reason == "" || r.Soon
	}
	// Asleep or offline wins its state, but woken it would still be draining.
	// Jobs off needs no cancel of its own: turning jobs on ends the drain.
	if m.Draining() && !m.Paused() && state != "" && state != "draining" {
		state += ", draining"
		r.Command = joinCmd("takt machine drain "+label+" --cancel", r.Command)
		r.AskUser = true
	}
	if r.Reason == "" && state == "" {
		return &CapabilityMachine{Machine: label, State: model.StateReady}, nil
	}
	r.Machine = label
	r.Reason = joinReason(state, r.Reason)
	if r.AskUser {
		r.Soon = false
	}
	return nil, &r
}

// A native Mac missing developer tools needs its owner's help. Don't
// suggest changing its execution mode and downloading VM images.
func nativeMacSetup(m model.Machine, j model.Job, r *CapabilityRoute) bool {
	if m.OS != "darwin" || (!m.HasFeature("macos-native") && !m.HasFeature("mxc")) || j.Container != nil {
		return false
	}
	features := j.Needs.Features
	simulator := slices.Contains(features, "ios-simulator")
	if !simulator && !slices.Contains(features, "xcode") {
		return false
	}
	ready := m
	ready.Features = append(slices.Clone(m.Features), "xcode", "ios-simulator")
	if !sched.RunsKind(ready, j, j.Needs) {
		return false
	}
	tool, fix := "Xcode", "install or select full Xcode and finish first launch"
	if simulator && m.HasFeature("xcode") {
		tool, fix = "an iOS simulator", "install an iOS runtime in Xcode and create a simulator"
	} else if simulator {
		fix += " with an iOS runtime and simulator"
	}
	*r = CapabilityRoute{Reason: "needs setup: " + tool, MissingTool: tool, Command: fix, AskUser: true}
	return true
}

// gpuSetupRoute is a machine with an NVIDIA card its Docker can't pass to
// jobs yet: cuda and nvenc run there once someone runs its fix.
func gpuSetupRoute(m model.Machine, features []string, r *CapabilityRoute) bool {
	for _, f := range features {
		if sched.GPUCapMissing(m, f) == "" {
			continue
		}
		with := m
		with.Features = append(slices.Clone(m.Features), "cuda", "nvenc")
		if with.Docker != nil {
			d := *with.Docker
			d.GPU = true
			with.Docker = &d
		}
		if !sched.RunsKind(with, probeJob(features), model.Needs{Features: features}) {
			return false
		}
		*r = CapabilityRoute{Reason: "needs setup: its Docker can't use its NVIDIA GPU yet", Command: setupFix(m, "GPU"), AskUser: true}
		return true
	}
	return false
}

// dockerSetupRoute is a Linux machine whose Docker isn't usable yet: its
// container jobs run there once someone runs the fix its note gives.
func dockerSetupRoute(m model.Machine, j model.Job, r *CapabilityRoute) bool {
	fix := setupFix(m, "Docker")
	if m.OS != "linux" || m.Docker != nil || fix == "" {
		return false
	}
	with := m
	with.Docker = &model.DockerEngine{Platform: "linux/" + m.Arch}
	with.Features = append(slices.Clone(m.Features), "docker")
	if !sched.RunsKind(with, j, j.Needs) {
		return false
	}
	*r = CapabilityRoute{Reason: "needs setup: Docker isn't usable yet", Command: fix, AskUser: true}
	return true
}

// setupFix is the command m's readiness note about what gives (any blocking
// one when what is "") says to run.
func setupFix(m model.Machine, what string) string {
	for _, r := range m.Readiness {
		if r.Fix != "" && (r.What == what || (what == "" && r.Blocking)) {
			return r.Fix
		}
	}
	return ""
}

// gettingReady says what m is doing about a capability turned on that it
// doesn't advertise yet: "its Windows image is getting ready (34%)".
func gettingReady(m model.Machine, key string) string {
	what := map[string]string{"windows_vms": "Windows image", "macos_vms": "macOS image", "linux_vm": "Linux VM"}[key]
	for _, r := range m.Readiness {
		if !strings.Contains(r.What, strings.Fields(what)[0]) {
			continue
		}
		if r.Fix != "" {
			return what + ": " + r.Detail + " (needs setup: " + r.Fix + ")"
		}
		if r.Percent > 0 {
			return fmt.Sprintf("its %s is getting ready (%d%%)", what, r.Percent)
		}
		if r.Detail != "" {
			detail, _, _ := strings.Cut(r.Detail, ";")
			return "its " + what + " is getting ready (" + detail + ")"
		}
	}
	return "its " + what + " is getting ready"
}

func joinCmd(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + ", then " + b
}

func joinReason(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// fleetCapability evaluates one job shape across the fleet.
func fleetCapability(machines []model.Machine, j model.Job) FleetCapability {
	var fc FleetCapability
	for _, m := range machines {
		avail, route := machineRoute(m, j)
		switch {
		case avail != nil:
			fc.Available = append(fc.Available, *avail)
		case route != nil:
			fc.Possible = append(fc.Possible, *route)
		default:
			continue
		}
		sizeFor(&fc, m, j)
	}
	return fc
}

// sizeFor raises fc's most to what m gives one job like j.
func sizeFor(fc *FleetCapability, m model.Machine, j model.Job) {
	cores := m.Cores
	mem, _ := sched.MemMaxMB(m, j)
	if sched.InDockerVM(m, j) && m.Docker.CPUs > 0 {
		cores = m.Docker.CPUs
	}
	fc.MaxCores = max(fc.MaxCores, cores)
	if m.MemTotalMB > 0 {
		fc.MaxMemMB = max(fc.MaxMemMB, mem)
	}
	// GPU memory goes with a GPU capability, or with a plain job's bare
	// --gpu-mem; asking for docker or amd64 brings no card with it.
	if len(j.Needs.Features) == 0 || slices.ContainsFunc(j.Needs.Features, model.IsGPUCapability) {
		fc.MaxGPUMemMB = max(fc.MaxGPUMemMB, m.TotalGPUMemMB(j.Needs.Features...))
	}
}

// Capabilities says what the fleet can run: each capability Takt knows
// across machines, and plain jobs.
func Capabilities(machines []model.Machine) FleetCapabilities {
	slices.SortFunc(machines, func(a, b model.Machine) int { return strings.Compare(machineLabelFor(a), machineLabelFor(b)) })
	out := FleetCapabilities{Any: fleetCapability(machines, probeJob(nil))}
	out.Any.Name, out.Any.About = "any", "a job that asks for nothing special, in its project's container"
	if len(out.Any.Available)+len(out.Any.Possible) == 0 {
		out.Any.Unavailable = "no machine runs container jobs"
	}
	for _, f := range fleetFeatures {
		fc := fleetCapability(machines, probeJob([]string{f.name}))
		fc.Name, fc.About = f.name, f.about
		if fromImage[f.name] {
			fc.OnHost = machinesWith(machines, f.name)
		}
		if len(fc.Available)+len(fc.Possible) == 0 {
			fc.Unavailable = f.never
		}
		out.Capabilities = append(out.Capabilities, fc)
	}
	return out
}

// fromImage are the capabilities a container job gets from its image, so
// only a job on the host needs a machine that has them itself.
var fromImage = map[string]bool{"browser": true}

// machinesWith names the machines that have feature f themselves.
func machinesWith(machines []model.Machine, f string) []string {
	var names []string
	for _, m := range machines {
		if m.EphemeralJob == "" && m.HasFeature(f) {
			names = append(names, machineLabelFor(m))
		}
	}
	return names
}

// Capabilities says what the fleet can run, from the machines as stored.
func (c *Coordinator) Capabilities() (FleetCapabilities, error) {
	ms, err := c.store.ListMachines()
	if err != nil {
		return FleetCapabilities{}, err
	}
	return Capabilities(ms), nil
}

// RefuseImpossible says why no machine can ever run j, now or after any
// change: no machine has what it asks for. It is "" when one can (or may:
// a fleet with no machines yet, or one not yet probed, refuses nothing),
// and for a job that asks for nothing special, runs here or is pinned.
func RefuseImpossible(machines []model.Machine, j model.Job) string {
	asked := askedFeatures(j.Needs.Features)
	if j.Here {
		return refuseImpossibleHere(machines, j, asked)
	}
	if len(asked) == 0 || len(asked) != len(j.Needs.Features) {
		return ""
	}
	known := 0
	for _, m := range machines {
		if m.EphemeralJob != "" {
			continue
		}
		if len(m.Features) == 0 {
			return "" // not probed yet: it may have anything
		}
		known++
	}
	if known == 0 {
		return ""
	}
	fc := fleetCapability(machines, j)
	if len(fc.Available) == 0 && len(fc.Possible) > 0 && !slices.ContainsFunc(fc.Possible, func(r CapabilityRoute) bool { return r.MissingTool == "" }) {
		r := fc.Possible[0]
		return fmt.Sprintf("%s needs %s. Ask the user to %s on that Mac, then retry", r.Machine, r.MissingTool, r.Command)
	}
	if len(fc.Available)+len(fc.Possible) > 0 {
		return ""
	}
	// Name the first need nothing has on its own; else it is the mix.
	why := ""
	for _, f := range asked {
		if _, tool := program.ToolName(f); tool {
			if len(machinesWith(machines, f)) == 0 {
				why = neverWhy(f)
				break
			}
			continue // where it is, some other need isn't
		}
		if one := fleetCapability(machines, probeJob([]string{f})); len(one.Available)+len(one.Possible) == 0 {
			why = neverWhy(f)
			break
		}
	}
	if why == "" {
		why = "no single machine has all of " + strings.Join(asked, ", ")
	}
	return fmt.Sprintf("no machine can run a job that needs %s: %s. takt capabilities lists what the fleet can run", strings.Join(asked, ", "), why)
}

// FormatCapabilities writes fc for people: a block per capability, the
// machines by name.
func FormatCapabilities(fc FleetCapabilities) string {
	var b strings.Builder
	for _, c := range append([]FleetCapability{fc.Any}, fc.Capabilities...) {
		pad := fmt.Sprintf("%-14s ", c.Name)
		line := func(s string) {
			b.WriteString(pad + s + "\n")
			pad = strings.Repeat(" ", 15)
		}
		onHost := func() {
			if len(c.OnHost) > 0 {
				line("on host:   " + strings.Join(c.OnHost, ", "))
			}
		}
		if c.Unavailable != "" {
			line("unavailable: " + c.Unavailable)
			onHost()
			continue
		}
		if len(c.Available) > 0 {
			names := make([]string, len(c.Available))
			for i, m := range c.Available {
				names[i] = m.Machine
				if m.State != model.StateReady {
					names[i] += " (" + m.State + ")"
				}
			}
			line("available: " + strings.Join(names, ", "))
		}
		for _, r := range c.Possible {
			s := "possible:  " + r.Machine + ": " + r.Reason
			if r.Command != "" {
				s += "; " + runWords(r.Command)
			}
			line(s)
		}
		onHost()
		if most := capSize(c); most != "" {
			line("at most:   " + most)
		}
	}
	return b.String()
}

func capSize(c FleetCapability) string {
	var parts []string
	gb := func(mb int) string { return fmt.Sprintf("%.0f GB", float64(mb)/1024) }
	if c.MaxCores > 0 {
		parts = append(parts, fmt.Sprintf("%d cores", c.MaxCores))
	}
	if c.MaxMemMB > 0 {
		parts = append(parts, gb(c.MaxMemMB)+" memory")
	}
	if c.MaxGPUMemMB > 0 {
		parts = append(parts, gb(c.MaxGPUMemMB)+" GPU memory")
	}
	return strings.Join(parts, ", ")
}

// sessionLabel keeps an MCP session's label to one short printable line
// for the coordinator's log.
func sessionLabel(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	if s == "" {
		return "an agent"
	}
	return s
}

func neverWhy(f string) string {
	for _, ff := range fleetFeatures {
		if ff.name == f {
			return ff.never
		}
	}
	return "no machine has " + strings.TrimPrefix(f, program.ToolFeature)
}

// settingWait names the setup or settings that would let a job run.
// This also covers a portable project whose only worker needs Docker.
func settingWait(machines []model.Machine, j model.Job, n model.Needs) (string, bool) {
	asked := askedFeatures(n.Features)
	if (len(asked) == 0 && j.Container == nil) || len(asked) != len(n.Features) {
		return "", false
	}
	j.Needs = n
	fc := fleetCapability(machines, j)
	if len(fc.Available) > 0 {
		return "", false
	}
	// A machine that runs it once someone sets it up (a Windows PC that
	// joined without Git for Windows) comes first: it is likely the one the
	// person added for these jobs.
	var setup, parts []string
	for _, r := range fc.Possible {
		switch {
		case r.Setting != "":
			parts = append(parts, r.Reason+" on "+r.Machine+" ("+r.Command+")")
		case r.AskUser && r.Command != "" && strings.HasPrefix(r.Reason, "needs setup"):
			setup = append(setup, r.Machine+" "+r.Reason+" ("+r.Command+")")
		}
	}
	parts = append(setup, parts...)
	if len(parts) == 0 {
		return "", false
	}
	if len(parts) > 2 {
		parts = append(parts[:2:2], fmt.Sprintf("%d more", len(parts)-2))
	}
	if len(asked) == 0 {
		return strings.Join(parts, " · "), true
	}
	return "needs " + strings.Join(asked, ", ") + ": " + strings.Join(parts, " · "), true
}

// refuseImpossibleHere says why a --here job can never start: it runs only
// on the machine that submitted it, and that machine lacks something the job
// asks for (seen: a --here job asking for powershell, sent from Linux).
func refuseImpossibleHere(machines []model.Machine, j model.Job, asked []string) string {
	where := ""
	for _, f := range j.Needs.Features {
		if name, ok := strings.CutPrefix(f, "on:"); ok {
			where = name
		}
	}
	for _, m := range machines {
		if m.Name != where {
			continue
		}
		if why := j.LocalMismatch(m.OS); why != "" {
			return why
		}
		if len(m.Features) == 0 {
			continue
		}
		var missing []string
		for _, f := range asked {
			if !m.HasFeature(f) {
				missing = append(missing, f)
			}
		}
		if len(missing) == 0 {
			return ""
		}
		return fmt.Sprintf("--here runs on this machine (%s), which doesn't have %s; drop --here to run it where that exists (takt capabilities)", machineLabelFor(m), strings.Join(missing, ", "))
	}
	return ""
}

// runWords says to run cmd, unless it is already something a person does
// rather than a command ("restart Windows", "turn virtualization on in the
// firmware settings"): "run restart Windows" read as a command named
// restart.
func runWords(cmd string) string {
	for _, act := range []string{"restart ", "turn ", "update ", "install ", "log "} {
		if strings.HasPrefix(cmd, act) {
			return cmd
		}
	}
	return "run " + cmd
}
