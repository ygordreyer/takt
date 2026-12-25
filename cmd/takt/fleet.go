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
		for _, g := range held {
			line := fmt.Sprintf("  %s held by %s", model.SeatWords(g.Seats), g.JobID)
			if g.Machine != "" {
				line += " on " + g.Machine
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
		case "seats":
			ch.Seats = o.seats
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
	fmt.Printf("rerun-default  %s\nseats          %s\n", rerun, seats)
}
