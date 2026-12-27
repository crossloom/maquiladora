package maquiladora

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func site(t *testing.T) Site {
	dir := t.TempDir()
	s := Site{
		Listen: ":443", Cert: filepath.Join(dir, "c"), Key: filepath.Join(dir, "k"), Root: dir,
		Routes: []Route{{Path: "/", Socket: "/run/a.sock", Proto: HTTP1}, {Path: "/a/b", Socket: "/run/b.sock", Proto: H2C}, {Path: "/a/", Socket: "/run/c.sock", Proto: H2C}},
	}
	for _, f := range []string{s.Cert, s.Key} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() == 0 {
		s.User = "nobody"
	}
	return s
}

func TestCheck(t *testing.T) {
	c, err := site(t).Check()
	if err != nil {
		t.Fatal(err)
	}
	if c.Host != "" || c.Port != "443" {
		t.Errorf("listen is %q %q", c.Host, c.Port)
	}
	var order []string
	for _, r := range c.Routes {
		order = append(order, r.Path)
	}
	if got := strings.Join(order, " "); got != "/a/b /a/ /" {
		t.Errorf("routes in the order %s", got)
	}

	for want, breakIt := range map[string]func(*Site){
		"listen: address 443":      func(s *Site) { s.Listen = "443" },
		"invalid port":             func(s *Site) { s.Listen = ":0" },
		"not an ip address":        func(s *Site) { s.Listen = "localhost:443" },
		"not a host name":          func(s *Site) { s.Names = []string{"a b"} },
		"go together":              func(s *Site) { s.Key = "" },
		"cert: ":                   func(s *Site) { s.Cert += "x" },
		"key: \"k\" must be":       func(s *Site) { s.Key = "k" },
		"plain characters":         func(s *Site) { s.Root = "/srv/$x" },
		"path \"a\"":               func(s *Site) { s.Routes[0].Path = "a" },
		"path \"/a{\"":             func(s *Site) { s.Routes[0].Path = "/a{" },
		"path \"/a/../b\"":         func(s *Site) { s.Routes[0].Path = "/a/../b" },
		"path \"//\"":              func(s *Site) { s.Routes[0].Path = "//" },
		"second route for \"/a/\"": func(s *Site) { s.Routes[0].Path = "/a/" },
		"socket \"run\"":           func(s *Site) { s.Routes[0].Socket = "run" },
		"socket \"/run/a:b\"":      func(s *Site) { s.Routes[0].Socket = "/run/a:b" },
		"longer than 107":          func(s *Site) { s.Routes[0].Socket = "/" + strings.Repeat("a", 107) },
		"routes[1]: proto must be": func(s *Site) { s.Routes[1].Proto = "" },
		"root or a route for / is": func(s *Site) { s.Root = ""; s.Routes = s.Routes[1:] },
		"user ":                    func(s *Site) { s.User = map[bool]string{true: "", false: "nobody"}[s.User != ""] },
	} {
		s := site(t)
		breakIt(&s)
		if _, err := s.Check(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error with %q, got %v", want, err)
		}
	}
}

func TestBlock(t *testing.T) {
	var b Block
	b.Add("listen", "80")
	b.Add("listen", "443", "ssl")
	in := b.Block("location", "/")
	in.Add("root", "/srv")
	if b.Find("listen", "443") != b.Body[1] || b.Find("root") != nil || b.Find("listen", "443", "ssl", "x") != nil {
		t.Error("find")
	}
	c := b.Clone()
	c.Find("location").Add("index", "x")
	c.Find("listen").Args[0] = "81"
	c.Remove("listen", "443")
	if len(in.Body) != 1 || b.Body[0].Args[0] != "80" || len(b.Body) != 3 {
		t.Error("the clone shares something with the original")
	}
	if len(c.Body) != 2 || !c.Body[1].Open {
		t.Error("remove")
	}
}

func TestListen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	l, err := Listen(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	if _, err := Listen(path, ""); err == nil {
		t.Error("took over a socket in use")
	}
	// as after a crash
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if l, err = Listen(path, ""); err != nil {
		t.Fatal(err)
	}
	l.Close()
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(path, ""); err == nil {
		t.Error("replaced a file that is no socket")
	}
}

func TestFetch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("there are only servers for linux")
	}
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	w := tar.NewWriter(z)
	for _, f := range [][2]string{{"licenses/x", "text"}, {"nginx", "binary"}} {
		w.WriteHeader(&tar.Header{Name: f[0], Mode: 0o644, Size: int64(len(f[1]))})
		w.Write([]byte(f[1]))
	}
	w.Close()
	z.Close()
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/a.tar.gz" {
			http.NotFound(w, r)
			return
		}
		w.Write(packed.Bytes())
	}))
	defer s.Close()

	old := servers
	defer func() { servers = old }()
	sum := sha256.Sum256(packed.Bytes())
	pin := func(path, sum string) {
		servers = map[string]release{"nginx": {Version: "1", Files: map[string]archive{runtime.GOARCH: {URL: s.URL + path, SHA256: sum}}}}
	}
	r := Runner{Cache: filepath.Join(t.TempDir(), "cache")}
	left := func() int {
		files, _ := os.ReadDir(r.Cache)
		return len(files)
	}

	pin("/a.tar.gz", strings.Repeat("0", 64))
	if _, err := r.Fetch(t.Context(), "nginx"); err == nil || !strings.Contains(err.Error(), "instead of") {
		t.Errorf("a changed file: %v", err)
	}
	pin("/b.tar.gz", hex.EncodeToString(sum[:]))
	if _, err := r.Fetch(t.Context(), "nginx"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a missing file: %v", err)
	}
	if n := left(); n != 0 {
		t.Errorf("%d files after failed downloads", n)
	}

	pin("/a.tar.gz", hex.EncodeToString(sum[:]))
	requests = 0
	for range 2 {
		path, err := r.Fetch(t.Context(), "nginx")
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		st, _ := os.Stat(path)
		if err != nil || string(b) != "binary" || st.Mode().Perm() != 0o755 {
			t.Errorf("got %q %v %v", b, st.Mode(), err)
		}
	}
	if requests != 1 || left() != 1 {
		t.Errorf("%d downloads, %d files", requests, left())
	}
	if _, err := r.Fetch(t.Context(), "iis"); err == nil {
		t.Error("fetched an unknown server")
	}
}
