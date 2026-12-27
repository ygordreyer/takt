package main

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// runFleet shows or changes the settings that hold for the whole fleet.
func runFleet(stateDir string, args []string) {
	client := coord.NewClient(stateDir)
	if len(args) > 0 && args[0] == "free-seat" {
		id := oneArg("fleet free-seat", args[1:], "name the job that holds it (takt fleet lists them)")
		if err := client.FreeSeat(context.Background(), id); err != nil {
			fatal(err)
		}
		fmt.Printf("takt: job %s holds no seat any more\n", id)
		return
	}
	if len(args) == 0 || args[0] != "set" {
		fs := newFlags("fleet")
		asJSON := defineJSONFlag(fs)
		parseFlags("fleet", fs, args)
		noArgs("fleet", fs.Args())
		s, err := client.FleetSettings(context.Background())
		if err != nil {
			fatal(err)
		}
		held, err := client.SeatHolders(context.Background())
		if err != nil {
			fatal(err)
		}
		if *asJSON {
			printJSON(struct {
				coord.FleetSettings
				SeatsHeld []model.SeatGrant `json:"seats_held"`
			}{s, held})
			return
		}
		printFleet(s)
		if st, err := client.Status(context.Background()); err == nil {
			printWithoutRoom(st.Machines)
			printSeatLocks(st.Machines)
		}
		for _, g := range held {
			line := fmt.Sprintf("  %s held by %s", model.SeatWords(g.Seats), g.JobID)
			if g.Machine != "" {
				line += " on " + g.Machine
			}
			if g.UnderJob != "" {
				line += ", under the seat of job " + g.UnderJob
			}
			if g.Waiting != "" {
				line += ", which is over: " + g.Waiting
			}
			fmt.Println(line)
		}
		return
	}
	fs := newFlags("fleet set")
	o := defineFleetSetFlags(fs)
	parseFlags("fleet set", fs, args[1:])
	noArgs("fleet set", fs.Args())
	var ch coord.FleetSettingsChange
	asked := false
	fs.Visit(func(f *flag.Flag) {
		asked = true
		switch f.Name {
		case "rerun-default":
			ch.RerunDefault = o.rerunDefault
		case "start-limit":
			ch.StartLimit = o.startLimit
		case "caller-lease":
			ch.CallerLease = o.callerLease
		case "seats":
			ch.Seats = o.seats
		default:
			o.memory.change(f.Name, &ch.MemorySettingsChange)
		}
	})
	if !asked {
		fatal(usageErr("fleet set", "say what to change"))
	}
	s, err := client.SetFleetSettings(context.Background(), ch)
	if err != nil {
		fatal(err)
	}
	printFleet(s)
}

func printFleet(s coord.FleetSettings) {
	rerun := s.RerunDefault
	if rerun == "" {
		rerun = model.RerunAlways + " (Takt's own)"
	}
	seats := model.SeatWords(s.Seats)
	if seats == "" {
		seats = "none"
	}
	limit := s.StartLimit
	if limit == "" {
		limit = coord.DefaultStartLimit.String() + " (Takt's own)"
	}
	lease := s.CallerLease
	if lease == "" {
		lease = "30m (Takt's own)"
	}
	fmt.Printf("%-15s %s\n%-15s %s\n%-15s %s\n%-15s %s\n", "rerun-default", rerun, "start-limit", limit, "caller-lease", lease, "seats", seats)
	printMemorySettings(s.MemorySettings)
}

type memorySetOptions struct {
	policy, unknown, light, heavy, limit, safety, lightFamilies, heavyFamilies *string
}

