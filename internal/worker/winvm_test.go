//go:build !windows

package worker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/program"
	"time"
)

// The tests run on machines that may have KVM: keep the Windows image's
// note out of other tests' readiness, and never start a real build.
func TestMain(m *testing.M) {
	os.Setenv("TAKT_WINDOWS_VMS", "off")
	paths.IgnoreSystemInstall() // never the machine's real system install (/etc/takt/system.json)
	// Tests set HOME to a temp dir; an operator's own TAKT_CACHE_DIR or
	// XDG dirs in the environment would point them back at real data.
	for _, k := range []string{"TAKT_CACHE_DIR", "TAKT_STATE_DIR", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME"} {
		os.Unsetenv(k)
	}
	os.Exit(m.Run())
}

// The image goes none (ask the coordinator) → downloading or building →
// ready, and stays ready: Windows 11 Pro doesn't expire. A failure waits
// for its retry with a note saying why and when, for the jobs waiting
// there, and the note never blocks the machine: only Windows jobs wait
// for the image.
func TestWindowsImageStateMachine(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)
	cases := []struct {
		name       string
		cur        *winImage
		st         winBuildState
		busy       bool
		keeper     winKeeperNote
		ready, ask bool
		note       string
		pct        int
	}{
		{"none", nil, winBuildState{}, false, winKeeperNote{}, false, true, "", 0},
		{"waiting on another host", nil, winBuildState{}, false, winKeeperNote{Detail: "waiting for workstation to build the Windows image (34%)"}, false, true, "waiting for workstation to build the Windows image (34%)", 0},
		{"downloading", nil, winBuildState{Phase: "downloading", What: "Windows", Done: 34 << 20, Total: 100 << 20}, true, winKeeperNote{}, false, false, "downloading Windows 34% of 100 MB", 34},
		{"pulling", nil, winBuildState{Phase: "downloading", What: winPullWhat, Done: 3329 << 20, Total: 9523 << 20}, true, winKeeperNote{}, false, false, "downloading the Windows image: 3.3 of 9.3 GB", 34},
		{"installing", nil, winBuildState{Phase: "installing", Done: 6 << 30}, true, winKeeperNote{}, false, false, "installing Windows, 6.0 GB written", 0},
		{"ready", &winImage{Format: winImageFormat, BuiltAt: now.AddDate(0, -6, 0)}, winBuildState{}, false, winKeeperNote{}, true, false, "", 0},
		{"older format", &winImage{Format: winImageFormat - 1, BuiltAt: now}, winBuildState{}, false, winKeeperNote{}, false, true, "", 0},
		{"failed, retry later", nil, winBuildState{Error: "no disk", FailedAt: now.Add(-time.Minute), NextTry: now.Add(9 * time.Minute)}, false, winKeeperNote{}, false, false, "failed: no disk; next try in 9 min", 0},
		{"failed, retry in hours", nil, winBuildState{Error: "no disk", NextTry: now.Add(110 * time.Minute)}, false, winKeeperNote{}, false, false, "failed: no disk; next try in 1 h 50 min", 0},
		{"failed, retry due", nil, winBuildState{Error: "no disk", FailedAt: now.Add(-11 * time.Minute), NextTry: now.Add(-time.Minute)}, false, winKeeperNote{}, false, true, "", 0},
		{"retrying", nil, winBuildState{Phase: "downloading", What: "Windows"}, true, winKeeperNote{}, false, false, "downloading Windows", 0},
	}
	for _, c := range cases {
		p := planWindowsImage(now, c.cur, c.st, c.busy, c.keeper)
		if p.Ready != c.ready || p.Need != c.ask {
			t.Errorf("%s: ready=%v ask=%v, want %v %v", c.name, p.Ready, p.Need, c.ready, c.ask)
		}
		switch {
		case c.note == "" && p.Note != nil:
			t.Errorf("%s: note %+v, want none", c.name, *p.Note)
		case c.note != "" && (p.Note == nil || p.Note.Detail != c.note):
			t.Errorf("%s: note %+v, want %q", c.name, p.Note, c.note)
		case p.Note != nil && (p.Note.Blocking || p.Note.Fix != "" || p.Note.What != "Windows image" || p.Note.Percent != c.pct):
			t.Errorf("%s: note %+v", c.name, *p.Note)
		}
	}
	for n, want := range map[int]time.Duration{1: 10 * time.Minute, 2: 30 * time.Minute, 3: 2 * time.Hour, 4: 6 * time.Hour, 9: 6 * time.Hour} {
		if got := winRetryDelay(n); got != want {
			t.Errorf("failure %d: retry after %s, want %s", n, got, want)
		}
	}
}

