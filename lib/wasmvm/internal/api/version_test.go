package api

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLibwasmvmVersion(t *testing.T) {
	version, err := LibwasmvmVersion()
	require.NoError(t, err)
	require.Regexp(t, regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)(-[a-z0-9.]+)?(\+[a-zA-Z0-9.-]+)?$`), version)
}

func TestCheckABI(t *testing.T) {
	version, err := LibwasmvmVersion()
	require.NoError(t, err)
	require.NoError(t, checkABI(version))
	require.ErrorContains(t, checkABI("1.5.11"), "ABI mismatch")
	require.ErrorContains(t, checkABI("1.5.10-nibiru.1+nibiru-wasmvm.cranelift.7.4.2.01"), "ABI mismatch")
}
