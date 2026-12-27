package maquiladora

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// how servers are started. the zero value downloads the server on first use
// and keeps its files in a temporary directory
type Runner struct {
	// where the server's own files go: config, pid, sockets, temporary
	// files. created if missing, one server at a time. empty is a new
	// directory that Close removes
	Dir string
	// run this binary and download nothing
	Binary string
	// where downloaded servers are kept. empty is /var/cache/maquiladora for
	// root and the user cache directory for others
	Cache string
	// gets everything the server prints
	Log io.Writer
	// how long Close waits before it kills the server. 0 is 10 seconds
	Grace time.Duration
}

const (
	defaultGrace = 10 * time.Second
	// for a start or reload whose context has no deadline
	defaultReady = 30 * time.Second
	// lines of output kept for error messages
	tailLines = 12
	// path of a socket in the directory of a server
	longestInDir = len("/master.sock")
)

// a running server
type Server struct {
	plan   *Plan
	dir    string
	temp   bool
	binary string
	env    []string
	grace  time.Duration
	out    *tail
	proc   *os.Process
	held   *os.File // the lock on dir

	mu       sync.Mutex // one reload or close at a time
	closed   bool
	stopping atomic.Bool
	done     chan struct{}
	err      error // set before done is closed
}

// Start returns when the server has opened its ports, or with the reason why it
// did not. ctx limits only the start. the server is stopped by Close, and by
// the system if this process dies
func (r *Runner) Start(ctx context.Context, conf Config) (_ *Server, err error) {
	s := &Server{dir: r.Dir, grace: r.Grace, done: make(chan struct{}), out: &tail{to: r.Log}}
	if s.grace <= 0 {
		s.grace = defaultGrace
	}
	if s.dir == "" {
		if s.dir, err = os.MkdirTemp("", "maquiladora-"); err != nil {
			return nil, err
		}
		s.temp = true
		defer func() {
			if err != nil {
				os.RemoveAll(s.dir)
			}
		}()
	} else {
		if s.dir, err = filepath.Abs(s.dir); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return nil, err
		}
	}
	if err := s.lock(); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.held.Close()
		}
	}()
	if len(s.dir)+longestInDir > maxSocket {
		return nil, fmt.Errorf("maquiladora: directory path is too long for sockets: %s", s.dir)
	}
	if s.plan, err = conf.Plan(s.dir); err != nil {
		return nil, err
	}
	if s.plan.Keep && s.temp {
		return nil, fmt.Errorf("maquiladora: %s keeps certificates in its directory, set Dir", s.plan.Server)
	}
	if s.binary = r.Binary; s.binary == "" {
		if s.binary, err = r.Fetch(ctx, s.plan.Server); err != nil {
			return nil, err
		}
	}
	// a download takes as long as it takes, a start does not
	ctx, cancel := withDefault(ctx, defaultReady)
	defer cancel()
	// nothing of this process's environment, which may hold secrets
	s.env = []string{"HOME=" + s.dir, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	if tz, ok := os.LookupEnv("TZ"); ok {
		s.env = append(s.env, "TZ="+tz)
	}
	if err := s.own(); err != nil {
		return nil, err
	}
	if err := s.write("conf.new", s.plan.Conf); err != nil {
		return nil, err
	}
	if err := s.test(ctx, s.plan); err != nil {
		return nil, err
	}
	if err := os.Rename(s.path("conf.new"), s.path("conf")); err != nil {
		return nil, err
	}
	if err := s.start(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func withDefault(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

func (s *Server) path(name string) string { return filepath.Join(s.dir, name) }

// the server's own look at the config, before anything depends on it
func (s *Server) test(ctx context.Context, p *Plan) error {
	if p.Test == nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, s.binary, p.Test(s.path("conf.new"))...)
	cmd.Dir, cmd.Env = s.dir, s.env
	cmd.WaitDelay = time.Second
	if err := s.as(cmd, p.User); err != nil {
		return err
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && ctx.Err() == nil {
			return fmt.Errorf("maquiladora: %s refuses the config:\n%s", p.Server, lastLines(out))
		}
		return fmt.Errorf("maquiladora: %s: %w", p.Server, errors.Join(err, ctx.Err()))
	}
	return nil
}

// Reload replaces the config without closing the ports. connections the server
// already has end as that server ends them on a reload. after an error the old
// config is still in use
func (s *Server) Reload(ctx context.Context, conf Config) error {
	ctx, cancel := withDefault(ctx, defaultReady)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.done:
		return s.gone()
	default:
	}
	p, err := conf.Plan(s.dir)
	if err != nil {
		return err
	}
	if p.Server != s.plan.Server || p.User != s.plan.User {
		return errors.New("maquiladora: a reload cannot change the server or its account")
	}
	if p.Keep && s.temp {
		return fmt.Errorf("maquiladora: %s keeps certificates in its directory, set Dir", p.Server)
	}
	if err := s.write("conf.new", p.Conf); err != nil {
		return err
	}
	if err := s.test(ctx, p); err != nil {
		return err
	}
	if err := os.Rename(s.path("conf.new"), s.path("conf")); err != nil {
		return err
	}

	// a server that dies ends the wait
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-s.done:
			stop()
		case <-ctx.Done():
		}
	}()
	if err := p.Reload(ctx, s.proc.Pid); err != nil {
		select {
		case <-s.done:
			return s.gone()
		default:
		}
		return errors.Join(fmt.Errorf("maquiladora: %s did not reload: %w%s", p.Server, err, s.out.last()),
			s.write("conf", s.plan.Conf))
	}
	s.plan = p
	return nil
}

// Done is closed when the server is gone, whether by Close or on its own. it is
// not started again
func (s *Server) Done() <-chan struct{} { return s.done }

// Err is why the server ended: nil while it runs and after Close
func (s *Server) Err() error {
	select {
	case <-s.done:
		return s.err
	default:
		return nil
	}
}

func (s *Server) gone() error {
	if s.err == nil {
		return errors.New("maquiladora: the server is closed")
	}
	return fmt.Errorf("maquiladora: %w", s.err)
}

// Dir holds the server's own files
func (s *Server) Dir() string { return s.dir }

// Close stops the server and its open connections
func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.stop()
	s.held.Close()
	if s.temp {
		return os.RemoveAll(s.dir)
	}
	return nil
}

func lastLines(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.Join(lines[max(0, len(lines)-tailLines):], "\n")
}

// passes output on and remembers the end of it
type tail struct {
	to  io.Writer
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	for bytes.Count(t.buf, []byte("\n")) > tailLines {
		t.buf = t.buf[bytes.IndexByte(t.buf, '\n')+1:]
	}
	if extra := len(t.buf) - 16<<10; extra > 0 {
		t.buf = t.buf[extra:]
	}
	if t.to != nil {
		// a full disk must not stop the server
		t.to.Write(p)
	}
	return len(p), nil
}

// with a leading newline, for the end of an error
func (t *tail) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := lastLines(t.buf); s != "" {
		return "\n" + s
	}
	return ""
}
