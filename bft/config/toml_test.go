package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
)

func ensureFiles(t *testing.T, rootDir string, files ...string) {
	for _, f := range files {
		p := filepath.Join(rootDir, f)
		_, err := os.Stat(p)
		assert.NoError(t, err, p)
	}
}

func TestEnsureRoot(t *testing.T) {
	require := require.New(t)

	// setup temp dir for test
	tmpDir, err := os.MkdirTemp("", "config-test")
	require.Nil(err)
	defer os.RemoveAll(tmpDir)

	// create root dir
	config.EnsureRoot(tmpDir)

	// make sure config is set properly
	data, err := os.ReadFile(filepath.Join(tmpDir, config.DefaultConfigDir, config.DefaultConfigFileName))
	require.Nil(err)

	assertValidConfig(t, string(data))

	ensureFiles(t, tmpDir, "data")
}

func TestLegacyEventSearchConfig(t *testing.T) {
	const legacy = `[tx_index]
indexer = "kv"
event-search = false

[storage]
discard_abci_responses = false
`
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(legacy)))
	cfg := config.DefaultConfig()
	require.NoError(t, v.Unmarshal(cfg))
	require.NoError(t, cfg.ValidateBasic())
	require.Equal(t, "kv", cfg.TxIndex.Indexer)
	require.False(t, cfg.Storage.DiscardABCIResponses)
}

func TestRPCWebSocketCompressionConfig(t *testing.T) {
	cfg := config.DefaultConfig()
	require.False(t, cfg.RPC.WebSocketCompression)
	cfg.RPC.WebSocketCompression = true

	configPath := filepath.Join(t.TempDir(), "config.toml")
	config.WriteConfigFile(configPath, cfg)

	v := viper.New()
	v.SetConfigFile(configPath)
	require.NoError(t, v.ReadInConfig())
	loaded := config.DefaultConfig()
	require.NoError(t, v.Unmarshal(loaded))
	require.True(t, loaded.RPC.WebSocketCompression)
}

func TestRPCSearchServiceURLConfig(t *testing.T) {
	cfg := config.DefaultConfig()
	require.Empty(t, cfg.RPC.SearchServiceURL)
	for _, invalid := range []string{"127.0.0.1:26659", "tcp://127.0.0.1:26659", "http://"} {
		cfg.RPC.SearchServiceURL = invalid
		require.Error(t, cfg.RPC.ValidateBasic(), invalid)
	}
	cfg.RPC.SearchServiceURL = "http://127.0.0.1:26659"
	require.NoError(t, cfg.RPC.ValidateBasic())

	configPath := filepath.Join(t.TempDir(), "config.toml")
	config.WriteConfigFile(configPath, cfg)
	v := viper.New()
	v.SetConfigFile(configPath)
	require.NoError(t, v.ReadInConfig())
	loaded := config.DefaultConfig()
	require.NoError(t, v.Unmarshal(loaded))
	require.Equal(t, cfg.RPC.SearchServiceURL, loaded.RPC.SearchServiceURL)
}

func TestEnsureTestRoot(t *testing.T) {
	require := require.New(t)

	// create root dir
	cfg := test.ResetTestRoot("ensureTestRoot")
	defer os.RemoveAll(cfg.RootDir)
	rootDir := cfg.RootDir

	// make sure config is set properly
	data, err := os.ReadFile(filepath.Join(rootDir, config.DefaultConfigDir, config.DefaultConfigFileName))
	require.Nil(err)

	assertValidConfig(t, string(data))

	// TODO: make sure the cfg returned and testconfig are the same!
	baseConfig := config.DefaultBaseConfig()
	ensureFiles(t, rootDir, config.DefaultDataDir, baseConfig.Genesis, baseConfig.PrivValidatorKey, baseConfig.PrivValidatorState)
}

func assertValidConfig(t *testing.T, configFile string) {
	t.Helper()
	// list of words we expect in the config
	var elems = []string{
		"moniker",
		"seeds",
		"proxy_app",
		"create_empty_blocks",
		"peer",
		"timeout",
		"broadcast",
		"send",
		"addr",
		"wal",
		"propose",
		"max",
		"genesis",
	}
	for _, e := range elems {
		assert.Contains(t, configFile, e)
	}
}
