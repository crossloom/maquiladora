package maquiladora

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
)

// what each server is downloaded from, written by go tool mage pin
//
//go:embed servers.json
var serversJSON []byte

type release struct {
	Version string             `json:"version"`
	Files   map[string]archive `json:"files"` // by GOARCH
}

type archive struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

var servers = func() (m map[string]release) {
	if err := json.Unmarshal(serversJSON, &m); err != nil {
		panic(err)
	}
	return m
}()

// no server is close to this
const maxBinary = 512 << 20

// Version is the version of a server that Fetch downloads
func Version(server string) string { return servers[server].Version }

// Fetch returns the path of a server's binary: nginx, haproxy, caddy or httpd.
// the first call downloads it, checks it against the sha256 in this package and
// keeps it in Cache. Start does this itself, Fetch is for doing it earlier
func (r *Runner) Fetch(ctx context.Context, server string) (string, error) {
	rel, ok := servers[server]
	if !ok {
		return "", fmt.Errorf("maquiladora: unknown server %q", server)
	}
	from, ok := rel.Files[runtime.GOARCH]
	if !ok || runtime.GOOS != "linux" {
		return "", fmt.Errorf("maquiladora: there is no %s for %s/%s, set Binary", server, runtime.GOOS, runtime.GOARCH)
	}
	dir := r.Cache
	switch {
	case dir != "":
	case os.Geteuid() == 0:
		dir = "/var/cache/maquiladora"
	default:
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("maquiladora: %w, set Cache", err)
		}
		dir = filepath.Join(base, "maquiladora")
	}
	path, err := filepath.Abs(filepath.Join(dir, fmt.Sprintf("%s-%s-%.12s", server, rel.Version, from.SHA256)))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := download(ctx, from, server, path); err != nil {
		return "", fmt.Errorf("maquiladora: %s %s: %w", server, rel.Version, err)
	}
	return path, nil
}

// the file appears under its name only when it is complete and checked
func download(ctx context.Context, from archive, member, path string) error {
	dir := filepath.Dir(path)
	// workers and caddy run under other accounts
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from.URL, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", from.URL, res.Status)
	}

	packed, err := os.CreateTemp(dir, ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(packed.Name())
	defer packed.Close()
	sum := sha256.New()
	if _, err := io.Copy(io.MultiWriter(packed, sum), io.LimitReader(res.Body, maxBinary)); err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != from.SHA256 {
		return fmt.Errorf("%s has sha256 %s instead of %s", from.URL, got, from.SHA256)
	}

	if _, err := packed.Seek(0, io.SeekStart); err != nil {
		return err
	}
	binary, err := os.CreateTemp(dir, ".unpack-")
	if err != nil {
		return err
	}
	defer os.Remove(binary.Name())
	defer binary.Close()
	if err := unpack(packed, member, binary); err != nil {
		return err
	}
	if err := errors.Join(binary.Chmod(0o755), binary.Sync(), binary.Close()); err != nil {
		return err
	}
	return os.Rename(binary.Name(), path)
}

func unpack(from io.Reader, member string, to io.Writer) error {
	z, err := gzip.NewReader(from)
	if err != nil {
		return err
	}
	for t := tar.NewReader(z); ; {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("no %s in the archive", member)
		}
		if err != nil {
			return err
		}
		if h.Name != member || h.Typeflag != tar.TypeReg {
			continue
		}
		n, err := io.Copy(to, io.LimitReader(t, maxBinary))
		if err == nil && n != h.Size {
			err = fmt.Errorf("%s is larger than %d bytes", member, maxBinary)
		}
		return err
	}
}
