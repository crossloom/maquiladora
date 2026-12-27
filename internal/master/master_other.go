//go:build !linux

package master

import (
	"context"
	"errors"
)

func Reload(context.Context, int, int) error { return errors.ErrUnsupported }
