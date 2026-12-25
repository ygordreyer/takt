package worker

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/selfupdate"
)

// A standalone worker runs in the foreground, as the person who started
// it, from one folder: it installs no service, asks for no administrator,
// sets nothing up on the machine (no VM, no systemd slice, no agent skill)
// and never changes its own program. Deleting the folder removes it.

// runStandalone is `takt worker standalone`. The first run joins with the
// values of a join line; later ones need only the folder.
func runStandalone(args []string) int {
	fs := flag.NewFlagSet("standalone", flag.ContinueOnError)
	dir := fs.String("dir", "", "The folder that holds everything this worker keeps")
	url := fs.String("url", "", "Coordinator URL, e.g. https://workstation.local:7743")
	urls := fs.String("urls", "", "Every address the coordinator answers at, comma-separated, best first")
	token := fs.String("token", "", "Join token from takt join-command")
	tokenFile := fs.String("token-file", "", "Read the join token from this file, and remove the file")
	pin := fs.String("pin", "", "Coordinator key pin, sha256//…")
	name := fs.String("name", defaultMachineName(), "This machine's name in Takt")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	say := func(err error) int {
		fmt.Fprintln(os.Stderr, "takt worker standalone:", err)
		return 1
	}
	if *dir == "" || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: takt worker standalone --dir FOLDER [--url URL --pin PIN --token-file FILE [--urls URLS] [--name NAME]]")
		return 2
	}
	if err := paths.UseStandalone(*dir); err != nil {
		return say(err)
	}
	// Nothing would start the new build: this process is all there is.
	_ = os.Setenv(selfupdate.OffEnv, "1")
	if code, ran := runWithoutWindow(append([]string{"worker", "standalone"}, args...)); ran {
		return code
	}
	unlock, ok := filelock.TryLock(filepath.Join(paths.Standalone(), "worker.lock"))
	if !ok {
		return say(fmt.Errorf("another worker already runs from %s", paths.Standalone()))
	}
	defer unlock()

	_, statErr := os.Stat(linkConfigPath())
	joined := statErr == nil
	if *tokenFile != "" {
		tok, err := ReadTokenFile(*tokenFile)
		if err != nil && !(joined && missing(*tokenFile)) { // the first run read and removed it
			return say(err)
		}
		*token = tok
	}
	switch {
	case *url != "" && *token != "" && *pin != "":
		cfg := link.WorkerConfig{URL: *url, URLs: workerURLs(*url, *urls), Token: *token, Pin: *pin, Name: *name}
		cfg.Previous = previousCredential(linkConfigPath(), cfg)
		_ = os.Remove(linkConfigPath() + ".next") // an earlier join's half-stored credential is not this one's
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return say(err)
		}
		if err := os.WriteFile(linkConfigPath(), data, 0o600); err != nil {
			return say(err)
		}
	case !joined:
		return say(errors.New("the first run joins: give it --url, --pin and --token-file (or --token) from the line takt join-command prints"))
	}
	fmt.Fprintf(os.Stderr, "takt worker: standalone, takt %s, everything in %s\n", model.BuildVersion, paths.Standalone())
	return runServe()
}

func missing(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// workerURLs are the addresses a join line gives: urls, with url among them.
func workerURLs(url, urls string) []string {
	var out []string
	for _, u := range strings.Split(urls, ",") {
		if u = strings.TrimSpace(u); u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	if len(out) > 0 && !slices.Contains(out, url) {
		out = append([]string{url}, out...)
	}
	return out
}
