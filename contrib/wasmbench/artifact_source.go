// Package wasmbench shares verification code for the benchmark and replay tools.
package wasmbench

import _ "embed"

// CompilerArtifactSource is the Python source for the native artifact checks.
//
//go:embed compiler_artifact.py
var CompilerArtifactSource string
