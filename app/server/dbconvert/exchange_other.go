//go:build !linux

package dbconvert

import "errors"

func exchange(_, _ string) error { return errors.ErrUnsupported }
