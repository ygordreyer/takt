package worker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/ssh"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/joblog"
)

// Takt talks to its Windows VMs over SSH: the image's OpenSSH Server, on a
// localhost port QEMU forwards to the guest. The key is the image's own,
// made when it was built, and so is the guest's host key, which every clone
// shares and the worker pins. SSH gives a job what the macOS VMs' guest
// agent does (a command with its output streamed back, stdin for the
// checkout) and needs nothing on the host but a free port.

// newWinKey writes a fresh ed25519 key to path and returns its public half
// as an authorized_keys line.
func newWinKey(path string) (string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, "takt windows image")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return "", err
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))), nil
}

// waitWinSSH connects to a VM's sshd as takt, retrying until it answers or
// timeout. With hostKey set the guest must have that key; without it the
// first key is accepted and handed to seen (an image's build).
func waitWinSSH(ctx context.Context, port int, keyPath, hostKey string, timeout time.Duration, seen func(ssh.PublicKey)) (*ssh.Client, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, err
	}
	hostCB := func(_ string, _ net.Addr, key ssh.PublicKey) error {
		if seen != nil {
			seen(key)
		}
		return nil
	}
	if hostKey != "" {
		want, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostKey))
		if err != nil {
			return nil, fmt.Errorf("the image's host key: %w", err)
		}
		hostCB = ssh.FixedHostKey(want)
	}
	cfg := &ssh.ClientConfig{
		User:            "takt",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: hostCB,
		Timeout:         15 * time.Second,
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(timeout)
	lastErr := errors.New("no answer")
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
			c, chans, reqs, herr := ssh.NewClientConn(conn, addr, cfg)
			if herr == nil {
				_ = conn.SetDeadline(time.Time{})
				return ssh.NewClient(c, chans, reqs), nil
			}
			conn.Close()
			lastErr = herr
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// winRun runs command in the guest (cmd.exe runs it, as OpenSSH's default
// shell on Windows) and returns its exit code; err is for a lost
// connection or ctx ending, not for the command failing.
func winRun(ctx context.Context, cl *ssh.Client, command string, stdin io.Reader, out io.Writer) (int, error) {
	sess, err := cl.NewSession()
	if err != nil {
		return 1, err
	}
	defer sess.Close()
	// The session copies stdout and stderr in goroutines of their own:
	// one writer for both must take one write at a time.
	w := &lockedWriter{w: out}
	sess.Stdout, sess.Stderr, sess.Stdin = w, w, stdin
	done := make(chan error, 1)
	go func() { done <- sess.Run(command) }()
	select {
	case <-ctx.Done():
		_ = sess.Close()
		return 124, ctx.Err()
	case err := <-done:
		var ee *ssh.ExitError
		switch {
		case err == nil:
			return 0, nil
		case errors.As(err, &ee):
			return ee.ExitStatus(), nil
		}
		return 1, err
	}
}

// winRunOutput is winRun that collects the output, failing on a non-zero exit.
func winRunOutput(ctx context.Context, cl *ssh.Client, command string, stdin io.Reader) (string, error) {
	var buf bytes.Buffer
	code, err := winRun(ctx, cl, command, stdin, &buf)
	if err != nil {
		return buf.String(), err
	}
	if code != 0 {
		return buf.String(), fmt.Errorf("exit %d: %s", code, strings.TrimSpace(lastLines(buf.String(), 6)))
	}
	return buf.String(), nil
}

// powershellCommand runs a PowerShell script through -EncodedCommand, so
// nothing in it is cmd.exe's to parse. Text output: with -EncodedCommand and
// redirected streams PowerShell otherwise answers in CLIXML.
func powershellCommand(script string) string {
	// Progress records would come out as CLIXML on stderr.
	u := utf16.Encode([]rune("$ProgressPreference = 'SilentlyContinue'\n" + script))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -InputFormat None -OutputFormat Text -EncodedCommand " + base64.StdEncoding.EncodeToString(b)
}

// shipToWindows copies a job's checkout into the guest as C:\w, with a
// shallow .git of its snapshot (and origin/<base> when there is one), like
// a CI checkout with fetch-depth 1, and the job's script as C:\takt\job.ps1.
// A tar stream over SSH: Windows has tar.exe built in, and it needs no
// shared folder (Windows' virtiofs would need WinFsp in the image).
// A job that builds against other repositories (--with) gets each of them
// the same way, at its place under C:\w beside its own checkout.
func shipToWindows(ctx context.Context, cl *ssh.Client, repos []winRepo, script string) error {
	var parts []jobTarPart
	// A submodule's sibling directory is inside the parent checkout.
	// Keep every temporary Git directory outside the trees being archived.
	tmp, err := os.MkdirTemp(filepath.Dir(repos[0].dir), ".wingit-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for i, r := range repos {
		gitDir := filepath.Join(tmp, fmt.Sprint(i))
		if err := shallowGitDir(r.dir, gitDir, r.baseBranch); err != nil {
			return fmt.Errorf("shallow git of %s: %w", path.Join("w", r.place), err)
		}
		parts = append(parts, jobTarPart{dir: r.dir, gitDir: gitDir, prefix: path.Join("w", r.place)})
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeJobTar(pw, parts, script)) }()
	_, err = winRunOutput(ctx, cl, `tar -xf - -C C:/`, pr)
	pr.Close()
	return err
}