func defineMemorySetFlags(fs *flag.FlagSet) memorySetOptions {
	return memorySetOptions{
		policy:        fs.String("memory-policy", "", "measured (Takt's own): running jobs count by what they use. held: each is promised its memory until it exits, so one that sits idle and then grows still has its room"),
		unknown:       fs.String("unknown-mem", "", "Held: what a command nobody has seen run is promised (32G)"),
		light:         fs.String("light-mem", "", "Held: the same for a light family, such as a linter or a test runner on a few files (4G)"),
		heavy:         fs.String("heavy-mem", "", "Held: the same for a heavy family, such as a compiler or an image build (32G)"),
		limit:         fs.String("native-limit", "", "Held: the least memory at which a native macOS or Windows job is stopped, however little it was promised (24G)"),
		safety:        fs.String("safety-mem", "", "Held: the memory jobs always leave free on a computer, beside what its programs use (4G, or a quarter of a small computer's)"),
		lightFamilies: fs.String("light-families", "", "Held: more programs that are light, comma-separated, such as 'terraform,npm run lint'"),
		heavyFamilies: fs.String("heavy-families", "", "Held: more programs that are heavy"),
	}
}

func (o memorySetOptions) change(flagName string, ch *coord.MemorySettingsChange) {
	switch flagName {
	case "memory-policy":
		ch.MemoryPolicy = o.policy
	case "unknown-mem":
		ch.UnknownMem = o.unknown
	case "light-mem":
		ch.LightMem = o.light
	case "heavy-mem":
		ch.HeavyMem = o.heavy
	case "native-limit":
		ch.NativeLimit = o.limit
	case "safety-mem":
		ch.SafetyMem = o.safety
	case "light-families":
		ch.LightFamilies = o.lightFamilies
	case "heavy-families":
		ch.HeavyFamilies = o.heavyFamilies
	}
}

func printSeatLocks(machines []model.MachineStatus) {
	for _, m := range machines {
		for _, l := range m.SeatLocks {
			seat, folder, _ := strings.Cut(l, "=")
			now := "free"
			if state, locked := m.SeatLocked[seat]; !m.Online {
				now = "not known, it is offline"
			} else if state.Trouble != "" {
				now = "can't be taken: " + state.Trouble
			} else if locked {
				now = "taken (" + state.Held + ")"
			}
			fmt.Printf("  %s seat lock on %s, %s: %s\n", seat, m.Name, folder, now)
		}
	}
}

// printWithoutRoom names the machines that take no new jobs because of how
// busy they are, whatever their jobs.
func printWithoutRoom(machines []model.MachineStatus) {
	for _, m := range machines {
		if !m.Online {
			continue
		}
		if why := m.CPUStarved(); why != "" {
			fmt.Printf("  %s gets no new jobs, which would be %s\n", m.Name, why)
		}
		if why, _ := m.CPUOverloaded(); why != "" {
			fmt.Printf("  %s gets jobs only when no other machine takes them first: it is %s (%s)\n", m.Name, sched.OverloadedState, why)
		}
		if m.MemPressure != "" && m.SafetyMemMB > 0 { // counts under the held policy
			fmt.Printf("  %s gets no new jobs: its system says memory is short (%s)\n", m.Name, m.MemPressure)
		}
	}
}

func printMemorySettings(s coord.MemorySettings) {
	line := func(name, value, own string) {
		if value == "" {
			value = own + " (Takt's own)"
		}
		fmt.Printf("%-15s %s\n", name, value)
	}
	size := func(mb int) string {
		if mb <= 0 {
			return ""
		}
		return sched.GB(mb)
	}
	line("memory-policy", s.MemoryPolicy, coord.MemoryMeasured)
	if s.MemoryPolicy != coord.MemoryHeld {
		return
	}
	line("unknown-mem", size(s.UnknownMemMB), sched.GB(coord.DefaultUnknownMemMB))
	line("light-mem", size(s.LightMemMB), sched.GB(coord.DefaultLightMemMB))
	line("heavy-mem", size(s.HeavyMemMB), sched.GB(coord.DefaultHeavyMemMB))
	line("native-limit", size(s.NativeLimitMB), sched.GB(sched.DefaultNativeLimitMB))
	line("safety-mem", size(s.SafetyMemMB), sched.GB(model.DefaultSafetyMemMB(1<<20)))
	if len(s.LightFamilies) > 0 {
		line("light-families", strings.Join(s.LightFamilies, ", "), "")
	}
	if len(s.HeavyFamilies) > 0 {
		line("heavy-families", strings.Join(s.HeavyFamilies, ", "), "")
	}
}
