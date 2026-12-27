package maquiladora

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// a server that is a shell script. the config is what it runs
type script struct {
	conf   string
	reload error
	keep   bool
}

func (c script) Plan(dir string) (*Plan, error) {
	return &Plan{
		Server: "nginx", Conf: []byte(c.conf), PidFile: filepath.Join(dir, "pid"), Keep: c.keep,
		Run:    func(conf string) []string { return []string{conf} },
		Test:   func(conf string) []string { return []string{"-n", conf} },
		Reload: func(context.Context, int) error { return c.reload },
	}, nil
}

const (
	up   = "echo $$ >pid\n"
	wait = "while :; do sleep 0.05; done\n"
)

func start(t *testing.T, r Runner, conf string) (*Server, error) {
	t.Helper()
	if r.Binary == "" {
		r.Binary = "/bin/sh"
	}
	s, err := r.Start(t.Context(), script{conf: conf})
	if err == nil {
		t.Cleanup(func() { s.Close() })
	}
	return s, err
}

func TestStart(t *testing.T) {
	t.Setenv("SECRET", "1")
	var log bytes.Buffer
	s, err := start(t, Runner{Log: &log}, "env\npwd\n"+up+wait)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "SECRET") || !strings.Contains(log.String(), "HOME="+s.Dir()) {
		t.Errorf("environment:\n%s", log.String())
	}
	if !strings.Contains(log.String(), "\n"+s.Dir()+"\n") {
		t.Errorf("not started in %s:\n%s", s.Dir(), log.String())
	}
}

func TestStartFails(t *testing.T) {
	short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	for name, c := range map[string]struct {
		ctx  context.Context
		conf script
		want string
	}{
		"syntax":      {t.Context(), script{conf: "if\n"}, "refuses the config"},
		"exits":       {t.Context(), script{conf: "echo no such port >&2; exit 3"}, "exit status 3\nno such port"},
		"never ready": {short, script{conf: "echo thinking\n" + wait}, "did not open its ports: context deadline exceeded\nthinking"},
		"needs dir":   {t.Context(), script{conf: up + wait, keep: true}, "set Dir"},
	} {
		s, err := (&Runner{Binary: "/bin/sh"}).Start(c.ctx, c.conf)
		if err == nil {
			s.Close()
			t.Errorf("%s: started", name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := (&Runner{Binary: "/nowhere"}).Start(t.Context(), script{conf: up}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no binary: %v", err)
	}
	// a pid file from an earlier run does not count
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "pid"), []byte("1"), 0o600)
	if _, err := start(t, Runner{Dir: dir}, "exit 1"); err == nil {
		t.Error("an old pid file was taken for a new one")
	}
}

func TestGrace(t *testing.T) {
	s, err := start(t, Runner{Grace: 200 * time.Millisecond}, "trap '' TERM\n"+up+wait)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	s.Close()
	if d := time.Since(at); d < 200*time.Millisecond || d > 5*time.Second {
		t.Errorf("killed after %s", d)
	}
	if s.Err() != nil {
		t.Error(s.Err())
	}
}

func TestReload(t *testing.T) {
	s, err := start(t, Runner{}, up+wait)
	if err != nil {
		t.Fatal(err)
	}
	conf := func() string {
		b, _ := os.ReadFile(s.path("conf"))
		return string(b)
	}
	if err := s.Reload(t.Context(), script{conf: "# 2\n"}); err != nil || conf() != "# 2\n" {
		t.Errorf("%v, config %q", err, conf())
	}
	for _, c := range []script{{conf: "if\n"}, {conf: "# 3\n", reload: fmt.Errorf("broken")}} {
		if err := s.Reload(t.Context(), c); err == nil || conf() != "# 2\n" {
			t.Errorf("%v, config %q", err, conf())
		}
	}
}

func TestTail(t *testing.T) {
	var l tail
	for i := range 100 {
		fmt.Fprintf(&l, "line %d\n", i)
	}
	if got := l.last(); !strings.HasPrefix(got, "\nline 88\n") || !strings.HasSuffix(got, "line 99") {
		t.Errorf("%q", got)
	}
	l.Write(bytes.Repeat([]byte("x"), 1<<20))
	if len(l.buf) > 16<<10 {
		t.Errorf("keeps %d bytes", len(l.buf))
	}
}
