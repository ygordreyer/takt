package program

import (
	"os"
	"path/filepath"
	"runtime"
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
		{"'my tool' x", "", ""},
		{"'a'b", "", ""},
		{"./run.sh", "./run.sh", ""},
		{`tools\run.bat`, "", `tools\run.bat`},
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
