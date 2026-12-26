//go:build !windows

package worker

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"takt.now/takt/internal/container"
	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/registry"
	"takt.now/takt/internal/secrets"
)

// dockerBin finds the docker CLI; workers run with a minimal PATH over SSH.
func dockerBin() string {
	if p, err := exec.LookPath("docker"); err == nil {
		return p
	}
	for _, p := range []string{"/opt/homebrew/bin/docker", "/usr/local/bin/docker", "/usr/bin/docker"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "docker"
}

func dockerEnv() []string {
	env := os.Environ()
	path := os.Getenv("PATH")
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if !strings.Contains(path, d) {
			path = d + ":" + path
		}
	}
	return append(env, "PATH="+path, "DOCKER_BUILDKIT=1", "DOCKER_CLI_HINTS=false")
}

func docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, dockerBin(), args...)
	cmd.Env = dockerEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		return strings.TrimSpace(string(out)), fmt.Errorf("docker %s: %v: %s", args[0], err, msg)
	}
	return strings.TrimSpace(string(out)), nil
}

func dockerStream(ctx context.Context, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, dockerBin(), args...)
	cmd.Env = dockerEnv()
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

// ProbeDocker reports the machine's Docker daemon, or nil when none answers.
// It is cached and refreshed in the background, so it can wait as long as
// readiness's own docker info does: a shorter wait let the two disagree.
func ProbeDocker() *model.DockerEngine {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := docker(ctx, "info", "--format", "{{.OSType}}/{{.Architecture}} {{.NCPU}} {{.MemTotal}} {{.CgroupDriver}} {{json .SecurityOptions}} {{json .Runtimes}}")
	if err != nil {
		return nil
	}
	e := parseDockerInfo(out)
	if e == nil {
		return nil
	}
	if _, err := docker(ctx, "compose", "version", "--short"); err == nil {
		e.Compose = true
	}
	return e
}

// parseDockerInfo reads ProbeDocker's docker info line: platform, CPUs,
// memory, cgroup driver, security options and runtimes (the last two JSON
// without spaces).
func parseDockerInfo(out string) *model.DockerEngine {
	f := strings.SplitN(out, " ", 6)
	if len(f) < 3 {
		return nil
	}
	e := &model.DockerEngine{Platform: normalizePlatform(f[0])}
	e.CPUs, _ = strconv.Atoi(f[1])
	if b, err := strconv.ParseInt(f[2], 10, 64); err == nil {
		e.MemMB = int(b / (1024 * 1024))
	}
	if len(f) == 6 {
		e.CgroupDriver, e.Rootless = f[3], strings.Contains(f[4], "rootless")
		e.GPU = strings.Contains(f[5], "nvidia")
	}
	return e
}

func normalizePlatform(p string) string {
	p = strings.ToLower(p)
	p = strings.Replace(p, "x86_64", "amd64", 1)
	p = strings.Replace(p, "aarch64", "arm64", 1)
	return p
}

// lowerName makes a string safe for docker image, container and project names.
func lowerName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func containerName(jobID string, attempt int) string {
	return lowerName("takt-" + AttemptKey(jobID, attempt))
}

