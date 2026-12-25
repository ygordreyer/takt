package coord

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/selfupdate"
)

// A coordinator installed from a release has its own build only, and a
// machine of another kind joining it (a Mac joining a Linux coordinator)
// needs its own. The coordinator fetches that build from the release of
// its own version, once, checks it against the release's checksums, and
// keeps it in BinDir, where it serves it from then on, to the join line and
// to updates. A development build has no release, and says where to put
// the build instead.

// releaseBase is where the release of version is (selfupdate.ReleaseBase).
func releaseBase(version string) string { return selfupdate.ReleaseBase(version) }

var releaseFetches sync.Mutex

// releaseClient fetches release files; tests replace it.
var releaseClient = &http.Client{Timeout: 3 * time.Minute}

// fetchReleaseBuild puts file, a name binaryName matches, in BinDir from
// this coordinator's release, and returns its path.
func fetchReleaseBuild(ctx context.Context, file string) (string, error) {
	version := model.BuildVersion
	if selfupdate.Off() {
		return "", selfupdate.ErrOff
	}
	if !selfupdate.IsRelease(version) {
		return "", fmt.Errorf("this coordinator is a development build (%s), with no release to fetch it from", version)
	}
	m := binaryName.FindStringSubmatch(file)
	if m == nil {
		return "", fmt.Errorf("no such build: %s", file)
	}
	goos, arch, member, ext := m[1], m[2], "takt", "tar.gz"
	if goos == "" {
		goos, arch, member, ext = "windows", m[4], "takt.exe", "zip"
		if m[3] != "" {
			member = "takt-worker.exe"
		}
	}
	releaseFetches.Lock()
	defer releaseFetches.Unlock()
	dst := filepath.Join(BinDir(), file)
	if _, err := os.Stat(dst); err == nil {
		return dst, nil // another request fetched it meanwhile
	}
	base := releaseBase(version)
	archive := fmt.Sprintf("takt_%s_%s_%s.%s", version, goos, arch, ext)
	data, err := releaseGet(ctx, base+"/"+archive, 300<<20)
	if err != nil {
		return "", err
	}
	sums, err := releaseGet(ctx, base+"/checksums.txt", 1<<20)
	if err != nil {
		return "", err
	}
	if err := selfupdate.CheckSum(sums, archive, data); err != nil {
		return "", err
	}
	bin, err := selfupdate.ExtractMember(data, archive, member)
	if err != nil {
		return "", fmt.Errorf("%s: %w", archive, err)
	}
	if err := os.MkdirAll(BinDir(), 0o755); err != nil {
		return "", err
	}
	tmp := dst + ".download"
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	fmt.Fprintf(os.Stderr, "takt: fetched %s from %s for the machines that join\n", file, base)
	return dst, nil
}

func releaseGet(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := releaseClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// buildsVersionFile names the version of the builds in BinDir. The deploy
// writes it beside the builds it puts there; the coordinator writes its
// own when it empties the folder.
const buildsVersionFile = "VERSION"

// servedBuilds are the builds the coordinator serves from BinDir.
var servedBuilds = []string{
	"takt-linux-amd64", "takt-linux-arm64", "takt-darwin-amd64", "takt-darwin-arm64",
	"takt-windows-amd64.exe", "takt-windows-arm64.exe",
	"takt-worker-windows-amd64.exe", "takt-worker-windows-arm64.exe",
}

// dropStaleBuilds empties BinDir of builds from another version than this
// coordinator's, as when a package or the installer replaced a coordinator
// a deploy had put builds beside: a worker that updated to them would find
// itself still on another version and update again, for ever. With them
// gone, the coordinator serves its own build, or its release's (on
// demand), or says where to put the build. It returns the builds dropped.
func dropStaleBuilds() []string {
	dir := BinDir()
	stamp := filepath.Join(dir, buildsVersionFile)
	if b, err := os.ReadFile(stamp); err == nil && strings.TrimSpace(string(b)) == model.BuildVersion {
		return nil
	}
	var dropped []string
	for _, f := range servedBuilds {
		if os.Remove(filepath.Join(dir, f)) == nil {
			dropped = append(dropped, f)
		}
	}
	if _, err := os.Stat(dir); err == nil {
		_ = os.WriteFile(stamp, []byte(model.BuildVersion+"\n"), 0o664)
	}
	if len(dropped) > 0 {
		fmt.Fprintf(os.Stderr, "takt: dropped builds from another version than this coordinator's (%s): %s\n", model.BuildVersion, strings.Join(dropped, ", "))
	}
	return dropped
}
