package coord

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	"takt.now/takt"
	"takt.now/takt/internal/worker"

	"takt.now/takt/internal/install"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/selfupdate"
)

// Machines join by running one line the coordinator prints (takt
// join-command): it fetches the installer from the coordinator over TLS
// pinned to the coordinator's key, installs the binary and the worker
// service, and the worker dials in with a token. takt remove revokes the
// token, and the worker uninstalls itself when the coordinator says so.

// DefaultLinkAddr is where workers dial in and fetch the installer.
const DefaultLinkAddr = ":7743"

//go:embed install.sh.tmpl
var installScript string

// installPS1 is install.sh's counterpart for Windows (GET /install.ps1).
//
//go:embed install.ps1.tmpl
var installPS1 string

type joinToken struct {
	Hash    string    `json:"hash"`              // sha256 of the token; the token itself is never kept
	Machine string    `json:"machine,omitempty"` // bound on first connect
	Created time.Time `json:"created"`
	Revoked bool      `json:"revoked,omitempty"`
	Job     string    `json:"job,omitempty"`  // a Windows job's VM: good for that one job
	Host    string    `json:"host,omitempty"` // a Windows job's VM: the machine that runs it
	// Started: the job runs on the VM's worker, so a coordinator restarting
	// reattaches to it there once the worker dials in again.
	Started bool `json:"started,omitempty"`
	// Coordinator marks the token takt setup joined the coordinator's own
	// machine with.
	Coordinator bool `json:"coordinator,omitempty"`
	// NotUsed: the machine joins with Run jobs here off (takt join-command
	// --not-used), set in the same write that first records it, so no
	// fleet job lands there first. NotUsedDone once that write happened.
	NotUsed     bool `json:"not_used,omitempty"`
	NotUsedDone bool `json:"not_used_done,omitempty"`
	// For is the only name this token joins as, when whoever made it knew
	// the name: an approved request's, takt join's, the coordinator's own.
	For string `json:"for,omitempty"`
	// Takeover lets this token take its name from a machine that is in the
	// fleet: the person on the coordinator's machine said so (takt
	// join-command --replace). The coordinator's own machine always may.
	Takeover bool `json:"takeover,omitempty"`
	// Replace marks a join token a worker connected with: the worker is
	// handed a credential of its own in its place (credential), and the join
	// token goes once that one is used. Until then it still works, for a
	// worker that stopped before it stored the new one, and for a worker
	// from before this, which never takes one.
	Replace bool `json:"replace,omitempty"`
	// Replaces is, on a credential handed to a worker and not used yet, the
	// hash of the join token it replaces.
	Replaces string `json:"replaces,omitempty"`
}

type tokenStore struct {
	path string
	mu   sync.Mutex
	said map[string]bool // tokens whose refusal was logged
}

// UnusedTokenTTL is how long a join token nobody used stays valid.
const UnusedTokenTTL = 24 * time.Hour

func (t *tokenStore) load() []joinToken {
	var all []joinToken
	if data, err := os.ReadFile(t.path); err == nil {
		_ = json.Unmarshal(data, &all)
	}
	out := all[:0]
	for _, tok := range all {
		if tok.Machine == "" && time.Since(tok.Created) > UnusedTokenTTL {
			continue // never used, and expired
		}
		out = append(out, tok)
	}
	return out
}

// forget drops a token nobody has used yet (a VM setup that failed).
func (t *tokenStore) forget(tok string) {
	h := hashToken(tok)
	t.mu.Lock()
	defer t.mu.Unlock()
	toks := t.load()
	out := toks[:0]
	for _, x := range toks {
		if x.Hash != h || x.Machine != "" {
			out = append(out, x)
		}
	}
	_ = t.save(out)
}

func (t *tokenStore) save(toks []joinToken) error {
	data, _ := json.MarshalIndent(toks, "", " ")
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, t.path)
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// mint makes a new join token.
func (t *tokenStore) mint() (string, error) { return t.mintToken(joinToken{}) }

// takeNotUsed says whether name joined with a token that asked for Run jobs
// here off and that hasn't been applied yet, and marks it applied: a
// worker that connects again later keeps whatever was set since.
func (t *tokenStore) takeNotUsed(name string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	toks := t.load()
	found := false
	for i := range toks {
		// Every token of the machine: its join token and the credential
		// that replaces it both carry the wish.
		if toks[i].Machine == name && !toks[i].Revoked && toks[i].NotUsed && !toks[i].NotUsedDone {
			toks[i].NotUsedDone = true
			found = true
		}
	}
	return found && t.save(toks) == nil
}

// mintCoordinator makes the token the coordinator's own machine joins with.
func (t *tokenStore) mintCoordinator() (string, error) {
	return t.mintToken(joinToken{Coordinator: true})
}

func (t *tokenStore) mintToken(x joinToken) (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := "tkj_" + hex.EncodeToString(b)
	x.Hash, x.Created = hashToken(tok), time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	return tok, t.save(append(t.load(), x))
}

// coordinatorMachine says whether name joined as the coordinator's own
// machine.
func (t *tokenStore) coordinatorMachine(name string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.load() {
		if x.Machine == name && x.Coordinator && !x.Revoked {
			return true
		}
	}
	return false
}

var machineName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// auth checks a worker's token. An unused token binds to the name the
// worker gives, or only to the name it was made for. A name a machine in
// the fleet has (a token that isn't revoked) isn't given to another: a new
// token takes it only when the person on the coordinator's machine said so
// (Takeover), or when the worker shows the credential that has the name,
// as a machine that joins again with a new join line does. Its older
// tokens stop working then.
func (t *tokenStore) auth(tok string, hello link.Hello) (string, error) {
	return t.authReplacing(tok, hello, nil)
}