// composeService is the part of `docker compose config --format json` Takt reads.
type composeService struct {
	Image string `json:"image"`
	Build *struct {
		Context    string            `json:"context"`
		Dockerfile string            `json:"dockerfile"`
		Target     string            `json:"target"`
		Args       map[string]string `json:"args"`
		Secrets    []struct {
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"secrets"`
	} `json:"build"`
	Environment map[string]*string `json:"environment"`
	container.ComposeService
	ShmSize     string   `json:"shm_size"`
	CapAdd      []string `json:"cap_add"`
	SecurityOpt []string `json:"security_opt"`
	Privileged  bool     `json:"privileged"`
	User        string   `json:"user"`
}

// runOptions are the main compose service's settings Takt carries over to the job's container.
func (s composeService) runOptions() []string {
	var args []string
	if s.ShmSize != "" {
		args = append(args, "--shm-size", s.ShmSize)
	}
	for _, c := range s.CapAdd {
		args = append(args, "--cap-add", c)
	}
	for _, o := range s.SecurityOpt {
		args = append(args, "--security-opt", o)
	}
	if s.Privileged {
		args = append(args, "--privileged")
	}
	if s.User != "" {
		args = append(args, "--user", s.User)
	}
	return args
}

// resolveCompose fills c's image or build from its compose service and
// returns the sidecar services to start and the service's environment.
func resolveCompose(ctx context.Context, repoRoot string, c *model.Container) (sidecars, unlimited []string, env map[string]string, runOpts []string, err error) {
	// Relative paths resolve from the first compose file's folder, as compose does.
	args := []string{"compose"}
	for _, f := range c.Compose {
		args = append(args, "-f", filepath.Join(repoRoot, f))
	}
	args = append(args, "config", "--format", "json")
	out, err := docker(ctx, args...)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var cfg struct {
		Services map[string]composeService `json:"services"`
		Secrets  map[string]struct {
			Environment string `json:"environment"`
		} `json:"secrets"`
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read compose config: %w", err)
	}
	svc, ok := cfg.Services[c.Service]
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("compose has no service %q", c.Service)
	}
	env = map[string]string{}
	for k, v := range svc.Environment {
		if v != nil {
			env[k] = *v
		}
	}
	if svc.Build != nil {
		ctxDir := svc.Build.Context
		if !filepath.IsAbs(ctxDir) {
			ctxDir = filepath.Join(repoRoot, ctxDir)
		}
		df := svc.Build.Dockerfile
		if df == "" {
			df = "Dockerfile"
		}
		if !filepath.IsAbs(df) {
			df = filepath.Join(ctxDir, df)
		}
		relCtx, err1 := filepath.Rel(repoRoot, ctxDir)
		relDF, err2 := filepath.Rel(repoRoot, df)
		if err1 != nil || err2 != nil || strings.HasPrefix(relCtx, "..") || strings.HasPrefix(relDF, "..") {
			return nil, nil, nil, nil, fmt.Errorf("compose service %s builds outside the repository", c.Service)
		}
		c.Context, c.Dockerfile, c.Target, c.BuildArgs = relCtx, relDF, svc.Build.Target, svc.Build.Args
		allowed := c.BuildSecrets
		c.BuildSecrets = maps.Clone(allowed)
		for _, s := range svc.Build.Secrets {
			// Compose mounts a build secret under its target, else its source.
			if name := cfg.Secrets[s.Source].Environment; name != "" && allowed[name] == name {
				id := cmp.Or(s.Target, s.Source)
				if other := c.BuildSecrets[id]; other != "" && other != name {
					return nil, nil, nil, nil, fmt.Errorf("compose build secret %q conflicts with %s", id, other)
				}
				c.BuildSecrets[id] = name
			}
		}
	} else {
		c.Image = svc.Image
	}
	plain := make(map[string]container.ComposeService, len(cfg.Services))
	for name, s := range cfg.Services {
		plain[name] = s.ComposeService
	}
	sidecars = container.Sidecars(plain, c.Service, c.RunServices)
	for _, name := range sidecars {
		if plain[name].DeclaredMemMB() == 0 {
			unlimited = append(unlimited, name)
		}
	}
	return sidecars, unlimited, env, svc.runOptions(), nil
}

// imageTag names the image built from c: the repo, then container.ImageHash
// (a hash of the Dockerfile, its lockfiles and COPY sources, target and
// build args).
func imageTag(repoRoot, repoID string, c *model.Container) string {
	name := lowerName(repoID)
	if name == "" {
		name = "project"
	}
	return "takt/" + name + ":" + container.ImageHash(repoRoot, c)
}

// ensureImage returns an image for c on this machine, pulling it, or
// building it once (or pulling that build from the coordinator's registry
// when another machine pushed it); later jobs with the same inputs reuse it.
// secrets are the job's takt.yml secrets, by name, for a build to mount.
func ensureImage(ctx context.Context, repoRoot, repoID string, c *model.Container, secrets map[string]string, acc *registry.Access, out io.Writer) (string, error) {
	if c.Dockerfile == "" {
		if c.Image == "" {
			return "", fmt.Errorf("no image to run")
		}
		// A cached image of another architecture would run emulated: pull the native one.
		daemon, _ := docker(ctx, "info", "--format", "{{.OSType}}/{{.Architecture}}")
		platform := normalizePlatform(daemon)
		if have, err := docker(ctx, "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", c.Image); err == nil {
			if platform == "" || normalizePlatform(have) == platform {
				return c.Image, nil
			}
		}
		fmt.Fprintf(out, "takt: pulling %s\n", c.Image)
		pull := []string{"pull", "--quiet"}
		if platform != "" {
			pull = append(pull, "--platform", platform)
		}
		if err := dockerStream(ctx, out, append(pull, c.Image)...); err != nil {
			return "", fmt.Errorf("pull %s: %w", c.Image, err)
		}
		return c.Image, nil
	}
	tag := imageTag(repoRoot, repoID, c)
	unlock := lockFile(filepath.Join(paths.CacheDir(), "locks", lowerName(tag)+".lock"))
	defer unlock()
	err := builtImage(ctx, dockerImages{}, acc, tag, model.ImageRepo(repoID), container.CacheKey(c), func(cacheFrom string) error {
		return buildImage(ctx, repoRoot, repoID, c, tag, cacheFrom, secrets, out)
	}, out)
	if err != nil {
		return "", err
	}
	pruneImages(tag)
	return tag, nil
}

// buildImage builds c's Dockerfile on this machine as tag. The image
// carries its build cache, so a later build elsewhere can take its layers;
// cacheFrom names such an image in a registry, or is "". A missing
// cacheFrom image only costs BuildKit a warning.
func buildImage(ctx context.Context, repoRoot, repoID string, c *model.Container, tag, cacheFrom string, secrets map[string]string, out io.Writer) error {
	fmt.Fprintf(out, "takt: building %s from %s\n", tag, c.Dockerfile)
	args := []string{"build", "--progress=plain", "-f", filepath.Join(repoRoot, c.Dockerfile), "-t", tag,
		"--label", "takt.repo=" + lowerName(repoID), "--cache-to", "type=inline"}
	if cacheFrom != "" {
		args = append(args, "--cache-from", "type=registry,ref="+cacheFrom)
	}
	if c.Target != "" {
		args = append(args, "--target", c.Target)
	}
	keys := make([]string, 0, len(c.BuildArgs))
	for k := range c.BuildArgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--build-arg", k+"="+c.BuildArgs[k])
	}
	secretArgs, secretEnv, err := buildSecrets(c, secrets)
	if err != nil {
		return err
	}
	args = append(args, secretArgs...)
	args = append(args, filepath.Join(repoRoot, c.Context))
	// The build's progress is kept back: an agent reading the job's
	// output through `| tail` saw only BuildKit's last lines, even when
	// every step came from the cache. One line says the image is ready;
	// a failed build prints everything.
	log := &buildLog{}
	for _, name := range c.BuildSecrets {
		log.values = append(log.values, secrets[name])
	}
	start := time.Now()
	cmd := exec.CommandContext(ctx, dockerBin(), args...)
	cmd.Env = append(dockerEnv(), secretEnv...)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		if cacheFrom != "" && ctx.Err() == nil && cacheLost(log.Bytes(), cacheFrom) {
			fmt.Fprintf(out, "takt: the coordinator's registry stopped answering during the build; building %s again without its layers\n", tag)
			return buildImage(ctx, repoRoot, repoID, c, tag, "", secrets, out)
		}
		_, _ = out.Write(log.Bytes())
		return fmt.Errorf("build %s: %w", c.Dockerfile, err)
	}
	fmt.Fprintf(out, "takt: image ready (%s, %s)\n", log.summary(), time.Since(start).Round(100*time.Millisecond))
	return nil
}

// cacheLost says whether a failed build's last lines blame the registry
// cacheFrom is in: BuildKit fetches a cached layer only when a later step
// needs it, so a registry that goes away mid-build fails the build.
func cacheLost(log []byte, cacheFrom string) bool {
	host, _, _ := strings.Cut(cacheFrom, "/")
	return strings.Contains(lastLines(string(log), 3), host+"/")
}

// Only explicitly allowed names reach Docker. Keep values out of argv and
// avoid letting a project set Docker's own environment variables.
func buildSecrets(c *model.Container, secrets map[string]string) (args, env []string, err error) {
	keys := make(map[string]string)
	for _, id := range slices.Sorted(maps.Keys(c.BuildSecrets)) {
		name := c.BuildSecrets[id]
		if id == "" || name == "" || strings.ContainsAny(id+name, ",=\r\n\x00\"") {
			return nil, nil, fmt.Errorf("invalid build secret name or id")
		}
		value, ok := secrets[name]
		if !ok {
			return nil, nil, fmt.Errorf("build secret %s is unavailable", name)
		}
		// Compose aliases of one secret share one environment entry.
		key, seen := keys[name]
		if !seen {
			key = fmt.Sprintf("TAKT_BUILD_SECRET_%d", len(env))
			keys[name] = key
			env = append(env, key+"="+value)
		}
		args = append(args, "--secret", "id="+id+",env="+key)
	}
	return args, env, nil
}

// buildLogMax bounds how much of a build's output is kept for a failure:
// its end, where the error is.
const buildLogMax = 1 << 20

// buildLog holds a build's plain progress output, its last buildLogMax
// bytes, and counts its steps. Keep one extra secret length before the
// tail so masking covers values split by writes, newlines or the cut.
type buildLog struct {
	buf     []byte
	cut     bool
	partial []byte
	values  []string
	steps   map[string]bool
	cached  map[string]bool
}

func (b *buildLog) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	limit := buildLogMax
	for _, v := range b.values {
		limit = max(limit, buildLogMax+len(v))
	}
	if len(b.buf) > limit {
		b.buf = b.buf[len(b.buf)-limit:]
		b.cut = true
	}
	b.partial = append(b.partial, p...)
	for {
		i := bytes.IndexByte(b.partial, '\n')
		if i < 0 {
			break
		}
		b.line(string(b.partial[:i]))
		b.partial = b.partial[i+1:]
	}
	if len(b.partial) > buildLogMax {
		b.partial = nil
	}
	return len(p), nil
}

// line counts a BuildKit plain progress line: "#7 [2/5] RUN ..." starts a
// step of the Dockerfile, "#7 CACHED" says it came from the cache.
func (b *buildLog) line(l string) {
	id, rest, ok := strings.Cut(strings.TrimSpace(l), " ")
	if !ok || len(id) < 2 || id[0] != '#' {
		return
	}
	if b.steps == nil {
		b.steps, b.cached = map[string]bool{}, map[string]bool{}
	}
	if strings.HasPrefix(rest, "[") && strings.Contains(rest, "] ") && !strings.HasPrefix(rest, "[internal]") {
		b.steps[id] = true
	}
	if rest == "CACHED" {
		b.cached[id] = true
	}
}

// Bytes is the output kept for a failed build.
func (b *buildLog) Bytes() []byte {
	out := []byte(secrets.RedactTail(string(b.buf), b.values, buildLogMax))
	b.cut = b.cut || len(b.buf) > buildLogMax
	if len(out) > buildLogMax {
		out = out[len(out)-buildLogMax:]
		b.cut = true
	}
	if b.cut {
		return append([]byte("takt: (the build's output is cut to its last 1 MB)\n"), out...)
	}
	return out
}

// summary says how many of the Dockerfile's steps ran or came from the cache.
func (b *buildLog) summary() string {
	n, cached := len(b.steps), 0
	for id := range b.steps {
		if b.cached[id] {
			cached++
		}
	}
	switch {
	case n == 0:
		return "built"
	case cached == n:
		return fmt.Sprintf("all %d steps cached", n)
	case cached == 0:
		return fmt.Sprintf("built %d steps", n)
	}
	return fmt.Sprintf("built %d of %d steps, %d cached", n-cached, n, cached)
}

// pruneImages keeps the three newest images of a repo.
func pruneImages(tag string) {
	repo := strings.SplitN(tag, ":", 2)[0]
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := docker(ctx, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", repo)
	if err != nil {
		return
	}
	lines := strings.Fields(out)
	for i, ref := range lines {
		if i >= 3 && ref != tag {
			_, _ = docker(ctx, "image", "rm", ref)
		}
	}
}

// cacheMounts gives every project warm package and build caches that live
// beside the image, never inside the checkout: directories in Takt's cache
// directory, which the disk policy (disk.go) tidies. The job calls release
// once its container is gone: until then the policy leaves its cargo
// target dir alone.
func cacheMounts(ctx context.Context, repoRoot, repoID, image, home string, env map[string]string) (mounts []string, release func()) {
	release = func() {}
	cacheDir := buildCacheDir(lowerName(repoID))
	mount := func(name, dst string) string {
		src := filepath.Join(cacheDir, name)
		_ = os.MkdirAll(src, 0o755)
		touchCache(src)
		return "type=bind,src=" + src + ",dst=" + dst
	}
	mounts = []string{mount("cache", "/takt-cache")}
	set := func(k, v string) {
		if _, ok := env[k]; !ok {
			env[k] = v
		}
	}
	set("CCACHE_DIR", "/takt-cache/ccache")
	set("SCCACHE_DIR", "/takt-cache/sccache")
	set("MBX_CACHE_DIR", "/takt-cache/mbx")
	set("GRADLE_USER_HOME", "/takt-cache/gradle")
	set("npm_config_cache", "/takt-cache/npm")
	set("YARN_CACHE_FOLDER", "/takt-cache/yarn")
	set("npm_config_store_dir", "/takt-cache/pnpm")
	set("BUN_INSTALL_CACHE_DIR", "/takt-cache/bun")
	set("PIP_CACHE_DIR", "/takt-cache/pip")
	set("UV_CACHE_DIR", "/takt-cache/uv")
	set("GOMODCACHE", "/takt-cache/go/mod")
	set("GOCACHE", "/takt-cache/go/build")
	set("BUNDLE_USER_CACHE", "/takt-cache/bundler")
	// Anything else a build caches under ~/.cache (downloaded libraries,
	// toolchains) persists per project too: a fresh HOME lost it every job.
	set("XDG_CACHE_HOME", "/takt-cache/xdg")
	if _, err := os.Stat(filepath.Join(repoRoot, "Cargo.toml")); err == nil {
		if _, ok := env["CARGO_TARGET_DIR"]; !ok {
			var target string
			target, release = prepareCargoTarget(ctx, cacheDir, imageID(ctx, image))
			mounts = append(mounts, mount(target, "/takt-target"))
			env["CARGO_TARGET_DIR"] = "/takt-target"
		}
		cargoHome := imageEnv(ctx, image, "CARGO_HOME")
		if cargoHome == "" {
			if home == "" {
				home = imageEnv(ctx, image, "HOME")
			}
			if home == "" {
				home = "/root"
			}
			cargoHome = home + "/.cargo"
		}
		mounts = append(mounts, mount("cargo-registry", cargoHome+"/registry"), mount("cargo-git", cargoHome+"/git"))
	}
	return mounts, release
}

// prepareCargoTarget makes the project's cargo target dir ready for a job
// in image: when the image changed, every build script runs again: build-script results such as a CMake configure
// depend on the image's system libraries, which cargo can't see (a failed
// configure survived an image change).
//
// Each job builds into a target dir of its own: the first one no other job
// holds, and a new one when all are taken, so jobs that run at once neither
// wait for cargo's lock on a shared dir nor overwrite each other's crates.
// A new one starts empty; a compile cache in the image (sccache, mbx) fills
// it from the project's cache.
//
// The job holds the targets' lock shared until it calls the returned
// release, after its container is gone: the disk policy removes a target
// only while nobody holds it (cacheItems), and a job that starts during a
// removal waits for it here.
func prepareCargoTarget(ctx context.Context, cacheDir, image string) (name string, release func()) {
	unlockAll, err := filelock.LockShared(cargoTargetLock(cacheDir))
	if err != nil {
		unlockAll = func() {}
	}
	name, unlock := takeCargoTarget(cacheDir)
	release = func() { unlock(); unlockAll() }
	dir := filepath.Join(cacheDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	marker := filepath.Join(dir, ".takt-image")
	if have, _ := os.ReadFile(marker); string(have) == image {
		return
	}
	if err := rerunBuildScripts(dir); err != nil {
		// A root job's files: drop the same fingerprints as root.
		if _, err := docker(ctx, "run", "--rm", "--user", "0", "--entrypoint", "find", "-v", bindVolume(dir, "/t", false), "busybox:stable",
			"/t", "-maxdepth", "5", "-path", "*/.fingerprint/*/run-build-script-*", "-delete"); err != nil {
			return // the next job tries again
		}
	}
	_ = os.WriteFile(marker, []byte(image), 0o644)
	return
}

// takeCargoTarget takes the first of a project's cargo target dirs that no
// job holds, making it when need be. With cargoTargetsMax of them taken the
// job shares the first.
func takeCargoTarget(cacheDir string) (name string, unlock func()) {
	for n := 1; n <= cargoTargetsMax; n++ {
		name := cargoTargetName(n)
		dir := filepath.Join(cacheDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			break
		}
		if unlock, ok := filelock.TryLock(filepath.Join(dir, cargoTargetUse)); ok {
			return name, unlock
		}
	}
	return cargoTarget, func() {}
}

// rerunBuildScripts drops the fingerprints of build-script runs in a cargo
// target dir, so cargo runs every build script again and rebuilds what
// depends on their output, and nothing else.
func rerunBuildScripts(target string) error {
	var failed error
	_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if d.Name() == ".fingerprint" {
			units, _ := os.ReadDir(p)
			for _, u := range units {
				files, _ := os.ReadDir(filepath.Join(p, u.Name()))
				for _, f := range files {
					if strings.HasPrefix(f.Name(), "run-build-script-") {
						if err := os.Remove(filepath.Join(p, u.Name(), f.Name())); err != nil && !os.IsNotExist(err) {
							failed = err
						}
					}
				}
			}
			return filepath.SkipDir
		}
		// .fingerprint sits in <profile>/ or <triple>/<profile>/: look no deeper.
		if rel, _ := filepath.Rel(target, p); strings.Count(rel, string(filepath.Separator)) >= 2 {
			return filepath.SkipDir
		}
		return nil
	})
	return failed
}

// labelVolumes creates the named volumes in mounts with labels that say
// they are a project's caches, before Docker would create them bare.
func labelVolumes(ctx context.Context, project string, mounts []string) {
	for _, m := range mounts {
		if !strings.HasPrefix(m, "type=volume,") {
			continue
		}
		for _, part := range strings.Split(m, ",") {
			if name, ok := strings.CutPrefix(part, "src="); ok {
				_, _ = docker(ctx, "volume", "create", "--label", "takt.cache=volume", "--label", "takt.project="+project, name)
			}
		}
	}
}

// sidecarOverride is a compose file (JSON is YAML) putting every sidecar in
// cgroupParent, when there is one, and giving each of unlimited a memory
// limit of mb, with no swap beyond it; "" when it would change nothing.
func sidecarOverride(sidecars, unlimited []string, mb int, cgroupParent string) string {
	svcs := map[string]map[string]string{}
	if cgroupParent != "" {
		for _, name := range sidecars {
			svcs[name] = map[string]string{"cgroup_parent": cgroupParent}
		}
	}
	if mb > 0 {
		for _, name := range unlimited {
			if svcs[name] == nil {
				svcs[name] = map[string]string{}
			}
			svcs[name]["mem_limit"] = fmt.Sprintf("%dm", mb)
			svcs[name]["memswap_limit"] = fmt.Sprintf("%dm", mb) // no swap beyond it
		}
	}
	if len(svcs) == 0 {
		return ""
	}
	raw, _ := json.Marshal(map[string]any{"services": svcs})
	return string(raw)
}

// imageVolumes lists the paths an image declares as VOLUME.
func imageVolumes(ctx context.Context, image string) []string {
	out, err := docker(ctx, "image", "inspect", "--format", "{{json .Config.Volumes}}", image)
	if err != nil {
		return nil
	}
	var vols map[string]struct{}
	_ = json.Unmarshal([]byte(out), &vols)
	paths := make([]string, 0, len(vols))
	for p := range vols {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// imageVolumeMounts keeps each VOLUME an image declares (a downloaded SDK,
// a cache) in a named volume of the project's on this machine, so it lasts
// between jobs instead of starting empty in an anonymous volume every run.
// A named volume starts as a copy of what the image put there. Paths that
// are, or hold, the checkout or the working directory stay the checkout's,
// and paths another mount already covers are left alone.
func imageVolumeMounts(base string, volumes, taken []string, repoRoot, workDir string) []string {
	within := func(p, dir string) bool {
		if dir == "" {
			return false
		}
		rel, err := filepath.Rel(dir, p)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
	}
	used := map[string]bool{}
	for _, m := range taken {
		for _, part := range strings.Split(m, ",") {
			if dst, ok := strings.CutPrefix(part, "dst="); ok {
				used[filepath.Clean(dst)] = true
			}
		}
	}
	var mounts []string
	for _, v := range volumes {
		p := filepath.Clean(v)
		if !filepath.IsAbs(p) || p == "/" || used[p] {
			continue
		}
		if within(p, repoRoot) || within(repoRoot, p) || within(p, workDir) || within(workDir, p) {
			continue
		}
		name := "takt-" + base + "-vol" + lowerName(p)
		mounts = append(mounts, "type=volume,src="+name+",dst="+p)
		used[p] = true
	}
	return mounts
}

// imageID is the short id of an image, naming caches that belong to it.
func imageID(ctx context.Context, image string) string {
	out, err := docker(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return lowerName(image)
	}
	id := strings.TrimPrefix(out, "sha256:")
	if len(id) > 12 {
		id = id[:12]
	}
	return id
}

func imageEnv(ctx context.Context, image, key string) string {
	out, err := docker(ctx, "image", "inspect", "--format", "{{json .Config.Env}}", image)
	if err != nil {
		return ""
	}
	var env []string
	_ = json.Unmarshal([]byte(out), &env)
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			return strings.TrimPrefix(kv, key+"=")
		}
	}
	return ""
}

// containerPriorityArgs are docker create's CPU and IO weights for req, and
// its cgroup parent when it has one (takt-containers.slice, once the
// one-time setup made it). In that slice the container's weight, by its
// cores and priority, only ranks it against the other jobs: Interactive mode
// lowers the slice, at once for every container in it. Without the slice
// Docker puts the container under system.slice, where only the container's
// own weight can do anything, so in Interactive mode it gets the lowest Docker
// allows (--cpu-shares 2 and --blkio-weight 10, which cgroup v2 turns into
// a cpu.weight and io.weight of 1), against other containers and services.
func containerPriorityArgs(req ExecRequest, cgroupParent string) []string {
	if cgroupParent != "" {
		return append(jobShares(req), "--cgroup-parent="+cgroupParent)
	}
	if req.Interactive {
		return []string{"--cpu-shares", "2", "--blkio-weight", "10"}
	}
	return jobShares(req)
}

func jobShares(req ExecRequest) []string {
	shares := req.Cores * 1024
	if shares < 1024 {
		shares = 1024
	}
	if req.Priority <= model.PriorityExplore {
		shares = 256
	}
	return []string{"--cpu-shares", strconv.Itoa(shares)}
}

// runInContainer runs req.Command in the project's image with the checkout
// mounted at its own path, the job's memory cap and CPU weight, its compose
// sidecars, and warm cache volumes.
func runInContainer(ctx context.Context, req ExecRequest, repoRoot string, out io.Writer) ExecResult {
	jobOut := shareWriter(joblog.Own(out)) // the OOM watch writes to it too
	out = joblog.WithOwn(out, jobOut)
	if req.TimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer cancel()
	}
	c := *req.Container
	project := c.Project
	if project == "" {
		project = req.RepoID
	}
	prepStart := time.Now()
	name := containerName(req.JobID, req.Attempt)
	env := map[string]string{}

	var network string
	var sidecarStats []*containerStats
	stopSidecarStats := func() int {
		total := 0
		for _, st := range sidecarStats {
			mb, _, _ := st.stop(0)
			total += mb
		}
		sidecarStats = nil
		return total
	}
	defer stopSidecarStats()
	var runOpts, sidecars, unlimited []string
	// The job and its sidecars start in takt-containers.slice when the
	// machine has it, which then gets this job's Interactive mode (the
	// coordinator also sets it live whenever someone changes it).
	cgroupParent := containerCgroupParent()
	if cgroupParent != "" {
		if line := setContainersSlice(req.Interactive); strings.Contains(line, "polkit") {
			fmt.Fprintln(out, "takt:", line)
		}
	}
	if len(c.Compose) > 0 {
		var svcEnv map[string]string
		var err error
		sidecars, unlimited, svcEnv, runOpts, err = resolveCompose(ctx, repoRoot, &c)
		if err != nil {
			return ExecResult{ExitCode: 1, FailReason: err.Error()}
		}
		for k, v := range svcEnv {
			env[k] = v
		}
	}

	if why := tidyBeforeJob(out); why != "" { // before a build or a pull fills the disk further
		return req.withoutRoom(why)
	}
	if err := req.launch(ctx); err != nil { // the image may be the project's own build
		return refusedLaunch(err)
	}
	image, err := ensureImage(ctx, repoRoot, project, &c, req.openedSecrets, registryFor(req), out)
	if err != nil {
		if ctx.Err() != nil {
			return ExecResult{ExitCode: 124, InfraError: "timeout"}
		}
		return ExecResult{ExitCode: 1, FailReason: err.Error()}
	}
	if why := imageBrowserFailure(ctx, image, c.Source, req.Features, out); why != "" {
		fmt.Fprintln(out, "takt:", why)
		return ExecResult{ExitCode: 1, FailReason: why}
	}

	// Sidecars start once the image is ready, so they don't idle through a build.
	if len(sidecars) > 0 {
		sidecarProject := name
		args := []string{"compose", "-p", sidecarProject}
		for _, f := range c.Compose {
			args = append(args, "-f", filepath.Join(repoRoot, f))
		}
		// A sidecar that sets no memory limit gets the job's sidecar allowance,
		// so one can't take the machine; ones that set a limit keep it. With
		// takt-containers.slice they all start in it, as the job does.
		if override := sidecarOverride(sidecars, unlimited, req.SidecarMemMB, cgroupParent); override != "" {
			if f, err := os.CreateTemp("", "takt-sidecars-*.json"); err == nil {
				_, _ = f.WriteString(override)
				_ = f.Close()
				defer os.Remove(f.Name())
				args = append(args, "-f", f.Name())
				if len(unlimited) > 0 && req.SidecarMemMB > 0 {
					fmt.Fprintf(out, "takt: %s may use up to %s each (no memory limit of their own)\n", strings.Join(unlimited, ", "), formatMemCap(req.SidecarMemMB))
				}
			}
		}
		defer func() {
			dctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			_, _ = docker(dctx, "compose", "-p", sidecarProject, "down", "-v", "--remove-orphans", "--timeout", "5")
		}()
		fmt.Fprintf(out, "takt: starting %s\n", strings.Join(sidecars, ", "))
		upArgs := append(append([]string(nil), args...), "up", "-d", "--wait", "--quiet-pull")
		upArgs = append(upArgs, sidecars...)
		if err := dockerStream(ctx, out, upArgs...); err != nil {
			return ExecResult{ExitCode: 1, InfraError: "start sidecars: " + err.Error()}
		}
		network = sidecarProject + "_default"
		if ids, err := docker(ctx, "compose", "-p", sidecarProject, "ps", "-q"); err == nil {
			for _, id := range strings.Fields(ids) {
				sidecarStats = append(sidecarStats, watchContainer(id))
			}
		}
	}
	user := resolveJobUser(ctx, image, c.User, out)
	markImageUsed(ctx, image)
	if user.Image != image {
		markImageUsed(ctx, user.Image)
	}
	if user.Root {
		fmt.Fprintf(out, "takt: running in %s as root\n", image)
	} else {
		fmt.Fprintf(out, "takt: running in %s as uid %d\n", image, user.UID)
	}
	for k, v := range c.Env {
		env[k] = v
	}
	if user.Home != "" {
		env["HOME"] = user.Home
	}
	// The job's root: its checkout, or the folder that holds it and the
	// repositories it builds against (--with), mounted whole at its own
	// path so relative paths between them resolve.
	jobRoot := jobRootOf(repoRoot, req)
	for _, kv := range withEnv(req, jobRoot, hostJoin) {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	mounts, releaseCaches := cacheMounts(ctx, repoRoot, project, image, user.Home, env)
	defer releaseCaches() // runs after the container's removal, deferred below
	volumeMounts := imageVolumeMounts(lowerName(project), imageVolumes(ctx, image), mounts, jobRoot, req.WorkDir)
	labelVolumes(ctx, lowerName(project), volumeMounts)
	mounts = append(mounts, volumeMounts...)
	if !user.Root {
		ownCaches(ctx, image, mounts, user.UID, user.GID, out)
	}
	image = user.Image
	for _, kv := range req.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	workers := jobWorkers(req.Cores, engineCPUs(ctx))
	if workers > 0 {
		env["TAKT_CORES"] = strconv.Itoa(workers)
	}
	if req.MemMB > 0 {
		env["TAKT_MEM_MB"] = strconv.Itoa(req.MemMB)
	}
	// Tools are told how many workers to start (cores.go).
	for _, kv := range coreEnv(workers, func(k string) bool { _, ok := env[k]; return ok }) {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	// Git in the container runs as another user over the mounted checkout.
	env["GIT_CONFIG_COUNT"] = "1"
	env["GIT_CONFIG_KEY_0"] = "safe.directory"
	env["GIT_CONFIG_VALUE_0"] = "*"

	args := []string{"create", "--name", name, "--init",
		"--label", "takt.job=" + sanitizeUnit(req.JobID),
		"--label", fmt.Sprintf("takt.attempt=%d", req.Attempt)}
	args = append(args, containerPriorityArgs(req, cgroupParent)...)
	args = append(args,
		"--add-host", "host.docker.internal:host-gateway",
		"--entrypoint=",
		"-w", req.WorkDir,
		"-v", bindVolume(jobRoot, jobRoot, false),
	)
	if req.MemMB > 0 {
		limit := jobMemLimitMB(req.MemMB, true)
		args = append(args, "--memory", fmt.Sprintf("%dm", limit), "--memory-swap", fmt.Sprintf("%dm", limit))
	}
	// The checkout borrows the mirror's objects; the container only reads them.
	if req.objectsDir != "" {
		args = append(args, "-v", bindVolume(req.objectsDir, req.objectsDir, true))
	}
	for _, o := range req.withObjects {
		if o != "" && o != req.objectsDir {
			args = append(args, "-v", bindVolume(o, o, true))
		}
	}
	args = append(args, mountArgs(mounts)...)
	args = append(args, user.Args...)
	// Only a job that asked for a GPU capability gets a card.
	if c.GPU || asksGPU(req.Features) {
		gr := gpuRunFor(req.Features, c.GPU, localGPUs(), deviceGIDs)
		args = append(args, gr.Args...)
		for k, v := range gr.Env {
			if _, set := env[k]; !set {
				env[k] = v
			}
		}
	}
	// A job that asked for KVM gets the device, and the group that owns it
	// (the job runs as a non-root user): without them a VM in the job falls
	// back to emulation, many times slower.
	args = append(args, kvmRunArgs(req.Features, kvmDevice, deviceGIDs)...)
	if network != "" {
		args = append(args, "--network", network)
	}
	if !strings.Contains(strings.Join(runOpts, " "), "--shm-size") {
		args = append(args, "--shm-size", "1g") // browsers need more than Docker's 64 MB
	}
	args = append(args, runOpts...)
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	cliEnv := dockerEnv()
	for _, k := range keys {
		// Values reach the container through the CLI's environment, never its arguments.
		args = append(args, "-e", k)
		cliEnv = append(cliEnv, k+"="+env[k])
	}
	command := req.Command
	if req.PrepareCmd != "" {
		// takt.yml's prepare runs in the container first, in the job's
		// directory with its environment; the job runs only if it succeeds.
		fmt.Fprintf(out, "takt: preparing: %s\n", req.PrepareCmd)
		command = posixPrepared(req.PrepareCmd, req.Command)
	}
	run := []string{image, "sh", "-c", command}

	_, _ = docker(context.Background(), "rm", "-f", name)
	create := func(extra ...string) (string, error) {
		argv := append(append(append([]string(nil), args...), extra...), run...)
		cmd := exec.CommandContext(ctx, dockerBin(), argv...)
		cmd.Env = cliEnv
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", errors.New(strings.TrimSpace(stderr.String()))
		}
		return string(out), nil
	}
	idOut, err := create()
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "docker create: " + err.Error()}
	}
	id := strings.TrimSpace(idOut)
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_, _ = docker(dctx, "rm", "-f", "-v", id)
	}()
	prepSec := time.Since(prepStart).Seconds()

	start := time.Now()
	stats := watchContainer(id)
	runCtx, stopKill := context.WithCancel(context.Background())
	go func() {
		select {
		case <-ctx.Done():
			// TERM first (its init passes it on), KILL after StopGrace.
			kctx, cancel := context.WithTimeout(context.Background(), StopGrace+30*time.Second)
			_, _ = docker(kctx, stopArgs(id)...)
			cancel()
		case <-runCtx.Done():
		}
	}()
	// The kernel kills a process at the job's cap: say so in its log as it
	// happens (Docker's OOMKilled tells only of the container's own
	// process), and stop the whole container at once rather than let the
	// kernel kill its processes one at a time. Docker has no way to set the
	// container's memory.oom.group, and its cgroup is root's, so the worker
	// kills the container's init, which takes every process with it.
	// A job stuck at its cap with nothing killed is stopped too (capstall.go).
	killContainer := func() {
		kctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = docker(kctx, "kill", id)
	}
	stall := newCapStall(req, killContainer)
	ooms := watchMemCap(func() string { return cgroupDirFor(id) }, jobMemLimitMB(req.MemMB, true), out, stall, killContainer)
	runErr := runToExit(id, out)
	stopKill()
	kills := ooms.stop(readOOMKills(cgroupDirFor(id)))
	sidecarKilled := reportSidecarOOM(name, len(sidecars) > 0, out)
	peakMB, avgCores, peakCores := stats.stop(time.Since(start))

	res := ExecResult{PrepareSec: prepSec, PeakMemMB: peakMB, SidecarPeakMB: stopSidecarStats(), AvgCPUCores: avgCores, PeakCPUCores: peakCores}
	ictx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	state, _ := docker(ictx, "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}", id)
	cancel()
	if user.Root {
		fixOwnership(image, jobRoot)
	}
	f := strings.Fields(state)
	if len(f) == 3 {
		res.ExitCode, res.InfraError = containerExit(f[0], f[1], runErr)
		if f[2] == "true" && kills == 0 {
			kills = 1 // Docker saw it; the cgroup isn't readable from here
		}
	} else if exitErr, ok := runErr.(*exec.ExitError); ok {
		// The container is gone (removed under us); docker start passed on its exit code.
		res.ExitCode = exitErr.ExitCode()
		res.InfraError = "container removed before Takt read its state"
	} else if runErr != nil {
		res.ExitCode = 1
		res.InfraError = "docker start: " + runErr.Error()
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.ExitCode = 124
		res.InfraError = "timeout"
	}
	if ctx.Err() != context.Canceled { // a stopped job's kills decide nothing
		settleOOMKills(&res, kills, jobMemLimitMB(req.MemMB, true), out)
		settleCapStall(&res, stall)
	}
	if sidecarKilled != "" && res.ExitCode != 0 && res.FailReason == "" {
		res.FailReason = sidecarKilled
	}
	return res
}

// runToExit starts container id and returns once it has exited, with its
// output going to out. docker start -a also returns when it can't write that
// output (the disk the job's log is on is full), while the container runs on:
// its job is then waited for without its log. The error is docker start's.
func runToExit(id string, out io.Writer) error {
	err := dockerStream(context.Background(), joblog.Own(out), "start", "-a", id)
	if err == nil {
		return nil
	}
	cut := false
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		running, ierr := docker(ctx, "inspect", "--format", "{{.State.Running}}", id)
		cancel()
		if ierr != nil || running != "true" {
			break
		}
		if cut {
			time.Sleep(time.Second) // docker wait failed: don't spin
		}
		cut = true
		_, _ = docker(context.Background(), "wait", id)
	}
	if cut {
		// Said at the end, when the disk may have room again.
		fmt.Fprintf(out, "\ntakt: this log is incomplete: Docker stopped passing on the job's output (%v), and Takt waited for the job without it\n", err)
	}
	return err
}

// containerExit is the exit code of a container in state status, and what
// went wrong on the machine, if anything. Docker says 0 for a container that
// never started or hasn't exited, which is no success.
func containerExit(status, code string, runErr error) (int, string) {
	n, err := strconv.Atoi(code)
	if status == "exited" || status == "dead" || err == nil && n != 0 {
		return n, ""
	}
	msg := "the container is " + status + ", not exited"
	if runErr != nil {
		msg += ": docker start: " + runErr.Error()
	}
	return 1, msg
}

// reportSidecarOOM says in the job's log which sidecars the kernel killed at
// their memory cap, and returns that sentence ("" when none was).
func reportSidecarOOM(project string, any bool, out io.Writer) string {
	if !any {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ids, err := docker(ctx, "compose", "-p", project, "ps", "-a", "-q")
	if err != nil || strings.TrimSpace(ids) == "" {
		return ""
	}
	args := append([]string{"inspect", "--format", `{{index .Config.Labels "com.docker.compose.service"}} {{.State.OOMKilled}} {{.HostConfig.Memory}}`}, strings.Fields(ids)...)
	info, err := docker(ctx, args...)
	if err != nil {
		return ""
	}
	var killed []string
	for _, line := range strings.Split(info, "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[1] == "true" {
			limit, _ := strconv.ParseInt(f[2], 10, 64)
			killed = append(killed, fmt.Sprintf("%s was killed at its %s memory cap", f[0], formatMemCap(int(limit>>20))))
		}
	}
	if len(killed) == 0 {
		return ""
	}
	msg := strings.Join(killed, "; ")
	fmt.Fprintf(out, "\ntakt: %s (give it a mem_limit in the compose file, or Takt learns its size from runs that finish)\n", msg)
	return msg
}

// fixOwnership hands files a root container wrote in the checkout back to
// the worker's user, so the worktree can be cleaned up. Only a job whose
// devcontainer asks for root writes as anyone else.
func fixOwnership(image, root string) {
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 || runtime.GOOS != "linux" {
		return
	}
	found := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return filepath.SkipAll
		}
		if info, ierr := d.Info(); ierr == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
				found = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	if !found {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	_, _ = docker(ctx, "run", "--rm", "--entrypoint=", "--network", "none", "-v", bindVolume(root, root, false), image,
		"chown", "-R", fmt.Sprintf("%d:%d", uid, gid), root)
}

// containerStats samples a running container's memory and CPU: from its
// cgroup when the daemon runs on this kernel, else from `docker stats`.
type containerStats struct {
	mu        sync.Mutex
	peakMB    int
	peakCores float64
	cpuUsec   int64
	sumCores  float64
	samples   int
	done      chan struct{}
	wg        sync.WaitGroup
	statsCmd  *exec.Cmd
}

// cgroupRoot is where the cgroup v2 tree is mounted; tests use a fake one.
var cgroupRoot = "/sys/fs/cgroup"

// cgroupDirFor is the cgroup of container id when its daemon runs on this
// kernel, "" when there is none (yet). Under the systemd cgroup driver
// takt-containers.slice sits in takt.slice.
func cgroupDirFor(id string) string {
	for _, p := range []string{
		cgroupRoot + "/system.slice/docker-" + id + ".scope",
		cgroupRoot + "/takt.slice/" + ContainersSlice + "/docker-" + id + ".scope",
		cgroupRoot + "/" + ContainersSlice + "/docker-" + id + ".scope",
		cgroupRoot + "/docker/" + id,
	} {
		if _, err := os.Stat(filepath.Join(p, "cpu.stat")); err == nil {
			return p
		}
	}
	return ""
}

func watchContainer(id string) *containerStats {
	s := &containerStats{done: make(chan struct{})}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		var cg string
		tries := 0
		var prevUsec int64
		var prevAt time.Time
		for {
			select {
			case <-s.done:
				return
			case now := <-t.C:
				if cg == "" {
					// The cgroup appears once the container starts; a daemon in a
					// VM (a Mac's Linux VM) never shows one here, so fall back to docker stats.
					if cg = cgroupDirFor(id); cg == "" {
						tries++
						if tries >= 6 {
							s.startDockerStats(id)
							return
						}
						continue
					}
				}
				// The working set, not memory.peak: a build fills its cap with
				// page cache, and learning that would grow every next cap.
				ws := cgroupWorkingSetMB(cg)
				usec := readCPUStatUsec(filepath.Join(cg, "cpu.stat"))
				s.mu.Lock()
				if ws > s.peakMB {
					s.peakMB = ws
				}
				if usec > 0 {
					if prevUsec > 0 && usec > prevUsec {
						if dt := now.Sub(prevAt).Seconds(); dt > 0.1 {
							if cores := float64(usec-prevUsec) / 1e6 / dt; cores > s.peakCores {
								s.peakCores = cores
							}
						}
					}
					s.cpuUsec = usec
					prevUsec, prevAt = usec, now
				}
				s.mu.Unlock()
			}
		}
	}()
	return s
}

// startDockerStats streams `docker stats` for daemons in a VM (a Mac's Linux VM).
func (s *containerStats) startDockerStats(id string) {
	cmd := exec.Command(dockerBin(), "stats", "--format", "{{.MemUsage}}|{{.CPUPerc}}", id)
	cmd.Env = dockerEnv()
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return
	}
	s.mu.Lock()
	s.statsCmd = cmd
	s.mu.Unlock()
	sc := bufio.NewScanner(pipe)
	for sc.Scan() {
		line := stripANSI(sc.Text())
		mem, cpu, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		used := strings.TrimSpace(strings.SplitN(mem, "/", 2)[0])
		mb := parseDockerSize(used)
		pct, _ := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(cpu), "%"), 64)
		s.mu.Lock()
		if mb > s.peakMB {
			s.peakMB = mb
		}
		cores := pct / 100
		if cores > s.peakCores {
			s.peakCores = cores
		}
		if mb > 0 || cores > 0 {
			s.sumCores += cores
			s.samples++
		}
		s.mu.Unlock()
	}
	_ = cmd.Wait()
}

func (s *containerStats) stop(wall time.Duration) (peakMB int, avgCores, peakCores float64) {
	close(s.done)
	s.mu.Lock()
	if s.statsCmd != nil && s.statsCmd.Process != nil {
		_ = s.statsCmd.Process.Kill()
	}
	s.mu.Unlock()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cpuUsec > 0 && wall.Seconds() > 0.05 {
		avgCores = float64(s.cpuUsec) / 1e6 / wall.Seconds()
	} else if s.samples > 0 {
		avgCores = s.sumCores / float64(s.samples)
	}
	round := func(v float64) float64 { return float64(int(v*10+0.5)) / 10 }
	peakCores = s.peakCores
	if peakCores < avgCores {
		peakCores = avgCores
	}
	return s.peakMB, round(avgCores), round(peakCores)
}

func readCPUStatUsec(p string) int64 {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "usage_usec ") {
			v, _ := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "usage_usec ")), 10, 64)
			return v
		}
	}
	return 0
}

func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			for i++; i < len(s) && !((s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z')); i++ {
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseDockerSize reads docker's "1.5GiB" / "512MiB" / "800kB" into MB.
func parseDockerSize(s string) int {
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		mb     float64
	}{{"TiB", 1024 * 1024}, {"GiB", 1024}, {"MiB", 1}, {"KiB", 1.0 / 1024}, {"GB", 1e9 / 1048576.0}, {"MB", 1000000 / 1048576.0}, {"kB", 1000 / 1048576.0}, {"B", 1 / 1048576.0}}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			v, err := strconv.ParseFloat(strings.TrimSuffix(s, u.suffix), 64)
			if err != nil {
				return 0
			}
			return int(v * u.mb)
		}
	}
	return 0
}

// StopContainers removes a job's containers and sidecar projects: one
// attempt's, or every attempt's when attempt is -1.
func StopContainers(jobID string, attempt int) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clean := sanitizeUnit(jobID)
	filter := []string{"ps", "-aq", "--filter", "label=takt.job=" + clean}
	prefix := lowerName("takt-" + clean + "-r")
	if attempt >= 0 {
		filter = append(filter, "--filter", fmt.Sprintf("label=takt.attempt=%d", attempt))
		prefix = containerName(jobID, attempt)
	}
	if ids, err := docker(ctx, filter...); err == nil && ids != "" {
		// TERM first, so the job's traps and cleanup run; KILL for what is
		// left after StopGrace, then remove them.
		_, _ = docker(ctx, stopArgs(strings.Fields(ids)...)...)
		_, _ = docker(ctx, append([]string{"rm", "-f", "-v"}, strings.Fields(ids)...)...)
	}
	// Networks a --here job made through its Docker endpoint carry its labels too.
	_, _ = docker(ctx, append([]string{"network", "prune", "-f"}, filter[2:]...)...)
	if out, err := docker(ctx, "compose", "ls", "-a", "-q"); err == nil {
		for _, p := range strings.Fields(out) {
			if strings.HasPrefix(p, prefix) {
				_, _ = docker(ctx, "compose", "-p", p, "down", "-v", "--remove-orphans", "--timeout", "5")
			}
		}
	}
}

func init() {
	ReapContainers = func(reapable func(job string) bool) {
		if dockerBin() == "docker" { // no CLI on this machine
			return
		}
		for id := range ListJobContainers() {
			if reapable(id) {
				StopContainers(id, -1)
			}
		}
		// Sidecar projects left without their job container.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		out, err := docker(ctx, "compose", "ls", "-a", "-q")
		cancel()
		if err != nil {
			return
		}
		for _, p := range strings.Fields(out) {
			id, ok := jobFromProject(p)
			if ok && reapable(id) {
				StopContainers(id, -1)
			}
		}
	}
}

// stopArgs are docker's arguments to stop containers: TERM, then KILL
// after StopGrace.
func stopArgs(ids ...string) []string {
	return append([]string{"stop", "--time", strconv.Itoa(int(StopGrace / time.Second))}, ids...)
}

// ListJobContainers returns the sanitized job ids of Takt containers on this machine.
func ListJobContainers() map[string]bool {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := docker(ctx, "ps", "-a", "--filter", "label=takt.job", "--format", `{{.Label "takt.job"}}`)
	if err != nil {
		return nil
	}
	ids := map[string]bool{}
	for _, id := range strings.Fields(out) {
		ids[id] = true
	}
	return ids
}

// jobFromProject reads the job id out of a sidecar project name, takt-<id>-r<attempt>.
func jobFromProject(p string) (string, bool) {
	rest, ok := strings.CutPrefix(p, "takt-")
	if !ok {
		return "", false
	}
	job, _, ok := splitAttemptKey(rest)
	return job, ok
}

// engineCPUs is how many CPUs the Docker engine has (0 when unknown).
var engineCPUs = func(ctx context.Context) int {
	out, err := docker(ctx, "info", "--format", "{{.NCPU}}")
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n
}
