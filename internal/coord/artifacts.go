package coord

import (
	"archive/tar"
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// A job's --artifact files go back into the submitter's checkout. A
// coordinator that runs as the submitter (a per-user install) writes them
// there itself, as before. One that runs as Takt's own account (a system
// install) never writes into a person's home: it keeps the files the
// worker sent, and the client, which runs as the person (takt run, takt
// wait, takt artifacts, MCP), fetches them and writes them into the
// checkout. A job submitted from another machine gets them the same way,
// written there by its client.

// artifactKeep is how long kept artifacts wait for their client.
const artifactKeep = 7 * 24 * time.Hour

var artifactJobID = regexp.MustCompile(`^[0-9A-Za-z._-]{1,128}$`)

// keepsArtifacts says whether j's artifacts wait for its client instead
// of being written into its checkout by the coordinator.
func (c *Coordinator) keepsArtifacts(j model.Job) bool {
	if c.alwaysKeepArtifacts || j.Submitter != "" {
		return true
	}
	sys, ok := paths.SystemInstall()
	return ok && filepath.Clean(c.stateDir) == filepath.Clean(sys.State)
}

func (c *Coordinator) artifactPath(jobID string) string {
	return filepath.Join(c.stateDir, "artifacts", jobID+".tar.gz")
}

// newArchive returns a file that holds what write wrote, a job's artifacts
// as a gzipped tar, or "" when it wrote nothing. A job's artifacts can be
// gigabytes, so the coordinator has them on disk and never in its memory.
// The caller removes the file. It is beside the kept ones, and files there
// that nobody fetched, or that a killed coordinator left, go once old.
func (c *Coordinator) newArchive(write func(io.Writer) error) (string, error) {
	dir := filepath.Join(c.stateDir, "artifacts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > artifactKeep {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	f, err := os.CreateTemp(dir, "incoming-*.tmp") // 0600
	if err != nil {
		return "", err
	}
	err = write(f)
	st, statErr := f.Stat()
	err = cmp.Or(err, statErr, f.Close())
	if err != nil || st.Size() == 0 {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// keepArtifacts keeps a job's artifacts, the gzipped tar in archive, for
// its client and returns the files in it. archive stays its caller's.
func (c *Coordinator) keepArtifacts(jobID, archive string) ([]string, error) {
	if !artifactJobID.MatchString(jobID) {
		return nil, fmt.Errorf("bad job id %q", jobID)
	}
	names, err := artifactNames(archive)
	if err != nil {
		return nil, err
	}
	// Another name for the same file where the disk has those, else a copy.
	tmp := c.artifactPath(jobID) + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Link(archive, tmp); err != nil {
		if tmp, err = c.newArchive(func(out io.Writer) error {
			f, err := os.Open(archive)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(out, f)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return names, os.Rename(tmp, c.artifactPath(jobID))
}

// artifactNames are the regular files in an artifacts tarball.
func artifactNames(archive string) ([]string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var names []string
	err = eachArtifact(f, func(rel string, _ int64, _ io.Reader) error {
		names = append(names, rel)
		return nil
	})
	return names, err
}

// eachArtifact calls fn for each regular file in a gzipped tar read from r,
// with its path cleaned and anything absolute or outside skipped. fn reads
// the file's body from the tar as it streams: nothing is held in memory.
// An archive that came damaged or cut short is an error, which may come
// after fn had files of it: its checksum is at its end.
func eachArtifact(r io.Reader, fn func(rel string, size int64, body io.Reader) error) error {
	br := bufio.NewReader(r)
	if _, err := br.Peek(1); err == io.EOF {
		return nil // no artifacts
	}
	gz, err := gzip.NewReader(br)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			// The tar can end before the gzip around it, which checks what
			// it unpacked only where it ends.
			if _, err := io.Copy(io.Discard, gz); err != nil {
				return fmt.Errorf("damaged archive: %w", err)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		rel := filepath.Clean(hdr.Name)
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if err := fn(rel, hdr.Size, tr); err != nil {
			return err
		}
	}
}

// writeArtifacts writes the files of the artifacts tarball in archive
// under destRoot.
func writeArtifacts(destRoot, archive string) ([]string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return writeArtifactsFrom(destRoot, f)
}

// writeArtifactsFrom writes the files of an artifacts tarball read from r
// under destRoot, one file at a time as it streams.
func writeArtifactsFrom(destRoot string, r io.Reader) ([]string, error) {
	var written []string
	err := eachArtifact(r, func(rel string, _ int64, body io.Reader) error {
		if err := writeArtifact(destRoot, rel, body); err != nil {
			return err
		}
		written = append(written, rel)
		return nil
	})
	return written, err
}

// serveArtifacts is GET /jobs/{id}/artifacts (the kept tarball, 404 when
// there is none) and DELETE, which its client sends once it wrote them.
func (c *Coordinator) serveArtifacts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !artifactJobID.MatchString(id) {
		http.Error(w, "bad job id", http.StatusBadRequest)
		return
	}
	p := c.artifactPath(id)
	if r.Method == http.MethodDelete {
		if forbidden(w, c.refuseOthersJob(clientMachine(r), id, "delete the artifacts of")) {
			return
		}
		_ = os.Remove(p)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "no artifacts kept for "+id, http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/gzip")
	_, _ = io.Copy(w, f)
}

// DeliverArtifacts writes the artifacts the coordinator kept for j into
// j's checkout, as this process's user (the person), and returns what it
// wrote: nothing when there were none, the coordinator wrote them itself,
// or they were delivered already.
func (c *Client) DeliverArtifacts(ctx context.Context, j model.Job) ([]string, error) {
	if len(j.Artifacts) == 0 || j.Here || j.WorkDir == "" {
		return nil, nil
	}
	req, err := c.newRequest(ctx, "GET", "/jobs/"+url.PathEscape(j.ID)+"/artifacts", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("fetching %s's artifacts: %s", j.ID, strings.TrimSpace(string(msg)))
	}
	if st, err := os.Stat(j.WorkDir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%s's artifacts go to %s, which isn't a folder here: run takt artifacts %s on the machine that submitted it", j.ID, j.WorkDir, j.ID)
	}
	// Streamed from the coordinator into the files: a job's artifacts can
	// be gigabytes of screenshots, never held in this process's memory.
	written, err := writeArtifactsFrom(j.WorkDir, resp.Body)
	if err != nil {
		return written, err
	}
	if del, err := c.newRequest(ctx, "DELETE", "/jobs/"+url.PathEscape(j.ID)+"/artifacts", nil); err == nil {
		if resp, err := c.do(del); err == nil {
			resp.Body.Close()
		}
	}
	return written, nil
}
