package coord

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"takt.now/takt/internal/model"
)

// Settings that hold for the whole fleet (takt fleet set). Without one,
// Takt does what it did before the setting existed.

// FleetSettings are the settings as set; an empty one was never set.
type FleetSettings struct {
	RerunDefault string         `json:"rerun_default,omitempty"`
	Seats        map[string]int `json:"seats,omitempty"`
	// StartLimit is how long a job's command may take to start.
	StartLimit string `json:"start_limit,omitempty"`
	// CallerLease is how long a job goes on while its caller's computer
	// sleeps or is off the network.
	CallerLease string `json:"caller_lease,omitempty"`
	MemorySettings
}

// FleetSettingsChange is what to change; a nil field stays, an empty one
// goes back to Takt's own.
type FleetSettingsChange struct {
	RerunDefault *string `json:"rerun_default,omitempty"`
	Seats        *string `json:"seats,omitempty"`        // all of them, as unity=1,phone=2
	StartLimit   *string `json:"start_limit,omitempty"`  // 30s, 2m or off
	CallerLease  *string `json:"caller_lease,omitempty"` // 10m, 2h
	MemorySettingsChange
}

// FleetSettings reads the fleet's settings.
func (c *Coordinator) FleetSettings() (FleetSettings, error) {
	var s FleetSettings
	var err error
	if s.RerunDefault, err = c.store.FleetSetting(rerunDefaultKey); err != nil {
		return s, err
	}
	if s.Seats, err = c.seatTotals(); err != nil {
		return s, err
	}
	if s.StartLimit, err = c.store.FleetSetting(startLimitKey); err != nil {
		return s, err
	}
	if s.CallerLease, err = c.store.FleetSetting(callerLeaseKey); err != nil {
		return s, err
	}
	s.MemorySettings, err = c.memorySettings()
	return s, err
}

// SetFleetSettings changes the fleet's settings, all or none, and logs who
// asked.
func (c *Coordinator) SetFleetSettings(ch FleetSettingsChange, from string) (FleetSettings, error) {
	set := map[string]string{}
	if ch.RerunDefault != nil {
		v, err := model.ParseRerun(*ch.RerunDefault)
		if err != nil {
			return FleetSettings{}, err
		}
		set[rerunDefaultKey] = v
	}
	if ch.StartLimit != nil {
		if _, err := ParseStartLimit(*ch.StartLimit); err != nil {
			return FleetSettings{}, err
		}
		set[startLimitKey] = *ch.StartLimit
	}
	if ch.CallerLease != nil {
		if _, err := ParseCallerLease(*ch.CallerLease); err != nil {
			return FleetSettings{}, err
		}
		set[callerLeaseKey] = *ch.CallerLease
	}
	if ch.Seats != nil {
		seats, err := model.ParseSeats(*ch.Seats)
		if err != nil {
			return FleetSettings{}, err
		}
		set[seatsKey] = model.SeatWords(seats)
	}
	if err := ch.MemorySettingsChange.check(set); err != nil {
		return FleetSettings{}, err
	}
	for key, v := range set {
		if err := c.store.SetFleetSetting(key, v); err != nil {
			return FleetSettings{}, err
		}
		fmt.Fprintf(os.Stderr, "takt: fleet setting %s=%q, from %s\n", key, v, from)
	}
	c.triggerTick()
	return c.FleetSettings()
}

func (c *Coordinator) addFleetRoutes(mux *http.ServeMux, wrap, admin func(http.HandlerFunc) http.HandlerFunc) {
	c.addSeatRoutes(mux, wrap, admin)
	mux.HandleFunc("GET /fleet/settings", wrap(func(w http.ResponseWriter, _ *http.Request) {
		s, err := c.FleetSettings()
		writeJSON(w, s, err)
	}))
	mux.HandleFunc("POST /fleet/settings", wrap(admin(func(w http.ResponseWriter, r *http.Request) {
		var ch FleetSettingsChange
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields() // a setting this build doesn't know is never dropped quietly
		if err := dec.Decode(&ch); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		from := "the CLI"
		if asker := clientMachine(r); asker != "" {
			from += " on " + asker
		}
		s, err := c.SetFleetSettings(ch, from)
		writeJSON(w, s, err)
	})))
}

// FleetSettings asks the coordinator for the fleet's settings.
func (c *Client) FleetSettings(ctx context.Context) (FleetSettings, error) {
	var s FleetSettings
	err := c.doJSON(ctx, "GET", "/fleet/settings", nil, &s)
	return s, err
}

// SetFleetSettings changes the fleet's settings and returns them.
func (c *Client) SetFleetSettings(ctx context.Context, ch FleetSettingsChange) (FleetSettings, error) {
	var s FleetSettings
	err := c.doJSON(ctx, "POST", "/fleet/settings", ch, &s)
	return s, err
}
