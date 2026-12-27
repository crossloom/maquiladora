// package caddy makes configs of caddy for maquiladora
package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/crossloom/maquiladora/pkg/maquiladora"
)

// a config in the json form of caddy: https://caddyserver.com/docs/json/
type Conf struct {
	// objects are map[string]any, arrays []any. Set and Add put values of
	// any type in this form
	JSON map[string]any
	// account caddy runs as when started by root. it has to be able to read
	// the certificate and the site
	User string
}

type object = map[string]any

// where Config puts the site; "routes" below it are tried in order
const Site = "apps/http/servers/site"

// longest time open streams go on after a reload
const idle = "1h"

// Config makes the config of a site. without Cert caddy gets a certificate for
// Names itself, for which the site has to be reachable from outside, and the
// Runner needs a Dir to keep it in
func Config(site maquiladora.Site) (*Conf, error) {
	s, err := site.Check()
	if err != nil {
		return nil, fmt.Errorf("caddy: %w", err)
	}
	certificates, policy := object{}, object{}
	if s.Cert != "" {
		certificates["load_files"] = []object{{"certificate": s.Cert, "key": s.Key, "tags": []string{"site"}}}
		// like the other servers, whatever name the client asks for
		policy["certificate_selection"] = object{"any_tag": []string{"site"}}
	} else {
		if len(s.Names) == 0 {
			return nil, errors.New("caddy: cert and key, or names to get a certificate for, are required")
		}
		certificates["automate"] = s.Names
	}

	routes := []object{}
	for _, r := range s.Routes { // longest first, the first match wins
		path := r.Path
		if r.Prefix() {
			path += "*"
		}
		proxy := object{
			"handler":            "reverse_proxy",
			"upstreams":          []object{{"dial": "unix/" + r.Socket}},
			"flush_interval":     -1,
			"stream_close_delay": idle,
		}
		if r.Proto == maquiladora.H2C {
			proxy["transport"] = object{"protocol": "http", "versions": []string{"h2c"}}
		}
		routes = append(routes, object{
			"match":    []object{{"path": []string{path}}},
			"handle":   []object{proxy},
			"terminal": true,
		})
	}
	if s.Root != "" {
		routes = append(routes, object{"handle": []object{{"handler": "file_server", "root": s.Root}}})
	}

	c := &Conf{JSON: object{}, User: s.User}
	err = errors.Join(
		c.Set("logging/logs/default/level", "WARN"),
		c.Set("apps/tls/certificates", certificates),
		c.Set(Site, object{
			"listen": []string{net.JoinHostPort(s.Host, s.Port)},
			"routes": routes,
			// tls with the certificates above; the rest of caddy's
			// automatic https would open port 80
			"tls_connection_policies": []object{policy},
			"automatic_https":         object{"disable": true},
		}))
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Get returns the value at a path like that of caddy's api,
// "apps/http/servers/site/listen/0", or nil
func (c *Conf) Get(path string) any {
	var v any = c.JSON
	for _, key := range split(path) {
		switch in := v.(type) {
		case object:
			v = in[key]
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(in) {
				return nil
			}
			v = in[i]
		default:
			return nil
		}
	}
	return v
}

// Set puts a value at a path and makes the objects on the way
func (c *Conf) Set(path string, value any) error {
	value, err := plain(value)
	if err != nil {
		return fmt.Errorf("caddy: %s: %w", path, err)
	}
	keys := split(path)
	if len(keys) == 0 {
		return errors.New("caddy: empty path")
	}
	if c.JSON == nil {
		c.JSON = object{}
	}
	var in any = c.JSON
	for i, key := range keys {
		last := i == len(keys)-1
		switch at := in.(type) {
		case object:
			if last {
				at[key] = value
				return nil
			}
			if at[key] == nil {
				at[key] = object{}
			}
			in = at[key]
		case []any:
			n, err := strconv.Atoi(key)
			if err != nil || n < 0 || n >= len(at) {
				return fmt.Errorf("caddy: %s: no element %q", path, key)
			}
			if last {
				at[n] = value
				return nil
			}
			in = at[n]
		default:
			return fmt.Errorf("caddy: %s: %q is inside a plain value", path, key)
		}
	}
	return nil
}

// Add appends a value to the array at a path, making one if there is none. a
// new route after the site's own is only reached without Root
func (c *Conf) Add(path string, value any) error {
	switch at := c.Get(path).(type) {
	case nil:
		return c.Set(path, []any{value})
	case []any:
		return c.Set(path, append(at, value))
	}
	return fmt.Errorf("caddy: %s: not an array", path)
}

func split(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
}

// whatever goes in comes out as maps, slices, strings, numbers and booleans
func plain(v any) (out any, err error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return out, d.Decode(&out)
}

// the config as caddy reads it, without what the Runner adds
func (c *Conf) String() string {
	b, err := json.MarshalIndent(c.JSON, "", "\t")
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// Plan is for the Runner
func (c *Conf) Plan(dir string) (*maquiladora.Plan, error) {
	if c.JSON["admin"] != nil {
		return nil, errors.New("caddy: admin is set by maquiladora")
	}
	copied, err := plain(c.JSON)
	if err != nil {
		return nil, fmt.Errorf("caddy: %w", err)
	}
	own := &Conf{JSON: copied.(object)}
	socket := filepath.Join(dir, "admin.sock")
	if err := own.Set("admin", object{
		"listen": "unix/" + socket + "|0600",
		"config": object{"persist": false},
	}); err != nil {
		return nil, err
	}
	text := []byte(own.String())
	return &maquiladora.Plan{
		Server: "caddy",
		Conf:   text,
		Run:    func(conf string) []string { return []string{"run", "--config", conf, "--adapter", ""} },
		Test:   func(conf string) []string { return []string{"validate", "--config", conf, "--adapter", ""} },
		Reload: func(ctx context.Context, _ int) error { return load(ctx, socket, text) },
		// sigterm would wait for every open stream
		Stop: syscall.SIGQUIT,
		User: c.User,
		Keep: c.Get("apps/tls/certificates/automate") != nil,
	}, nil
}

// caddy answers when the new config runs or has been given up
func load(ctx context.Context, socket string, conf []byte) error {
	t := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}
	defer t.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/load", bytes.NewReader(conf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// the same config again is no error, and reads renewed certificates
	req.Header.Set("Cache-Control", "must-revalidate")
	res, err := t.RoundTrip(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	return fmt.Errorf("%s: %s", res.Status, bytes.TrimSpace(b))
}
