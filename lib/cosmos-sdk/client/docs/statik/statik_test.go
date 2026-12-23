package statik_test

import (
	"io"
	"strings"
	"testing"

	"github.com/rakyll/statik/fs"
	"github.com/stretchr/testify/require"

	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/docs/statik"
)

// The bundle serves the files index.html loads, and its API docs list no
// module that nibid does not run.
func TestSwaggerBundle(t *testing.T) {
	statikFS, err := fs.New()
	require.NoError(t, err)

	for _, name := range []string{
		"/index.html", "/swagger-ui.css", "/swagger-ui-bundle.js",
		"/swagger-ui-standalone-preset.js", "/favicon-32x32.png",
	} {
		f, err := statikFS.Open(name)
		require.NoError(t, err, name)
		require.NoError(t, f.Close())
	}

	f, err := statikFS.Open("/swagger.yaml")
	require.NoError(t, err)
	defer f.Close()
	bz, err := io.ReadAll(f)
	require.NoError(t, err)
	doc := string(bz)
	require.Contains(t, doc, "/cosmos/bank/v1beta1/balances/{address}:")
	require.Contains(t, doc, "/cosmos/auth/v1beta1/accounts/{address}:")
	for _, gone := range []string{"/cosmos/authz/", "/cosmos/group/", "/cosmos/nft/", "/cosmos/mint/"} {
		require.False(t, strings.Contains(doc, gone), gone)
	}
}