// shallowGitDir makes dst a depth-1 .git of checkout's HEAD (detached) and
// of origin/<baseBranch>.
func shallowGitDir(checkout, dst, baseBranch string) error {
	gitship.FindGit()
	_ = os.RemoveAll(dst)
	git := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-c", "safe.directory=*", "-C", dst}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_LFS_SKIP_SMUDGE=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if out, err := exec.Command("git", "init", "--bare", "-q", dst).CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %v: %s", err, out)
	}
	src := "file://" + checkout
	if err := git("fetch", "-q", "--depth=1", src, "HEAD:refs/takt/head"); err != nil {
		return err
	}
	if baseBranch != "" {
		ref := "refs/remotes/origin/" + baseBranch
		if git("fetch", "-q", "--depth=1", src, ref+":"+ref) == nil {
			_ = git("symbolic-ref", "refs/remotes/origin/HEAD", ref)
		}
	}
	out, err := exec.Command("git", "-c", "safe.directory=*", "-C", dst, "rev-parse", "refs/takt/head").Output()
	if err != nil {
		return err
	}
	if err := git("update-ref", "--no-deref", "HEAD", strings.TrimSpace(string(out))); err != nil {
		return err
	}
	if err := git("update-ref", "-d", "refs/takt/head"); err != nil {
		return err
	}
	return git("config", "core.bare", "false")
}

// winRepo is a checkout shipToWindows copies in: dir on this machine, at
// place under C:\w (slash-separated; "" for C:\w itself), with origin/
// baseBranch in its shallow git when baseBranch is set.
type winRepo struct{ dir, place, baseBranch string }

// jobTarPart is a checkout in the job's tar: dir as prefix/..., its
// shallow git gitDir as prefix/.git/...
type jobTarPart struct{ dir, gitDir, prefix string }

