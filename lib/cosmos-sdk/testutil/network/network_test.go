package network_test

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/network"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx/config"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/genutil"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking"
)

// A network that fails to start must not block the next one on the lock.
func TestNewReleasesLockOnError(t *testing.T) {
	cfg, err := network.DefaultConfigWithAppConfig(network.MinimumAppConfig())
	require.NoError(t, err)
	cfg.NumValidators = 1
	cfg.TimeoutCommit = 100 * time.Millisecond
	cfg.SkipREST = true
	cfg.SkipGRPC = true

	used, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer used.Close()

	portInUse := cfg
	portInUse.RPCAddress = "tcp://" + used.Addr().String()
	_, err = network.New(t, t.TempDir(), portInUse)
	require.ErrorContains(t, err, "address already in use")

	badAlgo := cfg
	badAlgo.SigningAlgo = "unknown" // fails before the validator exists
	_, err = network.New(t, t.TempDir(), badAlgo)
	require.Error(t, err)

	done := make(chan error, 1)
	go func() {
		n, err := network.New(t, t.TempDir(), cfg)
		if err == nil {
			n.Cleanup()
		}
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the failed networks still hold the lock")
	}
}
