package model

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A seat is one of a counted thing the whole fleet shares: a licence that
// two machines may not use at once, a test account, a device. The fleet
// says how many there are, a job how many it takes.

// ParseSeats reads seats as name=count, or name for one, each string
// perhaps several separated by commas.
func ParseSeats(in ...string) (map[string]int, error) {
	out := map[string]int{}
	for _, s := range in {
		for _, one := range strings.Split(s, ",") {
			if one = strings.TrimSpace(one); one == "" {
				continue
			}
			name, count, counted := strings.Cut(one, "=")
			name, n := strings.ToLower(strings.TrimSpace(name)), 1
			if counted {
				var err error
				if n, err = strconv.Atoi(strings.TrimSpace(count)); err != nil || n < 1 {
					return nil, fmt.Errorf("seat %q: give a count of at least 1, such as unity=1", one)
				}
			}
			if !labelRe.MatchString(name) {
				return nil, fmt.Errorf("seat %q: use letters, digits, dots, dashes and underscores", name)
			}
			if _, twice := out[name]; twice {
				return nil, fmt.Errorf("seat %s is given twice", name)
			}
			out[name] = n
		}
	}
	return out, nil
}

// SeatWords writes seats as ParseSeats reads them, in order.
func SeatWords(seats map[string]int) string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(seats)) {
		out = append(out, fmt.Sprintf("%s=%d", name, seats[name]))
	}
	return strings.Join(out, ",")
}

// SeatGrant is the seats one attempt of a job holds.
type SeatGrant struct {
	JobID     string         `json:"job"`
	Attempt   int            `json:"attempt"`
	Machine   string         `json:"machine"`
	Seats     map[string]int `json:"seats"`
	GrantedAt time.Time      `json:"granted_at"`
	// Under names, by seat, the attempt around this one whose seat it runs
	// under (coord/seatinside.go), and UnderJob its job.
	Under    map[string]string `json:"-"`
	UnderJob string            `json:"under_job,omitempty"`
	// Acked: the worker answered the start, so an attempt it knows
	// nothing of any more did run.
	Acked bool `json:"acked,omitempty"`
	// Waiting says, once the attempt is over, why its seats aren't free yet.
	Waiting string `json:"waiting,omitempty"`
}