// writeJobTar writes each checkout as w/... (or w/<place>/...), its shallow
// git as .git/... in it, and the job's script as takt/job.ps1. A symlink
// becomes a file holding its target, as Git for Windows checks symlinks out
// by default.
func writeJobTar(w io.Writer, parts []jobTarPart, script string) error {
	tw := tar.NewWriter(w)
	now := time.Now()
	// Each nested checkout has a separate part with its own shallow Git directory.
	checkouts := make(map[string]bool, len(parts))
	for _, part := range parts {
		checkouts[part.dir] = true
	}
	add := func(root, prefix string, skipGit bool) error {
		return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			if skipGit && (rel == ".git" || p != root && checkouts[p]) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			name := prefix
			if rel != "." {
				name = prefix + "/" + filepath.ToSlash(rel)
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch {
			case d.IsDir():
				return tw.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: info.ModTime()})
			case info.Mode()&fs.ModeSymlink != 0:
				target, err := os.Readlink(p)
				if err != nil {
					return err
				}
				if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(target)), ModTime: info.ModTime()}); err != nil {
					return err
				}
				_, err = io.WriteString(tw, target)
				return err
			case info.Mode().IsRegular():
				if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: int64(info.Mode().Perm()), Size: info.Size(), ModTime: info.ModTime()}); err != nil {
					return err
				}
				f, err := os.Open(p)
				if err != nil {
					return err
				}
				_, err = io.Copy(tw, f)
				f.Close()
				return err
			}
			return nil // sockets and such stay behind
		})
	}
	for _, p := range parts {
		if err := add(p.dir, p.prefix, true); err != nil {
			return err
		}
		if p.gitDir != "" {
			if err := add(p.gitDir, p.prefix+"/.git", false); err != nil {
				return err
			}
		}
	}
	// A BOM, so Windows PowerShell reads the script as UTF-8.
	body := "\ufeff" + script
	if err := tw.WriteHeader(&tar.Header{Name: "takt/job.ps1", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)), ModTime: now}); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, body); err != nil {
		return err
	}
	return tw.Close()
}

// psQuote quotes s for PowerShell: a single-quoted string, which expands
// nothing. PowerShell takes curly single quotes for quotes too.
func psQuote(s string) string {
	r := strings.NewReplacer("'", "''", "\u2018", "\u2018\u2018", "\u2019", "\u2019\u2019", "\u201a", "\u201a\u201a", "\u201b", "\u201b\u201b")
	return "'" + r.Replace(s) + "'"
}

// winJobScript is C:\takt\job.ps1: the job's environment, its directory
// (sub, slash-separated, within C:\w), the index of the shallow git, then
// the prepare step and the command, each run by cmd.exe exactly as given
// (`cmd /c` semantics; PowerShell is there as powershell.exe). PowerShell
// sets the environment because it quotes any value; --% hands the command
// line to cmd.exe untouched. repos are the places of the checkouts under
// C:\w whose index it reads (the job's own and those it builds against);
// none means C:\w itself.
func winJobScript(env, repos []string, sub, prepare, cmdline string) string {
	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Continue'\n")
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !validEnvName(k) || strings.EqualFold(k, "PATH") || strings.EqualFold(k, "HOME") {
			continue // Linux paths would break the guest's own
		}
		fmt.Fprintf(&b, "$env:%s = %s\n", k, psQuote(v))
	}
	if len(repos) == 0 {
		repos = []string{""}
	}
	for _, r := range repos {
		fmt.Fprintf(&b, "Set-Location -LiteralPath %s\n", psQuote(winJoin(`C:\w`, r)))
		b.WriteString("if (Test-Path -LiteralPath '.git') { git reset -q }\n")
	}
	if sub != "" || len(repos) > 1 {
		fmt.Fprintf(&b, "Set-Location -LiteralPath %s\n", psQuote(winJoin(`C:\w`, sub)))
	}
	if prepare != "" {
		fmt.Fprintf(&b, "$env:TAKT_PREPARE = %s\n", psQuote(prepare))
		fmt.Fprintf(&b, "[Console]::Write(%s)\n", psMark(joblog.PrepareStart))
		b.WriteString("cmd.exe --% /d /s /c \"%TAKT_PREPARE%\"\n")
		b.WriteString("if ($LASTEXITCODE -ne 0) { Write-Output \"takt: prepare failed (exit $LASTEXITCODE)\"; exit $LASTEXITCODE }\n")
		fmt.Fprintf(&b, "[Console]::Write(%s)\n", psMark(joblog.PrepareEnd))
	}
	fmt.Fprintf(&b, "$env:TAKT_COMMAND = %s\n", psQuote(cmdline))
	b.WriteString("cmd.exe --% /d /s /c \"%TAKT_COMMAND%\"\n")
	b.WriteString("exit $LASTEXITCODE\n")
	return b.String()
}

