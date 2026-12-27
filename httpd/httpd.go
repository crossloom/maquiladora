// package httpd makes configs of apache httpd for maquiladora
package httpd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/crossloom/maquiladora/internal/master"
	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

// a config as a tree of directives; a section is a block, <Directory "/srv">
// being Block("Directory", "/srv"). any directive of the modules in the binary
// can be added: https://httpd.apache.org/docs/2.4/mod/directives.html
type Conf struct {
	Main *maquiladora.Block // server config, holds Host
	Host *maquiladora.Block // the virtual host of the site
}

// longest silence on a connection to a route, in seconds
const idle = "3600"

// Config makes the config of a site
func Config(site maquiladora.Site) (*Conf, error) {
	s, err := site.Check()
	if err != nil {
		return nil, fmt.Errorf("httpd: %w", err)
	}
	if s.Cert == "" {
		return nil, errors.New("httpd: cert and key are required")
	}

	c := &Conf{Main: &maquiladora.Block{Open: true}}
	if s.User != "" {
		c.Main.Add("User", s.User)
		c.Main.Add("Group", s.Group)
	}
	name := "localhost"
	if len(s.Names) > 0 {
		name = s.Names[0]
	}
	c.Main.Add("ServerName", name)
	listen := s.Listen
	if s.Host == "" {
		listen = s.Port
	}
	c.Main.Add("Listen", listen)
	c.Main.Add("ErrorLog", "/dev/stderr")
	c.Main.Add("LogLevel", "warn")
	c.Main.Add("SSLSessionCache", "none")
	c.Main.Add("Protocols", "h2", "http/1.1")
	c.Main.Add("ProxyRequests", "Off")
	root := c.Main.Block("Directory", "/")
	root.Add("AllowOverride", "None")
	root.Add("Options", "None")
	root.Add("Require", "all", "denied")

	c.Host = c.Main.Block("VirtualHost", "*:"+s.Port)
	c.Host.Add("ServerName", name)
	if len(s.Names) > 1 {
		c.Host.Add("ServerAlias", s.Names[1:]...)
	}
	c.Host.Add("SSLEngine", "on")
	c.Host.Add("SSLProtocol", "-all", "+TLSv1.2", "+TLSv1.3")
	c.Host.Add("SSLCertificateFile", s.Cert)
	c.Host.Add("SSLCertificateKeyFile", s.Key)
	if s.Root != "" {
		c.Host.Add("DocumentRoot", s.Root)
		dir := c.Host.Block("Directory", s.Root)
		dir.Add("Require", "all", "granted")
		dir.Add("DirectoryIndex", "index.html")
		for _, t := range mimeTypes {
			dir.Add("AddType", append([]string{t[0]}, strings.Fields(t[1])...)...)
		}
	}

	c.Host.Add("ProxyPreserveHost", "On")
	c.Host.Add("ProxyAddHeaders", "Off")
	c.Host.Add("ProxyTimeout", idle)
	for i, r := range s.Routes { // longest first, the first match wins
		// the host only names the pool of connections to this socket
		host := fmt.Sprintf("route%d", i)
		target := "unix:" + r.Socket + "|http://" + host
		extra := []string{"upgrade=websocket", "flushpackets=on"}
		if r.Proto == maquiladora.H2C {
			target = "unix:" + r.Socket + "|h2c://" + host
			extra = extra[1:]
		}
		// a match without a group gets the whole path added by httpd
		match, section, where := "ProxyPassMatch", "LocationMatch", "^"+regexp.QuoteMeta(r.Path)+"$"
		if r.Prefix() {
			match, section, where = "ProxyPass", "Location", r.Path
			target += r.Path
		}
		c.Host.Add(match, append([]string{where, target}, extra...)...)
		l := c.Host.Block(section, where)
		l.Add("Require", "all", "granted")
		l.Add("LimitRequestBody", "0")
		l.Add("RequestHeader", "set", "X-Forwarded-For", "expr=%{REMOTE_ADDR}")
	}
	return c, nil
}

// the config as httpd reads it, without what the Runner adds
func (c *Conf) String() string {
	b, err := render(c.Main)
	if err != nil {
		return "# " + err.Error()
	}
	return string(b)
}

// Plan is for the Runner. what it needs is added unless the config has it
func (c *Conf) Plan(dir string) (*maquiladora.Plan, error) {
	if c.Main.Find("PidFile") != nil {
		return nil, errors.New("httpd: the directive PidFile is set by maquiladora")
	}
	pid := filepath.Join(dir, "httpd.pid")
	main := c.Main.Clone()
	if err := certificates(main); err != nil {
		return nil, fmt.Errorf("httpd: %w", err)
	}
	first := &maquiladora.Block{}
	add := func(name string, args ...string) {
		if main.Find(name) == nil {
			first.Add(name, args...)
		}
	}
	add("ServerRoot", dir)
	add("DefaultRuntimeDir", dir)
	add("TypesConfig", "/dev/null")
	add("PidFile", pid)
	main.Body = append(first.Body, main.Body...)
	text, err := render(main)
	if err != nil {
		return nil, fmt.Errorf("httpd: %w", err)
	}
	return &maquiladora.Plan{
		Server:  "httpd",
		Conf:    text,
		Run:     func(conf string) []string { return []string{"-DFOREGROUND", "-f", conf} },
		Test:    func(conf string) []string { return []string{"-t", "-f", conf} },
		PidFile: pid,
		Reload: func(ctx context.Context, pid int) error {
			return master.Reload(ctx, pid, master.SIGUSR1)
		},
	}, nil
}

// httpd -t does not open certificates, and a running httpd that cannot use one
// exits on a reload. so they are checked here
func certificates(in *maquiladora.Block) error {
	if cert := in.Find("SSLCertificateFile"); cert != nil && len(cert.Args) == 1 {
		key := in.Find("SSLCertificateKeyFile")
		if key == nil {
			key = cert
		}
		if len(key.Args) == 1 {
			if _, err := tls.LoadX509KeyPair(cert.Args[0], key.Args[0]); err != nil {
				return fmt.Errorf("certificate %s: %w", cert.Args[0], err)
			}
		}
	}
	for _, d := range in.Body {
		if err := certificates(d); err != nil {
			return err
		}
	}
	return nil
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
		if d.Open {
			b.WriteByte('<')
		}
		b.WriteString(d.Name)
		for _, a := range d.Args {
			if strings.ContainsAny(a, "\x00\r\n") {
				return fmt.Errorf("%s: line break in an argument", d.Name)
			}
			b.WriteByte(' ')
			b.WriteString(quote(a))
		}
		if !d.Open {
			if len(d.Body) > 0 {
				return fmt.Errorf("%s: a directive has no body, use Block", d.Name)
			}
			b.WriteByte('\n')
			continue
		}
		b.WriteString(">\n")
		if err := body(b, d, indent+"\t"); err != nil {
			return err
		}
		fmt.Fprintf(b, "%s</%s>\n", indent, d.Name)
	}
	return nil
}

var escape = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func quote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'\\#<>") {
		return s
	}
	return `"` + escape.Replace(s) + `"`
}
