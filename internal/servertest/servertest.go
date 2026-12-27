//go:build linux

// package servertest holds the tests every server has to pass, with real
// traffic through the real binary
package servertest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

// as root the servers listen below 1024 and give up root for this account
var account = func() string {
	if os.Geteuid() == 0 {
		return "nobody"
	}
	return ""
}()

const page = "<!doctype html><title>site</title>\n"

type Make func(maquiladora.Site) (maquiladora.Config, error)

// Binary returns bin/<server> of the repository, or what
// $MAQUILADORA_<SERVER> names. without one the test is skipped, unless
// $MAQUILADORA_REQUIRE is set
func Binary(t *testing.T, server string) string {
	t.Helper()
	path := os.Getenv("MAQUILADORA_" + strings.ToUpper(server))
	if path == "" {
		_, here, _, _ := runtime.Caller(0)
		path = filepath.Join(filepath.Dir(here), "../../bin", server)
	}
	if _, err := os.Stat(path); err != nil {
		if os.Getenv("MAQUILADORA_REQUIRE") != "" {
			t.Fatal(err)
		}
		t.Skipf("no %s, see go tool mage servers", path)
	}
	return path
}

type env struct {
	server, binary string
	make           Make
	site           maquiladora.Site
	dir            string
}

// Run is the whole set
func Run(t *testing.T, server string, make Make) {
	if os.Getenv(childEnv) != "" {
		child(server, make)
	}
	binary := Binary(t, server)
	for name, test := range map[string]func(*testing.T, *env){
		"traffic":         traffic,
		"port in use":     portInUse,
		"broken config":   brokenConfig,
		"reload":          reload,
		"close":           closed,
		"server dies":     dies,
		"parent killed":   parentKilled,
		"directory reuse": reuse,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, newEnv(t, server, binary, make))
		})
	}
}

// Odd checks that a value with characters special to the server comes through
// its config unharmed. add makes the server send it as the header x-odd
func Odd(t *testing.T, server string, make Make, values []string, add func(c maquiladora.Config, value string)) {
	binary := Binary(t, server)
	for _, value := range values {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, server, binary, func(s maquiladora.Site) (maquiladora.Config, error) {
				c, err := make(s)
				if err == nil {
					add(c, value)
				}
				return c, err
			})
			e.start(t)
			if res, _ := e.get(t, client(t), "/"); res.Header.Get("X-Odd") != value {
				t.Errorf("got %q", res.Header.Get("X-Odd"))
			}
		})
	}
}

func newEnv(t *testing.T, server, binary string, make Make) *env {
	// short, for the sockets in it
	dir, err := os.MkdirTemp("", "mt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	os.Chmod(dir, 0o755)
	e := &env{server: server, binary: binary, make: make, dir: dir}
	e.cert(t, "one")
	root := filepath.Join(dir, "www")
	os.Mkdir(root, 0o755)
	e.file(t, "www/index.html", page)
	if server == "haproxy" {
		root = filepath.Join(root, "index.html")
	}
	e.site = maquiladora.Site{
		Listen: "127.0.0.1:" + freePort(),
		Cert:   filepath.Join(dir, "cert.pem"),
		Key:    filepath.Join(dir, "key.pem"),
		Root:   root,
		User:   account,
		Routes: []maquiladora.Route{
			{Path: "/up/", Socket: filepath.Join(dir, "h2.sock"), Proto: maquiladora.H2C},
			{Path: "/up/ws/", Socket: filepath.Join(dir, "h1.sock"), Proto: maquiladora.HTTP1},
			{Path: "/exact.v1", Socket: filepath.Join(dir, "h1.sock"), Proto: maquiladora.HTTP1},
		},
	}
	backend(t, "h2", filepath.Join(dir, "h2.sock"))
	backend(t, "h1", filepath.Join(dir, "h1.sock"))
	return e
}

func (e *env) file(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *env) conf(t *testing.T) maquiladora.Config {
	t.Helper()
	c, err := e.make(e.site)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (e *env) start(t *testing.T) *maquiladora.Server {
	t.Helper()
	var log bytes.Buffer
	s, err := (&maquiladora.Runner{Binary: e.binary, Log: &log}).Start(t.Context(), e.conf(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		if t.Failed() {
			t.Logf("output of %s:\n%s", e.server, log.String())
		}
	})
	return s
}

var lastPort atomic.Int32

// below the range the system takes ports for connections from. trying it with a
// listener would not do: a process forked at that moment holds on to it
func freePort() string {
	base, size := 10000, 20000
	if account != "" {
		base, size = 200, 800
	}
	for {
		port := strconv.Itoa(base + (os.Getpid()*50+int(lastPort.Add(1)))%size)
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err != nil {
			return port
		}
		c.Close()
	}
}

// a certificate whose common name tells it from others
func (e *env) cert(t *testing.T, name string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<60))
	c := &x509.Certificate{
		SerialNumber: serial, DNSNames: []string{name + ".example"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	e.file(t, "cert.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	e.file(t, "key.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})))
}

