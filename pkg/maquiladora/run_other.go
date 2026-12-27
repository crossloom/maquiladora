//go:build !linux

package maquiladora

import (
	"context"
	"errors"
	"os/exec"
)

// configs can be made anywhere, servers run on linux
var errSystem = errors.New("maquiladora: servers run on linux only")

func (s *Server) start(context.Context) error { return errSystem }
func (s *Server) stop()                       {}
func (s *Server) own() error                  { return errSystem }
func (s *Server) as(*exec.Cmd, string) error  { return errSystem }
func (s *Server) write(string, []byte) error  { return errSystem }
func (s *Server) lock() error                 { return errSystem }