// psMark is one of joblog's marks in PowerShell.
func psMark(mark string) string {
	return "'" + strings.ReplaceAll(mark, "\x1b", "' + [char]27 + '") + "'"
}

// artifactRoot is a directory to list for artifact patterns, and how deep.
type artifactRoot struct {
	dir   string // slash-separated, within C:\w; "" for C:\w itself
	depth int    // 0: only its own files
}

// artifactRoots are the directories a set of glob patterns can match in:
// each pattern's literal leading directories, as deep as its remaining
// segments go.
func artifactRoots(patterns []string) []artifactRoot {
	var roots []artifactRoot
	seen := map[artifactRoot]bool{}
	for _, p := range patterns {
		p = path.Clean(filepath.ToSlash(p))
		if p == "." || path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") {
			continue
		}
		segs := strings.Split(p, "/")
		lit := 0
		for lit < len(segs)-1 && !strings.ContainsAny(segs[lit], `*?[\`) {
			lit++
		}
		r := artifactRoot{dir: strings.Join(segs[:lit], "/"), depth: len(segs) - lit - 1}
		if !seen[r] {
			seen[r] = true
			roots = append(roots, r)
		}
	}
	return roots
}

// matchArtifacts picks the guest's files (slash-separated, within C:\w)
// that patterns match, as filepath.Glob would on the host.
func matchArtifacts(files, patterns []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range files {
		for _, p := range patterns {
			if ok, _ := path.Match(path.Clean(filepath.ToSlash(p)), f); ok && !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// fetchWindowsArtifacts copies the files patterns match out of the guest's
// C:\w into checkout, where the coordinator collects them as from any job.
func fetchWindowsArtifacts(ctx context.Context, cl *ssh.Client, patterns []string, checkout string) (int, error) {
	roots := artifactRoots(patterns)
	if len(roots) == 0 {
		return 0, nil
	}
	var ps strings.Builder
	for _, r := range roots {
		dir := `C:\w`
		if r.dir != "" {
			dir += `\` + strings.ReplaceAll(r.dir, "/", `\`)
		}
		fmt.Fprintf(&ps, "Get-ChildItem -LiteralPath %s -Recurse -Depth %d -File -Force -ErrorAction SilentlyContinue | ForEach-Object { $_.FullName }\n", psQuote(dir), r.depth)
	}
	listing, err := winRunOutput(ctx, cl, powershellCommand(ps.String()), nil)
	if err != nil {
		return 0, err
	}
	var files []string
	for _, l := range strings.Split(listing, "\n") {
		l = strings.TrimSpace(l)
		if len(l) > 5 && strings.EqualFold(l[:5], `C:\w\`) {
			files = append(files, strings.ReplaceAll(l[5:], `\`, "/"))
		}
	}
	picked := matchArtifacts(files, patterns)
	if len(picked) == 0 {
		return 0, nil
	}
	sess, err := cl.NewSession()
	if err != nil {
		return 0, err
	}
	defer sess.Close()
	sess.Stdin = strings.NewReader(strings.Join(picked, "\n") + "\n")
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := sess.Start(`cd /d C:\w && tar -cf - -T -`); err != nil {
		return 0, err
	}
	n, xerr := extractTar(stdout, checkout)
	if werr := sess.Wait(); werr != nil && xerr == nil {
		xerr = fmt.Errorf("%v: %s", werr, strings.TrimSpace(stderr.String()))
	}
	return n, xerr
}

// extractTar writes a tar's regular files under dir, refusing any path
// that would land outside it.
func extractTar(r io.Reader, dir string) (int, error) {
	tr := tar.NewReader(r)
	n := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		rel := path.Clean(filepath.ToSlash(h.Name))
		if path.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") || strings.Contains(rel, ":") {
			continue
		}
		dst := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return n, err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return n, err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return n, err
		}
		if err := f.Close(); err != nil {
			return n, err
		}
		n++
	}
}
