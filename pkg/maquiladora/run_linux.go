package maquiladora

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const capNetBindService = 10

func (s *Server) start(ctx context.Context) error {
	cmd := exec.Command(s.binary, s.plan.Run(s.path("conf"))...)
	cmd.Dir, cmd.Env = s.dir, s.env
	cmd.Stdout, cmd.Stderr = s.out, s.out
	// workers may hold the output longer than the master lives
	cmd.WaitDelay = time.Second
	if err := s.as(cmd, s.plan.User); err != nil {
		return err
	}
	cmd.SysProcAttr.Pdeathsig = s.plan.signal()

	ready := make(chan struct{})
	if s.plan.PidFile != "" {
		// an old one may hold the pid this server is about to get
		if err := os.Remove(s.plan.PidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		n, err := s.notifySocket()
		if err != nil {
			return err
		}
		defer n.Close()
		cmd.Env = append(cmd.Env, "NOTIFY_SOCKET="+n.LocalAddr().String())
		go func() {
			b := make([]byte, 4096)
			for {
				k, err := n.Read(b)
				if err != nil {
					return
				}
				// both say READY=1 after a failed start too, right
				// before they exit: haproxy with the failure in
				// STATUS, caddy after a message with only that
				var up bool
				for line := range strings.Lines(string(b[:k])) {
					switch key, value, _ := strings.Cut(strings.TrimSpace(line), "="); key {
					case "READY":
						up = true
					case "STATUS":
						if value != "Ready." {
							return
						}
					}
				}
				if up {
					close(ready)
					return
				}
			}
		}()
	}

	started := make(chan error, 1)
	go func() {
		// the death signal is tied to the thread that forked, so this one
		// has to live as long as the server
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err := cmd.Start()
		if err == nil {
			s.proc = cmd.Process
		}
		started <- err
		if err != nil {
			return
		}
		cmd.Wait()
		if !s.stopping.Load() {
			s.err = fmt.Errorf("%s ended: %s%s", s.plan.Server, cmd.ProcessState, s.out.last())
		}
		// workers that outlived the master
		syscall.Kill(-s.proc.Pid, syscall.SIGKILL)
		close(s.done)
	}()
	if err := <-started; err != nil {
		return fmt.Errorf("maquiladora: %w", err)
	}

	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ready:
			return nil
		case <-s.done:
			return fmt.Errorf("maquiladora: %w", s.err)
		case <-ctx.Done():
			s.stop()
			return fmt.Errorf("maquiladora: %s did not open its ports: %w%s", s.plan.Server, ctx.Err(), s.out.last())
		case <-tick.C:
			if s.plan.PidFile == "" {
				continue
			}
			b, _ := os.ReadFile(s.plan.PidFile)
			if string(bytes.TrimSpace(b)) == strconv.Itoa(s.proc.Pid) {
				return nil
			}
		}
	}
}

// ends the server with everything it started, politely at first
func (s *Server) stop() {
	s.stopping.Store(true)
	s.proc.Signal(s.plan.signal())
	t := time.NewTimer(s.grace)
	defer t.Stop()
	select {
	case <-s.done:
	case <-t.C:
		syscall.Kill(-s.proc.Pid, syscall.SIGKILL)
		<-s.done
	}
}

// two servers in one directory would share their sockets and pid files. the
// system gives the lock back when this process ends
func (s *Server) lock() error {
	f, err := os.OpenFile(s.path("lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return fmt.Errorf("maquiladora: another server uses %s", s.dir)
	}
	s.held = f
	return nil
}

func (p *Plan) signal() syscall.Signal {
	if p.Stop != 0 {
		return p.Stop
	}
	return syscall.SIGTERM
}

func (s *Server) notifySocket() (*net.UnixConn, error) {
	path := s.path("notify.sock")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	n, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return nil, err
	}
	return n, s.give(path)
}

// account of the whole server; zero when it is that of this process
func account(name string) (uid, gid uint32, err error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	n, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, 0, err
	}
	g, err := strconv.ParseUint(u.Gid, 10, 32)
	return uint32(n), uint32(g), err
}

// a process group of its own keeps a ctrl-c in the terminal from reaching the
// server before this process has decided anything
func (s *Server) as(cmd *exec.Cmd, name string) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if name == "" {
		return nil
	}
	uid, gid, err := account(name)
	if err != nil {
		return err
	}
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uid, Gid: gid}
	cmd.SysProcAttr.AmbientCaps = []uintptr{capNetBindService}
	return nil
}

// the directory belongs to the account of the server. a server that gives up
// root itself keeps it for root, but its workers have to pass through
func (s *Server) own() error {
	if os.Geteuid() != 0 {
		return nil
	}
	if s.plan.User == "" {
		return os.Chmod(s.dir, 0o711)
	}
	return s.give(s.dir)
}

func (s *Server) give(path string) error {
	if s.plan.User == "" {
		return nil
	}
	uid, gid, err := account(s.plan.User)
	if err != nil {
		return err
	}
	return os.Chown(path, int(uid), int(gid))
}

func (s *Server) write(name string, b []byte) error {
	path := s.path(name)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	return s.give(path)
}
