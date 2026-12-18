package wasmvm

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
)

// ExpectedVersion is the version of the in-tree libwasmvm Rust crate.
//
// Keep this value in sync with libwasmvm/Cargo.toml. It is used by nibid at
// startup to ensure that a dynamically linked libwasmvm matches the version
// the binary was built against.
const ExpectedVersion = wvm.ExpectedVersion

const buildMetadataPrefix = "+nibiru-wasmvm."

// ErrMissingBuildMetadata means the library exports only its package version.
var ErrMissingBuildMetadata = errors.New("lacks compiler and target metadata")

// LibwasmvmVersion returns the package version of the loaded library.
func LibwasmvmVersion() (string, error) {
	raw, err := libwasmvmVersionImpl()
	version, _, _ := strings.Cut(raw, buildMetadataPrefix)
	return version, err
}

// BuildInfo identifies the loaded libwasmvm artifact and its Wasmer backend.
type BuildInfo struct {
	Version         string
	Compiler        string
	CompilerVersion string
	Target          string
}

// LibwasmvmBuildInfo returns the loaded library's build identity. Older libraries
// export only the package version, which is returned alongside an error.
func LibwasmvmBuildInfo() (BuildInfo, error) {
	raw, err := libwasmvmVersionImpl()
	if err != nil {
		return BuildInfo{}, err
	}
	return parseBuildInfo(raw)
}

func parseBuildInfo(raw string) (BuildInfo, error) {
	version, metadata, ok := strings.Cut(raw, buildMetadataPrefix)
	info := BuildInfo{Version: version}
	if !ok {
		return info, fmt.Errorf("libwasmvm %q %w", version, ErrMissingBuildMetadata)
	}
	compiler, rest, _ := strings.Cut(metadata, ".")
	targetStart := strings.LastIndex(rest, ".")
	if version == "" || compiler == "" || targetStart < 1 || targetStart == len(rest)-1 {
		return info, fmt.Errorf("invalid libwasmvm build metadata %q", metadata)
	}
	target, err := hex.DecodeString(rest[targetStart+1:])
	if err != nil {
		return info, fmt.Errorf("invalid libwasmvm target metadata: %w", err)
	}
	info.Compiler = compiler
	info.CompilerVersion = rest[:targetStart]
	info.Target = string(target)
	return info, nil
}
