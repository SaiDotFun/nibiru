//go:build wasmbench

package keeper_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
)

const saiSweepPerpsRevision = "db69e8b36dd7c72f372eb2874150b124079eb9d9"

// Homebox index/wasm-wide artifacts and ordered event and state hashes from
// the baseline at Nibiru commit 84812dc4d.
var saiSweepArtifactPins = map[string]string{
	"oracle":             "bf8e71892da1b5fcd672f4ea14592c41a4078f4605a13bccb6258de482b0baaf",
	"perp":               "4cd5588996f2c486d0ac66eee24f31aef200780ce72419b9e5ff8adca9e1a28b",
	"sai_pulse":          "269ef53f053fc26c35329c8d724f8e8d26bb766c612f5c5dfdfe4b8a301ca610",
	"vault":              "d40ea993809cd5dd9f28640f46e683a93747acbf1fffe99ac845287f7995eaca",
	"vault_token_minter": "4caed5173068c0a18965a90dd833fe3bfc67630630558bdcacfaee2807833ce5",
}

var saiSweepResultPins = map[string][3]string{
	"w1": {
		"e734c47256f204c97e9e165670fd61b882a9ba7cee9a3438bde4f81a2ade9faa",
		"eb36fcae2ca5dbf432b3d108432f02a760a7a26a4d9fef1efd48a907a8096f95",
		"6d88365906556b108e68ec645eb34e2920aa5a44427cf9c4802282ccad1e99cc",
	},
	"w2": {
		"d2ec1eea1196d57781f175317840b4a5f4bc4ba7369f0996ca9fb3d75c7d76c6",
		"380f18f9fc3d1104c15d5ed51ffdbfd177a38e58071a22161ff20b932ddb9230",
		"c94ccb58c9697450a07940b09bcdb826a103156d2c9a9232cc57a9a34b07cf95",
	},
	"w3": {
		"95df383026bb4ec0f4b19dc21d1d83b8c37a54ee5f634f759063d24b4a6bd754",
		"68eaff2383fe672ef5d25b9dc31ccca7175b35c4ef5ea5857b498541ca2532a3",
		"88c52121071f4686fa07c702c01b5b7b3766830cc8e64ef7a5bd4d4f16aec8b7",
	},
}

const saiSweepTraderPin = "12ae32cb1ec02d01eda3581b127c1fee3b0dc53572ed6baf239721a03d82e126"

func checkSaiSweepArtifacts(artifacts map[string]sweepArtifact) error {
	for name, artifact := range artifacts {
		want := saiSweepArtifactPins[name]
		if artifact.sha256 != want || want == "" {
			return fmt.Errorf("%s.wasm sha256 = %s, want pinned %s", name, artifact.sha256, want)
		}
	}
	if len(artifacts) != len(saiSweepArtifactPins) {
		return fmt.Errorf("got %d pinned Wasm artifacts, want %d", len(artifacts), len(saiSweepArtifactPins))
	}
	return nil
}

func TestSaiSweepArtifactPins(t *testing.T) {
	dir := saiSweepArtifactDir(t)
	require.NoError(t, checkSaiSweepArtifacts(loadSweepArtifacts(t, dir)))

	changed := t.TempDir()
	for name := range saiSweepArtifactPins {
		filename := name + ".wasm"
		code, err := os.ReadFile(filepath.Join(dir, filename))
		require.NoError(t, err)
		if name == "perp" {
			code[len(code)-1] ^= 1
		}
		require.NoError(t, os.WriteFile(filepath.Join(changed, filename), code, 0o600))
	}
	require.ErrorContains(t, checkSaiSweepArtifacts(loadSweepArtifacts(t, changed)), "perp.wasm sha256")
}

func TestWasmBenchLoadedLibraryHash(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the test compares against the x86_64 Linux library")
	}
	stale := filepath.Join(t.TempDir(), "libwasmvm.x86_64.so")
	require.NoError(t, os.WriteFile(stale, []byte("stale library"), 0o600))
	t.Setenv("WBB_LIBWASMVM", stale)
	shipped, err := os.ReadFile("../../../lib/wasmvm/internal/api/libwasmvm.x86_64.so")
	require.NoError(t, err)
	actual, err := wasmbench.LoadedLibWasmVMHash()
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(shipped)), actual)
}
