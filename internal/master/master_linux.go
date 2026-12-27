package master

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Reload sends the signal that makes a master read its config again, and
// returns when it has started a worker. a master that finds the config unusable
// goes on with the workers it has
func Reload(ctx context.Context, pid, signal int) error {
	old, err := children(pid)
	if err != nil {
		return err
	}
	if err := syscall.Kill(pid, syscall.Signal(signal)); err != nil {
		return err
	}
	// longer than nginx tries to open a port that is in use
	limit := time.NewTimer(5 * time.Second)
	defer limit.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-limit.C:
			return errors.New("no new workers")
		case <-tick.C:
		}
		now, err := children(pid)
		if err != nil {
			return err
		}
		for child := range now {
			if !old[child] {
				return nil
			}
		}
	}
}

func children(pid int) (map[int]bool, error) {
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		return nil, err
	}
	found := map[int]bool{}
	for _, path := range stats {
		b, err := os.ReadFile(path)
		if err != nil {
			continue // gone in the meantime
		}
		// pid (name) state ppid ..., and the name may hold anything
		f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
		if len(f) < 2 || string(f[1]) != strconv.Itoa(pid) {
			continue
		}
		child, err := strconv.Atoi(filepath.Base(filepath.Dir(path)))
		if err == nil {
			found[child] = true
		}
	}
	return found, nil
}
