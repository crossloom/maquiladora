// package haproxy makes configs of haproxy for maquiladora
package haproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

// a config as sections of keywords. any keyword can be added:
// https://docs.haproxy.org. most keywords given twice apply the last one, rules
// are run in order
type Conf struct {
	Main     *maquiladora.Block // all sections, holds the others
	Global   *maquiladora.Block
	Defaults *maquiladora.Block
	Frontend *maquiladora.Block // the site
}

// longest silence on a connection to a route
const idle = "1h"

// Config makes the config of a site. haproxy serves no files: Root is one html
// page for /, anything else needs a route
func Config(site maquiladora.Site) (*Conf, error) {
	s, err := site.Check()
	if err != nil {
		return nil, fmt.Errorf("haproxy: %w", err)
	}
	if s.Cert == "" {
		return nil, errors.New("haproxy: cert and key are required")
	}
	if s.Root != "" {
		if st, err := os.Stat(s.Root); err != nil {
			return nil, fmt.Errorf("haproxy: %w", err)
		} else if !st.Mode().IsRegular() {
			return nil, errors.New("haproxy: it cannot serve a directory. set root to one html page, or make a route for /")
		}
	}

	c := &Conf{Main: &maquiladora.Block{Open: true}}
	c.Global = c.Main.Block("global")
	c.Global.Add("log", "stderr", "format", "raw", "daemon", "notice")
	if s.User != "" {
		c.Global.Add("user", s.User)
		c.Global.Add("group", s.Group)
	}
	store := c.Main.Block("crt-store")
	store.Add("load", "crt", s.Cert, "key", s.Key, "alias", "site")

	c.Defaults = c.Main.Block("defaults")
	c.Defaults.Add("mode", "http")
	c.Defaults.Add("timeout", "connect", "5s")
	c.Defaults.Add("timeout", "http-request", "10s")
	c.Defaults.Add("timeout", "http-keep-alive", "75s")
	c.Defaults.Add("timeout", "client", idle)
	c.Defaults.Add("timeout", "server", idle)
	c.Defaults.Add("timeout", "tunnel", idle)

	c.Frontend = c.Main.Block("frontend", "site")
	bind := []string{s.Listen}
	if s.Host == "" {
		bind = []string{"*:" + s.Port}
		if s.IPv6 {
			bind = []string{":::" + s.Port, "v4v6"}
		}
	} else if strings.Contains(s.Host, ":") {
		bind = []string{s.Host + ":" + s.Port}
	}
	c.Frontend.Add("bind", append(bind, "ssl", "crt", "@/site", "alpn", "h2,http/1.1")...)
	c.Frontend.Add("http-request", "set-header", "X-Forwarded-For", "%[src]")

	for i, r := range s.Routes { // longest first, the first match wins
		name := "route" + strconv.Itoa(i)
		match := "path"
		if r.Prefix() {
			match = "path_beg"
		}
		c.Frontend.Add("use_backend", name, "if", "{", match, r.Path, "}")
		server := []string{"route", "unix@" + r.Socket}
		if r.Proto == maquiladora.H2C {
			server = append(server, "proto", "h2")
		}
		c.Main.Block("backend", name).Add("server", server...)
	}
	c.Frontend.Add("default_backend", "page")
	page := c.Main.Block("backend", "page")
	if s.Root != "" {
		page.Add("http-request", "return", "status", "200", "content-type", "text/html",
			"file", s.Root, "if", "{", "path", "/", "}")
	}
	page.Add("http-request", "deny", "deny_status", "404")
	return c, nil
}

// the config as haproxy reads it, without what the Runner adds
func (c *Conf) String() string {
	b, err := render(c.Main)
	if err != nil {
		return "# " + err.Error()
	}
	return string(b)
}

// Plan is for the Runner
func (c *Conf) Plan(dir string) (*maquiladora.Plan, error) {
	text, err := render(c.Main)
	if err != nil {
		return nil, fmt.Errorf("haproxy: %w", err)
	}
	master := filepath.Join(dir, "master.sock")
	return &maquiladora.Plan{
		Server: "haproxy",
		Conf:   text,
		Run: func(conf string) []string {
			return []string{"-Ws", "-S", master + ",mode,600", "-f", conf}
		},
		Test:   func(conf string) []string { return []string{"-c", "-f", conf} },
		Reload: func(ctx context.Context, _ int) error { return reload(ctx, master) },
	}, nil
}

// the master answers when the new worker runs or has failed
func reload(ctx context.Context, path string) error {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if _, err := io.WriteString(conn, "reload\n"); err != nil {
		return err
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		return errors.Join(ctx.Err(), err)
	}
	if strings.TrimSpace(line) == "Success=1" {
		return nil
	}
	rest, _ := io.ReadAll(io.LimitReader(r, 16<<10))
	return errors.New(strings.TrimSpace(line + string(rest)))
}

func render(main *maquiladora.Block) ([]byte, error) {
	var b strings.Builder
	line := func(d *maquiladora.Block) error {
		b.WriteString(d.Name)
		for _, a := range d.Args {
			if strings.ContainsAny(a, "\x00\r\n") {
				return fmt.Errorf("%s: line break in an argument", d.Name)
			}
			b.WriteByte(' ')
			b.WriteString(quote(a))
		}
		b.WriteByte('\n')
		return nil
	}
	for i, section := range main.Body {
		if i > 0 {
			b.WriteByte('\n')
		}
		if err := line(section); err != nil {
			return nil, err
		}
		for _, d := range section.Body {
			if len(d.Body) > 0 {
				return nil, fmt.Errorf("%s: only sections have a body", d.Name)
			}
			b.WriteByte('\t')
			if err := line(d); err != nil {
				return nil, err
			}
		}
	}
	return []byte(b.String()), nil
}

// single quotes keep everything as it is, environment variables too
func quote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'\\#$") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
