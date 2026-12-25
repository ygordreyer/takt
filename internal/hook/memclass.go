package hook

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
)

// MemClass is what a command's text says of the memory its first run may
// take, before any run of it was measured.
type MemClass string

const (
	MemUnknown MemClass = ""      // nothing says: it may take anything
	MemLight   MemClass = "light" // a test runner on a few files, a linter, a small image tool
	MemHeavy   MemClass = "heavy" // a compiler, a game engine, an image build, a database restore
)

// lightTools are light whatever they are given: linters, formatters that
// read a file at a time, and small image tools.
var lightTools = wordSet(`eslint ruff flake8 prettier biome stylelint markdownlint markdownlint-cli2
	yamllint hadolint actionlint shellcheck shfmt rubocop standardrb erb_lint swiftlint swiftformat
	black isort gofmt
	sips optipng pngquant oxipng jpegoptim cwebp dwebp svgo identify exiftool`)

// quietTools never decide a line's class: they print, wait or filter.
var quietTools = wordSet(`cd export set source . ulimit unset mkdir true false : echo printf test [ [[
	sleep date pwd ls cat head tail wc grep tee sort uniq cut tr basename dirname hostname uname which exit wait`)

// fileRunners are test runners that are light on a few named files. On a
// whole suite nothing says what they take.
var fileRunners = wordSet(`pytest py.test vitest jest mocha ava rspec phpunit bats unittest minitest testrb`)

var heavyTools = wordSet(`unity unity-editor unityeditor unrealeditor unrealeditor-cmd unrealbuildtool runuat godot
	xcodebuild gradle gradlew mvn mvnw sbt bazel bazelisk buck2 ninja msbuild
	clang clang++ g++ gcc c++ cl link lld ld ld.lld mold
	pg_restore mysqlimport blender
	docker-compose podman-compose buildah nix-build`)

// heavySubs are programs heavy with these subcommands only.
var heavySubs = map[string]map[string]bool{
	"docker":  wordSet("build buildx compose"),
	"podman":  wordSet("build compose"),
	"nerdctl": wordSet("build compose"),
	"swift":   wordSet("build"),
	"cargo":   wordSet("build install"),
	"dotnet":  wordSet("build publish"),
	"flutter": wordSet("build"),
	"next":    wordSet("build"),
}

// interpreters run a program of their first file: python3 a.py and
// python3 b.py have nothing in common but the interpreter.
var interpreters = wordSet(`python python2 python3 pypy pypy3 node deno bun ruby perl php java rscript julia lua osascript pwsh powershell tsx ts-node`)

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

// ClassifyMemory reads a command line for sizing its first run: its class,
// and a kind that keeps apart commands whose memory has nothing in common
// (python3 a.py from python3 b.py, go test on one package from go test on
// all of them), which its history is kept under. light and heavy are extra
// programs of a class, by name or by name and subcommand ("terraform",
// "npm run lint"). A line of several commands is as heavy as its heaviest,
// and light only when all of them are. kind is "" when nothing in the line
// can be named.
func ClassifyMemory(src string, light, heavy []string) (class MemClass, kind string) {
	r := memReader{light: light, heavy: heavy}
	r.read(src, 0)
	kinds := r.kinds
	if len(kinds) > 3 {
		kinds = append(append([]string(nil), kinds[:3]...), shortHash(strings.Join(kinds[3:], "\n")))
	}
	kind = strings.Join(kinds, " + ")
	switch {
	case r.isHeavy:
		return MemHeavy, kind
	case r.isUnknown || !r.any:
		return MemUnknown, kind
	}
	return MemLight, kind
}

type memReader struct {
	light, heavy            []string
	any, isHeavy, isUnknown bool
	kinds                   []string
}

func (r *memReader) unknown(kind string) {
	r.any, r.isUnknown = true, true
	r.name(kind)
}

func (r *memReader) name(kind string) {
	for _, k := range r.kinds {
		if k == kind {
			return
		}
	}
	if kind != "" {
		r.kinds = append(r.kinds, kind)
	}
}

func (r *memReader) read(src string, depth int) {
	if depth > 4 {
		r.unknown(shortHash(src))
		return
	}
	for _, c := range parse(src) {
		r.command(c, depth)
	}
}

func (r *memReader) command(c command, depth int) {
	w := c.texts()
	for _, a := range w {
		// What a substitution runs, or puts on the line, isn't known.
		if strings.Contains(a, "$(") || strings.Contains(a, "`") || strings.Contains(a, "<(") {
			r.any, r.isUnknown = true, true
		}
	}
	for i := 0; i < len(w); {
		prog := memProgName(w[i])
		switch {
		case keywords[w[i]] || assignment.MatchString(w[i]):
			i++
		case hasKey(wrappers, prog) && prog != "watch" && prog != "xargs":
			i = skipOptions(w, i+1, wrappers[prog])
		case prog == "timeout" || prog == "gtimeout":
			i = skipOptions(w, i+1, "-k -s --kill-after --signal") + 1
		case prog == "xcrun" && i+1 < len(w) && !strings.HasPrefix(w[i+1], "-"):
			i++
		case isRunner(w, i):
			i = skipRunner(w, i)
		case shells[prog]:
			if script, ok := shellScript(w, i+1); ok {
				r.read(script, depth+1)
				return
			}
			if len(c.heredocs) > 0 && len(positional(w[i+1:])) == 0 {
				for _, h := range c.heredocs {
					r.read(h, depth+1)
				}
				return
			}
			kind := strings.TrimSpace(prog + " " + strings.ToLower(path.Base(first(w[i+1:])))) // a script file
			switch {
			case listed(r.heavy, prog, kind):
				r.any, r.isHeavy = true, true
				r.name(kind)
			case listed(r.light, prog, kind):
				r.any = true
				r.name(kind)
			default:
				r.unknown(kind)
			}
			return
		default:
			r.program(prog, w[i+1:], c.heredocs)
			return
		}
	}
}