// echoes request bodies as they arrive, and the bytes of an upgraded connection
func backend(t *testing.T, name, path string) {
	l, err := maquiladora.Listen(path, account)
	if err != nil {
		t.Fatal(err)
	}
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	s := &http.Server{Protocols: p, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			c, b, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer c.Close()
			io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
				"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
			io.Copy(c, b)
			return
		}
		h := w.Header()
		h.Set("X-Backend", name)
		h.Set("X-Path", r.URL.RequestURI())
		h.Set("X-Host", r.Host)
		h.Set("X-Client", strings.Join(r.Header.Values("X-Forwarded-For"), "|"))
		rc := http.NewResponseController(w)
		if r.ProtoMajor == 1 {
			rc.EnableFullDuplex()
		}
		w.WriteHeader(http.StatusOK)
		rc.Flush()
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				if _, err := w.Write(buf[:n]); err != nil {
					return
				}
				rc.Flush()
			}
			if err != nil {
				return
			}
		}
	})}
	go s.Serve(l)
	t.Cleanup(func() { s.Close() })
}

func client(t *testing.T) *http.Client {
	tr := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (e *env) get(t *testing.T, c *http.Client, path string, header ...string) (*http.Response, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+e.site.Listen+path, nil)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return res, string(b)
}

// a request whose two directions are open at the same time
type stream struct {
	w   *io.PipeWriter
	res *http.Response
}

