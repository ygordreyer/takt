package coord

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/selfupdate"
)

// A coordinator installed from a release fetches the build a machine of
// another kind needs from its own release, checked against its checksums,
// and serves it from BinDir after.
func TestCoordinatorFetchesAnotherOSBuildFromItsRelease(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := model.BuildVersion
	model.BuildVersion = "1.2.3"
	t.Cleanup(func() { model.BuildVersion = old })

	var tgz, zbuf bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{{"./README.md", "readme"}, {"./takt", "darwin takt"}} {
		_ = tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(f.body))
	}
	_ = tw.Close()
	_ = gz.Close()
	zw := zip.NewWriter(&zbuf)
	for _, f := range []struct{ name, body string }{{"takt.exe", "windows takt"}, {"takt-worker.exe", "windowless takt"}} {
		w, _ := zw.Create(f.name)
		_, _ = w.Write([]byte(f.body))
	}
	_ = zw.Close()
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	files := map[string][]byte{
		"takt_1.2.3_darwin_arm64.tar.gz": tgz.Bytes(),
		"takt_1.2.3_windows_amd64.zip":   zbuf.Bytes(),
		"takt_1.2.3_linux_arm64.tar.gz":  []byte("tampered"),
	}
	sums := fmt.Sprintf("%s  takt_1.2.3_darwin_arm64.tar.gz\n%s  takt_1.2.3_windows_amd64.zip\n%s  takt_1.2.3_linux_arm64.tar.gz\n",
		sum(tgz.Bytes()), sum(zbuf.Bytes()), strings.Repeat("0", 64))
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets++
		name := strings.TrimPrefix(r.URL.Path, "/v1.2.3/")
		if name == "checksums.txt" {
			_, _ = w.Write([]byte(sums))
			return
		}
		if b, ok := files[name]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	t.Setenv("TAKT_RELEASE_URL", srv.URL+"/v1.2.3")

	ctx := context.Background()
	for file, want := range map[string]string{
		"takt-darwin-arm64":             "darwin takt",
		"takt-windows-amd64.exe":        "windows takt",
		"takt-worker-windows-amd64.exe": "windowless takt",
	} {
		p, err := fetchReleaseBuild(ctx, file)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Fatalf("%s: %q", file, b)
		}
	}
	before := gets
	if _, err := fetchReleaseBuild(ctx, "takt-darwin-arm64"); err != nil || gets != before {
		t.Fatalf("fetched again (%d gets): %v", gets-before, err)
	}
	if _, err := fetchReleaseBuild(ctx, "takt-linux-arm64"); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("a build that doesn't match its checksum: %v", err)
	}
	model.BuildVersion = "1.2.3+abcdef0"
	if _, err := fetchReleaseBuild(ctx, "takt-darwin-amd64"); err == nil || !strings.Contains(err.Error(), "development build") {
		t.Fatalf("a development build: %v", err)
	}
}

// Builds a deploy left beside a coordinator that a package later replaced
// are another version's: the coordinator drops them as it starts, and
// keeps builds stamped with its own version.
func TestCoordinatorDropsBuildsOfAnotherVersion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := model.BuildVersion
	model.BuildVersion = "1.2.3"
	t.Cleanup(func() { model.BuildVersion = old })
	dir := BinDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	put := func(version string) {
		for _, f := range []string{"takt-darwin-arm64", "takt-worker-windows-amd64.exe"} {
			_ = os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o755)
		}
		_ = os.WriteFile(filepath.Join(dir, "VERSION"), []byte(version+"\n"), 0o644)
	}
	put("1.2.3+abcdef0")
	if got := dropStaleBuilds(); len(got) != 2 {
		t.Fatalf("dropped %v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "takt-darwin-arm64")); err == nil {
		t.Fatal("kept another version's build")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "VERSION")); strings.TrimSpace(string(b)) != "1.2.3" {
		t.Fatalf("VERSION: %q", b)
	}
	put("1.2.3")
	if got := dropStaleBuilds(); len(got) != 0 {
		t.Fatalf("dropped its own version's builds: %v", got)
	}
	// No stamp at all (a deploy from before it): another version's too.
	_ = os.Remove(filepath.Join(dir, "VERSION"))
	if got := dropStaleBuilds(); len(got) != 2 {
		t.Fatalf("unstamped: dropped %v", got)
	}
}

// With updates off, the coordinator serves only the builds it has.
func TestCoordinatorWithUpdatesOffFetchesNoBuild(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(selfupdate.OffEnv, "1")
	old := model.BuildVersion
	model.BuildVersion = "1.2.3"
	t.Cleanup(func() { model.BuildVersion = old })
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { gets++ }))
	defer srv.Close()
	t.Setenv("TAKT_RELEASE_URL", srv.URL)
	if _, err := fetchReleaseBuild(context.Background(), "takt-windows-amd64.exe"); !errors.Is(err, selfupdate.ErrOff) || gets != 0 {
		t.Fatalf("fetched %d files: %v", gets, err)
	}
	if line := new(Client).noteVersion("1.2.4"); !strings.Contains(line, "1.2.4") || !strings.Contains(line, "by hand") {
		t.Fatalf("the client's mismatch: %q", line)
	}
}
