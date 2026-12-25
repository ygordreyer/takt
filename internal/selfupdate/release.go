package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
)

// A release publishes checksums.txt, the SHA-256 of each archive, and
// checksums.txt.sig, a raw Ed25519 signature of its exact bytes made with
// the release key (native-packages sign-checksums, release.yml). A machine
// that replaces itself with a release's build checks the signature with the
// public key it carries, then the archive's checksum, before it unpacks
// anything. There is no unsigned fallback.

//go:embed update-public-key.hex
var publicKeyHex string

// ErrNoKey: this build carries no release key (update-public-key.hex is
// empty), so it can't check a release's signature.
var ErrNoKey = errors.New("this build carries no key to check a release's signature with")

// PublicKey is the release key this build trusts.
func PublicKey() (ed25519.PublicKey, error) {
	h := strings.TrimSpace(publicKeyHex)
	if h == "" {
		return nil, ErrNoKey
	}
	key, err := hex.DecodeString(h)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("this build's release key isn't 64 hexadecimal digits")
	}
	return ed25519.PublicKey(key), nil
}

// HasKey says whether this build can check a release's signature.
func HasKey() bool {
	_, err := PublicKey()
	return err == nil
}

// VerifyChecksums checks sig, checksums.txt.sig, against sums with key.
func VerifyChecksums(sums, sig []byte, key ed25519.PublicKey) error {
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(key, sums, sig) {
		return errors.New("the release's checksums.txt isn't signed with Takt's release key")
	}
	return nil
}

// ReleaseBase is where the release of version is: TAKT_RELEASE_URL, as the
// installer reads it, else GitHub's.
func ReleaseBase(version string) string {
	if u := os.Getenv("TAKT_RELEASE_URL"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "https://github.com/crmne/takt/releases/download/v" + version
}

// buildName matches the builds a coordinator serves: takt-linux-arm64,
// takt-windows-amd64.exe, takt-worker-windows-amd64.exe.
var buildName = regexp.MustCompile(`^takt-(linux|darwin)-(amd64|arm64)$|^takt-(worker-)?windows-(amd64|arm64)\.exe$`)

// ArchiveFor is the release archive of version that holds build, and the
// build's file in it.
func ArchiveFor(build, version string) (archive, member string, err error) {
	m := buildName.FindStringSubmatch(build)
	if m == nil {
		return "", "", fmt.Errorf("no such build: %s", build)
	}
	if m[1] != "" {
		return fmt.Sprintf("takt_%s_%s_%s.tar.gz", version, m[1], m[2]), "takt", nil
	}
	member = "takt.exe"
	if m[3] != "" {
		member = "takt-worker.exe"
	}
	return fmt.Sprintf("takt_%s_windows_%s.zip", version, m[4]), member, nil
}

// Fetcher downloads a release's files.
type Fetcher struct {
	Progress func(int) // archive download percentage, when the server gives its size
	Client   *http.Client
	Key      ed25519.PublicKey
	sums     map[string][]byte // checksums.txt by version, once verified
	files    map[string][]byte // archives by URL, once checked
}

// Build is build from release version, checked against the release's
// signed checksums: the archive is downloaded once for all its builds.
func (f *Fetcher) Build(ctx context.Context, version, build string) ([]byte, error) {
	if Off() {
		return nil, ErrOff
	}
	archive, member, err := ArchiveFor(build, version)
	if err != nil {
		return nil, err
	}
	base := ReleaseBase(version)
	if f.sums == nil {
		f.sums, f.files = map[string][]byte{}, map[string][]byte{}
	}
	sums, ok := f.sums[version]
	if !ok {
		if sums, err = f.get(ctx, base+"/checksums.txt", 1<<20); err != nil {
			return nil, err
		}
		sig, err := f.get(ctx, base+"/checksums.txt.sig", 1<<10)
		if err != nil {
			return nil, fmt.Errorf("release %s has no signed checksums: %w", version, err)
		}
		if err := VerifyChecksums(sums, sig, f.Key); err != nil {
			return nil, err
		}
		f.sums[version] = sums
	}
	url := base + "/" + archive
	data, ok := f.files[url]
	if !ok {
		if data, err = get(ctx, f.Client, url, 300<<20, f.Progress); err != nil {
			return nil, err
		}
		if err := CheckSum(sums, archive, data); err != nil {
			return nil, err
		}
		f.files[url] = data
	}
	bin, err := ExtractMember(data, archive, member)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", archive, err)
	}
	return bin, nil
}

func (f *Fetcher) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	return Get(ctx, f.Client, url, limit)
}

// Get downloads url, up to limit bytes.
func Get(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	return get(ctx, client, url, limit, nil)
}

func get(ctx context.Context, client *http.Client, url string, limit int64, progress func(int)) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(WithProgress(resp, progress), limit))
}

// WithProgress reports bytes received as a percentage of the response size.
// Chunked downloads stay indeterminate.
func WithProgress(resp *http.Response, progress func(int)) io.Reader {
	if progress == nil || resp.ContentLength <= 0 {
		return resp.Body
	}
	return &progressReader{Reader: resp.Body, size: resp.ContentLength, report: progress}
}

type progressReader struct {
	io.Reader
	read, size int64
	last       int
	report     func(int)
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += int64(n)
	if pct := int(100 * r.read / r.size); pct > r.last {
		r.last = pct
		r.report(pct)
	}
	return n, err
}

// CheckSum checks data, the release's file name, against its line in sums.
func CheckSum(sums []byte, name string, data []byte) error {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			got := sha256.Sum256(data)
			if hex.EncodeToString(got[:]) != f[0] {
				return fmt.Errorf("%s doesn't match the release's checksum", name)
			}
			return nil
		}
	}
	return fmt.Errorf("the release's checksums.txt doesn't list %s", name)
}

// ExtractMember is the file name at the root of the release archive
// (a .zip, else a .tar.gz).
func ExtractMember(data []byte, archive, name string) ([]byte, error) {
	if strings.HasSuffix(archive, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if strings.TrimPrefix(f.Name, "./") == name {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(rc)
			}
		}
		return nil, fmt.Errorf("no %s in it", name)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("no %s in it", name)
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimPrefix(h.Name, "./") == name && h.Typeflag == tar.TypeReg {
			return io.ReadAll(tr)
		}
	}
}
