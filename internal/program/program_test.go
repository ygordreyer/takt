package program

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFirst(t *testing.T) {
	for _, tc := range []struct{ command, sh, cmd string }{
		{"ffmpeg -version", "ffmpeg", "ffmpeg"},
		{"  cargo build && cargo test", "cargo", "cargo"},
		{"make", "make", "make"},
		{"make;ls", "", ""},
		{"make\nls", "", ""},
		{"make || ls", "", ""},
		{"make & ls", "", ""},
		{"make && ls", "make", "make"},
		{"make 2>&1 | tee log", "make", "make"},
		{`python3 -c "a; b || c"`, "python3", "python3"},
		{`python3 -c 'a; b'`, "python3", "python3"},
		{"'ffmpeg' '-i' 'a b'", "ffmpeg", "ffmpeg"},
		{"'my tool' x", "my tool", ""},
		{"'my tool' 'x'", "my tool", "my tool"},
		{`"/no where/prog" x`, "/no where/prog", ""},
		{`"/nowhere/prog" x`, "/nowhere/prog", ""},
		{"'/no where/prog' x && y", "/no where/prog", ""},
		{`/no\ where/prog x`, "/no where/prog", ""},
		{`"/no where"/prog x`, "/no where/prog", ""},
		{`/no' 'where/"prog" x`, "/no where/prog", ""},
		{`"/a \"b\" \$c/prog"`, `/a "b" $c/prog`, ""},
		{`'it'\''s' 'x'`, "it's", "it's"},
		{`"ffmpeg" -i x`, "ffmpeg", "ffmpeg"},
		{`\ffmpeg -i x`, "ffmpeg", ""},
		{`"C:\Program Files\x\prog.exe" x`, "", `C:\Program Files\x\prog.exe`},
		{`'C:\Program Files\x\prog.exe' 'x y'`, "", `C:\Program Files\x\prog.exe`},
		{`"C:\Program Files"\x\prog.exe`, "", `C:\Program Files\x\prog.exe`},
		{`C:\"Program Files"\x\prog.exe`, `C:"Program`, `C:\Program Files\x\prog.exe`},
		{`"C:/Program Files/x/prog.exe" x`, "C:/Program Files/x/prog.exe", `C:/Program Files/x/prog.exe`},
		{`"\\server\a share\prog.exe" x`, "", `\\server\a share\prog.exe`},
		{`"tools dir\run.bat" x`, "", `tools dir\run.bat`},
		// cmd.exe's reading of these isn't certain, or depends on more.
		{`C:\Program^ Files\x\prog.exe x`, "", ""},
		{`"%ProgramFiles%\x\prog.exe" x`, "", ""},
		{`"!tool!" x`, "!tool!", ""},
		{`"tools/run" x`, "tools/run", ""},
		{`C:/x/prog x`, "C:/x/prog", ""},
		{"'C:/x/prog' 'x'", "C:/x/prog", ""},
		{`C:prog.exe x`, "C:prog.exe", ""},
		{`\tools\run.bat x`, "toolsrun.bat", ""},
		{`cd\tools && prog`, "cdtools", ""},
		{`"echo" hi`, "", ""},
		{`"echo.x" hi`, "echo.x", ""},
		{`"prog." hi`, "prog.", ""},
		// PowerShell's call operator is none of cmd.exe's, and what a
		// PowerShell is given to run is its own to look up.
		{`& "C:\no where\prog.exe" x`, "", ""},
		{"C:\\Program` Files\\prog.exe", "", ""},
		{`powershell -NoProfile -Command "& 'C:\no where\prog.exe' x"`, "powershell", "powershell"},
		{`"powershell" -File "C:\no where\x.ps1"`, "powershell", "powershell"},
		// Assignments, variables, substitutions and what doesn't end.
		{`"$TOOL" x`, "", "$TOOL"},
		{"\"`which x`\" y", "", "`which x`"},
		{`"/opt/$V/prog" x`, "", ""},
		{`$'/no\x20where/prog' x`, "", ""},
		{`CC="a b" make`, "", ""},
		{`"CC=x" make`, "", "CC=x"},
		{`C"C"=x make`, "", ""},
		{`"cd" x`, "", ""},
		{`e'c'ho x`, "", ""},
		{`"" x`, "", ""},
		{`"/no where/prog`, "", ""},
		{"'/no where/prog", "", ""},
		{`/no\`, "", ""},
		{`"/no where/prog" || x`, "", ""},
		{`"/no where/prog"; x`, "", ""},
		{`"prog"(x)`, "", ""},
		{`"prog"*`, "", ""},
		{"'a'b", "ab", ""},
		{"./run.sh", "./run.sh", ""},
		{`tools\run.bat`, "toolsrun.bat", `tools\run.bat`},
		{"/opt/x/bin/tool a", "/opt/x/bin/tool", ""},
		{"cd x && ffmpeg", "", ""},
		{"cd..", "cd..", ""},
		{"echo hi", "", ""},
		{"'echo' hi", "", ""},
		{"CC=clang make", "", ""},
		{"$TOOL x", "", ""},
		{"%TOOL% x", "", ""},
		{"`which x`", "", ""},
		{"~/bin/x", "", ""},
		{"!foo", "", ""},
		{"(ffmpeg)", "", ""},
		{"{ ffmpeg; }", "", ""},
		{"build() { :; }; build", "", ""},
		{"build () { :; }; build", "", ""},
		{"if true; then x; fi", "", ""},
		{"2>err ffmpeg", "", ""},
		{"ffmpeg>out", "", ""},
		{"# note\nffmpeg", "", ""},
		{"@echo off", "", ""},
		{"fo*o", "", ""},
		{"", "", ""},
	} {
		if got := First(tc.command, false); got != tc.sh {
			t.Errorf("sh, %q: %q, want %q", tc.command, got, tc.sh)
		}
		if got := First(tc.command, true); got != tc.cmd {
			t.Errorf("cmd, %q: %q, want %q", tc.command, got, tc.cmd)
		}
	}
}

// What First says of a command is what sh itself makes of its first word,
// for every short command of the characters that quote.
func TestFirstReadsAsShDoes(t *testing.T) {
	var commands, want []string
	var grow func(string, int)
	grow = func(s string, left int) {
		// The rest has to end its quotes, for sh to read them all at once.
		_, rest, _ := shWord(strings.TrimLeft(s, " "))
		if name := First(s, false); name != "" && !strings.ContainsAny(rest, "`('\"\\") {
			commands, want = append(commands, s), append(want, name)
		}
		if left > 0 {
			for _, c := range "a/ '\"\\$`=~*(" {
				grow(s+string(c), left-1)
			}
		}
	}
	grow("", 5)
	if len(commands) < 1000 {
		t.Fatalf("only %d commands", len(commands))
	}
	for _, name := range []string{"sh", "dash", "bash"} {
		sh, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		cmd := exec.Command(sh)
		cmd.Dir = t.TempDir()
		cmd.Stdin = strings.NewReader("f() { printf '%s\\n' \"$1\"; }\nf " + strings.Join(commands, "\nf ") + "\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %.500s", name, err, out)
		}
		got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
		if len(got) != len(want) {
			t.Fatalf("%s read %d words of %d", name, len(got), len(want))
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%q: %q, and %s reads %q", commands[i], want[i], name, got[i])
			}
		}
		t.Logf("%s: %d commands", name, len(commands))
	}
}

func TestMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths")
	}
	dir, bin := t.TempDir(), t.TempDir()
	for _, p := range []string{filepath.Join(bin, "tool"), filepath.Join(dir, "here"), filepath.Join(bin, "script.CMD")} {
		if err := os.WriteFile(p, nil, 0o644); err != nil { // not executable: the shell says so
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(bin, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=/none", "PATH=" + bin + ":" + filepath.Join(bin, "tool") + ":/no/such"}
	for name, want := range map[string]bool{"tool": false, "nope": true, "here": true, "./here": false, "./gone": true, "folder": true, "": false} {
		if got := Missing(name, dir, env, false); got != want {
			t.Errorf("%q missing: %v, want %v", name, got, want)
		}
	}
	if Missing("here", dir, []string{"PATH=" + bin + ":"}, false) {
		t.Error("an empty entry is the job's folder")
	}
	if Missing("nope", dir, nil, false) {
		t.Error("without a search path nothing is certain")
	}
	if Missing("here", dir, []string{"Path=" + bin}, true) || Missing("script", dir, []string{"Path=" + bin, "PathExt=.EXE;.CMD"}, true) || !Missing("nope", dir, []string{"Path=" + bin}, true) {
		t.Error("cmd.exe's lookup")
	}
}

func TestToolName(t *testing.T) {
	for f, want := range map[string]string{"tool:ffmpeg": "ffmpeg", "tool:g++": "g++", "tool:../x": "", "tool:": "", "tool:a b": ""} {
		if got, ok := ToolName(f); !ok || got != want {
			t.Errorf("%s: %q, %v", f, got, ok)
		}
	}
	if _, ok := ToolName("ffmpeg"); ok {
		t.Error("ffmpeg asks for no tool")
	}
}