func (t *tokenStore) authReplacing(tok string, hello link.Hello, replace func(string) error) (string, error) {
	name := strings.ToLower(strings.TrimSuffix(hello.Machine, ".local"))
	if !machineName.MatchString(name) || name == "local" {
		return "", fmt.Errorf("machine name %q isn't usable; join with --name", hello.Machine)
	}
	h := hashToken(tok)
	t.mu.Lock()
	defer t.mu.Unlock()
	toks := t.load()
	for i := range toks {
		if toks[i].Hash != h {
			continue
		}
		if toks[i].Revoked {
			return "", link.ErrRevoked
		}
		if toks[i].Machine == "" {
			if want := tokenName(toks[i].For); want != "" && want != name {
				return "", fmt.Errorf("this token joins %s, not %s: join as %s (--name %s), or print a new line with takt join-command on the coordinator", want, name, want, want)
			}
			prev := ""
			if hello.Previous != "" {
				prev = hashToken(hello.Previous)
			}
			taken, same := false, false
			for j := range toks {
				if j != i && toks[j].Machine == name && !toks[j].Revoked {
					taken = true
					same = same || toks[j].Hash == prev
				}
			}
			if taken && !same && !toks[i].Takeover && !toks[i].Coordinator {
				if t.said == nil {
					t.said = map[string]bool{}
				}
				if !t.said[h] { // once a token: the worker dials again and again
					t.said[h] = true
					fmt.Fprintf(os.Stderr, "takt: a machine asked to join as %s, which is in the fleet already, and was turned away: takt join-command --replace %s prints a line that puts a machine in its place\n", name, name)
				}
				return "", fmt.Errorf("a machine named %s is in the fleet already, so this one can't join as %s: join under another name (--name), or on the coordinator's machine run takt remove %s first, or takt join-command --replace %s for a line that puts this machine in its place", name, name, name, name)
			}
			if replace != nil && !same && toks[i].Job == "" {
				if err := replace(name); err != nil {
					return "", err
				}
			}
			for j := range toks {
				if j != i && toks[j].Machine == name {
					toks[j].Revoked = true
				}
			}
			toks[i].Machine, toks[i].Replace = name, true
			if err := t.save(toks); err != nil {
				return "", err
			}
		}
		name = toks[i].Machine
		if toks, used := credentialUsed(toks, i); used {
			if err := t.save(toks); err != nil {
				return "", err
			}
		}
		return name, nil
	}
	return "", errors.New("unknown token: run takt join-command on the coordinator for a new join line")
}

// credentialUsed is toks without the join token that toks[i] replaces,
// when toks[i] is a credential used for the first time: the worker has
// stored it, so the join token has done its work.
func credentialUsed(toks []joinToken, i int) ([]joinToken, bool) {
	old := toks[i].Replaces
	if old == "" {
		return toks, false
	}
	toks[i].Replaces = ""
	out := toks[:0]
	for _, x := range toks {
		if x.Hash != old {
			out = append(out, x)
		}
	}
	return out, true
}

// credential hands the worker that just connected with join token tok a
// credential of its own, or "" when tok is one already (or a job VM's).
// The join token keeps working until the new one is used: a worker that
// stops before it stores it connects with the join token again and gets
// another, and the one it never stored is dropped.
func (t *tokenStore) credential(tok string) string {
	h := hashToken(tok)
	t.mu.Lock()
	defer t.mu.Unlock()
	toks := t.load()
	var join *joinToken
	out := toks[:0]
	for _, x := range toks {
		if x.Replaces == h {
			continue // handed out before, never used
		}
		out = append(out, x)
		if x.Hash == h && x.Replace && !x.Revoked && x.Job == "" {
			join = &out[len(out)-1]
		}
	}
	if join == nil {
		return ""
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	fresh := "tkw_" + hex.EncodeToString(b)
	x := *join
	x.Hash, x.Created, x.Replace, x.Replaces = hashToken(fresh), time.Now(), false, h
	if t.save(append(out, x)) != nil {
		return ""
	}
	return fresh
}

// machineFor returns the machine a joined, unrevoked token belongs to.
func (t *tokenStore) machineFor(tok string) string {
	h := hashToken(tok)
	t.mu.Lock()
	defer t.mu.Unlock()
	toks := t.load()
	for i, x := range toks {
		if x.Hash == h && !x.Revoked {
			if toks, used := credentialUsed(toks, i); used {
				_ = t.save(toks)
			}
			return x.Machine
		}
	}
	return ""
}

// pending says whether tok is a join token no worker has connected with
// yet: the machine joined (its config holds it), and its worker service
// binds it to the machine's name when it first connects.
func (t *tokenStore) pending(tok string) bool {
	h := hashToken(tok)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.load() {
		if x.Hash == h {
			return !x.Revoked && x.Machine == "" && x.Job == ""
		}
	}
	return false
}

// revoke revokes every token of a machine.
func (t *tokenStore) revoke(name string) bool {
	found, err := t.revokeDurable(name)
	return err == nil && found
}

func (t *tokenStore) revokeDurable(name string) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	raw, err := os.ReadFile(t.path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var toks []joinToken
	if err := json.Unmarshal(raw, &toks); err != nil {
		return false, err
	}
	found := false
	for i := range toks {
		if toks[i].Machine == name && !toks[i].Revoked {
			toks[i].Revoked = true
			found = true
		}
	}
	if !found {
		return false, nil
	}
	return true, t.save(toks)
}

// linkHosts are every name and address workers can reach the coordinator
// at, best first: TAKT_LINK_HOSTS (or TAKT_LINK_HOST) when set, else its
// .local name, its LAN addresses and, when Tailscale is up, its Tailscale
// name and address, so a machine off the LAN still finds it. The pinned key
// makes any of them safe to use.
func linkHosts() []string {
	if v := os.Getenv("TAKT_LINK_HOSTS"); v != "" {
		return splitHosts(v)
	}
	if h := os.Getenv("TAKT_LINK_HOST"); h != "" {
		return []string{h}
	}
	h, _ := os.Hostname()
	name := strings.TrimSuffix(h, ".local") + ".local"
	return defaultLinkHosts(name, announcesMDNS(), lanIPv4s(), tailscaleHosts())
}

// defaultLinkHosts names the coordinator by its .local name only when it
// announces that name over mDNS: Ubuntu Server has no avahi, and a join
// line naming vma.local failed on every other machine with "Could not
// resolve host". Its LAN addresses work either way.
func defaultLinkHosts(name string, announced bool, lan, tailscale []string) []string {
	var hosts []string
	if announced {
		hosts = append(hosts, name)
	}
	hosts = append(hosts, lan...)
	hosts = append(hosts, tailscale...)
	if len(hosts) == 0 {
		hosts = []string{name}
	}
	return splitHosts(strings.Join(hosts, ","))
}

// announcesMDNS reports whether this machine answers for its .local name
// on the network: a Mac always does (Bonjour); Linux does when avahi runs
// or systemd-resolved has mDNS on a link. Resolving the name here proves
// nothing: Ubuntu resolves its own .local name with no announcer running.
func announcesMDNS() bool {
	switch runtime.GOOS {
	case "darwin":
		return true
	case "linux":
		if _, err := os.Stat("/run/avahi-daemon/socket"); err == nil {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, _ := exec.CommandContext(ctx, "resolvectl", "status").Output()
		return strings.Contains(string(out), "+mDNS")
	}
	return false
}

// lanIPv4s are this machine's private IPv4 addresses on interfaces that are
// up, leaving out container and VM bridges and Tailscale (named separately).
func lanIPv4s() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || virtualInterface(ifc.Name) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && ipn.IP.IsPrivate() {
				out = append(out, ipn.IP.String())
			}
		}
	}
	return out
}