// A laptop on battery gets no image; one on mains power, or a desktop with
// a wireless mouse's battery, does.
func TestOnBattery(t *testing.T) {
	mk := func(supplies map[string][2]string) string {
		root := t.TempDir()
		for name, v := range supplies {
			_ = os.MkdirAll(filepath.Join(root, name), 0o755)
			_ = os.WriteFile(filepath.Join(root, name, "type"), []byte(v[0]+"\n"), 0o644)
			if v[0] == "Battery" {
				_ = os.WriteFile(filepath.Join(root, name, "scope"), []byte(v[1]+"\n"), 0o644)
			} else {
				_ = os.WriteFile(filepath.Join(root, name, "online"), []byte(v[1]+"\n"), 0o644)
			}
		}
		return root
	}
	cases := []struct {
		supplies map[string][2]string
		want     bool
	}{
		{map[string][2]string{"BAT0": {"Battery", "System"}, "AC": {"Mains", "0"}}, true},
		{map[string][2]string{"BAT0": {"Battery", "System"}, "AC": {"Mains", "1"}}, false},
		{map[string][2]string{"hidpp_battery_0": {"Battery", "Device"}}, false},
		{map[string][2]string{}, false},
	}
	for _, c := range cases {
		if got := onBatteryIn(mk(c.supplies)); got != c.want {
			t.Errorf("%v: %v", c.supplies, got)
		}
	}
}

// A KVM host without libvirt needs setup for Windows jobs only, with the
// command for its distro, listing only what's missing.
func TestWindowsHostNeedsSetupWithTheFix(t *testing.T) {
	cases := []struct {
		check winHostCheck
		fix   string
	}{
		{winHostCheck{KVMWritable: true, Missing: []string{"virsh", "virtqemud"}, Distro: " arch"}, "sudo pacman -Syu --needed libvirt"},
		{winHostCheck{KVMWritable: true, Missing: []string{"virsh", "virtqemud", "qemu-system-x86_64", "qemu-img", "OVMF"}, Distro: " arch"}, "sudo pacman -Syu --needed libvirt qemu-system-x86 qemu-img edk2-ovmf"},
		{winHostCheck{KVMWritable: true, Missing: []string{"virsh", "OVMF"}, Distro: " ubuntu debian"}, "sudo apt install libvirt-clients ovmf"},
		{winHostCheck{KVMWritable: true, Missing: []string{"qemu-img"}, Distro: " fedora"}, "sudo dnf install qemu-img"},
		{winHostCheck{KVMWritable: false, User: "alice", Distro: " arch"}, "sudo usermod -aG kvm alice"},
	}
	for _, c := range cases {
		item, bad := winHostItem(c.check)
		if !bad || !strings.HasPrefix(item.Fix, c.fix) || item.Blocking || item.What != "Windows VMs" {
			t.Errorf("%+v: %v %+v, want fix %q", c.check, bad, item, c.fix)
		}
	}
	if item, bad := winHostItem(winHostCheck{KVMWritable: true, Distro: " arch"}); bad {
		t.Errorf("a host with everything needs %+v", item)
	}
}