func (r *memReader) program(prog string, args, heredocs []string) {
	sub := first(args)
	if (strings.HasPrefix(prog, "python") || strings.HasPrefix(prog, "pypy")) && len(args) > 1 {
		for i, a := range args {
			if a == "-m" && i+1 < len(args) {
				r.program(args[i+1], args[i+2:], heredocs)
				return
			}
			if !strings.HasPrefix(a, "-") || a == "-c" {
				break
			}
		}
	}
	kind := prog
	if heavyTools[prog] {
		// Its first word is a task (gradlew assembleDebug), a later one may
		// be an option's value (ninja -C out).
		if len(args) > 0 && plainSubcommand(strings.ToLower(args[0])) {
			kind += " " + args[0]
		}
	} else if plainSubcommand(sub) {
		kind += " " + sub
		if p := positional(args); (sub == "run" || sub == "compose" || sub == "buildx") && len(p) > 1 && plainSubcommand(p[1]) {
			kind += " " + p[1] // npm run build is not npm run lint
		}
	}
	if interpreters[prog] && !plainSubcommand(sub) && sub != "" && inlineProgram(args) == "" {
		kind = prog + " " + path.Base(strings.ReplaceAll(sub, `\`, "/"))
	}
	switch {
	case listed(r.heavy, prog, strings.ToLower(kind)):
		r.any, r.isHeavy = true, true
	case listed(r.light, prog, strings.ToLower(kind)):
		r.any = true
	case quietTools[prog]:
		r.any = true
		return
	case heavyTools[prog] || heavySubs[prog][sub] || prog == "cmake" && hasArg(args, "--build"):
		r.any, r.isHeavy = true, true
	case lightTools[prog]:
		r.any = true
	case fileRunners[prog] || (prog == "node" || prog == "bun" || prog == "deno") && (hasArg(args, "--test") || sub == "test"):
		kind = prog + " test"
		if fileRunners[prog] {
			kind = prog
		}
		if namesFewFiles(args) {
			r.any = true
			kind += " (few files)"
		} else {
			r.any, r.isUnknown = true, true
		}
	case prog == "go" && sub == "test":
		if fewGoPackages(positional(args)[1:]) {
			r.any = true
			kind += " (few packages)"
		} else {
			r.any, r.isUnknown = true, true
		}
	case interpreters[prog]:
		r.any, r.isUnknown = true, true
		switch inline := inlineProgram(args); {
		case inline != "":
			kind = prog + " -c " + shortHash(inline)
		case sub != "":
			kind = prog + " " + path.Base(strings.ReplaceAll(sub, `\`, "/"))
		case len(heredocs) > 0:
			kind = prog + " " + shortHash(strings.Join(heredocs, "\n"))
		}
	default:
		r.any, r.isUnknown = true, true
	}
	r.name(kind)
}

// memProgName is a program's name whichever system's path it was typed
// with: C:\Editor\Unity.exe and ./gradlew are unity and gradlew.
func memProgName(p string) string {
	p = strings.ToLower(path.Base(strings.ReplaceAll(p, `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".com"} {
		p = strings.TrimSuffix(p, ext)
	}
	return p
}

// plainSubcommand says whether a word reads as a subcommand, not as a
// file or a value: letters, digits, dashes and colons, from a letter.
func plainSubcommand(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789:_-") == ""
}

func listed(names []string, prog, kind string) bool {
	for _, n := range names {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" && (n == prog || n == kind) {
			return true
		}
	}
	return false
}

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// maxFewFiles is how many files or packages still make a light test run.
const maxFewFiles = 3

// namesFewFiles says whether args name one to maxFewFiles files, and no
// folder or pattern that stands for more.
func namesFewFiles(args []string) bool {
	files := 0
	for _, a := range positional(args) {
		name, _, _ := strings.Cut(a, "::")
		switch {
		case strings.ContainsAny(name, "*?[{"):
			return false
		case path.Ext(name) != "" && !strings.HasSuffix(name, "/") && name != "." && name != "..":
			files++
		case strings.Contains(name, "/") || name == "." || name == "..":
			return false
		}
	}
	return files > 0 && files <= maxFewFiles
}

func fewGoPackages(pkgs []string) bool {
	n := 0
	for _, p := range pkgs {
		if strings.Contains(p, "...") || p == "std" || p == "all" {
			return false
		}
		if strings.HasPrefix(p, ".") || strings.Contains(p, "/") {
			n++
		}
	}
	return n <= maxFewFiles
}

// inlineProgram is the program given on the command line itself (-c, -e).
func inlineProgram(args []string) string {
	for i, a := range args {
		if (a == "-c" || a == "-e" || a == "--eval" || a == "-command") && i+1 < len(args) {
			return args[i+1]
		}
		if !strings.HasPrefix(a, "-") {
			return ""
		}
	}
	return ""
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}