func virtualInterface(name string) bool {
	for _, p := range []string{"docker", "br-", "veth", "virbr", "vnet", "tailscale", "bridge", "lxc", "cni", "flannel", "podman"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func splitHosts(v string) []string {
	var out []string
	for _, h := range strings.Split(v, ",") {
		if h = strings.TrimSpace(h); h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// tailscaleHosts are this machine's Tailscale name and IPv4 address when
// Tailscale is running, else none.
func tailscaleHosts() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return nil
	}
	return parseTailscaleStatus(out)
}

func parseTailscaleStatus(data []byte) []string {
	var st struct {
		BackendState string
		Self         struct {
			DNSName      string
			TailscaleIPs []string
		}
	}
	if json.Unmarshal(data, &st) != nil || st.BackendState != "Running" {
		return nil
	}
	var hosts []string
	if n := strings.TrimSuffix(st.Self.DNSName, "."); n != "" {
		hosts = append(hosts, n)
	}
	for _, ip := range st.Self.TailscaleIPs {
		if a := net.ParseIP(ip); a != nil && a.To4() != nil {
			hosts = append(hosts, ip)
			break
		}
	}
	return hosts
}

// linkURLs are the coordinator's addresses as worker URLs, first the one a
// request came in on.
func (c *Coordinator) linkURLs(first string) []string {
	var urls []string
	if first != "" {
		urls = append(urls, "https://"+first)
	}
	for _, h := range linkHosts() {
		u := "https://" + net.JoinHostPort(h, c.linkPort)
		if !slices.Contains(urls, u) {
			urls = append(urls, u)
		}
	}
	return urls
}

// JoinLines are the lines that join a machine, sharing one token: the sh
// line for Linux and macOS, and the PowerShell line for Windows.
type JoinLines struct {
	Sh, PowerShell string
	// Installed joins a machine where takt is installed already, as a
	// package (Nix, a distribution's) installs it: takt worker join, with
	// no installer, as the user the worker runs for.
	Installed string
	// InstalledRoot is the same join as root, for a whole machine's
	// install: the token from a file, and no agent setup, which belongs to
	// the person the worker runs for.
	InstalledRoot string
}

// JoinOptions are what takt join-command can ask of the join line.
type JoinOptions struct {
	// NotUsed joins the machine with Run jobs here off: Takt sends it no
	// fleet job until someone turns it on.
	NotUsed bool `json:"not_used,omitempty"`
	// Host is the coordinator address the line fetches the installer from,
	// first among those the worker tries (a tunnel's or a tailnet's), with
	// or without a port.
	Host string `json:"host,omitempty"`
	// Probe makes the lines with no token in them (takt join checks the
	// address a host would dial before one is minted).
	Probe bool `json:"probe,omitempty"`
	// Name is the only name the line's token joins as, when it is known
	// (takt join <host>). Empty: the name the machine gives.
	Name string `json:"name,omitempty"`
	// Replace lets the machine take Name from one that is in the fleet
	// (takt join-command --replace NAME).
	Replace bool `json:"replace,omitempty"`
}

// token is the join token opts asks for.
func (opts JoinOptions) token() (joinToken, error) {
	name := tokenName(opts.Name)
	if name != "" && (!machineName.MatchString(name) || name == legacyLocal) {
		return joinToken{}, fmt.Errorf("%q isn't a machine name Takt takes (letters, digits and -)", opts.Name)
	}
	if opts.Replace && name == "" {
		return joinToken{}, errors.New("name the machine to replace")
	}
	return joinToken{NotUsed: opts.NotUsed, For: name, Takeover: opts.Replace}, nil
}

// tokenName is a machine's name as a worker's is read when it connects
// (auth): lower case, without .local.
func tokenName(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, ".local"))
}