func TestWindowsDomainXML(t *testing.T) {
	d := winDomain{Name: "takt-winvm-20261130-120000-abcdef01-r1", Cores: 4, MemMB: 8192, Disk: "/scratch/jobs/a&b/disk.qcow2", DiskCache: "unsafe",
		Code: "/usr/share/edk2/x64/OVMF_CODE.4m.fd", Vars: "/scratch/jobs/x/vars.fd", SSHPort: 40022}
	x := d.XML()
	var parsed struct {
		Name   string `xml:"name"`
		Memory int    `xml:"memory"`
		VCPU   int    `xml:"vcpu"`
		Disks  []struct {
			Device string `xml:"device,attr"`
			Source struct {
				File string `xml:"file,attr"`
			} `xml:"source"`
			Driver struct {
				Cache string `xml:"cache,attr"`
			} `xml:"driver"`
			Boot struct {
				Order int `xml:"order,attr"`
			} `xml:"boot"`
		} `xml:"devices>disk"`
	}
	if err := xml.Unmarshal([]byte(x), &parsed); err != nil {
		t.Fatalf("not XML: %v\n%s", err, x)
	}
	if parsed.Name != d.Name || parsed.Memory != 8192 || parsed.VCPU != 4 || len(parsed.Disks) != 1 {
		t.Fatalf("%+v", parsed)
	}
	if disk := parsed.Disks[0]; disk.Source.File != d.Disk || disk.Driver.Cache != "unsafe" || disk.Boot.Order != 1 {
		t.Fatalf("disk %+v", disk)
	}
	for _, want := range []string{"cores='4'", "<loader readonly='yes' type='pflash'>/usr/share/edk2/x64/OVMF_CODE.4m.fd</loader>",
		"<nvram>/scratch/jobs/x/vars.fd</nvram>", "hostfwd=tcp:127.0.0.1:40022-:22", "e1000e,netdev=taktnet,bus=pcie.0,addr=0x10", "<hyperv mode='custom'>", "machine='q35'"} {
		if !strings.Contains(x, want) {
			t.Errorf("no %q in\n%s", want, x)
		}
	}

	// The build boots its install disc first, then the disk.
	d.CDROMs = []string{"/dl/win.iso", "/dl/virtio-win.iso", "/img/answer.iso"}
	d.DiskCache = ""
	parsed.Disks = nil
	if err := xml.Unmarshal([]byte(d.XML()), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Disks) != 4 || parsed.Disks[0].Boot.Order != 2 || parsed.Disks[0].Driver.Cache != "writeback" ||
		parsed.Disks[1].Device != "cdrom" || parsed.Disks[1].Source.File != "/dl/win.iso" || parsed.Disks[1].Boot.Order != 1 || parsed.Disks[2].Boot.Order != 0 {
		t.Fatalf("build disks %+v", parsed.Disks)
	}
}

