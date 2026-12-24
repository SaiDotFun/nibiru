package api

/*
#include "bindings.h"
*/
import "C"

import "errors"

func LibwasmvmVersion() (string, error) {
	// A non-null result is valid regardless of errno left by the library.
	versionPtr := C.version_str()
	if versionPtr == nil {
		return "", errors.New("libwasmvm returned a null version string")
	}
	return C.GoString(versionPtr), nil
}