var joinHostChars = regexp.MustCompile(`^[A-Za-z0-9._:\[\]%-]+$`)

// joinLineHost is the address a join line fetches the installer from when
// it isn't told one: an IP address, the LAN's before the tailnet's, as it
// needs nothing on the other machine. A fresh Linux server has no mDNS, so
// a line naming the coordinator's .local name failed there with "Could not
// resolve host"; the worker still tries that name, and every other address,
// after it. Addresses set in TAKT_LINK_HOSTS keep their order.
func joinLineHost() string {
	hosts := linkHosts()
	if os.Getenv("TAKT_LINK_HOSTS") != "" || os.Getenv("TAKT_LINK_HOST") != "" {
		return hosts[0]
	}
	return firstAddress(hosts)
}

// firstAddress is the first IP address in hosts, else the first host.
func firstAddress(hosts []string) string {
	for _, h := range hosts {
		if net.ParseIP(strings.Trim(h, "[]")) != nil {
			return h
		}
	}
	return hosts[0]
}

// joinBase is the URL the join line fetches the installer from: host (with
// the link port when it names none), else joinLineHost.
func joinBase(host, port string) (string, error) {
	if host == "" {
		return "https://" + net.JoinHostPort(joinLineHost(), port), nil
	}
	if !joinHostChars.MatchString(host) {
		return "", fmt.Errorf("--host %q: give a name or address, with a port or not (vpn-gateway.example or 100.64.0.7:7743)", host)
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return "https://" + host, nil
	}
	return "https://" + net.JoinHostPort(strings.Trim(host, "[]"), port), nil
}

// JoinCommand mints a token and returns the lines that join a machine.
func (c *Coordinator) JoinCommand(opts JoinOptions) (JoinLines, error) {
	lines, _, err := c.joinLine(opts)
	return lines, err
}

// joinHosts are the addresses a join line's worker tries, the one the line
// fetches the installer from first.
func joinHosts(opts JoinOptions) []string {
	first := opts.Host
	if first == "" {
		first = joinLineHost()
	}
	return splitHosts(first + "," + strings.Join(linkHosts(), ","))
}

// joinSelf is the worker config that joins this coordinator's own machine
// as name, over loopback, with a token that marks it the coordinator's.
func (c *Coordinator) joinSelf(name string) (link.WorkerConfig, error) {
	c.mu.Lock()
	port := c.linkPort
	c.mu.Unlock()
	if c.linkPin == "" || port == "" {
		return link.WorkerConfig{}, errors.New("the coordinator isn't listening for workers (takt serve --link)")
	}
	tok, err := c.tokens.mintToken(joinToken{Coordinator: true, For: name})
	if err != nil {
		return link.WorkerConfig{}, err
	}
	return link.WorkerConfig{URL: "https://" + net.JoinHostPort("127.0.0.1", port), Token: tok, Pin: c.linkPin, Name: name}, nil
}

func (c *Coordinator) joinLine(opts JoinOptions) (lines JoinLines, token string, err error) {
	if c.linkPin == "" {
		return lines, "", errors.New("the coordinator isn't listening for workers (takt serve --link)")
	}
	base, err := joinBase(opts.Host, c.linkPort)
	if err != nil {
		return lines, "", err
	}
	tok := "probe"
	if !opts.Probe {
		x, err := opts.token()
		if err != nil {
			return lines, "", err
		}
		if tok, err = c.tokens.mintToken(x); err != nil {
			return lines, "", err
		}
	}
	lines.Sh = shJoinLine(c.linkPin, base, tok)
	urls := c.linkURLs(strings.TrimPrefix(base, "https://"))
	lines.Installed = installedJoinLine(c.linkPin, urls, tok)
	lines.InstalledRoot = installedRootJoinLine(c.linkPin, urls)
	if prefix, hash, ok := keyPinParts(c.linkCert.Leaf); ok {
		lines.PowerShell = powerShellJoinLine(base, prefix, hash, tok)
	}
	return lines, tok, nil
}

// shJoinLine is the Linux and macOS join line. It runs the installer with
// sh -c rather than through a pipe, which would hide a failed download and
// exit 0: a download that fails runs a script that says so and exits 1.
// The installer runs nothing until its last line, so one cut short fails
// too. It has no single quotes but the pin's, so it runs as
// ssh <host> '<line>' as well.
func shJoinLine(pin, base, token string) string {
	failed := "echo takt: could not download the installer from " + base + ", so nothing was installed. If this machine reaches the coordinator at another address, print the line again there with takt join-command --host ADDRESS >&2; exit 1"
	return fmt.Sprintf(`sh -c "$(curl -fsSk --pinnedpubkey '%s' %s/install || echo "%s")" takt-install --token %s`, pin, base, failed, token)
}

// installedFlags are the flags both installed lines carry: the address the
// worker dials first, every address it retries, and the coordinator's pin.
// The URLs are quoted: a bracketed IPv6 address is a glob in zsh.
func installedFlags(pin string, urls []string) string {
	return fmt.Sprintf(`--url '%s' --urls '%s' --pin '%s'`, urls[0], strings.Join(urls, ","), pin)
}

