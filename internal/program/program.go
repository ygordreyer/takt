// Package program finds the program a job's command begins with, and looks
// it up the way the job's shell would.
package program

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ToolFeature opens a feature that asks for a program by name: tool:ffmpeg.
const ToolFeature = "tool:"

var toolName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)

// ToolName is the program a feature asks for, and whether it asks for one.
// A name that is none ("tool:../x") is "".
func ToolName(feature string) (string, bool) {
	name, ok := strings.CutPrefix(feature, ToolFeature)
	if !ok {
		return "", false
	}
	if !toolName.MatchString(name) {
		return "", true
	}
	return name, true
}

// Words sh runs itself, or reads as syntax, in dash, bash, ksh or zsh.
var shWords = words(`! [ [[ ]] { } . : alias autoload bg bind bindkey break
	builtin caller case cd chdir command compgen complete compopt continue
	coproc declare dirs disable disown do done echo elif else emulate enable
	end esac eval exec exit export false fc fg fi float for foreach function
	functions getopts hash hist history if in integer jobs kill let limit
	local logout mapfile nameref nocorrect noglob popd print printf pushd pwd
	read readarray readonly rehash repeat return sched select set setopt
	shift shopt source suspend test then time times trap true type typeset
	ulimit umask unalias unfunction unhash unlimit unset unsetopt until vared
	wait whence where which while zmodload zstyle`)

// Words cmd.exe runs itself.
var cmdWords = words(`assoc break call cd chcp chdir cls color copy date del
	dir dpath echo endlocal erase exit for ftype goto if keys md mkdir mklink
	move path pause popd prompt pushd rd rem ren rename rmdir set setlocal
	shift start time title type ver verify vol`)

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// First is the program command begins with when sh (or cmd.exe) is certain
// to look it up as written, and "" otherwise: a builtin, an assignment, a
// variable, a substitution or a pattern. It is "" too for a command that
// goes on without that program (foo || bar, foo; bar): it may be meant to.
// Quotes and escapes are read as that shell reads them.
func First(command string, windows bool) string {
	if goesOn(command, windows) {
		return ""
	}
	s := strings.TrimLeft(command, " \t\r\n")
	word, rest, ok := "", "", false
	if !windows {
		word, rest, ok = shWord(s)
	} else if argv, quoted := SplitQuoted(s); quoted {
		// The worker writes these words again for cmd.exe, and puts one
		// with a space in double quotes.
		word = argv[0]
		ok = cmdCertain(word, strings.Contains(word, " "))
	} else {
		word, rest, ok = cmdWord(s)
	}
	if !ok || word == "" || strings.HasPrefix(word, "-") || strings.HasPrefix(word, "@") {
		return ""
	}
	if strings.HasPrefix(strings.TrimLeft(rest, " \t"), "(") {
		return "" // a function's definition
	}
	if !windows && shWords[word] {
		return ""
	}
	return word
}

func plain(c byte, also string) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(also, c) >= 0
}

// shWord takes the first word of s apart as sh does, and says whether that
// is certain.
func shWord(s string) (word, rest string, ok bool) {
	var b strings.Builder
	i := 0
	for ; i < len(s) && strings.IndexByte(" \t\r\n;&|", s[i]) < 0; i++ {
		switch c := s[i]; {
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return "", "", false
			}
			b.WriteString(s[i+1 : i+1+end])
			i += end + 1
		case c == '"':
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '$' || s[i] == '`' {
					return "", "", false
				}
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\\n", s[i+1]) >= 0 {
					i++
				}
				b.WriteByte(s[i])
			}
			if i >= len(s) {
				return "", "", false
			}
		case c == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case plain(c, "_./+@:,-"):
			b.WriteByte(c)
		default:
			return "", "", false
		}
	}
	word = b.String()
	// A quoted = may still be an assignment's, and a backslash or a control
	// character is more likely a misreading than part of a name.
	return word, s[i:], !strings.ContainsFunc(word, func(r rune) bool { return r < ' ' || r == 0x7f || r == '=' || r == '\\' })
}

// cmdWord is shWord for cmd.exe, where only double quotes quote and a
// backslash is part of a path. What ^ escapes isn't certain.
func cmdWord(s string) (word, rest string, ok bool) {
	var b strings.Builder
	i, quotes := 0, false
	for ; i < len(s) && strings.IndexByte(" \t\r\n&|", s[i]) < 0; i++ {
		switch c := s[i]; {
		case c == '"':
			end := strings.IndexByte(s[i+1:], '"')
			if end < 0 {
				return "", "", false
			}
			b.WriteString(s[i+1 : i+1+end])
			i, quotes = i+end+1, true
		case plain(c, `_.\+@:-`):
			b.WriteByte(c)
		default:
			return "", "", false
		}
	}
	word = b.String()
	return word, s[i:], cmdCertain(word, quotes)
}

