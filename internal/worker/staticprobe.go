package worker

import (
	"context"
	"os"
	"runtime"
	"slices"
	"sync"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/power"
)

// Features and the Docker engine take dozens of commands to find (docker
// info, tart list) and rarely change, so the worker keeps the last reading
// and the probe only measures live numbers. A reading StaticProbeTTL old is
// served while a new one is taken in the background: a heartbeat never
// waits for it.

// StaticProbeTTL is how old a static reading gets before it is taken again.
var StaticProbeTTL = time.Minute

type staticProbe struct {
	Features []string
	Docker   *model.DockerEngine
}

var static struct {
	sync.Mutex
	probe      staticProbe
	at         time.Time
	refreshing bool
}

// ownDocker is the Docker daemon this machine runs container jobs in, or
// nil. A Mac runs them only in Takt's Linux VM, so a Docker of its own
// (Colima, Docker Desktop, OrbStack) says nothing about the room they get.
func ownDocker(goos string, probe func() *model.DockerEngine) *model.DockerEngine {
	if goos == "darwin" {
		return nil
	}
	return probe()
}

func computeStaticProbe() staticProbe {
	features := probeFeatures()
	if runtime.GOOS != "darwin" || slices.Contains(features, "macos") {
		if err := ProbeMXC(context.Background()); err == nil {
			features = append(features, "mxc")
			if runtime.GOOS == "linux" {
				features = append(features, "linux-sandbox")
			}
		}
	}
	docker := ownDocker(runtime.GOOS, ProbeDocker)
	if docker == nil && linuxVMOn() && linuxVMAvailable() {
		// A Mac runs container jobs in its Linux VM, a Windows machine in its
		// WSL 2 distro, started on demand.
		docker = linuxVMDocker()
		features = append(features, "linux-vm")
		if runtime.GOOS == "windows" {
			features = append(slices.DeleteFunc(features, func(f string) bool { return f == "docker" }), "linux")
		}
	}
	if docker != nil {
		features = append(features, "docker")
	}
	if os.Getenv(JobWrapperEnv) != "" {
		features, docker = wrappedFeatures(features), nil
	}
	features = appendHostFeatures(features)
	return staticProbe{Features: features, Docker: docker}
}

// loadStaticProbe returns the last static reading, taking the first one
// inline and a stale one's successor in the background.
func loadStaticProbe() staticProbe {
	static.Lock()
	defer static.Unlock()
	if static.at.IsZero() {
		static.probe, static.at = computeStaticProbe(), time.Now()
		return static.probe
	}
	if time.Since(static.at) > StaticProbeTTL && !static.refreshing {
		static.refreshing = true
		go func() {
			p := computeStaticProbe()
			static.Lock()
			static.probe, static.at, static.refreshing = p, time.Now(), false
			static.Unlock()
		}()
	}
	return static.probe
}

// expireStaticProbe makes the next probe take a new static reading, when
// something it reports has just changed (Docker came up).
func expireStaticProbe() {
	static.Lock()
	if !static.at.IsZero() {
		static.at = time.Now().Add(-StaticProbeTTL - time.Second)
	}
	static.Unlock()
}

// recheckSetup forgets what this machine was missing (git, Docker, buildx)
// and, on Linux when it had no Docker, takes a new static reading now:
// someone has just installed what takt doctor asked for, and "check
// again" (takt doctor, the dashboard) must see it at once.
func recheckSetup() {
	forgetReadiness()
	static.Lock()
	defer static.Unlock()
	if runtime.GOOS == "linux" && !static.at.IsZero() && static.probe.Docker == nil && !static.refreshing {
		static.probe, static.at = computeStaticProbe(), time.Now()
	}
}

// Power settings change under a running worker: someone installs the polkit
// rule or turns Wake-on-LAN on, and Takt must see it without a restart. So
// power is read apart from the static probe, again whenever its reading is
// older than PowerProbeTTL (a few quick commands), and at once when the
// coordinator asks to check again.

// PowerProbeTTL is how long a power reading is reused.
var PowerProbeTTL = 2 * time.Minute

// detectPower is power.Detect; tests replace it.
var detectPower = power.Detect

var lastPower struct {
	sync.Mutex
	info *power.Info
	at   time.Time
}

// loadPower returns this machine's power settings: the last reading while
// it is fresh, else (or when fresh is set) a new one.
func loadPower(fresh bool) *power.Info {
	lastPower.Lock()
	defer lastPower.Unlock()
	if !fresh && lastPower.info != nil && time.Since(lastPower.at) < PowerProbeTTL {
		return lastPower.info
	}
	lastPower.info, lastPower.at = detectPower(), time.Now()
	return lastPower.info
}