// installedJoinLine joins a machine that has takt already: urls are the
// coordinator's addresses, the one the line names first. The token comes in
// --token, as the user the worker runs for.
func installedJoinLine(pin string, urls []string, token string) string {
	return fmt.Sprintf(`takt worker join %s --token %s`, installedFlags(pin, urls), token)
}

// installedRootJoinLine is the same join as root, for a whole machine's
// install, where the worker runs as its own account: the token comes from a
// file, which keeps it out of sudo's log and the process list, and no agent
// setup runs, as the person's own shell teaches their agents after.
func installedRootJoinLine(pin string, urls []string) string {
	return fmt.Sprintf(`sudo takt worker join %s --token-file FILE --no-agents`, installedFlags(pin, urls))
}

// powerShellJoinLine is the Windows join line: it fetches /install.ps1
// trusting only the coordinator's key (Windows PowerShell 5.1 has no
// curl --pinnedpubkey, so the line checks the key itself) and runs
// Join-Takt only when that worked: a failed download stops the line with
// one error, instead of going on to say Join-Takt isn't recognized. It has
// no double quotes, so it also runs as powershell -Command "<line>" from
// cmd or over SSH, where that error is an exit code of 1.
func powerShellJoinLine(base, keyPrefix, keyHash, token string) string {
	return "[Net.ServicePointManager]::SecurityProtocol=[Net.ServicePointManager]::SecurityProtocol -bor 3072;" +
		"$k=[Convert]::FromBase64String('" + keyPrefix + "');" +
		"[Net.ServicePointManager]::ServerCertificateValidationCallback={param($s,$c)" +
		"$x=New-Object Security.Cryptography.X509Certificates.X509Certificate2 $c;" +
		"[Convert]::ToBase64String([Security.Cryptography.SHA256]::Create().ComputeHash([byte[]]($k+$x.PublicKey.EncodedKeyValue.RawData))) -eq '" + keyHash + "'};" +
		"try{iex (New-Object Net.WebClient).DownloadString('" + base + "/install.ps1')}" +
		"catch{[Net.ServicePointManager]::ServerCertificateValidationCallback=$null;" +
		"throw ('takt: could not load the installer from " + base + ", so nothing was installed (' + $_.Exception.GetBaseException().Message + '). If this machine reaches the coordinator at another address, print the line again there with takt join-command --windows --host ADDRESS')};" +
		"Join-Takt -Token " + token
}

// keyPinParts splits what the pin hashes, the certificate's
// SubjectPublicKeyInfo, into the bytes before the key itself (base64) and
// gives the pin's hash: .NET hands a certificate check the key alone.
func keyPinParts(cert *x509.Certificate) (prefix, hash string, ok bool) {
	if cert == nil {
		return "", "", false
	}
	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	raw := cert.RawSubjectPublicKeyInfo
	rest, err := asn1.Unmarshal(raw, &spki)
	if err != nil || len(rest) != 0 || !bytes.HasSuffix(raw, spki.PublicKey.Bytes) {
		return "", "", false
	}
	sum := sha256.Sum256(raw)
	return base64.StdEncoding.EncodeToString(raw[:len(raw)-len(spki.PublicKey.Bytes)]), base64.StdEncoding.EncodeToString(sum[:]), true
}

// Drop the old connection before accepting the replacement worker.
func (c *Coordinator) authorizeWorker(token string, hello link.Hello) (string, error) {
	c.membershipMu.Lock()
	defer c.membershipMu.Unlock()
	return c.tokens.authReplacing(token, hello, func(name string) error {
		c.hub.Drop(name)
		return nil
	})
}

// RemoveMachine forgets a machine and revokes its tokens; a joined worker
// uninstalls itself when it next dials in.
func (c *Coordinator) RemoveMachine(name string) error {
	c.membershipMu.Lock()
	defer c.membershipMu.Unlock()
	_, ok, err := c.store.GetMachine(name)
	if err != nil {
		return err
	}
	revoked, err := c.tokens.revokeDurable(name)
	if err != nil {
		return err
	}
	if !ok && !revoked {
		return fmt.Errorf("no machine named %q", name)
	}
	if running, _ := c.store.ListJobsByStates(model.StateRunning); ok {
		for _, j := range running {
			if j.Machine == name {
				_ = c.Cancel(j.ID, "machine removed")
			}
		}
	}
	if ok {
		c.hub.Drop(name)
	}
	// Under c.mu, as a probe's answer is written: one asked before it
	// finds it gone, and doesn't add it back (probeRemoteSince).
	c.mu.Lock()
	err = c.store.DeleteMachine(name)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	// Its tunnel stays open a little: the worker dials in through it to
	// hear it was removed, and uninstalls itself.
	c.RemoveTunnel(name, tunnelLinger)
	c.triggerTick()
	return nil
}

// ServeLink listens for workers: their links, the installer, and binaries.
func (c *Coordinator) ServeLink(ctx context.Context, addr string) error {
	return c.serveLink(ctx, addr, net.Listen)
}