func (e *env) stream(t *testing.T, c *http.Client) *stream {
	t.Helper()
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stuck := time.AfterFunc(10*time.Second, cancel)
	defer stuck.Stop()
	const first = "first"
	if e.server == "httpd" {
		// it keeps the response headers until there is a body
		go io.WriteString(pw, first)
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://"+e.site.Listen+"/up/x", pr)
	res, err := c.Do(req)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	t.Cleanup(func() { pw.Close(); res.Body.Close() })
	if res.ProtoMajor != 2 || res.Header.Get("X-Backend") != "h2" {
		t.Fatalf("stream over %s to backend %q", res.Proto, res.Header.Get("X-Backend"))
	}
	if e.server == "httpd" {
		b := make([]byte, len(first))
		if _, err := io.ReadFull(res.Body, b); err != nil || string(b) != first {
			t.Fatalf("stream start %q: %v", b, err)
		}
	}
	return &stream{pw, res}
}

func (s *stream) echo(t *testing.T, text string) {
	t.Helper()
	fail := time.AfterFunc(10*time.Second, func() { s.w.CloseWithError(errors.New("no echo")); s.res.Body.Close() })
	defer fail.Stop()
	if _, err := io.WriteString(s.w, text); err != nil {
		t.Fatalf("stream write: %v", err)
	}
	b := make([]byte, len(text))
	if _, err := io.ReadFull(s.res.Body, b); err != nil || string(b) != text {
		t.Fatalf("stream echo %q: %v", b, err)
	}
}

func (e *env) upgrade(t *testing.T, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := tls.Dial("tcp", e.site.Listen, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: a.example\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", path)
	r := bufio.NewReader(c)
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %s", res.Status)
	}
	return c, r
}

func echoConn(t *testing.T, c net.Conn, r *bufio.Reader, text string) {
	t.Helper()
	io.WriteString(c, text)
	b := make([]byte, len(text))
	if _, err := io.ReadFull(r, b); err != nil || string(b) != text {
		t.Fatalf("upgraded echo %q: %v", b, err)
	}
}

func traffic(t *testing.T, e *env) {
	e.start(t)
	c := client(t)

	res, body := e.get(t, c, "/")
	if res.StatusCode != 200 || body != page || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		t.Errorf("site: %s, %q, %q", res.Status, res.Header.Get("Content-Type"), body)
	}

	// a route must not be told from a path that does not exist
	none, noneBody := e.get(t, c, "/none")
	if none.StatusCode != 404 {
		t.Errorf("missing page: %s", none.Status)
	}
	for _, path := range []string{"/up", "/exact.v1/", "/exact.v1x", "/exactxv1", "/upx"} {
		res, body := e.get(t, c, path)
		if res.StatusCode != 404 || strings.ReplaceAll(body, path, "/none") != noneBody {
			t.Errorf("%s differs from a missing page: %s %v %q", path, res.Status, res.Header, body)
		}
	}

	for path, want := range map[string]string{
		"/up/": "h2", "/up/a%20b?q=1&r=%2F": "h2", "/up/ws/x": "h1", "/up/ws": "h2", "/exact.v1": "h1", "/exact.v1?a=b": "h1",
	} {
		res, _ := e.get(t, c, path, "X-Forwarded-For", "6.6.6.6")
		if res.StatusCode != 200 || res.Header.Get("X-Backend") != want {
			t.Errorf("%s: %s from backend %q, want %q", path, res.Status, res.Header.Get("X-Backend"), want)
			continue
		}
		if got := res.Header.Get("X-Path"); got != path {
			t.Errorf("%s arrived as %s", path, got)
		}
		if got := res.Header.Get("X-Client"); got != "127.0.0.1" {
			t.Errorf("%s: x-forwarded-for is %q", path, got)
		}
		if got := res.Header.Get("X-Host"); !strings.HasPrefix(got, "127.0.0.1") {
			t.Errorf("%s: host is %q", path, got)
		}
	}

	s := e.stream(t, c)
	for i := range 20 {
		s.echo(t, fmt.Sprintf("message %d", i))
	}
	conn, r := e.upgrade(t, "/up/ws/x")
	for i := range 20 {
		echoConn(t, conn, r, fmt.Sprintf("message %d", i))
	}

	// more than any default limit on a request body
	const size = 1200 << 20
	if testing.Short() {
		return
	}
	req, _ := http.NewRequestWithContext(t.Context(), "POST", "https://"+e.site.Listen+"/up/big", io.LimitReader(zeros{}, size))
	req.ContentLength = -1
	res, err := c.Do(req)
	if err != nil {
		t.Fatalf("large body: %v", err)
	}
	defer res.Body.Close()
	if n, err := io.Copy(io.Discard, res.Body); n != size || err != nil {
		t.Errorf("large body: %d bytes back, %v", n, err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func portInUse(t *testing.T, e *env) {
	l, err := net.Listen("tcp", e.site.Listen)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s, err := (&maquiladora.Runner{Binary: e.binary}).Start(t.Context(), e.conf(t))
	if err == nil {
		s.Close()
		t.Fatal("started on a port in use")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "in use") && !strings.Contains(err.Error(), "cannot bind") {
		t.Errorf("the error does not say why: %v", err)
	}
}

// a certificate that is not one passes every check but the server's
func brokenConfig(t *testing.T, e *env) {
	e.file(t, "cert.pem", "nothing\n")
	s, err := (&maquiladora.Runner{Binary: e.binary}).Start(t.Context(), e.conf(t))
	if err == nil {
		s.Close()
		t.Fatal("started without a certificate")
	}
	if !strings.Contains(err.Error(), "cert") {
		t.Errorf("the error does not say why: %v", err)
	}
}

func reload(t *testing.T, e *env) {
	s := e.start(t)
	c := client(t)
	open := e.stream(t, c)
	open.echo(t, "before")
	conn, r := e.upgrade(t, "/up/ws/x")
	echoConn(t, conn, r, "before")

	name := func() string {
		c, err := tls.Dial("tcp", e.site.Listen, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.ConnectionState().PeerCertificates[0].DNSNames[0]
	}
	if got := name(); got != "one.example" {
		t.Fatalf("certificate of %s", got)
	}

	// a renewed certificate under the same name, and a new route
	e.cert(t, "two")
	e.site.Routes = append(e.site.Routes, maquiladora.Route{Path: "/new", Socket: e.site.Routes[0].Socket, Proto: maquiladora.H2C})
	if err := s.Reload(t.Context(), e.conf(t)); err != nil {
		t.Fatal(err)
	}
	e.until(t, func() bool { return name() == "two.example" }, "the new certificate")
	if res, _ := e.get(t, client(t), "/new"); res.StatusCode != 200 {
		t.Errorf("new route: %s", res.Status)
	}
	open.echo(t, "after")
	echoConn(t, conn, r, "after")

	good, _ := os.ReadFile(filepath.Join(e.dir, "cert.pem"))
	e.file(t, "cert.pem", "nothing\n")
	if err := s.Reload(t.Context(), e.conf(t)); err == nil {
		t.Error("reloaded without a certificate")
	}
	e.file(t, "cert.pem", string(good))
	if got := name(); got != "two.example" {
		t.Errorf("certificate of %s after a failed reload", got)
	}
	open.echo(t, "still")
	if err := s.Err(); err != nil {
		t.Error(err)
	}
}

// workers of the old config may take a moment to let go of the port
func (e *env) until(t *testing.T, ok func() bool, what string) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never saw %s", what)
}

func closed(t *testing.T, e *env) {
	s := e.start(t)
	e.accounts(t, s)
	open := e.stream(t, client(t))
	open.echo(t, "open")
	start := time.Now()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("close took %s with a stream open", d)
	}
	select {
	case <-s.Done():
	default:
		t.Error("not done after close")
	}
	if err := s.Err(); err != nil {
		t.Errorf("close is an error: %v", err)
	}
	if _, err := os.Stat(s.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary directory is still there: %v", err)
	}
	if left := processes(s.Dir()); left != nil {
		t.Errorf("left running: %v", left)
	}
	if l, err := net.Listen("tcp", e.site.Listen); err != nil {
		t.Error(err)
	} else {
		l.Close()
	}
	if s.Close() != nil || s.Reload(t.Context(), e.conf(t)) == nil {
		t.Error("a closed server can be closed again but not reloaded")
	}
}

func dies(t *testing.T, e *env) {
	s := e.start(t)
	master, err := strconv.Atoi(processes(s.Dir())[0])
	if err != nil {
		t.Fatal(err)
	}
	syscall.Kill(master, syscall.SIGKILL)
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("nobody noticed")
	}
	if err := s.Err(); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Errorf("the reason is %v", err)
	}
	e.until(t, func() bool { return processes(s.Dir()) == nil }, "the workers go")
}

