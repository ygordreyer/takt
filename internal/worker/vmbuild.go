package worker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/registry"
	"takt.now/takt/internal/selfupdate"
)

// The takt inside a Linux VM (a Mac's Tart VM, a Windows machine's WSL 2
// distro) comes from the host, never from the network: the host gets the
// coordinator's build for Linux once per version (stageVMBuild), into a
// folder the VM sees (Takt's cache), and the VM installs it from there.
// Inside the VM, the coordinator's 127.0.0.1 is the VM itself (WSL 2's
// default NAT, Tart's), and a firewall may keep the VM from the host's
// other addresses (Windows counts WSL's network as Public), while the host
// itself always reaches its coordinator.

// coordGetter GETs a path from the coordinator.
type coordGetter func(ctx context.Context, path string) (*http.Response, error)

// linkGetter GETs from the coordinator over this worker's link: its
// addresses, trusted by its key pin.
func linkGetter() (coordGetter, error) {
	cfg, err := loadLinkConfig()
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 5 * time.Minute, Transport: link.PinnedTransport(cfg.Pin)}
	return func(ctx context.Context, path string) (*http.Response, error) {
		return getFromCoordinator(ctx, client, cfg, path)
	}, nil
}

// stageVMBuild puts the coordinator's takt build for Linux on arch, of
// version, in dir, and returns its path: the live build, or with canary the
// staged one, kept beside it. A build already there for that version is
// reused, so each version is fetched once.
func stageVMBuild(ctx context.Context, get coordGetter, dir, arch, version string, canary bool) (string, error) {
	name := "takt-linux-" + arch
	path, header := "/bin/"+name, "X-Takt-Version"
	if canary {
		path, header, name = "/bin/canary/"+name, "X-Takt-Canary-Version", name+"-canary"
	}
	dst := filepath.Join(dir, name)
	if raw, err := os.ReadFile(dst + ".version"); err == nil && strings.TrimSpace(string(raw)) == version {
		if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
			return dst, nil
		}
	}
	if selfupdate.Off() {
		return "", fmt.Errorf("takt %s for Linux isn't in %s: %w", version, dst, selfupdate.ErrOff)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	resp, err := get(ctx, path)
	if err != nil {
		return "", fmt.Errorf("getting takt %s for Linux from the coordinator: %w", version, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", fmt.Errorf("getting takt %s for Linux from the coordinator: %s %s", version, resp.Status, strings.TrimSpace(string(msg)))
	}
	if got := resp.Header.Get(header); got != version {
		if canary {
			return "", fmt.Errorf("the coordinator staged takt %q for Linux, not %q", got, version)
		}
		return "", fmt.Errorf("the coordinator serves takt %s for Linux, not this worker's %s; the worker updates itself to the coordinator's build, and its next job gets the matching one", got, version)
	}
	// Jobs that start together each write a file of their own, and either
	// puts it in place: the content is the same.
	f, err := os.CreateTemp(dir, name+".*.tmp")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_, err = io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("getting takt %s for Linux from the coordinator: %w", version, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return "", err
	}
	if err := os.WriteFile(dst+".version", []byte(version+"\n"), 0o644); err != nil {
		return "", err
	}
	return dst, nil
}

// vmRegistryAccess is how the takt in a Linux VM tries the coordinator's
// registry: each of the host's addresses as they are, and after one on
// loopback the same port at gw, the VM's default gateway, which is the
// host. Loopback reaches the host only where the VM shares its network
// (WSL's mirrored mode); in WSL 2's default NAT, or a Tart VM, the
// gateway does, when the host's firewall lets it. Neither reaching it
// costs nothing but a build here: the registry only saves building an
// image another machine built.
func vmRegistryAccess(acc registry.Access, gw string) registry.Access {
	if gw == "" {
		return acc
	}
	var urls []string
	add := func(u string) {
		if !slices.Contains(urls, u) {
			urls = append(urls, u)
		}
	}
	for _, raw := range acc.URLs {
		add(raw)
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			continue
		}
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(gw, port)
		} else {
			u.Host = gw
		}
		add(u.String())
	}
	acc.URLs = urls
	return acc
}

// parseDefaultGateway reads /proc/net/route for the default route's
// gateway, as an IPv4 address, or "".
func parseDefaultGateway(route string) string {
	for _, l := range strings.Split(route, "\n")[1:] {
		f := strings.Fields(l)
		if len(f) < 3 || f[1] != "00000000" || f[2] == "00000000" {
			continue
		}
		var g uint32
		if _, err := fmt.Sscanf(f[2], "%08X", &g); err != nil {
			continue
		}
		// The kernel writes it in the machine's byte order: little-endian
		// on amd64 and arm64.
		return net.IPv4(byte(g), byte(g>>8), byte(g>>16), byte(g>>24)).String()
	}
	return ""
}

// defaultGateway is this Linux machine's default gateway, or "".
func defaultGateway() string {
	raw, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	return parseDefaultGateway(string(raw))
}
