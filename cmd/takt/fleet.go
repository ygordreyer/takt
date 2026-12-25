package main

import (
	"context"
	"flag"
	"fmt"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// runFleet shows or changes the settings that hold for the whole fleet.
func runFleet(stateDir string, args []string) {
	client := coord.NewClient(stateDir)
	if len(args) == 0 || args[0] != "set" {
		fs := newFlags("fleet")
		asJSON := defineJSONFlag(fs)
		parseFlags("fleet", fs, args)
		noArgs("fleet", fs.Args())
		s, err := client.FleetSettings(context.Background())
		if err != nil {
			fatal(err)
		}
		if *asJSON {
			printJSON(s)
			return
		}
		printFleet(s)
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
		if f.Name == "rerun-default" {
			ch.RerunDefault = o.rerunDefault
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
	fmt.Printf("rerun-default  %s\n", rerun)
}
