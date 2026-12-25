package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// AptSources is the apt source the install script adds for Takt's
// repository: apt refreshes it alone, so an update doesn't wait for every
// other repository on the machine. Without it, apt refreshes them all.
var AptSources = "/etc/apt/sources.list.d/plenty.sources"

// Offered asks o's package manager which versions of takt it offers,
// refreshing what it knows first where that touches nothing else: apt's
// lists (Takt's source alone when it is there), dnf's metadata, Homebrew's
// formulae, pacman's copy of Takt's own repositories (refreshPacman).
func Offered(ctx context.Context, o Owner, r Runner) ([]string, error) {
	switch o.Manager {
	case Apt:
		args := []string{"update", "-qq"}
		if _, err := os.Stat(AptSources); err == nil {
			args = append(args, "-o", "Dir::Etc::sourcelist="+AptSources, "-o", "Dir::Etc::sourceparts=-", "-o", "APT::Get::List-Cleanup=0")
		}
		// A failed refresh still leaves what apt knew: ask that.
		_, refreshErr := r.Output(ctx, []string{"DEBIAN_FRONTEND=noninteractive"}, "apt-get", args...)
		out, err := r.Output(ctx, nil, "apt-cache", "madison", o.Package)
		if err != nil {
			return nil, errors.Join(refreshErr, err)
		}
		return parseMadison(out), nil
	case Dnf:
		// The trailing space separates the versions for dnf 5, which ends no
		// line by itself; dnf 4 puts each on its own line.
		out, err := r.Output(ctx, nil, "dnf", "repoquery", "--refresh", "--available", "--quiet", "--queryformat", "%{version}-%{release} ", o.Package)
		if err != nil {
			return nil, err
		}
		return strings.Fields(out), nil
	case Zypper:
		// Takt's repository alone, under the alias the install script gives
		// it; all of them where it has another.
		_, refreshErr := r.Output(ctx, nil, "zypper", "--non-interactive", "refresh", ZypperRepo)
		if refreshErr != nil {
			_, refreshErr = r.Output(ctx, nil, "zypper", "--non-interactive", "refresh")
		}
		out, err := r.Output(ctx, nil, "zypper", "--non-interactive", "--xmlout", "search", "-s", "--match-exact", o.Package)
		if err != nil {
			return nil, errors.Join(refreshErr, err)
		}
		return parseZypperSearch(out, o.Package), nil
	case Pacman:
		// A failed refresh still leaves what pacman knew: ask that.
		refreshErr := refreshPacman(ctx, r)
		out, err := r.Output(ctx, nil, "pacman", "-Si", o.Package)
		if err != nil {
			return nil, errors.Join(refreshErr, err)
		}
		return parsePacmanInfo(out), nil
	case Homebrew:
		v, err := brewStable(ctx, r)
		if err != nil {
			return nil, err
		}
		return []string{v}, nil
	}
	return nil, fmt.Errorf("no package manager owns %s", o.Path)
}

// PacmanRepos are the names the install script gives Takt's repositories in
// pacman.conf: the beta one, which has the pre-releases, and the stable one.
var PacmanRepos = []string{"plenty-beta", "plenty"}