func TestOverlayArgsBackTheJobDiskWithTheImage(t *testing.T) {
	got := overlayArgs("/img/disk.qcow2", "/jobs/x/disk.qcow2")
	want := []string{"create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", "/img/disk.qcow2", "/jobs/x/disk.qcow2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
}

func TestWindowsJobDomainNames(t *testing.T) {
	name := winJobDomain("20261130-120000-abcdef01", 2)
	if name != "takt-winvm-20261130-120000-abcdef01-r2" || winJobOfDomain(name) != "20261130-120000-abcdef01" {
		t.Fatalf("%s → %s", name, winJobOfDomain(name))
	}
	if job, attempt, ok := winAttemptOfDomain(name); !ok || job != "20261130-120000-abcdef01" || attempt != 2 {
		t.Fatalf("attempt of %s: %s %d %v", name, job, attempt, ok)
	}
	for _, n := range []string{"takt-winbuild-20261130-120000", "takt-wincheck-x", "win11", "takt-20261130-120000-abcdef01-r1"} {
		if j := winJobOfDomain(n); j != "" {
			t.Errorf("%s belongs to job %q", n, j)
		}
	}
}

// The reaper destroys only VMs of job attempts the coordinator forgot
// (including an earlier attempt of a job it still runs), never the image
// build's, a windows-run's or anything not Takt's, and deletes overlays,
// join discs and runtime directories nothing runs.
func TestReapWindowsVMs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("TAKT_CACHE_DIR", "")
	const kept, gone, orphan = "20261130-120000-aaaaaaaa", "20261130-120000-bbbbbbbb", "20261130-120000-cccccccc"
	running := []string{"takt-winvm-" + kept + "-r1", "takt-winvm-" + kept + "-r0", "takt-winvm-" + gone + "-r1", "takt-winvm-windows-run-20261130-120000-r0", "takt-winbuild-20261130-120000", "someone-elses-vm"}
	var destroyed []string
	old := virsh
	virsh = func(_ context.Context, args ...string) (string, error) {
		switch args[0] {
		case "list":
			return strings.Join(running, "\n") + "\n", nil
		case "destroy":
			destroyed = append(destroyed, args[1])
		}
		return "", nil
	}
	defer func() { virsh = old }()
	jobs := t.TempDir()
	for _, n := range []string{"takt-winvm-" + kept + "-r1", "takt-winvm-" + kept + "-r0", "takt-winvm-" + gone + "-r1", "takt-winvm-" + orphan + "-r3", "takt-winvm-windows-run-20261130-120000-r0"} {
		if err := os.MkdirAll(filepath.Join(jobs, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(jobs, "takt-winvm-"+gone+"-r1-join.iso"), nil, 0o600)
	rt := JobRuntimeDir(gone, 1)
	_ = os.MkdirAll(rt, 0o700)
	reapable := func(job string, attempt int) bool {
		return !(job == kept && attempt == 1) && coordinatorJobID.MatchString(job)
	}
	reaped := reapWindowsVMs(reapable, jobs)
	sort.Strings(reaped)
	sort.Strings(destroyed)
	if want := []string{"takt-winvm-" + kept + "-r0", "takt-winvm-" + gone + "-r1"}; !reflect.DeepEqual(reaped, want) || !reflect.DeepEqual(destroyed, want) {
		t.Fatalf("reaped %v, destroyed %v", reaped, destroyed)
	}
	var left []string
	entries, _ := os.ReadDir(jobs)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	sort.Strings(left)
	if want := []string{"takt-winvm-" + kept + "-r1", "takt-winvm-windows-run-20261130-120000-r0"}; !reflect.DeepEqual(left, want) {
		t.Fatalf("left %v", left)
	}
	if _, err := os.Stat(rt); !os.IsNotExist(err) {
		t.Fatal("the reaped attempt's runtime directory is still there")
	}
}

// A reaper that can't list the VMs touches nothing.
func TestReapWindowsVMsWithoutLibvirtTouchesNothing(t *testing.T) {
	old := virsh
	virsh = func(context.Context, ...string) (string, error) { return "", os.ErrNotExist }
	defer func() { virsh = old }()
	jobs := t.TempDir()
	dir := filepath.Join(jobs, "takt-winvm-20261130-120000-bbbbbbbb-r1")
	_ = os.MkdirAll(dir, 0o755)
	reapWindowsVMs(func(string, int) bool { return true }, jobs)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("deleted an overlay without knowing whether it runs")
	}
}

func TestWindowsCommandLine(t *testing.T) {
	cases := map[string]string{
		"'cmd' '/c' 'ver'":                        "cmd /c ver",
		"'cargo' 'build' '--release'":             "cargo build --release",
		"'echo' 'a b' 'it'\\''s'":                 `echo "a b" it's`,
		"'cmd' '/c' 'echo a&b'":                   `cmd /c "echo a&b"`,
		"'git' 'commit' '-m' 'say \"hi\"'":        `git commit -m "say \"hi\""`,
		"'dir' 'C:\\some path\\'":                 `dir "C:\some path\\"`,
		"'x' ''":                                  `x ""`,
		"cargo build && cargo test":               "cargo build && cargo test",
		"cmd /c ver":                              "cmd /c ver",
		"'unterminated":                           "'unterminated",
		"'a''b'":                                  "'a''b'",
		"'powershell' '-Command' 'Get-ChildItem'": "powershell -Command Get-ChildItem",
	}
	for in, want := range cases {
		if got := winCommandLine(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
	// What windows-run (and takt run's client) writes comes back as argv.
	argv := []string{"echo", "it's", "a b", ""}
	if got, ok := program.SplitQuoted(joinQuotedWords(argv)); !ok || !reflect.DeepEqual(got, argv) {
		t.Fatalf("%v %v", got, ok)
	}
}

// cmd.exe gets a job's command as the person wrote it, in both ways a
// Windows job runs: CreateProcess' command line on a Windows worker, and a
// PowerShell script in a Windows VM, whose --% line expands %TAKT_COMMAND%
// once and passes the rest through, giving cmd.exe the same command line.
func TestWindowsCommandReachesCmdExeAsWritten(t *testing.T) {
	cases := map[string]string{
		"bundle install >NUL && rspec":           "bundle install >NUL && rspec",
		"bundle install >/dev/null && rspec":     "bundle install >NUL && rspec",
		"bundle install 2>/dev/null & echo done": "bundle install 2>NUL & echo done",
		"build >> /dev/null 2>&1":                "build >> NUL 2>&1",
		"x >/dev/null":                           "x >NUL",
		"(x >/dev/null)":                         "(x >NUL)",
		`echo "a b" | findstr a`:                 `echo "a b" | findstr a`,
		"set X=1 && echo %X%":                    "set X=1 && echo %X%",
		`set "CI=true" && rake 2>&1 | more`:      `set "CI=true" && rake 2>&1 | more`,
		`echo ">/dev/null" >/dev/null`:           `echo ">/dev/null" >NUL`,
		"cat a >/dev/nullx":                      "cat a >/dev/nullx",
		"ls /dev/null":                           "ls /dev/null",
		"'echo' '>/dev/null'":                    `echo ">/dev/null"`,
	}
	for in, want := range cases {
		got := winCommandLine(in)
		if got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
		if line := cmdExeLine(got); line != `cmd.exe /d /s /c "`+want+`"` {
			t.Errorf("%s: command line %s", in, line)
		}
		script := winJobScript(nil, nil, "", "", got)
		if !strings.Contains(script, "$env:TAKT_COMMAND = "+psQuote(want)+"\ncmd.exe --% /d /s /c \"%TAKT_COMMAND%\"\n") {
			t.Errorf("%s: script\n%s", in, script)
		}
	}
}

func TestWindowsJobScript(t *testing.T) {
	s := winJobScript([]string{"TAKT_JOB_ID=x", "API_KEY=it's\nmultiline", "PATH=/usr/bin", "bad-name=1"}, nil, "crates/app", "cargo fetch", "cargo build")
	for _, want := range []string{
		"$env:TAKT_JOB_ID = 'x'\n",
		"$env:API_KEY = 'it''s\nmultiline'\n",
		"Set-Location -LiteralPath 'C:\\w'\n",
		"git reset -q",
		"Set-Location -LiteralPath 'C:\\w\\crates\\app'\n",
		"$env:TAKT_PREPARE = 'cargo fetch'\n[Console]::Write('' + [char]27 + '_takt[' + [char]27 + '\\')\ncmd.exe --% /d /s /c \"%TAKT_PREPARE%\"\nif ($LASTEXITCODE -ne 0) { Write-Output \"takt: prepare failed (exit $LASTEXITCODE)\"; exit $LASTEXITCODE }\n[Console]::Write('' + [char]27 + '_takt]' + [char]27 + '\\')\n",
		"$env:TAKT_COMMAND = 'cargo build'\ncmd.exe --% /d /s /c \"%TAKT_COMMAND%\"\nexit $LASTEXITCODE\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q in\n%s", want, s)
		}
	}
	if strings.Contains(s, "/usr/bin") || strings.Contains(s, "bad-name") {
		t.Errorf("a Linux PATH or an invalid name got in:\n%s", s)
	}
}

func TestArtifactRootsAndMatching(t *testing.T) {
	roots := artifactRoots([]string{"dist/*.zip", "target/release/app.exe", "*.log", "../escape", "/abs", "a/*/b.txt"})
	want := []artifactRoot{{"dist", 0}, {"target/release", 0}, {"", 0}, {"a", 1}}
	if !reflect.DeepEqual(roots, want) {
		t.Fatalf("%+v", roots)
	}
	files := []string{"dist/app.zip", "dist/sub/x.zip", "target/release/app.exe", "build.log", "a/x/b.txt", "src/main.rs"}
	got := matchArtifacts(files, []string{"dist/*.zip", "target/release/app.exe", "*.log", "a/*/b.txt"})
	if want := []string{"dist/app.zip", "target/release/app.exe", "build.log", "a/x/b.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
}

func TestExtractTarStaysInItsDirectory(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, n := range []string{"dist/app.zip", "../evil", "/etc/evil", "C:/evil"} {
		_ = tw.WriteHeader(&tar.Header{Name: n, Typeflag: tar.TypeReg, Size: 2, Mode: 0o644})
		_, _ = tw.Write([]byte("ok"))
	}
	_ = tw.Close()
	dir := t.TempDir()
	n, err := extractTar(&buf, filepath.Join(dir, "checkout"))
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "checkout", "dist", "app.zip")); string(b) != "ok" {
		t.Fatal("artifact missing")
	}
	if _, err := os.Stat(filepath.Join(dir, "evil")); err == nil {
		t.Fatal("wrote outside the checkout")
	}
}