// nobody but a master may stay root
func (e *env) accounts(t *testing.T, s *maquiladora.Server) {
	if account == "" {
		return
	}
	u, err := user.Lookup(account)
	if err != nil {
		t.Fatal(err)
	}
	pids := processes(s.Dir())
	if e.server != "caddy" {
		if len(pids) < 2 {
			t.Fatalf("no workers in %v", pids)
		}
		pids = pids[1:]
	}
	for _, pid := range pids {
		b, _ := os.ReadFile("/proc/" + pid + "/status")
		_, uids, _ := strings.Cut(string(b), "\nUid:")
		uids, _, _ = strings.Cut(uids, "\n")
		for _, uid := range strings.Fields(uids) {
			if uid != u.Uid {
				t.Errorf("process %s runs as%s", pid, uids)
				break
			}
		}
	}
}

// pids of processes with the directory in their command line or as their
// current one, lowest first
func processes(dir string) (pids []string) {
	out, _ := exec.Command("sh", "-c", `for p in /proc/[0-9]*; do
		case "$(readlink $p/cwd 2>/dev/null)/ $(tr '\0' ' ' <$p/cmdline 2>/dev/null)" in *"$1"*) echo ${p#/proc/};; esac
	done | sort -n`, "sh", dir+"/").Output()
	self := strconv.Itoa(os.Getpid())
	for _, pid := range strings.Fields(string(out)) {
		cmdline, _ := os.ReadFile("/proc/" + pid + "/cmdline")
		if pid != self && len(cmdline) > 0 && !bytes.HasPrefix(cmdline, []byte("sh\x00-c")) {
			pids = append(pids, pid)
		}
	}
	return pids
}

const childEnv = "MAQUILADORA_TEST_CHILD"

// runs in a process of its own, which is then killed
func child(server string, make Make) {
	f := strings.Split(os.Getenv(childEnv), "|")
	c, err := make(maquiladora.Site{
		Listen: f[2], Cert: f[3], Key: f[4], User: account,
		Routes: []maquiladora.Route{{Path: "/", Socket: f[5], Proto: maquiladora.HTTP1}},
	})
	if err == nil {
		_, err = (&maquiladora.Runner{Dir: f[0], Binary: f[1]}).Start(context.Background(), c)
	}
	fmt.Println("started:", err)
	select {}
}

func parentKilled(t *testing.T, e *env) {
	dir := filepath.Join(e.dir, "run")
	cmd := exec.Command(os.Args[0], "-test.run", "^"+strings.Split(t.Name(), "/")[0]+"$")
	cmd.Env = append(os.Environ(), childEnv+"="+strings.Join([]string{
		dir, e.binary, e.site.Listen, e.site.Cert, e.site.Key, e.site.Routes[0].Socket}, "|"))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if line != "started: <nil>\n" {
		cmd.Process.Kill()
		t.Fatal(line, err)
	}
	if processes(dir) == nil {
		t.Fatal("cannot see the server")
	}
	cmd.Process.Kill()
	cmd.Wait()
	e.until(t, func() bool { return processes(dir) == nil }, "the server go")
}

// a directory set by the caller stays and works again
func reuse(t *testing.T, e *env) {
	r := &maquiladora.Runner{Dir: filepath.Join(e.dir, "run"), Binary: e.binary}
	for range 2 {
		s, err := r.Start(t.Context(), e.conf(t))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Start(t.Context(), e.conf(t)); err == nil || !strings.Contains(err.Error(), "another server") {
			t.Errorf("second server in one directory: %v", err)
		}
		if res, _ := e.get(t, client(t), "/"); res.StatusCode != 200 {
			t.Error(res.Status)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(r.Dir); err != nil {
		t.Error(err)
	}
}