// pacmanConfig makes the file refreshPacman hands pacman, and removes it.
// A test puts it where it can read it.
var pacmanConfig = func(data string) (path string, remove func(), err error) {
	f, err := os.CreateTemp("", "takt-pacman-*.conf")
	if err != nil {
		return "", nil, err
	}
	_, err = f.WriteString(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

// refreshPacman refreshes pacman's copy of Takt's own repositories and of
// nothing else, as the install script does: core and extra stay as the last
// full upgrade left them, since refreshing those without upgrading is a
// partial upgrade, which Arch doesn't support. Takt's repositories hold
// programs that share no library with the system, so their copy alone can
// move.
//
// pacman reads a configuration made from its own: its [options] and the
// repositories' sections exactly as pacman-conf resolves them, so the
// servers, the keyring and every signature rule are the machine's. A
// repository whose packages pacman would install unsigned is left alone:
// Takt brings itself up to date only from one it checks signatures for.
func refreshPacman(ctx context.Context, r Runner) error {
	listed, err := r.Output(ctx, nil, "pacman-conf", "--repo-list")
	if err != nil {
		return err
	}
	var sections []string
	for _, repo := range PacmanRepos {
		if !slices.Contains(strings.Fields(listed), repo) {
			continue
		}
		section, err := r.Output(ctx, nil, "pacman-conf", "--repo", repo)
		if err != nil {
			return err
		}
		if !signedPacmanRepo(section) {
			continue
		}
		sections = append(sections, "["+repo+"]\n"+strings.TrimSpace(section)+"\n")
	}
	if len(sections) == 0 {
		return nil
	}
	all, err := r.Output(ctx, nil, "pacman-conf")
	if err != nil {
		return err
	}
	path, remove, err := pacmanConfig(pacmanOptions(all) + strings.Join(sections, ""))
	if err != nil {
		return err
	}
	defer remove()
	_, err = r.Output(ctx, nil, "pacman", "-Sy", "--noconfirm", "--config", path)
	return err
}

// signedPacmanRepo says whether pacman installs only signed packages from
// the repository whose resolved section this is, by a key it trusts fully:
// SigLevel = Required, which the install script sets.
func signedPacmanRepo(section string) bool {
	var required, trusted bool
	for _, line := range strings.Split(section, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "SigLevel" {
			continue
		}
		switch strings.TrimSpace(v) {
		case "PackageRequired":
			required = true
		case "PackageTrustedOnly":
			trusted = true
		case "PackageOptional", "PackageNever", "PackageTrustAll":
			return false
		}
	}
	return required && trusted
}

// pacmanOptions is the [options] section of pacman-conf's answer.
func pacmanOptions(all string) string {
	var b strings.Builder
	keep := false
	for _, line := range strings.Split(all, "\n") {
		if strings.HasPrefix(line, "[") {
			keep = strings.TrimSpace(line) == "[options]"
		}
		if keep {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// brewStable is the version Homebrew's takt formula installs, after a
// refresh of its formulae when the first answer may be stale.
func brewStable(ctx context.Context, r Runner) (string, error) {
	read := func() (string, error) {
		out, err := r.Output(ctx, []string{"HOMEBREW_NO_AUTO_UPDATE=1"}, "brew", "info", "--json=v2", "takt")
		if err != nil {
			return "", err
		}
		var info struct {
			Formulae []struct {
				Versions struct {
					Stable string `json:"stable"`
				} `json:"versions"`
			} `json:"formulae"`
		}
		if err := json.Unmarshal([]byte(out), &info); err != nil || len(info.Formulae) == 0 {
			return "", fmt.Errorf("brew info takt: no formula in its answer")
		}
		return info.Formulae[0].Versions.Stable, nil
	}
	// A failed refresh leaves what Homebrew knew already, which may do.
	_, _ = r.Output(ctx, []string{"HOMEBREW_NO_ENV_HINTS=1"}, "brew", "update", "--quiet")
	return read()
}

// parseMadison reads apt-cache madison's lines: "takt | 0.2.0 | URL ...".
func parseMadison(out string) []string {
	var vs []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "|")
		if len(f) >= 3 {
			if v := strings.TrimSpace(f[1]); v != "" {
				vs = append(vs, v)
			}
		}
	}
	return vs
}

// ZypperRepo is the alias the install script gives Takt's repository in
// zypper.
var ZypperRepo = "plenty"

// zypperSolvable is one line of zypper's XML search results: a package and
// its version-release ("edition"), with an epoch when it has one.
var zypperSolvable = regexp.MustCompile(`<solvable\b[^>]*>`)

var zypperAttr = regexp.MustCompile(`(\w+)="([^"]*)"`)

// parseZypperSearch reads zypper --xmlout search -s's solvables named name,
// each version once, as zypper spells it (0.2.0-1).
func parseZypperSearch(out, name string) []string {
	var vs []string
	seen := map[string]bool{}
	for _, s := range zypperSolvable.FindAllString(out, -1) {
		a := map[string]string{}
		for _, m := range zypperAttr.FindAllStringSubmatch(s, -1) {
			a[m[1]] = m[2]
		}
		if a["name"] != name || (a["kind"] != "" && a["kind"] != "package") || a["edition"] == "" || seen[a["edition"]] {
			continue
		}
		seen[a["edition"]] = true
		vs = append(vs, a["edition"])
	}
	return vs
}

// parsePacmanInfo reads pacman -Si's "Version : 0.2.0-1" lines, one per
// repository that has the package.
func parsePacmanInfo(out string) []string {
	var vs []string
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == "Version" {
			vs = append(vs, strings.TrimSpace(v))
		}
	}
	return vs
}

// Apply has o's package manager install want in place of current, where
// this process may run it: it asks what the package manager offers, decides
// (Decide), and runs the steps. The result says what happened, for the
// worker's log, takt status and takt doctor.
func Apply(ctx context.Context, o Owner, current, want string, r Runner) Result {
	res := Result{Want: want, At: time.Now().UTC()}
	if Off() {
		res.Detail, res.Fix = OffNote(current, want)
		return res
	}
	f := Facts{Current: current, Want: want, Owner: o, CanRun: true}
	p := Decide(f)
	if p.Action == Query {
		offered, err := Offered(ctx, o, r)
		if err != nil {
			res.Detail = fmt.Sprintf("couldn't ask %s which versions of takt it offers: %v", managerName(o.Manager), err)
			res.Fix = manualFix(o.Manager, current, want)
			return res
		}
		f.Asked, f.Offered = true, offered
		p = Decide(f)
	}
	switch p.Action {
	case Stay:
		res.OK = true
		res.Detail = "takt " + want + " is installed already"
		return res
	case Blocked:
		res.Detail, res.Fix = p.Detail, p.Fix
		return res
	case Install:
	default:
		res.Detail = "nothing in this build updates it this way"
		return res
	}
	for _, step := range p.Steps {
		if _, err := r.Output(ctx, p.Env, step[0], step[1:]...); err != nil {
			res.Detail = fmt.Sprintf("%s failed: %v", strings.Join(step, " "), err)
			res.Fix = manualFix(o.Manager, current, want)
			return res
		}
	}
	res.OK = true
	res.Detail = fmt.Sprintf("%s installed takt %s", managerName(o.Manager), want)
	return res
}
