//go:build !windows

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"takt.now/takt/internal/gitship"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// The worker's side of the disk policy (disk.go): what it finds on this
// machine, and how it removes it.

// touchCache marks a cache directory as used now; writes deep inside it
// don't change its own time.
func touchCache(dir string) {
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
}

// buildCacheDir is where a project's build and package caches live: in
// Takt's cache directory, which TAKT_CACHE_DIR can put on a bigger disk.
func buildCacheDir(project string) string {
	return filepath.Join(cacheRoot(), "cache", project)
}

// imageUseMarker is the file a job touches when it runs in an image (by
// its short ID), since Docker keeps no last use of images.
func imageUseMarker(root, id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		id = id[:12]
	}
	return filepath.Join(root, "used", "images", id)
}

// markImageUsed records that a job runs in image now.
func markImageUsed(ctx context.Context, image string) {
	if id := imageID(ctx, image); id != "" && id != lowerName(image) {
		markUsed(imageUseMarker(cacheRoot(), id))
	}
}

// tartUseMarker is the file touched when a VM starts from a Tart image.
func tartUseMarker(root, ref string) string {
	return filepath.Join(root, "used", "tart", lowerName(ref))
}

// --- Disks ----------------------------------------------------------------

func checkoutRunnerAlive(dir, id string, attempt int) bool {
	return isDetachedRunnerAlive(dir, id, attempt)
}

// statDisk is the free and total bytes of the disk path is on, and that
// disk's device number.
func statDisk(path string) (free, size uint64, dev string, ok bool) {
	var s syscall.Stat_t
	if syscall.Stat(path, &s) != nil {
		return 0, 0, "", false
	}
	free, size, ok = paths.DiskSpace(path)
	return free, size, strconv.FormatUint(uint64(s.Dev), 10), ok
}

func entryBytes(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Blocks) * 512
	}
	return 0
}

// --- Docker ---------------------------------------------------------------

type dockerCLI struct{}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// goneRe matches what Docker says of an object it doesn't have.
var goneRe = regexp.MustCompile(`(?i)\bno such (container|image|volume|object)\b`)

// onlyGone says whether all docker printed is that objects are gone.
func onlyGone(stderr string) bool {
	gone := false
	for _, line := range strings.Split(stderr, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !goneRe.MatchString(line) {
			return false
		}
		gone = true
	}
	return gone
}

// inspectAll runs `docker <kind> inspect` on every id and decodes each
// line; it fails when any of them can't be read. One Docker says is gone is
// left out: it went since it was listed, or it is what a Docker stopped
// halfway through a removal left behind, which it lists for good and can't
// inspect. Failing for those would stop every later cleanup too.
func inspectAll(ctx context.Context, kind string, ids []string, each func([]byte) error) error {
	if len(ids) == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, dockerBin(), append([]string{kind, "inspect", "--format", "{{json .}}"}, ids...)...)
	cmd.Env = dockerEnv()
	var stderr bytes.Buffer // whole: docker() keeps only its end
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && (ctx.Err() != nil || !onlyGone(stderr.String())) {
		return fmt.Errorf("docker %s inspect: %v: %s", kind, err, lastLines(stderr.String(), 1))
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if err := each([]byte(line)); err != nil {
			return err
		}
	}
	return nil
}

