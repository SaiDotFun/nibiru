package api

/*
#include "bindings.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"strings"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
)

func LibwasmvmVersion() (string, error) {
	// A non-null result is valid regardless of errno left by the library.
	versionPtr := C.version_str()
	if versionPtr == nil {
		return "", errors.New("libwasmvm returned a null version string")
	}
	return C.GoString(versionPtr), nil
}

func checkABI(raw string) error {
	version, _, _ := strings.Cut(raw, "+")
	if version != wvm.ExpectedVersion {
		return fmt.Errorf("libwasmvm ABI mismatch: expected %q, got %q", wvm.ExpectedVersion, raw)
	}
	return nil
}
