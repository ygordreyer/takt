package worker

import (
	"os"
	"path"
	"slices"
	"strings"
	"unicode"

	"takt.now/takt/internal/paths"
)

// A job on this machine itself starts from a small known environment, not
// from the worker's: whoever started the worker, a person's shell or a
// service, may have had passwords in theirs. On top come the variables the
// job brings and those the machine's owner names in JobEnvEnv.

// JobEnvEnv, in the worker's environment, names variables of the worker's
// that its jobs get too, separated by spaces or commas; "*" stands for any
// text (JAVA_HOME ANDROID_*).
const JobEnvEnv = "TAKT_JOB_ENV"

// basicEnv is what a job gets of the worker's environment by itself: who
// and where it is, its language, and what the system's own programs need.
var basicEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TEMP", "TMP",
	"LANG", "LANGUAGE", "LC_*", "TZ", "TERM", "__CF_USER_TEXT_ENCODING",
	"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_DIRS", "XDG_DATA_DIRS",
	"DBUS_SESSION_BUS_ADDRESS", // systemd-run finds the user's bus by it
	"DOCKER_HOST", "SSL_CERT_FILE", "SSL_CERT_DIR", "NIX_SSL_CERT_FILE", "NIX_PATH", "NIX_PROFILES", "LOCALE_ARCHIVE",
}

// basicWindowsEnv is what Windows sets for every process, besides.
var basicWindowsEnv = []string{
	"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "PSModulePath", "OS", "DriverData",
	"USERPROFILE", "USERNAME", "USERDOMAIN", "USERDOMAIN_ROAMINGPROFILE", "COMPUTERNAME", "HOMEDRIVE", "HOMEPATH",
	"APPDATA", "LOCALAPPDATA", "ProgramData", "ALLUSERSPROFILE", "PUBLIC",
	"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "CommonProgramFiles", "CommonProgramFiles(x86)", "CommonProgramW6432",
	"NUMBER_OF_PROCESSORS", "PROCESSOR_*",
}

// ownerEnvNames are the names in JobEnvEnv. Takt's own variables are never
// among them, whatever it says: they can hold its secrets.
func ownerEnvNames() []string {
	names := strings.FieldsFunc(os.Getenv(JobEnvEnv), func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	return slices.DeleteFunc(names, isTaktEnv)
}

func isTaktEnv(name string) bool {
	return len(name) >= 5 && strings.EqualFold(name[:5], "TAKT_")
}

// ownerEnv is JobEnvEnv and the names of the variables it picks from this
// process's environment, for a runner that doesn't inherit them. Only the
// names: they go on a command line, which others can read.
func ownerEnv() []string {
	names := ownerEnvNames()
	if len(names) == 0 {
		return nil
	}
	out := []string{JobEnvEnv}
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !isTaktEnv(name) && envNamed(names, name) {
			out = append(out, name)
		}
	}
	return out
}

// jobBaseEnv is the part of env, the worker's environment, that a job on
// this machine itself starts from.
func jobBaseEnv(env []string) []string {
	names := slices.Concat(basicEnv, systemEnvNames(), ownerEnvNames())
	out := make([]string, 0, 32)
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); !isTaktEnv(name) && envNamed(names, name) {
			out = append(out, kv)
		}
	}
	return append(out, paths.Overrides()...) // where Takt's folders are, for a takt the job itself runs
}

// envNamed says whether name is one of names, which may hold "*".
func envNamed(names []string, name string) bool {
	return name != "" && slices.ContainsFunc(names, func(n string) bool {
		if sameEnvName(n, name) {
			return true
		}
		ok, err := path.Match(envFold(n), envFold(name))
		return err == nil && ok && strings.Contains(n, "*")
	})
}
