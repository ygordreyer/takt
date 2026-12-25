package paths

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

// System is a machine-level install: Takt's services run as an account of
// their own (Account) from the OS's service manager, start at boot with no
// one logged in, and keep their files in system directories. The people who
// use the machine (Users) reach the coordinator over its socket and run
// --here jobs as themselves.
//
// The installer writes it to SystemMarker(); every Takt process on the
// machine, the services and the people's CLI alike, reads it, so they agree
// on where the state, the cache and the socket are. Without it Takt runs per
// user, as before.
type System struct {
	Account string   `json:"account"`         // the services' account: takt
	Home    string   `json:"home"`            // its home: Tart, slices and libvirt's session live there
	State   string   `json:"state"`           // the state directory
	Cache   string   `json:"cache"`           // the cache directory
	Bin     string   `json:"bin"`             // the account's own folder of Takt's programs (self-update replaces them)
	Run     string   `json:"run,omitempty"`   // where the coordinator's socket is, when not in State (Windows)
	Users   []string `json:"users,omitempty"` // the people who use Takt here (--here jobs run as them)
	// Packaged is the program a package manager installed, /usr/bin/takt,
	// when the services run it (Linux): the package manager updates it,
	// and Bin holds no copy.
	Packaged string `json:"packaged,omitempty"`
}

// ServiceDocs is the page Takt's services point to (systemd's
// Documentation=, the launchd and Windows services' descriptions): what
// the coordinator and the workers are, and how they fit together.
const ServiceDocs = "https://takt.now/how-it-works/"

// Program is the takt people run on this install: the package's program,
// the link on the PATH (/usr/local/bin/takt), or takt.exe in the programs
// folder on Windows.
func (s System) Program() string {
	if s.Packaged != "" {
		return s.Packaged
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(s.Bin, "takt.exe")
	}
	return "/usr/local/bin/takt"
}

// ServiceProgram is the program the services run: the package's, or the
// account's own copy in Bin.
func (s System) ServiceProgram() string {
	if s.Packaged != "" {
		return s.Packaged
	}
	return filepath.Join(s.Bin, "takt")
}

// SystemLayout is where a system install keeps everything on goos.
//
//	         home / state                     cache                 programs
//	Linux    /var/lib/takt, .../state         /var/cache/takt       /usr/local/lib/takt
//	macOS    /var/db/takt, .../state          /Library/Caches/takt  /usr/local/lib/takt
//	Windows  %ProgramData%\takt\state         ...\cache             ...\bin   (socket in ...\run)
//
// The programs folder belongs to the account, so the worker updates itself
// with an atomic rename (Unix) or a new versioned build (Windows); the
// command people run (/usr/local/bin/takt, or the folder on the system PATH)
// points into it.
func SystemLayout(goos string) System {
	s := System{Account: "takt"}
	switch goos {
	case "windows":
		root := filepath.Join(programData(), "takt")
		s.Home = root
		s.State = filepath.Join(root, "state")
		s.Cache = filepath.Join(root, "cache")
		s.Bin = filepath.Join(root, "bin")
		s.Run = filepath.Join(root, "run")
	case "darwin":
		s.Home = "/var/db/takt"
		s.State = "/var/db/takt/state"
		s.Cache = "/Library/Caches/takt"
		s.Bin = "/usr/local/lib/takt"
	default:
		s.Home = "/var/lib/takt"
		s.State = "/var/lib/takt/state"
		s.Cache = "/var/cache/takt"
		s.Bin = "/usr/local/lib/takt"
	}
	return s
}

func programData() string {
	if d := os.Getenv("ProgramData"); d != "" {
		return d
	}
	return `C:\ProgramData`
}

// SystemMarker is where a system install describes itself.
//
// TAKT_SYSTEM_MARKER names another file ("none": no system install, for
// tests and the processes they start, which must never use the machine's
// real install). Under go test it is "none" unless a test sets it.
func SystemMarker() string {
	if v := os.Getenv(systemMarkerEnv); v != "" {
		if v == "none" {
			return filepath.Join(os.TempDir(), "takt-no-system-install", "system.json")
		}
		return v
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(programData(), "takt", "system.json")
	}
	return "/etc/takt/system.json"
}

// systemMarkerEnv overrides SystemMarker.
const systemMarkerEnv = "TAKT_SYSTEM_MARKER"

func init() {
	// A test binary, and every takt it starts (they inherit this), never
	// reads the machine's real system install: its paths are the machine's
	// live Takt's.
	if testing.Testing() && os.Getenv(systemMarkerEnv) == "" {
		IgnoreSystemInstall()
	}
}

// IgnoreSystemInstall makes this process, and those it starts, see no
// system install (tests' TestMain call it too, to say so).
func IgnoreSystemInstall() {
	os.Setenv(systemMarkerEnv, "none")
	ReloadSystem()
}

var (
	sysOnce sync.Once
	sysVal  System
	sysOK   bool
)

// SystemInstall is this machine's system install, when it has one.
func SystemInstall() (System, bool) {
	sysOnce.Do(func() {
		// A job VM's one-job worker (and what it runs) keeps its own files,
		// whatever a job installs on its VM.
		// A standalone worker keeps its own too.
		if os.Getenv("TAKT_EPHEMERAL_WORKER") != "" || Standalone() != "" {
			return
		}
		sysVal, sysOK = readSystem(SystemMarker())
	})
	return sysVal, sysOK
}

func readSystem(path string) (System, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return System{}, false
	}
	var s System
	if json.Unmarshal(data, &s) != nil || s.State == "" || s.Cache == "" || s.Account == "" {
		return System{}, false
	}
	return s, true
}

// WriteSystem writes the marker (the installer, as an administrator).
func WriteSystem(s System) error {
	path := SystemMarker()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(s, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ReloadSystem()
	return nil
}

// ReloadSystem makes the next SystemInstall read the marker again (the
// installer, which writes or removes it in the same process).
func ReloadSystem() {
	sysOnce = sync.Once{}
	sysVal, sysOK = System{}, false
}

// BuildsDir holds the takt builds the coordinator serves to workers (and
// the canary's staged ones), which the operator's deploy puts there. On a
// system install it is Takt's group's to write, so the people who run Takt
// deploy without a password.
func BuildsDir() string {
	if s, ok := SystemInstall(); ok {
		return filepath.Join(s.Home, "builds")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "takt", "bin")
}

// SocketDir is the folder of the coordinator's socket for stateDir: the
// system install's Run folder (Windows, where its state is the account's
// alone), else stateDir itself.
func SocketDir(stateDir string) string {
	if s, ok := SystemInstall(); ok && s.Run != "" && filepath.Clean(stateDir) == filepath.Clean(s.State) {
		return s.Run
	}
	return stateDir
}