// The checkout goes in as w/..., its shallow git as w/.git/..., the script
// as takt/job.ps1; the checkout's own .git (borrowing the mirror's objects)
// stays behind, and a symlink becomes a file naming its target.
func TestWriteJobTar(t *testing.T) {
	co := t.TempDir()
	_ = os.MkdirAll(filepath.Join(co, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(co, "src", "main.rs"), []byte("fn main() {}"), 0o644)
	_ = os.MkdirAll(filepath.Join(co, ".git", "objects"), 0o755)
	_ = os.WriteFile(filepath.Join(co, ".git", "HEAD"), []byte("mirror"), 0o644)
	_ = os.Symlink("src/main.rs", filepath.Join(co, "link"))
	gd := t.TempDir()
	_ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("abc\n"), 0o644)
	var buf bytes.Buffer
	if err := writeJobTar(&buf, []jobTarPart{{dir: co, gitDir: gd, prefix: "w"}}, "exit 0\n"); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = string(b)
	}
	want := map[string]string{"w/": "", "w/src/": "", "w/src/main.rs": "fn main() {}", "w/link": "src/main.rs", "w/.git/": "", "w/.git/HEAD": "abc\n", "takt/job.ps1": "\ufeffexit 0\n"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("%v", files)
	}
}

func TestShallowGitDirIsTheSnapshotAndItsBase(t *testing.T) {
	co := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", co, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	_ = os.WriteFile(filepath.Join(co, "a"), []byte("1"), 0o644)
	git("add", "a")
	git("commit", "-qm", "one")
	base := git("rev-parse", "HEAD")
	git("update-ref", "refs/remotes/origin/main", base)
	_ = os.WriteFile(filepath.Join(co, "a"), []byte("2"), 0o644)
	git("commit", "-qam", "two")
	head := git("rev-parse", "HEAD")
	git("checkout", "-q", "--detach")

	dst := filepath.Join(t.TempDir(), "wingit")
	if err := shallowGitDir(co, dst, "main"); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "--git-dir", dst, "rev-parse", "HEAD", "refs/remotes/origin/main").Output()
	if err != nil || strings.Fields(string(out))[0] != head || strings.Fields(string(out))[1] != base {
		t.Fatalf("%s %v (want %s %s)", out, err, head, base)
	}
	if _, err := os.Stat(filepath.Join(dst, "shallow")); err != nil {
		t.Fatal("not shallow")
	}
	if out, _ := exec.Command("git", "--git-dir", dst, "config", "core.bare").Output(); strings.TrimSpace(string(out)) != "false" {
		t.Fatalf("core.bare=%s", out)
	}
}