func (c *Coordinator) serveLink(ctx context.Context, addr string, listen func(string, string) (net.Listener, error)) error {
	ln, err := listen("tcp", addr)
	// At login the configured interface can come up after the service.
	const wsaAddrNotAvail = syscall.Errno(10049)
	for errors.Is(err, syscall.EADDRNOTAVAIL) || runtime.GOOS == "windows" && errors.Is(err, wsaAddrNotAvail) {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(3 * time.Second):
			ln, err = listen("tcp", addr)
		}
	}
	if err != nil {
		return err
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	c.mu.Lock()
	c.linkPort = port
	c.mu.Unlock()
	tlsLn := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{c.linkCert}, MinVersion: tls.VersionTLS12})
	mux := http.NewServeMux()
	mux.Handle(link.ConnectPath, c.hub)
	mux.HandleFunc("GET /install", c.serveInstaller)
	mux.HandleFunc("GET /install.ps1", c.serveInstallerPS1)
	mux.HandleFunc("GET /install.sh", c.serveInstallSh)
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, model.BuildVersion)
	})
	mux.HandleFunc("GET /bin/{file}", c.serveBinary)
	mux.HandleFunc("GET /bin/canary/{file}", c.serveCanaryBinary)
	mux.HandleFunc("POST /worker/upgrading", c.workerUpgrading)
	mux.HandleFunc("POST /worker/bye", c.workerBye)
	mux.HandleFunc("POST /worker/credential", c.workerCredential) // it stored the credential it was handed
	mux.HandleFunc("POST /worker/leave", c.workerLeave)           // takt uninstall on a worker: forget it now
	mux.HandleFunc("POST /worker/lid", c.workerLid)               // its lid closed or opened (lid.go)
	mux.HandleFunc("POST /worker/sleep", c.workerSleep)           // it is about to sleep, or woke (lid.go)
	c.addPairRoutes(mux)                                          // the installer's wizard, before the machine has a token
	mux.Handle("POST /worker/event", c.remoteClientAPI())         // a worker reports for the event log, with its token
	// The CLI and MCP on other joined machines, with their worker's token.
	mux.Handle(ClientPath+"/", http.StripPrefix(ClientPath, c.remoteClientAPI()))
	if c.registry != nil {
		mux.Handle("/v2/", c.registry)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 15 * time.Second}
	go func() {
		<-ctx.Done()
		// Stopping before the links close: a job attached over one must
		// see the coordinator going (the next one reattaches it), not a
		// worker that vanished ("lost the link" at every deploy).
		c.mu.Lock()
		c.stopping = true
		c.mu.Unlock()
		_ = srv.Close()
	}()
	err = srv.Serve(tlsLn)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (c *Coordinator) serveInstaller(w http.ResponseWriter, r *http.Request) {
	tmpl, err := template.New("install").Delims("[[", "]]").Parse(installScript)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript")
	_ = tmpl.Execute(w, installData(r.Host, c.linkURLs(r.Host), c.linkPin, model.BuildVersion))
}

// installData fills the join line's script. Packages says the package
// repositories have this version (a stable release), so a Linux machine
// installs Takt from them as takt.now/install does; a pre-release or
// development coordinator serves its own build instead, as does one whose
// TAKT_RELEASE_URL stands in for GitHub's releases (a lab's or a trial's,
// whose builds no repository has).
func installData(host string, urls []string, pin, version string) map[string]string {
	packages := ""
	if selfupdate.IsRelease(version) && !selfupdate.IsPrerelease(version) && os.Getenv("TAKT_RELEASE_URL") == "" {
		packages = "1"
	}
	return map[string]string{
		"URL":      "https://" + host,
		"URLs":     strings.Join(urls, ","),
		"Pin":      pin,
		"Version":  version,
		"Packages": packages,
	}
}

// serveInstallSh serves install.sh, the one-line installer, which the join
// line runs to install the package on Linux.
func (c *Coordinator) serveInstallSh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript")
	_, _ = io.WriteString(w, takt.InstallScript)
}

// serveInstallerPS1 serves Join-Takt, the Windows installer.
func (c *Coordinator) serveInstallerPS1(w http.ResponseWriter, r *http.Request) {
	prefix, hash, ok := keyPinParts(c.linkCert.Leaf)
	if !ok {
		http.Error(w, "the coordinator's key can't be pinned from PowerShell", http.StatusInternalServerError)
		return
	}
	tmpl, err := template.New("install.ps1").Delims("[[", "]]").Parse(installPS1)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_ = tmpl.Execute(w, map[string]string{
		"URL":       "https://" + r.Host,
		"URLs":      strings.Join(c.linkURLs(r.Host), ","),
		"Pin":       c.linkPin,
		"KeyPrefix": prefix,
		"KeyHash":   hash,
		"Version":   model.BuildVersion,
		"Elevate":   installPS1Elevate,
	})
}

// installPS1Elevate is the join line's administrator step: $cmd, which
// installs Takt for the whole machine, run as an administrator.
var installPS1Elevate = install.WindowsElevatedVar("cmd", "install Takt for the whole machine (it runs from boot, as an account of its own)",
	"To try again, run the line again. To install Takt for you alone, with no administrator, add -User at its end.")

// BinDir holds the takt binaries the coordinator serves to workers,
// takt-<os>-<arch>, put there by script/deploy-local.
func BinDir() string { return paths.BuildsDir() }

// The Windows build comes twice: takt.exe, and the windowless build of the
// same code (-H windowsgui) a Windows machine's Scheduled Task runs.
var binaryName = regexp.MustCompile(`^takt-(linux|darwin)-(amd64|arm64)$|^takt-(worker-)?windows-(amd64|arm64)\.exe$`)

// binaryPath is the file served as takt-<os>-<arch>: the build in BinDir
// when there is one, else the coordinator's own binary for its own OS and
// architecture. A coordinator installed from a release has nothing in
// BinDir, and its join line must still install takt on machines like it.
func binaryPath(file string) (string, bool) {
	p := filepath.Join(BinDir(), file)
	if _, err := os.Stat(p); err == nil {
		return p, true
	}
	own := "takt-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		own += ".exe"
		// The windowless build a Windows worker's task runs, installed
		// beside a Windows coordinator's takt.exe.
		if file == "takt-worker-windows-"+runtime.GOARCH+".exe" {
			if exe, err := os.Executable(); err == nil {
				w := filepath.Join(filepath.Dir(exe), "takt-worker.exe")
				_, err := os.Stat(w)
				return w, err == nil
			}
		}
	}
	if file != own {
		return p, false
	}
	// /proc/self/exe is the running build even after a package upgrade
	// replaced the file, so a worker gets the version X-Takt-Version names.
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", true
	}
	exe, err := os.Executable()
	return exe, err == nil
}

