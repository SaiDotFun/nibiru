//go:build !linux

package dbconvert

import "errors"

func exchange(_, _ string) error { return errors.ErrUnsupported }

func mountRoot(string) (bool, error) { return false, nil }