// Microsoft's download API answers with the SKUs and then the links, as
// dockur's mido.sh reads them.
func TestWindowsDownloadAPIAnswers(t *testing.T) {
	sku, err := englishSKU(`{"Skus":[{"Id":"20047","Language":"English International"},{"Id":"20046","Language":"English"},{"Id":"1","Language":"German"}]}`)
	if err != nil || sku != "20046" {
		t.Fatalf("%q %v", sku, err)
	}
	link, err := x64Link(`{"ProductDownloadOptions":[{"Uri":"https://software.download.prss.microsoft.com/dbazure/Win11_25H2_English_Arm64.iso?t=1","DownloadType":2},{"Uri":"https://software.download.prss.microsoft.com/dbazure/Win11_25H2_English_x64_v2.iso?t=2","DownloadType":1}]}`)
	if err != nil || !strings.Contains(link, "Win11_25H2_English_x64_v2.iso") {
		t.Fatalf("%q %v", link, err)
	}
	if _, err := x64Link(`{"Errors":[{"Value":"Sentinel marked this request as rejected."}]}`); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a refusal: %v", err)
	}
	if !strings.Contains(winFallbackISO.URL, "CLIENT_CONSUMER_x64FRE_en-us.iso") {
		t.Fatal("the fallback isn't the consumer ISO")
	}
	id, _ := newUUID()
	if len(id) != 36 || id[14] != '4' {
		t.Fatalf("uuid %s", id)
	}
}

