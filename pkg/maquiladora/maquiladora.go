// package maquiladora runs a web server or reverse proxy for a crossloom
// transport: it gets the binary, writes the config, starts the process and
// ends it. the packages nginx, haproxy, caddy and httpd make the configs
package maquiladora

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// how the server talks to the socket of a route
type Proto string

const (
	// one request at a time on a connection. websocket and other upgrades
	// pass
	HTTP1 Proto = "http1"
	// http/2 without tls. request and response stream at the same time
	H2C Proto = "h2c"
)

// what most transports need: a site on a tls port with some paths going to
// sockets. every server package turns it into a config of its own, which can
// be changed further
type Site struct {
	// ip:port or :port for every address. required
	Listen string
	// host names of the site. optional, except for caddy without Cert
	Names []string
	// pem files. required, except for caddy, which can get a certificate
	// itself
	Cert, Key string
	// directory shown to everyone else; for haproxy, which serves no
	// files, one html page. required without a route for /
	Root   string
	Routes []Route
	// account the server gives up root for. required when running as root,
	// not allowed otherwise
	User string
}

// requests for Path go to a unix socket, unchanged except for x-forwarded-for,
// which holds the address of the client and nothing the client sent
type Route struct {
	// a path ending in / covers everything below it, any other only itself.
	// the longest match wins
	Path string
	// absolute path of a listening unix socket, see Listen
	Socket string
	Proto  Proto
}

// longest first, so that the first match is the right one
func (s *Site) sorted() []Route {
	return slices.SortedStableFunc(slices.Values(s.Routes), func(a, b Route) int {
		return cmp.Compare(len(b.Path), len(a.Path))
	})
}

// covers a whole subtree
func (r Route) Prefix() bool { return strings.HasSuffix(r.Path, "/") }

// a Site after its checks, for the server packages
type Checked struct {
	Site
	Host  string // empty for every address
	Port  string
	Group string // primary group of User
	IPv6  bool   // the system has it
}

var (
	// none of these means anything to a config parser or a regexp except
	// the dot
	safePath  = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)
	safeFile  = regexp.MustCompile(`^/[A-Za-z0-9._~/@+, -]*$`)
	safeName  = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*$`)
	maxSocket = 107 // sun_path without the final zero
)

// Check is for the server packages: it finds the mistakes that do not depend on
// the server and sorts the routes, longest path first
func (s Site) Check() (*Checked, error) {
	c := &Checked{Site: s}
	host, port, err := net.SplitHostPort(s.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return nil, fmt.Errorf("listen: invalid port in %q", s.Listen)
	}
	if host != "" {
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.Zone() != "" {
			return nil, fmt.Errorf("listen: %q is not an ip address", host)
		}
	}
	c.Host, c.Port = host, port
	if l, err := net.Listen("tcp6", "[::]:0"); err == nil {
		l.Close()
		c.IPv6 = true
	}
	for _, name := range s.Names {
		if !safeName.MatchString(name) {
			return nil, fmt.Errorf("names: %q is not a host name", name)
		}
	}
	if (s.Cert == "") != (s.Key == "") {
		return nil, errors.New("cert and key go together")
	}
	for _, f := range []struct{ what, path string }{{"cert", s.Cert}, {"key", s.Key}, {"root", s.Root}} {
		if f.path == "" {
			continue
		}
		if !filepath.IsAbs(f.path) || !safeFile.MatchString(f.path) {
			return nil, fmt.Errorf("%s: %q must be an absolute path of plain characters", f.what, f.path)
		}
		if _, err := os.Stat(f.path); err != nil {
			return nil, fmt.Errorf("%s: %w", f.what, err)
		}
	}
	seen := map[string]bool{}
	for i, r := range s.Routes {
		switch {
		case !safePath.MatchString(r.Path) || strings.Contains(r.Path, "//") || strings.Contains(r.Path, "/."):
			return nil, fmt.Errorf("routes[%d]: path %q must start with / and have only letters, digits and . _ ~ -", i, r.Path)
		case seen[r.Path]:
			return nil, fmt.Errorf("routes[%d]: second route for %q", i, r.Path)
		case !safePath.MatchString(r.Socket) || strings.HasSuffix(r.Socket, "/"):
			return nil, fmt.Errorf("routes[%d]: socket %q must be an absolute path of letters, digits and . _ ~ -", i, r.Socket)
		case len(r.Socket) > maxSocket:
			return nil, fmt.Errorf("routes[%d]: socket path is longer than %d bytes", i, maxSocket)
		case r.Proto != HTTP1 && r.Proto != H2C:
			return nil, fmt.Errorf("routes[%d]: proto must be http1 or h2c", i)
		}
		seen[r.Path] = true
	}
	if s.Root == "" && !seen["/"] {
		return nil, errors.New("root or a route for / is required")
	}
	c.Routes = s.sorted()

	switch root := os.Geteuid() == 0; {
	case root && s.User == "":
		return nil, errors.New("user is required when running as root")
	case !root && s.User != "":
		return nil, errors.New("user needs root to switch from")
	case root:
		u, err := user.Lookup(s.User)
		if err != nil {
			return nil, err
		}
		g, err := user.LookupGroupId(u.Gid)
		if err != nil {
			return nil, err
		}
		c.Group = g.Name
	}
	return c, nil
}

// Listen opens the socket of a route so that only root and the given account,
// the User of the site, can connect. an empty name is the current account. a
// socket left behind by a dead process is replaced
func Listen(path, name string) (net.Listener, error) {
	if len(path) > maxSocket {
		return nil, fmt.Errorf("socket path is longer than %d bytes: %s", maxSocket, path)
	}
	uid, gid := -1, -1
	if name != "" {
		u, err := user.Lookup(name)
		if err != nil {
			return nil, err
		}
		if uid, err = strconv.Atoi(u.Uid); err != nil {
			return nil, err
		}
		if gid, err = strconv.Atoi(u.Gid); err != nil {
			return nil, err
		}
	}
	if st, err := os.Lstat(path); err == nil && st.Mode().Type() == os.ModeSocket {
		if c, err := net.Dial("unix", path); err == nil {
			c.Close()
			return nil, fmt.Errorf("socket %s is in use", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(os.Chmod(path, 0o600), os.Chown(path, uid, gid)); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// a config of one server. Plan is for the Runner; dir is where the server's own
// files go
type Config interface {
	Plan(dir string) (*Plan, error)
}

// how to run a server with a config
type Plan struct {
	Server string // nginx, haproxy, caddy or httpd
	Conf   []byte
	// command line without the binary: one stays in the foreground, the
	// other only reads the config
	Run, Test func(conf string) []string
	// holds the pid of the server once its ports are open. empty for a
	// server that reports to $NOTIFY_SOCKET
	PidFile string
	// makes the server read the config again and returns when it did
	Reload func(ctx context.Context, pid int) error
	// signal that ends the server and its connections. 0 is sigterm
	Stop syscall.Signal
	// account to run the whole server as, for one that does not give up
	// root itself. it can still open ports below 1024
	User string
	// the server keeps things in dir that must outlive the process
	Keep bool
}

// Start runs a server with the defaults of Runner
func Start(ctx context.Context, conf Config) (*Server, error) {
	return new(Runner).Start(ctx, conf)
}