func (c *Coordinator) serveBinary(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !binaryName.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	p, ok := binaryPath(file)
	if !ok {
		fetched, err := fetchReleaseBuild(r.Context(), file)
		if err != nil {
			http.Error(w, fmt.Sprintf("this coordinator (%s/%s) has no %s (%v): put that build in %s", runtime.GOOS, runtime.GOARCH, file, err, BinDir()), http.StatusNotFound)
			return
		}
		p = fetched
	}
	w.Header().Set("X-Takt-Version", model.BuildVersion)
	http.ServeFile(w, r, p)
}

// workerCredential hears from a worker that it stored the credential it
// was handed in place of its join token: using it is what ends the join
// token (machineFor).
func (c *Coordinator) workerCredential(w http.ResponseWriter, r *http.Request) {
	if c.tokens.machineFor(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) == "" {
		http.Error(w, "unknown machine", http.StatusUnauthorized)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// A service update can run while the worker is disconnected. This
// display hint expires even if the worker never comes back.
func (c *Coordinator) workerUpgrading(w http.ResponseWriter, r *http.Request) {
	name := c.tokens.machineFor(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if name == "" {
		http.Error(w, "unknown machine", http.StatusUnauthorized)
		return
	}
	c.upgrading.Store(name, time.Now().Add(5*time.Minute))
	w.WriteHeader(http.StatusNoContent)
}

// workerBye records that a worker's system is shutting down.
func (c *Coordinator) workerBye(w http.ResponseWriter, r *http.Request) {
	name := c.tokens.machineFor(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if name == "" {
		http.Error(w, "unknown machine", http.StatusUnauthorized)
		return
	}
	// Under c.mu, as markOffline: the goodbye can arrive as the link drops,
	// and neither write may undo the other's.
	c.mu.Lock()
	if m, ok, _ := c.store.GetMachine(name); ok {
		m.ShutDownAt = time.Now()
		_ = c.store.UpsertMachine(m)
		fmt.Fprintf(os.Stderr, "takt: %s is shutting down\n", name)
	}
	c.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// workerLeave is takt uninstall on a joined machine: it forgets the
// machine as takt remove does, so the fleet doesn't list it offline for
// good. Only the machine's own token may, and never for the coordinator's
// own machine, which leaves with the fleet.
func (c *Coordinator) workerLeave(w http.ResponseWriter, r *http.Request) {
	name := c.tokens.machineFor(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if name == "" {
		http.Error(w, "unknown machine", http.StatusUnauthorized)
		return
	}
	if c.tokens.coordinatorMachine(name) {
		http.Error(w, "the coordinator's own machine leaves with the fleet", http.StatusConflict)
		return
	}
	if err := c.RemoveMachine(name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	fmt.Fprintf(os.Stderr, "takt: %s uninstalled Takt and left the fleet\n", name)
	w.WriteHeader(http.StatusNoContent)
}

// linkConnected registers a worker that dialed in and probes it at once.
func (c *Coordinator) linkConnected(name string, hello link.Hello) {
	c.upgrading.Delete(name)
	// Authorization can finish just before a retirement revokes this link.
	c.membershipMu.Lock()
	c.tokens.mu.Lock()
	revoked := false
	for _, token := range c.tokens.load() {
		if token.Machine == name {
			revoked = token.Revoked
			if !revoked {
				break
			}
		}
	}
	c.tokens.mu.Unlock()
	if revoked {
		c.membershipMu.Unlock()
		c.hub.Drop(name)
		return
	}
	linkUp := time.Now() // the hub holds the link by now; a drop after this wins over its probe
	self := c.tokens.coordinatorMachine(name)
	if self {
		c.adoptLegacyLocal(name)
	}
	m, ok, _ := c.store.GetMachine(name)
	if !ok {
		m = model.Machine{Name: name, OS: hello.OS, Arch: hello.Arch}
	}
	m.Coordinator = self
	// Joined with Run jobs here off: in the write that records it, before
	// any probe makes it online, so no fleet job lands there first.
	if c.tokens.takeNotUsed(name) && !m.Paused() {
		m.PausedSince = time.Now()
		if ok {
			_, _ = c.StopUsing(name, true)
		}
		fmt.Fprintf(os.Stderr, "takt: %s joined with Run jobs here off, as its join line asked\n", name)
	}
	m.VMsByDefault = hello.VMsByDefault && hello.OS == "windows"
	m.Version = hello.Version
	m.EphemeralJob = c.tokens.ephemeralJob(name)
	m.ShutDownAt = time.Time{}
	wasAsleep := m.Asleep()
	if m.LidClosed {
		// Asleep with its lid closed: it stays so until its probe says
		// the lid opened, so no job lands there in between.
		fmt.Fprintf(os.Stderr, "takt: %s connected with its lid closed; it takes jobs once the lid opens\n", name)
	} else {
		if wasAsleep {
			fmt.Fprintf(os.Stderr, "takt: %s woke up (asleep since %s)\n", name, m.AsleepSince.Local().Format("15:04"))
		}
		m.AsleepSince = time.Time{}
	}
	if m.WontWake() {
		fmt.Fprintf(os.Stderr, "takt: %s connected by itself; Takt wakes it for work again\n", name)
	}
	m.WakeFailures = 0 // it reconnected: wake packets get their chance again
	_ = c.store.UpsertMachine(m)
	c.membershipMu.Unlock()
	fmt.Fprintf(os.Stderr, "takt: %s connected (takt %s, %s/%s)\n", name, hello.Version, hello.OS, hello.Arch)
	go c.probeRemoteSince(m, false, linkUp) // it is online once it answers
	// Its worker may have restarted or rebooted: send its Interactive mode again.
	go c.applyInteractive(name)
	go c.applyCapabilities(name, false)
	go c.sendAcceptLabels(name)
	go c.reapJustConnected(name)
	c.mu.Lock()
	wokenByTakt := !c.wokeAt[name].IsZero() && time.Since(c.wokeAt[name]) < 5*time.Minute
	c.noteConnectedLocked(name, wasAsleep || wokenByTakt, time.Now())
	c.mu.Unlock()
	if wokenByTakt && hello.OS == "darwin" {
		// Takt woke it for work: make the dark wake a full one, or macOS puts
		// it back to sleep within seconds. A wake macOS made by itself is left
		// alone and ends in sleep again.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = c.hub.Call(ctx, name, []string{"stay-awake"}, nil, nil, nil)
		}()
	}
}

func (c *Coordinator) linkDisconnected(name string) {
	fmt.Fprintf(os.Stderr, "takt: %s disconnected\n", name)
	c.markOffline(name)
	m, ok, _ := c.store.GetMachine(name)
	if !ok {
		return
	}
	// An idle auto-sleep machine that drops off has almost surely gone back
	// to sleep (a Mac ending a maintenance wake, a Windows machine its own
	// idle timer put into Modern Standby): show it asleep, not offline.
	// Queued work it can run wakes it either way.
	// A worker restarting to update is back within seconds, so wait first.
	// One whose worker said its system was shutting down is off, not
	// asleep: the goodbye can come just after the link drops, so look again
	// after the wait.
	if m.AutoSleep && (m.CommandPower || m.Power.Ready()) && !m.Asleep() && m.ShutDownAt.IsZero() && !c.hasRunningJobs(name) {
		go func() {
			time.Sleep(DozedAfter)
			if c.hub.Connected(name) {
				return
			}
			busy := c.hasRunningJobs(name)
			c.mu.Lock()
			defer c.mu.Unlock()
			if m, ok, _ := c.store.GetMachine(name); ok && !m.Asleep() && m.ShutDownAt.IsZero() && !busy {
				m.AsleepSince = time.Now()
				m.Online = false
				_ = c.store.UpsertMachine(m)
				if !m.CommandPower && m.Power.SleepsItself {
					fmt.Fprintf(os.Stderr, "takt: %s is asleep (by its own idle timer)\n", name)
				} else {
					fmt.Fprintf(os.Stderr, "takt: %s went back to sleep\n", name)
				}
			}
		}()
	}
}

// DozedAfter is how long an idle auto-sleep machine stays away before Takt
// shows it as asleep rather than offline.
var DozedAfter = 30 * time.Second

func (c *Coordinator) hasRunningJobs(machine string) bool {
	running, _ := c.store.ListJobsByStates(model.StateRunning)
	for _, j := range running {
		if j.Machine == machine {
			return true
		}
	}
	return false
}

// serveCanaryBinary serves a build deploy-local staged for its canary,
// labelled with the version written beside it.
func (c *Coordinator) serveCanaryBinary(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !binaryName.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	v, err := os.ReadFile(filepath.Join(worker.CanaryStagingDir(), "VERSION"))
	if err != nil {
		http.Error(w, "no canary build is staged", http.StatusNotFound)
		return
	}
	w.Header().Set("X-Takt-Canary-Version", strings.TrimSpace(string(v)))
	http.ServeFile(w, r, filepath.Join(worker.CanaryStagingDir(), file))
}

// fetchCanary puts the staged build on the machine a canary job runs on.
func (c *Coordinator) fetchCanary(ctx context.Context, m model.Machine, version string, labels []string) error {
	return c.hub.Call(ctx, m.Name, c.jobLabels(m, labels).call("fetch-canary", version), nil, nil, nil)
}

// legacyLocal is what the coordinator called its own machine when it ran
// that machine's jobs itself, before its own worker joined like any other.
const legacyLocal = "local"

// adoptLegacyLocal moves the "local" machine's record, jobs and history to
// name, the coordinator's own worker that just joined, and attaches again
// to the jobs that kept running there across the upgrade.
func (c *Coordinator) adoptLegacyLocal(name string) {
	if name == legacyLocal {
		return
	}
	// Jobs submitted while the machine was "local" hold its secrets sealed
	// under that name. They move with the record, under the lock the
	// scheduler holds, so it never sees the boxes under one name and the
	// machine under the other (and fails those jobs as unplaceable). They
	// move also when the record moved earlier, under a coordinator that
	// stopped before it moved them.
	c.mu.Lock()
	c.renameSealedLocked(legacyLocal, name)
	if _, ok, _ := c.store.GetMachine(legacyLocal); !ok {
		c.mu.Unlock()
		return
	}
	err := c.store.RenameMachine(legacyLocal, name)
	c.mu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "takt: moving this machine's record from %q to %s: %v\n", legacyLocal, name, err)
		return
	}
	fmt.Fprintf(os.Stderr, "takt: this machine's jobs, history and settings are now under %s (they were under %q)\n", name, legacyLocal)
	c.reattachRunningJobs(name)
}