// The answer disc is plain ISO 9660 that Windows Setup reads: read it back
// as a CD drive would, and with bsdtar where it is installed.
func TestAnswerDiscIsISO9660(t *testing.T) {
	big := filepath.Join(t.TempDir(), "git.exe")
	payload := bytes.Repeat([]byte("0123456789"), 500000) // 5 MB, several sectors
	_ = os.WriteFile(big, payload, 0o644)
	files := []isoFile{
		{Name: "TAKTSETUP.PS1", Data: []byte(winFirstLogonScript)},
		{Name: "AUTOUNATTEND.XML", Data: []byte(winAnswerFile("pw"))},
		{Name: "GIT.EXE", Path: big},
		{Name: "EMPTY.TXT", Data: []byte{}},
	}
	var buf bytes.Buffer
	if err := writeISO(&buf, "takt", files, time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	img := buf.Bytes()
	if len(img)%isoSector != 0 {
		t.Fatalf("size %d", len(img))
	}
	pvd := img[16*isoSector:]
	if pvd[0] != 1 || string(pvd[1:6]) != "CD001" || strings.TrimSpace(string(pvd[40:72])) != "TAKT" {
		t.Fatal("no primary volume descriptor")
	}
	if total := binary.LittleEndian.Uint32(pvd[80:84]); int(total)*isoSector != len(img) || binary.BigEndian.Uint32(pvd[84:88]) != total {
		t.Fatalf("volume size %d for %d bytes", total, len(img))
	}
	root := pvd[156:190]
	rootLBA, rootSize := binary.LittleEndian.Uint32(root[2:6]), binary.LittleEndian.Uint32(root[10:14])
	got := map[string][]byte{}
	dir := img[rootLBA*isoSector : rootLBA*isoSector+rootSize]
	for off := 0; off < len(dir); {
		n := int(dir[off])
		if n == 0 {
			off = (off/isoSector + 1) * isoSector
			continue
		}
		r := dir[off : off+n]
		id := string(r[33 : 33+int(r[32])])
		if r[25]&2 == 0 {
			lba, size := binary.LittleEndian.Uint32(r[2:6]), binary.LittleEndian.Uint32(r[10:14])
			got[id] = img[int(lba)*isoSector : int(lba)*isoSector+int(size)]
		}
		off += n
	}
	want := map[string][]byte{"TAKTSETUP.PS1;1": []byte(winFirstLogonScript), "AUTOUNATTEND.XML;1": []byte(winAnswerFile("pw")), "GIT.EXE;1": payload, "EMPTY.TXT;1": {}}
	if len(got) != len(want) {
		t.Fatalf("files %v", keys(got))
	}
	for k, v := range want {
		if !bytes.Equal(got[k], v) {
			t.Errorf("%s differs (%d bytes, want %d)", k, len(got[k]), len(v))
		}
	}
	if _, err := exec.LookPath("bsdtar"); err == nil {
		p := filepath.Join(t.TempDir(), "answer.iso")
		_ = os.WriteFile(p, img, 0o644)
		out, err := exec.Command("bsdtar", "-tf", p).CombinedOutput()
		if err != nil {
			t.Fatalf("bsdtar: %v %s", err, out)
		}
		var listed []string
		for _, f := range strings.Fields(strings.ToUpper(string(out))) {
			if f != "." {
				listed = append(listed, f)
			}
		}
		sort.Strings(listed)
		if !reflect.DeepEqual(listed, []string{"AUTOUNATTEND.XML", "EMPTY.TXT", "GIT.EXE", "TAKTSETUP.PS1"}) {
			t.Fatalf("bsdtar lists %v", listed)
		}
	}
	if err := writeISO(io.Discard, "x", []isoFile{{Name: "autounattend.xml"}}, time.Now()); err == nil {
		t.Fatal("took a lowercase name")
	}
}

func keys(m map[string][]byte) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}
