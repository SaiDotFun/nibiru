package statik_test

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/rakyll/statik/fs"
	"github.com/stretchr/testify/require"

	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/docs/statik"
)

func TestEmbeddedSwaggerMatchesSource(t *testing.T) {
	assets, err := fs.New()
	require.NoError(t, err)
	file, err := assets.Open("/swagger.yaml")
	require.NoError(t, err)
	defer file.Close()
	served, err := io.ReadAll(file)
	require.NoError(t, err)
	source, err := os.ReadFile("../swagger-ui/swagger.yaml")
	require.NoError(t, err)
	require.True(t, bytes.Equal(source, served), "regenerate the SDK Swagger bundle after changing swagger.yaml")
}
