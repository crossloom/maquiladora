// package nginx makes configs of nginx for maquiladora
package nginx

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/crossloom/maquiladora/internal/master"
	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

// a config as a tree of directives. any directive of the modules in the binary
// can be added: https://nginx.org/en/docs/dirindex.html
type Conf struct {
	Main   *maquiladora.Block // top level, holds the others
	Events *maquiladora.Block
	HTTP   *maquiladora.Block
	Server *maquiladora.Block // the site
}

// longest silence on a connection to a route
const idle = "1h"

// Config makes the config of a site
func Config(site maquiladora.Site) (*Conf, error) {
	s, err := site.Check()
	if err != nil {
		return nil, fmt.Errorf("nginx: %w", err)
	}
	if s.Cert == "" {
		return nil, errors.New("nginx: cert and key are required")
	}

	c := &Conf{Main: &maquiladora.Block{Open: true}}
	if s.User != "" {
		c.Main.Add("user", s.User, s.Group)
	}
	c.Main.Add("worker_processes", "auto")
	c.Main.Add("error_log", "stderr", "warn")
	// a reload reads the certificate again even if its time is the same
	c.Main.Add("ssl_object_cache_inheritable", "off")
	c.Events = c.Main.Block("events")
	c.Events.Add("worker_connections", "4096")

	c.HTTP = c.Main.Block("http")
	c.HTTP.Add("access_log", "off")
	c.HTTP.Add("sendfile", "on")
	types := c.HTTP.Block("types")
	for _, t := range mimeTypes {
		types.Add(t[0], strings.Fields(t[1])...)
	}
	c.HTTP.Add("default_type", "application/octet-stream")
	c.HTTP.Block("map", "$http_upgrade", "$connection_upgrade").Body = []*maquiladora.Block{
		{Name: "default", Args: []string{"upgrade"}},
		{Name: "", Args: []string{""}},
	}

	c.Server = c.HTTP.Block("server")
	switch {
	case s.Host == "":
		c.Server.Add("listen", s.Port, "ssl")
		if s.IPv6 {
			c.Server.Add("listen", "[::]:"+s.Port, "ssl")
		}
	default:
		c.Server.Add("listen", s.Listen, "ssl")
	}
	c.Server.Add("http2", "on")
	if len(s.Names) > 0 {
		c.Server.Add("server_name", s.Names...)
	}
	c.Server.Add("ssl_certificate", s.Cert)
	c.Server.Add("ssl_certificate_key", s.Key)
	if s.Root != "" {
		c.Server.Add("root", s.Root)
	}

	exact := map[string]bool{}
	for _, r := range s.Routes {
		exact[r.Path] = true
	}
	for _, r := range s.Routes {
		var l *maquiladora.Block
		if r.Prefix() {
			l = c.Server.Block("location", r.Path)
			// nginx would answer the path without the slash with a
			// redirect and give the route away
			if bare := strings.TrimSuffix(r.Path, "/"); bare != "" && !exact[bare] {
				c.bare(bare, s)
			}
		} else {
			l = c.Server.Block("location", "=", r.Path)
		}
		c.route(l, r)
	}
	return c, nil
}

// what bare would get if the route below it did not exist
func (c *Conf) bare(path string, s *maquiladora.Checked) {
	l := c.Server.Block("location", "=", path)
	for _, r := range s.Routes { // longest first
		if r.Prefix() && strings.HasPrefix(path, r.Path) {
			c.route(l, r)
			return
		}
	}
}

func (c *Conf) route(l *maquiladora.Block, r maquiladora.Route) {
	l.Add("proxy_pass", "http://unix:"+r.Socket)
	if r.Proto == maquiladora.H2C {
		l.Add("proxy_http_version", "2")
	} else {
		l.Add("proxy_http_version", "1.1")
		l.Add("proxy_set_header", "Upgrade", "$http_upgrade")
		l.Add("proxy_set_header", "Connection", "$connection_upgrade")
	}
	l.Add("proxy_set_header", "Host", "$host")
	l.Add("proxy_set_header", "X-Forwarded-For", "$remote_addr")
	l.Add("proxy_buffering", "off")
	l.Add("proxy_request_buffering", "off")
	l.Add("client_max_body_size", "0")
	l.Add("client_body_timeout", idle)
	l.Add("send_timeout", idle)
	l.Add("proxy_read_timeout", idle)
	l.Add("proxy_send_timeout", idle)
}

// the config as nginx reads it, without what the Runner adds
func (c *Conf) String() string {
	b, err := render(c.Main)
	if err != nil {
		return "# " + err.Error()
	}
	return string(b)
}

// Plan is for the Runner. what it needs is added unless the config has it
func (c *Conf) Plan(dir string) (*maquiladora.Plan, error) {
	main := c.Main.Clone()
	for _, own := range []string{"daemon", "pid"} {
		if main.Find(own) != nil {
			return nil, fmt.Errorf("nginx: the directive %s is set by maquiladora", own)
		}
	}
	pid := filepath.Join(dir, "nginx.pid")
	main.Add("daemon", "off")
	main.Add("pid", pid)
	if http := main.Find("http"); http != nil {
		for _, kind := range []string{"client_body", "proxy", "fastcgi", "uwsgi", "scgi"} {
			if http.Find(kind+"_temp_path") == nil {
				http.Add(kind+"_temp_path", filepath.Join(dir, kind+"_temp"))
			}
		}
	}
	text, err := render(main)
	if err != nil {
		return nil, fmt.Errorf("nginx: %w", err)
	}
	args := func(conf string) []string { return []string{"-e", "stderr", "-p", dir, "-c", conf} }
	return &maquiladora.Plan{
		Server:  "nginx",
		Conf:    text,
		Run:     args,
		Test:    func(conf string) []string { return append(args(conf), "-t", "-q") },
		PidFile: pid,
		Reload: func(ctx context.Context, pid int) error {
			return master.Reload(ctx, pid, master.SIGHUP)
		},
	}, nil
}

func render(main *maquiladora.Block) ([]byte, error) {
	var b strings.Builder
	if err := body(&b, main, ""); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func body(b *strings.Builder, in *maquiladora.Block, indent string) error {
	for _, d := range in.Body {
		b.WriteString(indent)
		b.WriteString(quote(d.Name))
		for _, a := range d.Args {
			if strings.ContainsRune(a, 0) {
				return fmt.Errorf("%s: zero byte in an argument", d.Name)
			}
			b.WriteByte(' ')
			b.WriteString(quote(a))
		}
		if !d.Open {
			if len(d.Body) > 0 {
				return fmt.Errorf("%s: a directive has no body, use Block", d.Name)
			}
			b.WriteString(";\n")
			continue
		}
		b.WriteString(" {\n")
		if err := body(b, d, indent+"\t"); err != nil {
			return err
		}
		b.WriteString(indent + "}\n")
	}
	return nil
}

var escape = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// variables work inside quotes as well
func quote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\r\n;{}\"'\\#") {
		return s
	}
	return `"` + escape.Replace(s) + `"`
}