func uniqueFields(s string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range strings.Fields(s) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

func (dockerCLI) Images(ctx context.Context) ([]dImage, error) {
	ids, err := docker(ctx, "image", "ls", "-aq", "--no-trunc")
	if err != nil {
		return nil, err
	}
	var out []dImage
	err = inspectAll(ctx, "image", uniqueFields(ids), func(line []byte) error {
		var raw struct {
			ID       string   `json:"Id"`
			RepoTags []string `json:"RepoTags"`
			Created  string   `json:"Created"`
			Config   struct {
				Labels map[string]string `json:"Labels"`
			} `json:"Config"`
			Metadata struct {
				LastTagTime string `json:"LastTagTime"`
			} `json:"Metadata"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			return err
		}
		out = append(out, dImage{ID: raw.ID, Tags: raw.RepoTags, Labels: raw.Config.Labels, Created: parseTime(raw.Created), LastTag: parseTime(raw.Metadata.LastTagTime)})
		return nil
	})
	return out, err
}

func (dockerCLI) Containers(ctx context.Context) ([]dContainer, error) {
	ids, err := docker(ctx, "ps", "-aq", "--no-trunc")
	if err != nil {
		return nil, err
	}
	var out []dContainer
	err = inspectAll(ctx, "container", uniqueFields(ids), func(line []byte) error {
		var raw struct {
			ID      string `json:"Id"`
			Created string `json:"Created"`
			Image   string `json:"Image"`
			State   struct {
				Status     string `json:"Status"`
				FinishedAt string `json:"FinishedAt"`
			} `json:"State"`
			Config struct {
				Labels map[string]string `json:"Labels"`
			} `json:"Config"`
			Mounts []struct {
				Type   string `json:"Type"`
				Name   string `json:"Name"`
				Source string `json:"Source"`
			} `json:"Mounts"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			return err
		}
		c := dContainer{ID: raw.ID, State: raw.State.Status, Labels: raw.Config.Labels, ImageID: raw.Image,
			Created: parseTime(raw.Created), Finished: parseTime(raw.State.FinishedAt)}
		for _, m := range raw.Mounts {
			if m.Type == "volume" && m.Name != "" {
				c.Volumes = append(c.Volumes, m.Name)
			} else if m.Source != "" {
				c.Binds = append(c.Binds, filepath.Clean(m.Source))
			}
		}
		out = append(out, c)
		return nil
	})
	return out, err
}

func (dockerCLI) Volumes(ctx context.Context) ([]dVolume, error) {
	names, err := docker(ctx, "volume", "ls", "-q")
	if err != nil {
		return nil, err
	}
	var out []dVolume
	err = inspectAll(ctx, "volume", uniqueFields(names), func(line []byte) error {
		var raw struct {
			Name      string            `json:"Name"`
			Labels    map[string]string `json:"Labels"`
			CreatedAt string            `json:"CreatedAt"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			return err
		}
		out = append(out, dVolume{Name: raw.Name, Labels: raw.Labels, Created: parseTime(raw.CreatedAt)})
		return nil
	})
	return out, err
}

func (dockerCLI) PruneBuildCache(ctx context.Context, olderThan time.Duration) error {
	_, err := docker(ctx, "builder", "prune", "-af", "--filter", "until="+olderThan.String())
	return err
}

func (dockerCLI) RemoveImage(ctx context.Context, ref string) error {
	_, err := docker(ctx, "image", "rm", ref) // a name only drops that name
	return err
}

func (dockerCLI) RemoveContainer(ctx context.Context, id string) error {
	_, err := docker(ctx, "rm", "-v", id)
	return err
}

func (dockerCLI) Networks(ctx context.Context) ([]dNetwork, error) {
	ids, err := docker(ctx, "network", "ls", "-q", "--no-trunc")
	if err != nil {
		return nil, err
	}
	var out []dNetwork
	err = inspectAll(ctx, "network", uniqueFields(ids), func(line []byte) error {
		var raw struct {
			ID         string                     `json:"Id"`
			Name       string                     `json:"Name"`
			Labels     map[string]string          `json:"Labels"`
			Created    string                     `json:"Created"`
			Containers map[string]json.RawMessage `json:"Containers"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			return err
		}
		out = append(out, dNetwork{ID: raw.ID, Name: raw.Name, Labels: raw.Labels, Created: parseTime(raw.Created), Used: len(raw.Containers) > 0})
		return nil
	})
	return out, err
}

func (dockerCLI) RemoveNetwork(ctx context.Context, id string) error {
	_, err := docker(ctx, "network", "rm", id)
	return err
}

func (dockerCLI) RemoveVolume(ctx context.Context, name string) error {
	_, err := docker(ctx, "volume", "rm", name)
	return err
}

func (dockerCLI) TaktBytes(ctx context.Context) uint64 {
	out, err := docker(ctx, "system", "df", "-v", "--format", "{{json .}}")
	if err != nil {
		return 0
	}
	return taktDockerBytes(out)
}

// taktDockerBytes reads `docker system df -v`: what the policy could free
// in Docker. That is the space only Takt's images take (layers shared with
// other images aren't freed), and Takt's volumes. The build cache is
// everyone's, so it doesn't count.
func taktDockerBytes(df string) uint64 {
	var raw struct {
		Images []struct {
			Repository, Tag, UniqueSize string
		}
		Volumes []struct {
			Name, Labels, Size string
		}
	}
	if json.Unmarshal([]byte(df), &raw) != nil {
		return 0
	}
	b := func(s string) uint64 { return uint64(parseDockerSize(s)) << 20 }
	var total uint64
	for _, im := range raw.Images {
		if isTaktImageRef(im.Repository + ":" + im.Tag) {
			total += b(im.UniqueSize)
		}
	}
	for _, v := range raw.Volumes {
		if isTaktVolume(dVolume{Name: v.Name, Labels: parseLabelList(v.Labels)}) {
			total += b(v.Size)
		}
	}
	return total
}

func parseLabelList(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

// --- What is Takt's ---------------------------------------------------------

var proxyRefRe = regexp.MustCompile(`^(127\.0\.0\.1|localhost|\[::1\]):[0-9]+/takt/`)

// splitRef splits an image reference into its repository and tag.
func splitRef(ref string) (repo, tag string) {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}

// isTaktImageRef says whether ref is a name Takt gave an image: a project's
// (takt/<project>:<hash>), a job user's (takt-user:<hash>), or the
// registry's name for one a pull or push left behind.
func isTaktImageRef(ref string) bool {
	repo, _ := splitRef(ref)
	return repo == "takt-user" || strings.HasPrefix(repo, "takt/") || proxyRefRe.MatchString(ref)
}

// isTaktContainer says whether c is a job's container or one of its sidecars.
func isTaktContainer(c dContainer) bool {
	if c.Labels["takt.job"] != "" {
		return true
	}
	_, ok := jobFromProject(c.Labels["com.docker.compose.project"])
	return ok
}

// isTaktVolume says whether v is one of Takt's volumes: a project cache or
// a sidecar's.
func isTaktVolume(v dVolume) bool {
	if _, ok := isImageVolumeCache(v); ok {
		return true
	}
	_, ok := jobFromProject(v.Labels["com.docker.compose.project"])
	return ok
}

// --- The steps --------------------------------------------------------------

// steps lists every kind of thing a pass may remove. The pass goes through
// all their items together, least recently used first, so their order
// here doesn't matter.
func (e *tidyEnv) steps() []tidyStep {
	steps := []tidyStep{{"checkouts", e.checkoutItems}, {"mirrors", e.mirrorItems},
		{"caches", e.cacheItems}, {"leftovers", e.leftoverItems}}
	if e.docker != nil {
		steps = append(steps,
			tidyStep{"images", e.imageItems},
			tidyStep{"containers", e.containerItems},
			tidyStep{"volumes", e.orphanVolumeItems},
			tidyStep{"networks", e.networkItems},
			tidyStep{"build cache", e.buildCacheItems})
	}
	if e.docker != nil && e.ownedVM {
		steps = append(steps, tidyStep{"other images", e.vmOtherImageItems}, tidyStep{"other volumes", e.vmOtherVolumeItems})
	}
	if e.vmImages != nil {
		steps = append(steps, tidyStep{"VM images", func(ctx context.Context) []tidyItem { return e.vmImages(e, ctx) }})
	}
	return steps
}

// buildCacheItems: Docker's build cache, pruned by age under pressure, one
// item per pressureAges step. On a machine it is shared with every build
// there, not only Takt's (BuildKit's docker driver keeps one cache per
// daemon, and a builder of Takt's own would need the docker-container
// driver, whose --load copies every image into Docker once more), so it
// goes only when the disk is short of free space. In a VM Takt owns it is
// all Takt's: what no build used for buildCacheMaxAge goes on every pass.
func (e *tidyEnv) buildCacheItems(context.Context) []tidyItem {
	kind, what := tidyBuildCache, "Docker's shared build cache"
	if e.ownedVM {
		kind, what = tidyVMBuildCache, "build cache"
	}
	var out []tidyItem
	for _, age := range pressureAges {
		out = append(out, tidyItem{what: what + " unused for " + fmtAge(age), kind: kind, disk: e.dockerDisk, used: e.now.Add(-age),
			expired: e.ownedVM && age >= buildCacheMaxAge, shared: !e.ownedVM,
			remove: func(ctx context.Context) error { return e.docker.PruneBuildCache(ctx, age) }})
	}
	return out
}

// vmOtherImageItems: in a VM Takt owns, the images no job made by name
// (the bases builds pulled) are Takt's too. Untagged ones no container uses
// go on every pass; tagged ones only under pressure, least recently
// pulled first (Docker keeps no last use, and a base's creation date is
// its publisher's, not when it came here).
func (e *tidyEnv) vmOtherImageItems(ctx context.Context) []tidyItem {
	imgs, err := e.docker.Images(ctx)
	if err != nil {
		return nil
	}
	ctrs, err := e.docker.Containers(ctx)
	if err != nil {
		return nil
	}
	used := map[string]bool{}
	for _, c := range ctrs {
		used[c.ImageID] = true
	}
	var out []tidyItem
	for _, im := range imgs {
		if used[im.ID] || im.Labels["takt.repo"] != "" || im.Labels["takt.user-of"] != "" || slices.ContainsFunc(im.Tags, isTaktImageRef) {
			continue
		}
		when := latest(im.LastTag, im.Created, lastUsed(imageUseMarker(e.root, im.ID)))
		if e.now.Sub(when) < recentlyUsed {
			continue
		}
		if len(im.Tags) == 0 {
			id := im.ID
			out = append(out, tidyItem{what: "untagged image " + shortID(id), kind: tidyImages, disk: e.dockerDisk, used: when, expired: true,
				remove: func(ctx context.Context) error { return e.docker.RemoveImage(ctx, id) }})
			continue
		}
		for _, ref := range im.Tags {
			ref := ref
			out = append(out, tidyItem{what: "image " + ref, kind: tidyImages, disk: e.dockerDisk, used: when,
				remove: func(ctx context.Context) error { return e.docker.RemoveImage(ctx, ref) }})
		}
	}
	return out
}

var anonymousVolumeRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// vmOtherVolumeItems: in a VM Takt owns, volumes no container mounts that
// aren't one of Takt's by name. An anonymous one (a container's VOLUME left
// behind) goes after orphanGrace; a named one after projectCacheMaxAge, or
// sooner under pressure.
func (e *tidyEnv) vmOtherVolumeItems(ctx context.Context) []tidyItem {
	vols, err := e.docker.Volumes(ctx)
	if err != nil {
		return nil
	}
	ctrs, err := e.docker.Containers(ctx)
	if err != nil {
		return nil
	}
	mounted := mountedVolumes(ctrs)
	var out []tidyItem
	for _, v := range vols {
		if mounted[v.Name] || isTaktVolume(v) {
			continue
		}
		age := e.now.Sub(v.Created)
		anon := anonymousVolumeRe.MatchString(v.Name)
		if (anon && age < orphanGrace) || (!anon && age < recentlyUsed) {
			continue
		}
		name := v.Name
		out = append(out, tidyItem{what: "volume " + name, kind: tidyOrphans, disk: e.dockerDisk, used: v.Created,
			expired: anon || age > projectCacheMaxAge,
			remove:  func(ctx context.Context) error { return e.docker.RemoveVolume(ctx, name) }})
	}
	return out
}

// fmtAge writes one of pressureAges for the log: "7 days", "1 hour".
func fmtAge(d time.Duration) string {
	n, unit := int(d.Minutes()), "minute"
	switch {
	case d >= 24*time.Hour:
		n, unit = int(d.Hours()/24), "day"
	case d >= time.Hour:
		n, unit = int(d.Hours()), "hour"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}

// imageItems: Takt's images that no job's container uses and none used
// lately. Each project keeps its newest image until the disk is under
// pressure; the others go after imageMaxAge unused, or sooner under
// pressure. A job user's image goes with its base, or after imageMaxAge
// unused. Names a registry pull or push left behind always go. Images that
// aren't Takt's are never touched.
func (e *tidyEnv) imageItems(ctx context.Context) []tidyItem {
	imgs, err := e.docker.Images(ctx)
	if err != nil {
		return nil
	}
	ctrs, err := e.docker.Containers(ctx)
	if err != nil {
		return nil // can't tell what jobs use
	}
	return planImages(imgs, ctrs, e.now, func(id string) time.Time { return lastUsed(imageUseMarker(e.root, id)) },
		func(ref, what string, used time.Time, expired bool) tidyItem {
			return tidyItem{what: what, kind: tidyImages, disk: e.dockerDisk, used: used, expired: expired,
				remove: func(ctx context.Context) error { return e.docker.RemoveImage(ctx, ref) }}
		})
}

func planImages(imgs []dImage, ctrs []dContainer, now time.Time, marker func(id string) time.Time, item func(ref, what string, used time.Time, expired bool) tidyItem) []tidyItem {
	inUse := map[string]bool{}
	for _, c := range ctrs {
		inUse[c.ImageID] = true
	}
	ids := map[string]bool{}
	for _, im := range imgs {
		ids[im.ID] = true
	}
	usedAt := func(im dImage) time.Time { return latest(im.Created, im.LastTag, marker(im.ID)) }
	protected := func(im dImage) bool { return inUse[im.ID] || now.Sub(usedAt(im)) < recentlyUsed }

	var out []tidyItem
	type tagged struct {
		ref string
		im  dImage
	}
	byRepo := map[string][]tagged{}
	var users []tagged
	for _, im := range imgs {
		for _, ref := range im.Tags {
			repo, _ := splitRef(ref)
			switch {
			case proxyRefRe.MatchString(ref):
				if !protected(im) {
					out = append(out, item(ref, ref, usedAt(im), true))
				}
			case repo == "takt-user":
				users = append(users, tagged{ref, im})
			case strings.HasPrefix(repo, "takt/"):
				byRepo[repo] = append(byRepo[repo], tagged{ref, im})
			}
		}
		// An untagged image of Takt's (a tag moved on) is garbage.
		if len(im.Tags) == 0 && (im.Labels["takt.repo"] != "" || im.Labels["takt.user-of"] != "") && !inUse[im.ID] && now.Sub(im.Created) > recentlyUsed {
			out = append(out, item(im.ID, "untagged Takt image "+shortID(im.ID), im.Created, true))
		}
	}
	// Bases that go on this pass take their job users' images with them.
	going := map[string]bool{}
	for _, ts := range byRepo {
		newest := 0
		for i, t := range ts {
			if usedAt(t.im).After(usedAt(ts[newest].im)) {
				newest = i
			}
		}
		for i, t := range ts {
			if protected(t.im) {
				continue
			}
			expired := i != newest && now.Sub(usedAt(t.im)) > imageMaxAge
			if expired {
				going[t.im.ID] = true
			}
			out = append(out, item(t.ref, t.ref, usedAt(t.im), expired))
		}
	}
	for _, t := range users {
		if protected(t.im) {
			continue
		}
		out = append(out, item(t.ref, t.ref, usedAt(t.im), baseGone(t.im, ids, going) || now.Sub(usedAt(t.im)) > imageMaxAge))
	}
	return out
}

// baseGone says whether a job user's image outlived the image it was made
// from, by the base's ID it records.
func baseGone(im dImage, ids, going map[string]bool) bool {
	base := im.Labels["takt.base"]
	return base != "" && (!ids[base] || going[base])
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// containerItems: a job's container, or a sidecar, left stopped (a worker
// that died mid-job) or created and never started.
func (e *tidyEnv) containerItems(ctx context.Context) []tidyItem {
	ctrs, err := e.docker.Containers(ctx)
	if err != nil {
		return nil
	}
	var out []tidyItem
	for _, c := range ctrs {
		if !isTaktContainer(c) || c.running() {
			continue
		}
		since := c.Finished
		if c.State == "created" || since.IsZero() {
			since = c.Created
		}
		if e.now.Sub(since) < orphanGrace {
			continue // its job is still reading it, or about to start it
		}
		id := c.ID
		out = append(out, tidyItem{what: "stopped job container " + shortID(id), kind: tidyOrphans, disk: e.dockerDisk, expired: true,
			remove: func(ctx context.Context) error { return e.docker.RemoveContainer(ctx, id) }})
	}
	return out
}

// networkItems: the networks of jobs cut off before they removed them, with
// no container on them. They take no disk, but each holds a range of
// addresses: a Mac's Linux VM had 14 of them, which is all of Docker's
// 172.x ranges, and the next one got 192.168.0.0/20, the owner's own
// network. The VM couldn't reach the coordinator any more.
func (e *tidyEnv) networkItems(ctx context.Context) []tidyItem {
	nets, err := e.docker.Networks(ctx)
	if err != nil {
		return nil
	}
	var out []tidyItem
	for _, n := range nets {
		_, sidecars := jobFromProject(n.Labels["com.docker.compose.project"])
		if n.Used || !sidecars && n.Labels["takt.job"] == "" || n.Created.IsZero() || e.now.Sub(n.Created) < networkGrace {
			continue
		}
		id := n.ID
		out = append(out, tidyItem{what: "network " + n.Name, kind: tidyOrphans, disk: e.dockerDisk, used: n.Created, expired: true,
			remove: func(ctx context.Context) error { return e.docker.RemoveNetwork(ctx, id) }})
	}
	return out
}

// orphanVolumeItems: Takt's volumes no container mounts that no job will
// mount again: sidecars' volumes. A project's image volumes are caches (cacheItems).
func (e *tidyEnv) orphanVolumeItems(ctx context.Context) []tidyItem {
	vols, err := e.docker.Volumes(ctx)
	if err != nil {
		return nil
	}
	ctrs, err := e.docker.Containers(ctx)
	if err != nil {
		return nil
	}
	mounted := mountedVolumes(ctrs)
	var out []tidyItem
	for _, v := range vols {
		if _, cache := isImageVolumeCache(v); cache || mounted[v.Name] || !isTaktVolume(v) {
			continue
		}
		if e.now.Sub(v.Created) < orphanGrace {
			continue // a sidecar's, made just before its container
		}
		name := v.Name
		out = append(out, tidyItem{what: "volume " + name, kind: tidyOrphans, disk: e.dockerDisk, expired: true,
			remove: func(ctx context.Context) error { return e.docker.RemoveVolume(ctx, name) }})
	}
	return out
}

// removeCache deletes a cache, through a root container when a job that ran
// as root left files the worker's user can't remove.
func removeCache(ctx context.Context, path string) error {
	return removeUnder(ctx, filepath.Dir(path), []string{filepath.Base(path)})
}

// removeUnder deletes paths (relative to dir) like removeCache, with one
// root container for many of them rather than one each.
func removeUnder(ctx context.Context, dir string, rels []string) error {
	var left []string
	for _, rel := range rels {
		if err := os.RemoveAll(filepath.Join(dir, rel)); err != nil {
			left = append(left, rel)
		}
	}
	var failed error
	for len(left) > 0 {
		n := min(len(left), 500)
		args := []string{"run", "--rm", "--user", "0", "--entrypoint", "rm", "-v", bindVolume(dir, "/p", false), "busybox:stable", "-rf"}
		for _, rel := range left[:n] {
			args = append(args, "/p/"+filepath.ToSlash(rel))
		}
		if _, err := docker(ctx, args...); err != nil {
			return err
		}
		for _, rel := range left[:n] {
			if err := os.RemoveAll(filepath.Join(dir, rel)); err != nil && failed == nil {
				failed = err
			}
		}
		left = left[n:]
	}
	return failed
}

// --- VM images --------------------------------------------------------------

// winTidy is what the Windows image's rule needs to know; tests fake it.
type winTidy struct {
	dir     string
	wanted  bool // this machine runs Windows VMs
	busy    bool // a build or a VM is running
	current *winImage
}

func realWinTidy(ctx context.Context) winTidy {
	dir := windowsImageDir()
	w := winTidy{dir: dir, wanted: windowsVMsWanted(), current: currentWindowsImage(dir), busy: winBuildRunning(dir)}
	if out, err := virsh(ctx, "list", "--name"); err == nil {
		for _, n := range strings.Fields(out) {
			if strings.HasPrefix(n, "takt-win") {
				w.busy = true
			}
		}
	} else if w.wanted {
		w.busy = true // can't tell: leave it
	}
	return w
}

// windowsImageItems: the Windows image goes when it can't serve jobs any
// more (an old format), or when this machine no longer runs Windows VMs
// and it is vmImageMaxAge unused (sooner under pressure). An image
// replaced by a newer one goes too. Never while a build or a VM runs.
func windowsImageItems(e *tidyEnv, w winTidy) []tidyItem {
	if w.busy {
		return nil
	}
	entries, _ := os.ReadDir(filepath.Join(w.dir, "images"))
	used := lastUsed(filepath.Join(w.dir, "last-used"))
	if w.current != nil {
		used = latest(used, w.current.BuiltAt)
	}
	var out []tidyItem
	for _, en := range entries {
		path := filepath.Join(w.dir, "images", en.Name())
		item := tidyItem{what: "Windows image " + en.Name(), kind: tidyVMImages, disk: e.cacheDisk, used: used, expired: true, bytes: dirBytes(path),
			remove: func(context.Context) error { return os.RemoveAll(path) }}
		if w.current != nil && path == w.current.Dir {
			if w.wanted && w.current.usable() {
				continue // the image jobs run in
			}
			item.expired = !w.current.usable() || e.now.Sub(used) > vmImageMaxAge
			item.remove = func(context.Context) error {
				_ = os.Remove(filepath.Join(w.dir, "current"))
				return os.RemoveAll(path)
			}
		} else if w.current == nil && w.wanted {
			continue // a build that failed keeps its directory for the next try
		}
		out = append(out, item)
	}
	return out
}

// windowsProjectItems: a project's Windows image (and a setup that failed)
// goes once the base image it was made on is gone or replaced (its jobs get
// a new one, built on the new base), when Windows VMs are off, or after
// vmImageMaxAge unused; under pressure, least recently used first. Never
// while a build or a VM runs.
func windowsProjectItems(e *tidyEnv, w winTidy) []tidyItem {
	if w.busy {
		return nil
	}
	root := winProjectsDir(w.dir)
	entries, _ := os.ReadDir(root)
	base := ""
	if w.current != nil && w.current.usable() {
		base = winBaseVersion(*w.current)
	}
	var out []tidyItem
	for _, en := range entries {
		pdir := filepath.Join(root, en.Name())
		if !en.IsDir() || winProjectLocked(pdir) {
			continue
		}
		what, made, onBase := "Windows image "+en.Name(), time.Time{}, ""
		var p winProjectImage
		var f winSetupFailure
		if raw, err := os.ReadFile(filepath.Join(pdir, "project.json")); err == nil && json.Unmarshal(raw, &p) == nil {
			what, made, onBase = "Windows image for "+p.Project+" ("+en.Name()+")", p.BuiltAt, p.Base
		} else if raw, err := os.ReadFile(filepath.Join(pdir, "failed.json")); err == nil && json.Unmarshal(raw, &f) == nil {
			what, made, onBase = "failed Windows setup for "+f.Project+" ("+en.Name()+")", f.At, f.Base
		}
		used := latest(made, lastUsed(filepath.Join(pdir, "last-used")))
		item := tidyItem{what: what, kind: tidyVMImages, disk: e.cacheDisk, used: used, bytes: dirBytes(pdir),
			expired: onBase == "" || onBase != base || !w.wanted || e.now.Sub(used) > vmImageMaxAge,
			remove:  func(context.Context) error { return os.RemoveAll(pdir) }}
		out = append(out, item)
	}
	return out
}

// tartEntry is an image in Tart's OCI cache.
type tartEntry struct {
	Name string
	Path string // its directory, or the tag's link to one
}

// tartHome is where Tart keeps its VMs and images.
func tartHome() string {
	if h := os.Getenv("TART_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".tart")
}

// tartRefPath is where Tart's OCI cache keeps ref: a tag is a link to the
// digest's directory beside it.
func tartRefPath(home, ref string) string {
	if repo, digest, ok := strings.Cut(ref, "@"); ok {
		return filepath.Join(home, "cache", "OCIs", repo, digest)
	}
	repo, tag := splitRef(ref)
	return filepath.Join(home, "cache", "OCIs", repo, tag)
}

var tartOCIs = func(ctx context.Context) ([]tartEntry, error) {
	out, err := tart(ctx, "list", "--source", "oci", "--format", "json")
	if err != nil {
		return nil, err
	}
	var raw []struct{ Name string }
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, err
	}
	home := tartHome()
	var list []tartEntry
	for _, r := range raw {
		list = append(list, tartEntry{Name: r.Name, Path: tartRefPath(home, r.Name)})
	}
	return list, nil
}

var tartDelete = func(ctx context.Context, name string) error {
	_, err := tart(ctx, "delete", name)
	return err
}

// tartImageItems: Tart images the Mac's settings don't need (an image it
// stopped using, an old digest a tag moved on from) go after
// vmImageMaxAge unused, sooner under pressure. The images the settings
// need, and the digests their tags point to, always stay.
func tartImageItems(e *tidyEnv, list []tartEntry, needed []string) []tidyItem {
	keep, keepRepo := map[string]bool{}, map[string]bool{}
	for _, ref := range needed {
		keep[ref] = true
		repo, _ := splitRef(ref)
		if target, err := os.Readlink(tartRefPath(tartHome(), ref)); err == nil {
			keep[repo+"@"+filepath.Base(target)] = true
		} else {
			keepRepo[repo] = true // can't tell which digest it is: keep them all
		}
	}
	var out []tidyItem
	for _, en := range list {
		repo, _ := splitRef(strings.SplitN(en.Name, "@", 2)[0])
		if keep[en.Name] || keepRepo[repo] {
			continue
		}
		used := lastUsed(tartUseMarker(e.root, en.Name))
		if info, err := os.Lstat(en.Path); err == nil {
			used = latest(used, info.ModTime())
		}
		if e.now.Sub(used) < recentlyUsed {
			continue
		}
		name := en.Name
		out = append(out, tidyItem{what: "Tart image " + name, kind: tidyVMImages, disk: e.vmDisk, used: used, bytes: dirBytes(en.Path),
			expired: e.now.Sub(used) > vmImageMaxAge,
			remove:  func(ctx context.Context) error { return tartDelete(ctx, name) }})
	}
	return out
}

func neededTartImages() []string {
	var refs []string
	for _, im := range macImages() {
		refs = append(refs, im.ref)
	}
	return refs
}

// --- The Mac's Linux VM -------------------------------------------------------

// linuxVMTidy has the takt in the Mac's Linux VM tidy the VM's own disk
// (its Docker and caches) by the same rules, when the VM is running; it
// never starts it. Tests replace it.
var linuxVMTidy = func(ctx context.Context) (string, error) {
	if !linuxVMRunning(ctx) {
		return "", errVMNotRunning
	}
	// A pass counts as a job, so the idle check leaves the VM up meanwhile.
	jobs := filepath.Join(linuxVMStateDir(), "jobs")
	_ = os.MkdirAll(jobs, 0o755)
	mark := filepath.Join(jobs, "disk-tidy")
	_ = os.WriteFile(mark, []byte(fmt.Sprint(os.Getpid())), 0o644)
	defer func() {
		_ = os.Remove(mark)
		touchLinuxVMActive()
	}()
	cmd := exec.CommandContext(ctx, tartBin(), "exec", LinuxVMName, vmTaktBin, "worker", "tidy-disk", "--vm")
	cmd.Stderr = os.Stderr // what it removed, and what it couldn't
	out, err := cmd.Output()
	return string(out), err
}

// updateVMTakt brings the takt in the Mac's Linux VM to this build when the
// VM is running; it never starts it. Tests replace it.
var updateVMTakt = func(ctx context.Context, log io.Writer) error {
	if runtime.GOOS != "darwin" || tartBin() == "" || !linuxVMRunning(ctx) {
		return nil
	}
	return provisionLinuxVM(ctx, log, false)
}

// linuxVMRunning says whether the Mac's Linux VM is up and answers.
func linuxVMRunning(ctx context.Context) bool {
	return linuxVMProcessUp() && linuxVMAnswers(ctx)
}

// readVMDiskNow reads the Mac's Linux VM's Docker disk, when it runs.
func readVMDiskNow(ctx context.Context) (free, size uint64, err error) {
	if runtime.GOOS != "darwin" || tartBin() == "" || !linuxVMRunning(ctx) {
		return 0, 0, errVMNotRunning
	}
	out, err := vmExec(ctx, LinuxVMName, vmDFCommand)
	if err != nil {
		return 0, 0, err
	}
	free, size, ok := parseDF(out)
	if !ok {
		return 0, 0, fmt.Errorf("df said %q", lastLines(out, 1))
	}
	return free, size, nil
}

// vmDiskGrowPlan says what happens to the Mac's short Linux VM disk: Takt
// grows it by itself while the Mac has the room (growRunningLinuxVMDisk),
// and only when it hasn't does the note give the command.
func vmDiskGrowPlan(d model.VMDisk) vmGrowPlan {
	// A reading from before Takt last grew it still counts the old size.
	if runtime.GOOS != "darwin" || !vmDiskShort(d) || !d.At.After(lastVMDiskGrowth()) {
		return vmGrowPlan{}
	}
	cur := cachedTartDiskGB()
	if cur <= 0 { // Tart can't say: the filesystem's size, which is a little less
		cur = int((d.SizeBytes + 1e9 - 1) / 1e9)
	}
	free, size, ok := vmOps.hostDisk()
	account := ""
	if sys, isSys := paths.SystemInstall(); isSys {
		account = sys.Account
	}
	return vmDiskGrowPlanFor(cur, free, size, ok, tartBin(), account)
}

// vmDiskGrowPlanFor plans growing a VM disk of cur GB on a Mac with
// hostFree of hostSize bytes free (hostOK when it could tell). The command
// names Tart by its path (bin), which a plain shell or ssh's PATH often
// lacks, and runs as Takt's account on a system install, whose Tart has
// the VM.
func vmDiskGrowPlanFor(cur int, hostFree, hostSize uint64, hostOK bool, bin, account string) vmGrowPlan {
	if hostOK {
		if to := planVMDiskGrowth(cur, hostFree, hostSize); to > cur {
			return vmGrowPlan{From: cur, To: to}
		}
	}
	t := "tart"
	if bin != "" {
		t = shellQuote(bin)
	}
	if account != "" {
		t = "sudo -u " + account + " -H " + t
	}
	return vmGrowPlan{
		Fix: fmt.Sprintf("%s stop %s; %s set %s --disk-size %d", t, LinuxVMName, t, LinuxVMName, grownDiskGB(cur)),
		Why: fmt.Sprintf("; this Mac hasn't the room to grow it and keep %d%% of its own disk free: make room on the Mac, then", keepFreePercent),
	}
}

var tartDiskCache struct {
	sync.Mutex
	gb int
	at time.Time
}

// cachedTartDiskGB is the VM's disk size as Tart set it, asked at most
// every vmDiskStale, for the probe.
func cachedTartDiskGB() int {
	tartDiskCache.Lock()
	defer tartDiskCache.Unlock()
	if time.Since(tartDiskCache.at) > vmDiskStale {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		tartDiskCache.gb, tartDiskCache.at = vmOps.diskGB(ctx), time.Now()
		cancel()
	}
	return tartDiskCache.gb
}

// tidyElsewhere tidies what this machine runs jobs in besides itself: a
// Mac's Linux VM, whose disk Takt grows when it is still short after that.
func tidyElsewhere(ctx context.Context, log io.Writer) tidyReport {
	if runtime.GOOS != "darwin" {
		return tidyReport{}
	}
	rep := tidyInLinuxVM(ctx, log)
	growRunningLinuxVMDisk(ctx, log)
	return rep
}

// dockerDiskSpace is the free and total bytes of Docker's disk, on Linux.
func dockerDiskSpace(ctx context.Context) (free, size uint64, ok bool) {
	if runtime.GOOS != "linux" {
		return 0, 0, false
	}
	dir := dockerRootDir(ctx)
	if dir == "" {
		return 0, 0, false
	}
	free, size, _, ok = statDisk(dir)
	return free, size, ok
}

var dockerRoot struct {
	sync.Mutex
	dir string
	at  time.Time
}

// dockerRootDir is where Docker keeps its data, asked at most every few
// minutes (the probe reads its disk); "" when Docker doesn't answer.
func dockerRootDir(ctx context.Context) string {
	dockerRoot.Lock()
	defer dockerRoot.Unlock()
	if time.Since(dockerRoot.at) > diskCheckEvery {
		dockerRoot.dir, dockerRoot.at = "", time.Now()
		if dir, err := docker(ctx, "info", "--format", "{{.DockerRootDir}}"); err == nil {
			dockerRoot.dir = strings.TrimSpace(dir)
		}
	}
	return dockerRoot.dir
}

// tidyInLinuxVM runs the VM's pass and reads what it freed.
func tidyInLinuxVM(ctx context.Context, log io.Writer) tidyReport {
	out, err := linuxVMTidy(ctx)
	return readVMTidy(out, err, log)
}

// --- Passes -----------------------------------------------------------------

// newTidyEnv looks at this machine: its disks, Docker, its VM images.
// measure also adds up how much Takt's own files take (a walk of the
// cache dir and `docker system df`), which the hourly pass does.
func newTidyEnv(ctx context.Context, root string, measure bool) *tidyEnv {
	disks := diskSet{}
	e := &tidyEnv{now: time.Now(), root: root, jobs: filepath.Dir(JobRuntimeDir("job", 0)), cacheDisk: disks.at("the cache disk", root), ownedVM: ownedVM}
	if runtime.GOOS == "linux" {
		if dir, err := docker(ctx, "info", "--format", "{{.DockerRootDir}}"); err == nil {
			e.docker = dockerCLI{}
			e.dockerDisk = disks.at("Docker's disk", strings.TrimSpace(dir))
			if e.dockerDisk == nil {
				e.dockerDisk = e.cacheDisk // a rootful Docker's dir we can't stat: assume the same disk
			}
		}
		e.vmImages = func(e *tidyEnv, ctx context.Context) []tidyItem {
			w := realWinTidy(ctx)
			return append(windowsImageItems(e, w), windowsProjectItems(e, w)...)
		}
	}
	if runtime.GOOS == "darwin" && paths.Standalone() == "" && tartBin() != "" {
		e.vmDisk = disks.at("the Mac's disk", tartHome())
		e.vmImages = func(e *tidyEnv, ctx context.Context) []tidyItem {
			list, err := tartOCIs(ctx)
			if err != nil {
				return nil
			}
			return tartImageItems(e, list, neededTartImages())
		}
	}
	if measure {
		e.measure(ctx)
	}
	return e
}

// A retry checks its code out into the folder its first attempt used, where
// a job that ran as another user (a container's root) can leave files the
// worker's user can't remove.
func init() {
	gitship.RemoveTree = func(path string) error { return removeCache(context.Background(), path) }
}
