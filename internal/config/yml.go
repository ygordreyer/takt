package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"takt.now/takt/internal/model"
)

// Job is a named job from takt.yml: what `takt run <name>` runs, and what
// it needs. Zero values mean "not set": Takt sizes the job from history and
// places it wherever there is room, as it does for `takt run -- <cmd>`.
type Job struct {
	Isolation  string
	Rerun      string // always, before-start or never
	Labels     []string
	Seats      map[string]int
	Name       string
	Run        string
	RunsOn     []string // needs, never machines: darwin, xcode, cuda, vaapi, arm64...
	Cores      int
	MemMB      int
	GPUMemMB   int
	TimeoutSec int
	Priority   string
	Here       bool
	Env        map[string]string
	Secrets    map[string]SecretSource
	Artifacts  []string
	With       []string // other local repositories it builds against, absolute
}

var jobNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*$`)

// IsJobName reports whether s could name a takt.yml job (so a word like
// `make` could, and `echo hi` or `-v` can't).
func IsJobName(s string) bool { return jobNameRe.MatchString(s) }

// LoadYAML parses a takt.yml file. Keys Takt doesn't read become warnings;
// values it can't use are errors that name the file, line and key.
func LoadYAML(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p := &ymlParser{file: filepath.Base(path), dir: filepath.Dir(path)}
	cfg := &Config{}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %v", p.file, strings.TrimPrefix(err.Error(), "yaml: "))
	}
	if len(doc.Content) == 0 {
		return cfg, nil // empty or comments only
	}
	root := doc.Content[0]
	if isNull(root) {
		return cfg, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, p.errf(root, "", "expected keys (image, prepare, secrets, windows, with, local, move, hook, jobs) at the top")
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		switch k.Value {
		case "image":
			s, err := p.str(v, "image")
			if err != nil {
				return nil, err
			}
			if cfg.Image, cfg.Dockerfile, err = p.image(v, s); err != nil {
				return nil, err
			}
		case "prepare":
			if cfg.Prepare.Command, err = p.str(v, "prepare"); err != nil {
				return nil, err
			}
		case "build_secrets":
			if cfg.BuildSecrets, err = p.list(v, "build_secrets"); err != nil {
				return nil, err
			}
			for _, name := range cfg.BuildSecrets {
				if !envNameRe.MatchString(name) {
					return nil, p.errf(v, "build_secrets", "expected environment variable names")
				}
			}
		case "secrets":
			if cfg.Secrets, err = p.secrets(v, "secrets"); err != nil {
				return nil, err
			}
		case "jobs":
			if cfg.Jobs, err = p.jobs(v); err != nil {
				return nil, err
			}
		case "windows":
			if cfg.Windows, err = p.windows(v); err != nil {
				return nil, err
			}
		case "with":
			if cfg.With, err = p.dirs(v, "with"); err != nil {
				return nil, err
			}
		case "move":
			if cfg.Move, err = p.list(v, "move"); err != nil {
				return nil, err
			}
		case "local":
			if cfg.Local, err = p.list(v, "local"); err != nil {
				return nil, err
			}
		case "hook":
			if cfg.Hook, err = p.str(v, "hook"); err != nil {
				return nil, err
			}
			if cfg.Hook != "" && cfg.Hook != "rewrite" && cfg.Hook != "deny" {
				return nil, p.errf(v, "hook", "expected rewrite or deny, got %q", cfg.Hook)
			}
		default:
			p.unknown(k.Value)
		}
	}
	if len(p.unknownKeys) > 0 {
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("%s: ignoring %s (not a key Takt reads)", p.file, strings.Join(p.unknownKeys, ", ")))
	}
	return cfg, nil
}

type ymlParser struct {
	file        string
	dir         string
	unknownKeys []string
}

func (p *ymlParser) errf(n *yaml.Node, key, format string, args ...any) error {
	where := p.file
	if n != nil && n.Line > 0 {
		where = fmt.Sprintf("%s:%d", p.file, n.Line)
	}
	if key != "" {
		where += ": " + key
	}
	return fmt.Errorf("%s: %s", where, fmt.Sprintf(format, args...))
}

func (p *ymlParser) unknown(key string) { p.unknownKeys = append(p.unknownKeys, key) }

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null"
}

func (p *ymlParser) str(n *yaml.Node, key string) (string, error) {
	if isNull(n) {
		return "", nil
	}
	if n.Kind != yaml.ScalarNode {
		return "", p.errf(n, key, "expected a single value")
	}
	return strings.TrimSpace(n.Value), nil
}

// list takes `x` or `[x, y]`.
func (p *ymlParser) list(n *yaml.Node, key string) ([]string, error) {
	if isNull(n) {
		return nil, nil
	}
	if n.Kind == yaml.ScalarNode {
		return []string{strings.TrimSpace(n.Value)}, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, p.errf(n, key, "expected a value or a list")
	}
	var out []string
	for _, item := range n.Content {
		if item.Kind != yaml.ScalarNode {
			return nil, p.errf(item, key, "expected a list of values")
		}
		out = append(out, strings.TrimSpace(item.Value))
	}
	return out, nil
}

// dirs takes folders like list, each relative to takt.yml's folder or
// absolute, and gives them absolute.
func (p *ymlParser) dirs(n *yaml.Node, key string) ([]string, error) {
	l, err := p.list(n, key)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range l {
		if d == "" {
			continue
		}
		if strings.HasPrefix(d, "~") {
			return nil, p.errf(n, key, "%s: give a path relative to takt.yml's folder (as ../lib), or an absolute one", d)
		}
		if !filepath.IsAbs(d) {
			d = filepath.Join(p.dir, d)
		}
		out = append(out, filepath.Clean(d))
	}
	return out, nil
}

// image takes an image reference, a Dockerfile path, or .devcontainer
// (detection, said out loud). It returns (image, dockerfile).
func (p *ymlParser) image(n *yaml.Node, s string) (string, string, error) {
	if s == "" {
		return "", "", nil
	}
	if s == ".devcontainer" || strings.HasPrefix(s, ".devcontainer/") || s == ".devcontainer.json" {
		if _, err := os.Stat(filepath.Join(p.dir, s)); err != nil {
			return "", "", p.errf(n, "image", "%s does not exist", s)
		}
		return "", "", nil
	}
	path := s
	if !filepath.IsAbs(path) {
		path = filepath.Join(p.dir, s)
	}
	if isFile(path) {
		return "", path, nil
	}
	base := filepath.Base(s)
	if strings.HasPrefix(base, "Dockerfile") || strings.HasPrefix(base, "Containerfile") || strings.HasSuffix(base, ".Dockerfile") {
		return "", "", p.errf(n, "image", "%s does not exist (image takes an image like ruby:3.4, a Dockerfile path, or .devcontainer)", s)
	}
	return s, "", nil
}

func (p *ymlParser) secrets(n *yaml.Node, key string) (map[string]SecretSource, error) {
	if isNull(n) {
		return nil, nil
	}
	out := map[string]SecretSource{}
	if n.Kind == yaml.SequenceNode { // [API_TOKEN, OTHER]: from the env vars of those names
		names, err := p.list(n, key)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			out[name] = SecretSource{FromEnv: name}
		}
		return out, nil
	}
	if n.Kind != yaml.MappingNode {
		return nil, p.errf(n, key, "expected NAME: value pairs")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		name := k.Value
		where := key + "." + name
		switch {
		case isNull(v): // NAME: (alone) reads the env var NAME
			out[name] = SecretSource{FromEnv: name}
		case v.Kind == yaml.ScalarNode:
			if v.Value == "" {
				return nil, p.errf(v, where, "is empty; give a value like $(pass show api/key), or leave it bare to read the env var %s", name)
			}
			out[name] = SecretSource{Value: v.Value}
		case v.Kind == yaml.MappingNode:
			var src SecretSource
			for j := 0; j+1 < len(v.Content); j += 2 {
				sk, sv := v.Content[j], v.Content[j+1]
				s, err := p.str(sv, where+"."+sk.Value)
				if err != nil {
					return nil, err
				}
				switch sk.Value {
				case "from_env":
					src.FromEnv = s
				case "from_file":
					src.FromFile = s
				default:
					return nil, p.errf(sk, where, "unknown key %q (use from_env or from_file)", sk.Value)
				}
			}
			if src.FromEnv != "" && src.FromFile != "" {
				return nil, p.errf(v, where, "set from_env or from_file, not both")
			}
			if src.FromEnv == "" && src.FromFile == "" {
				src.FromEnv = name
			}
			out[name] = src
		default:
			return nil, p.errf(v, where, "expected a value, or { from_env: ... } or { from_file: ... }")
		}
	}
	return out, nil
}

// windows takes setup (a PowerShell script, usually a | block) and env.
func (p *ymlParser) windows(n *yaml.Node) (WindowsConfig, error) {
	var w WindowsConfig
	if isNull(n) {
		return w, nil
	}
	if n.Kind != yaml.MappingNode {
		return w, p.errf(n, "windows", "expected setup and env")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		key := "windows." + k.Value
		switch k.Value {
		case "setup":
			if !isNull(v) && v.Kind != yaml.ScalarNode {
				return w, p.errf(v, key, "expected a PowerShell script (setup: | with one command per line)")
			}
			w.Setup = strings.TrimSpace(v.Value)
		case "env":
			env, err := p.env(v, key)
			if err != nil {
				return w, err
			}
			for name := range env {
				if !envNameRe.MatchString(name) {
					return w, p.errf(v, key, "%q is not a variable name (letters, digits and _)", name)
				}
				if strings.EqualFold(name, "PATH") {
					return w, p.errf(v, key, "PATH can't be set here; add to it in setup, which keeps what installers put on it")
				}
			}
			w.Env = env
		default:
			p.unknown(key)
		}
	}
	return w, nil
}

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (p *ymlParser) jobs(n *yaml.Node) (map[string]Job, error) {
	if isNull(n) {
		return nil, nil
	}
	if n.Kind != yaml.MappingNode {
		return nil, p.errf(n, "jobs", "expected job names, each with a run command")
	}
	out := map[string]Job{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		name := k.Value
		if !IsJobName(name) {
			return nil, p.errf(k, "jobs", "%q is not a job name (letters, digits, and _ . : - after the first)", name)
		}
		if _, dup := out[name]; dup {
			return nil, p.errf(k, "jobs", "%s is named twice", name)
		}
		j, err := p.job(name, v)
		if err != nil {
			return nil, err
		}
		out[name] = j
	}
	return out, nil
}

func (p *ymlParser) job(name string, n *yaml.Node) (Job, error) {
	j := Job{Name: name}
	at := "jobs." + name
	if n.Kind == yaml.ScalarNode && !isNull(n) { // test: bin/rails test
		j.Run = strings.TrimSpace(n.Value)
		return j, nil
	}
	if n.Kind != yaml.MappingNode {
		return j, p.errf(n, at, "expected a command, or keys like run and mem")
	}
	var err error
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		key := at + "." + k.Value
		switch k.Value {
		case "run":
			j.Run, err = p.str(v, key)
		case "isolation":
			j.Isolation, err = p.str(v, key)
			if err == nil && j.Isolation != "auto" && j.Isolation != "native" && j.Isolation != "isolated" && j.Isolation != "sandbox" {
				return j, p.errf(v, key, "expected auto, native, isolated or sandbox")
			}
		case "rerun":
			if j.Rerun, err = p.str(v, key); err == nil {
				if _, perr := model.ParseRerun(j.Rerun); perr != nil {
					err = p.errf(v, key, "%v", perr)
				}
			}
		case "labels":
			if j.Labels, err = p.list(v, key); err == nil {
				if _, perr := model.ParseLabels(j.Labels...); perr != nil {
					err = p.errf(v, key, "%v", perr)
				}
			}
		case "seats":
			var list []string
			if list, err = p.list(v, key); err == nil {
				var perr error
				if j.Seats, perr = model.ParseSeats(list...); perr != nil {
					err = p.errf(v, key, "%v", perr)
				}
			}
		case "runs-on":
			j.RunsOn, err = p.list(v, key)
			for _, l := range j.RunsOn {
				if strings.HasPrefix(l, "on:") {
					return j, p.errf(v, key, "%s names a machine; say what the job needs (darwin, cuda, vaapi, arm64...) and Takt places it", l)
				}
				if l == "here" {
					return j, p.errf(v, key, "use here: true to run on the submitting machine")
				}
			}
		case "cores":
			j.Cores, err = p.int(v, key)
		case "mem":
			j.MemMB, err = p.mem(v, key)
		case "gpu-mem":
			j.GPUMemMB, err = p.mem(v, key)
		case "timeout":
			j.TimeoutSec, err = p.duration(v, key)
		case "priority":
			if j.Priority, err = p.str(v, key); err == nil {
				if _, perr := model.ParsePriority(j.Priority); perr != nil {
					err = p.errf(v, key, "%v", perr)
				}
			}
		case "here":
			if v.Kind != yaml.ScalarNode || (v.Value != "true" && v.Value != "false") {
				err = p.errf(v, key, "expected true or false")
			}
			j.Here = v.Value == "true"
		case "env":
			j.Env, err = p.env(v, key)
		case "secrets":
			j.Secrets, err = p.secrets(v, key)
		case "artifacts":
			j.Artifacts, err = p.list(v, key)
		case "with":
			j.With, err = p.dirs(v, key)
		default:
			p.unknown(key)
		}
		if err != nil {
			return j, err
		}
	}
	if j.Run == "" {
		return j, p.errf(n, at, "run is required (the command the job runs)")
	}
	return j, nil
}

func (p *ymlParser) int(n *yaml.Node, key string) (int, error) {
	s, err := p.str(n, key)
	if err != nil || s == "" {
		return 0, err
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, p.errf(n, key, "%q is not a whole number", s)
	}
	return v, nil
}

// mem takes 512M, 6G, 6GB, or a plain number of megabytes.
func (p *ymlParser) mem(n *yaml.Node, key string) (int, error) {
	s, err := p.str(n, key)
	if err != nil || s == "" {
		return 0, err
	}
	mb, ok := ParseMemMB(s)
	if !ok {
		return 0, p.errf(n, key, "%q is not a size (use 512M or 6G)", s)
	}
	return mb, nil
}

// ParseMemMB reads 512M, 6G, 6GB or a plain number of megabytes.
func ParseMemMB(s string) (int, bool) {
	u := strings.ToUpper(strings.TrimSpace(s))
	mult := 1
	switch {
	case strings.HasSuffix(u, "GB"), strings.HasSuffix(u, "G"):
		mult = 1024
		u = strings.TrimSuffix(strings.TrimSuffix(u, "B"), "G")
	case strings.HasSuffix(u, "MB"), strings.HasSuffix(u, "M"):
		u = strings.TrimSuffix(strings.TrimSuffix(u, "B"), "M")
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(u), 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return int(v * float64(mult)), true
}

// duration takes seconds (1500) or a Go duration (25m, 1h30m).
func (p *ymlParser) duration(n *yaml.Node, key string) (int, error) {
	s, err := p.str(n, key)
	if err != nil || s == "" {
		return 0, err
	}
	if v, err := strconv.Atoi(s); err == nil && v > 0 {
		return v, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Second {
		return 0, p.errf(n, key, "%q is not a timeout (use seconds like 1500, or 25m, 2h)", s)
	}
	return int(d.Seconds()), nil
}

func (p *ymlParser) env(n *yaml.Node, key string) (map[string]string, error) {
	if isNull(n) {
		return nil, nil
	}
	if n.Kind != yaml.MappingNode {
		return nil, p.errf(n, key, "expected NAME: value pairs")
	}
	out := map[string]string{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		s, err := p.str(v, key+"."+k.Value)
		if err != nil {
			return nil, err
		}
		out[k.Value] = s
	}
	return out, nil
}

// Apply fills j from the named job. Anything j already has (from flags or
// MCP arguments) wins; needs, env and artifacts add up. The caller handles
// priority, since its zero value is a real class.
func (nj Job) Apply(j *model.Job) {
	if j.Isolation == "" {
		j.Isolation = nj.Isolation
	}
	if j.Rerun == "" {
		j.Rerun = nj.Rerun
	}
	j.Labels = append(slices.Clone(j.Labels), nj.Labels...)
	if len(j.Seats) == 0 {
		j.Seats = nj.Seats
	}
	j.NamedJob = nj.Name
	if j.Command == "" {
		j.Command = nj.Run
	}
	if j.Kind == "" {
		j.Kind = nj.Name
	}
	if j.Needs.Cores == 0 {
		j.Needs.Cores = nj.Cores
	}
	if j.Needs.MemMB == 0 {
		j.Needs.MemMB = nj.MemMB
	}
	if j.Needs.GPUMemMB == 0 {
		j.Needs.GPUMemMB = nj.GPUMemMB
	}
	if j.TimeoutSec == 0 {
		j.TimeoutSec = nj.TimeoutSec
	}
	j.Here = j.Here || nj.Here
	j.Needs.Features = union(nj.RunsOn, j.Needs.Features)
	j.Artifacts = union(nj.Artifacts, j.Artifacts)
	j.WithDirs = union(nj.With, j.WithDirs)
	if len(nj.Env) > 0 {
		names := make([]string, 0, len(nj.Env))
		for k := range nj.Env {
			names = append(names, k)
		}
		sort.Strings(names)
		env := make([]string, 0, len(names)+len(j.Env))
		for _, k := range names {
			env = append(env, k+"="+nj.Env[k])
		}
		j.Env = append(env, j.Env...) // a later NAME= wins, so --env overrides
	}
}

func union(a, b []string) []string {
	if len(a) == 0 {
		return b
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, a...), b...) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
