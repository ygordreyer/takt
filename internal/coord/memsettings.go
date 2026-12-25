package coord

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/store"
)

// How running jobs' memory counts (memory_policy).
const (
	MemoryMeasured = "measured"       // by what they use, with room for one surprise: Takt's own
	MemoryHeld     = store.MemoryHeld // each is promised its memory until it exits (sched/held.go)
)

// MemorySettings are the fleet settings of the memory policy; an empty one
// was never set. Those beside the policy hold under the held one.
type MemorySettings struct {
	MemoryPolicy string `json:"memory_policy,omitempty"`
	// What a command nobody has seen run is promised: any, one of a light
	// family, one of a heavy one.
	UnknownMemMB int `json:"unknown_mem_mb,omitempty"`
	LightMemMB   int `json:"light_mem_mb,omitempty"`
	HeavyMemMB   int `json:"heavy_mem_mb,omitempty"`
	// NativeLimitMB is the least memory at which a native macOS or Windows
	// job is stopped, however little it was promised.
	NativeLimitMB int `json:"native_limit_mb,omitempty"`
	// SafetyMemMB is the least memory jobs leave free on a computer.
	SafetyMemMB int `json:"safety_mem_mb,omitempty"`
	// Programs that count in a family beside the ones Takt knows, by name
	// ("terraform") or name and subcommand ("npm run lint").
	LightFamilies []string `json:"light_families,omitempty"`
	HeavyFamilies []string `json:"heavy_families,omitempty"`
}

// MemorySettingsChange changes them: sizes like 32G, families separated by
// commas. A nil one stays, an empty one goes back to Takt's own.
type MemorySettingsChange struct {
	MemoryPolicy  *string `json:"memory_policy,omitempty"`
	UnknownMem    *string `json:"unknown_mem,omitempty"`
	LightMem      *string `json:"light_mem,omitempty"`
	HeavyMem      *string `json:"heavy_mem,omitempty"`
	NativeLimit   *string `json:"native_limit,omitempty"`
	SafetyMem     *string `json:"safety_mem,omitempty"`
	LightFamilies *string `json:"light_families,omitempty"`
	HeavyFamilies *string `json:"heavy_families,omitempty"`
}

// What the held policy promises when the fleet sets nothing.
const (
	DefaultUnknownMemMB = 32 * 1024
	DefaultLightMemMB   = 4 * 1024
	DefaultHeavyMemMB   = 32 * 1024
)

const (
	memoryPolicyKey  = store.MemoryPolicyKey
	unknownMemKey    = "unknown_mem_mb"
	lightMemKey      = "light_mem_mb"
	heavyMemKey      = "heavy_mem_mb"
	nativeLimitKey   = "native_limit_mb"
	lightFamiliesKey = "light_families"
	heavyFamiliesKey = "heavy_families"
)

func (c *Coordinator) memorySettings() (MemorySettings, error) {
	var s MemorySettings
	var failed error
	read := func(key string) string {
		v, err := c.store.FleetSetting(key)
		if err != nil && failed == nil {
			failed = err
		}
		return v
	}
	mb := func(key string) int {
		n, _ := strconv.Atoi(read(key))
		return n
	}
	s.MemoryPolicy = read(memoryPolicyKey)
	s.UnknownMemMB, s.LightMemMB, s.HeavyMemMB = mb(unknownMemKey), mb(lightMemKey), mb(heavyMemKey)
	s.NativeLimitMB, s.SafetyMemMB = mb(nativeLimitKey), mb(store.SafetyMemKey)
	s.LightFamilies, s.HeavyFamilies = families(read(lightFamiliesKey)), families(read(heavyFamiliesKey))
	return s, failed
}

// check puts the changes into set, by key, as they are stored.
func (ch MemorySettingsChange) check(set map[string]string) error {
	if p := ch.MemoryPolicy; p != nil {
		if *p != "" && *p != MemoryMeasured && *p != MemoryHeld {
			return fmt.Errorf("memory policy %q: give %s or %s", *p, MemoryMeasured, MemoryHeld)
		}
		set[memoryPolicyKey] = *p
	}
	for _, size := range []struct {
		key string
		v   *string
	}{{unknownMemKey, ch.UnknownMem}, {lightMemKey, ch.LightMem}, {heavyMemKey, ch.HeavyMem}, {nativeLimitKey, ch.NativeLimit}, {store.SafetyMemKey, ch.SafetyMem}} {
		if size.v == nil {
			continue
		}
		if set[size.key] = ""; *size.v == "" {
			continue
		}
		mb, ok := config.ParseMemMB(*size.v)
		if !ok || mb <= 0 {
			return fmt.Errorf("%q: give a size like 512M or 4G", *size.v)
		}
		set[size.key] = strconv.Itoa(mb)
	}
	if ch.LightFamilies != nil {
		set[lightFamiliesKey] = strings.Join(families(*ch.LightFamilies), ",")
	}
	if ch.HeavyFamilies != nil {
		set[heavyFamiliesKey] = strings.Join(families(*ch.HeavyFamilies), ",")
	}
	return nil
}

func families(list string) []string {
	var out []string
	for _, f := range strings.Split(list, ",") {
		if f = strings.ToLower(strings.Join(strings.Fields(f), " ")); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// memoryPolicy is the settings the scheduler goes by now, Takt's own where
// none is set. While they can't be read, the last ones hold: jobs were
// promised memory by them.
func (c *Coordinator) memoryPolicy() MemorySettings {
	s, err := c.memorySettings()
	c.memPolicyMu.Lock()
	defer c.memPolicyMu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "takt: can't read the memory settings, so the last ones hold: %v\n", err)
		return c.memPolicy
	}
	for _, d := range []struct {
		mb  *int
		own int
	}{{&s.UnknownMemMB, DefaultUnknownMemMB}, {&s.LightMemMB, DefaultLightMemMB}, {&s.HeavyMemMB, DefaultHeavyMemMB}} {
		if *d.mb <= 0 {
			*d.mb = d.own
		}
	}
	c.memPolicy = s
	return s
}

func (s MemorySettings) held() bool { return s.MemoryPolicy == MemoryHeld }

// slotMemMB is Snapshot.SlotMemMB.
func (s MemorySettings) slotMemMB() int {
	if !s.held() {
		return 0
	}
	return s.UnknownMemMB
}