var (
	// cmdDrive opens a path on a drive. C:tool and \tool depend on the
	// current folder and drive.
	cmdDrive = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	// cmdOdd is what cmd.exe reads as its own even in quotes, or no file
	// name can have.
	cmdOdd = regexp.MustCompile(`[%!"*?<>|\x00-\x1f]|[ .]$`)
)

// cmdCertain says whether cmd.exe is certain to look word up as a program.
// Unquoted, a / opens an option.
func cmdCertain(word string, quoted bool) bool {
	if cmdOdd.MatchString(word) {
		return false
	}
	path := word
	if cmdDrive.MatchString(word) {
		path = word[3:]
	} else if strings.HasPrefix(word, `\`) && !strings.HasPrefix(word, `\\`) || strings.Contains(word, "/") {
		return false
	}
	if strings.Contains(path, ":") || strings.Contains(path, "/") && !quoted {
		return false
	}
	// cd.. and echo\ and echo. are builtins too.
	if name := strings.IndexAny(word, ` .\/:+,;=()[]`); name >= 0 {
		word = word[:name]
	}
	return !cmdWords[strings.ToLower(word)]
}

// goesOn says whether something may follow command's first program when that
// fails. What it can't tell apart from that counts.
func goesOn(command string, windows bool) bool {
	s := strings.TrimSpace(command)
	quote := byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			if ch == '\\' && quote == '"' && !windows {
				i++
			} else if ch == quote {
				quote = 0
			}
		case ch == '\\' && !windows:
			i++
		case ch == '"' || ch == '\'' && !windows:
			quote = ch
		case ch == '\n' || ch == ';' && !windows:
			return true
		case ch == '|' && strings.HasPrefix(s[i:], "||"):
			return true
		case ch == '&':
			if strings.HasPrefix(s[i:], "&&") {
				i++
				continue
			}
			if i > 0 && s[i-1] == '>' || i+1 < len(s) && s[i+1] == '>' {
				continue // 2>&1, &>file
			}
			return true
		}
	}
	return false
}

// SplitQuoted parses exactly what takt run writes for a command given as
// several arguments: words in single quotes, separated by one space. A quote
// in one is closed, escaped and opened again.
func SplitQuoted(s string) ([]string, bool) {
	if !strings.HasPrefix(s, "'") {
		return nil, false
	}
	var words []string
	var cur strings.Builder
	i := 0
	for i < len(s) {
		if s[i] != '\'' {
			return nil, false
		}
		end := strings.IndexByte(s[i+1:], '\'')
		if end < 0 {
			return nil, false
		}
		cur.WriteString(s[i+1 : i+1+end])
		i += end + 2
		if strings.HasPrefix(s[i:], `\''`) {
			cur.WriteByte('\'')
			i += 2 // onto the quote that reopens the word
			continue
		}
		words = append(words, cur.String())
		cur.Reset()
		if i == len(s) {
			return words, true
		}
		if s[i] != ' ' {
			return nil, false
		}
		i++
	}
	return nil, false
}

// IsPath says whether name is looked up as a path, not on the search path.
func IsPath(name string) bool { return strings.ContainsAny(name, `/\`) }

// Missing says whether name is certainly not there for a job with the
// environment env that runs in dir. Whatever can't be read, or is there and
// can't be run, isn't missing: the shell has the better words for that.
func Missing(name, dir string, env []string, windows bool) bool {
	if name == "" {
		return false
	}
	at := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	var exts []string
	if windows {
		exts = append(exts, "")
		pathext := getenv(env, "PATHEXT", true)
		if pathext == "" {
			pathext = ".COM;.EXE;.BAT;.CMD"
		}
		for _, e := range strings.Split(pathext, ";") {
			if e != "" {
				exts = append(exts, e)
			}
		}
	} else {
		exts = []string{""}
	}
	gone := func(p string) bool {
		for _, e := range exts {
			st, err := os.Stat(at(p) + e)
			if err == nil && !st.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist) && !notDir(err) {
				return false
			}
		}
		return true
	}
	if IsPath(name) {
		return gone(name)
	}
	path := getenv(env, "PATH", windows)
	if path == "" {
		return false // the shell has a default of its own
	}
	if windows && !gone(name) { // cmd.exe looks in the folder first
		return false
	}
	for _, d := range strings.Split(path, string(os.PathListSeparator)) {
		if windows {
			d = strings.Trim(d, `"`)
			if d == "" {
				continue
			}
		}
		if strings.HasPrefix(d, "~") {
			return false // some shells expand it
		}
		if !gone(filepath.Join(at(d), name)) {
			return false
		}
	}
	return true
}

// getenv is the value the last of env's entries gives key.
func getenv(env []string, key string, fold bool) string {
	for i := len(env) - 1; i >= 0; i-- {
		k, v, _ := strings.Cut(env[i], "=")
		if k == key || fold && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}
