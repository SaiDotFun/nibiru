package simapp_test

import (
	"bytes"
	"math/rand"
	"slices"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	simtestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	simtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/simulation"
	vesting "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/vesting/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"

	"github.com/NibiruChain/nibiru/v2/app"
)

// lastValidators returns the consensus addresses that a normal export must
// contain: the set of the last block. GetLastValidators panics if that set is
// larger than a lowered max_validators, so this function does not use it.
func lastValidators(t *testing.T, simApp *app.NibiruApp, ctx sdk.Context) (addrs [][]byte) {
	simApp.StakingKeeper.IterateLastValidators(ctx, func(_ int64, val stakingtypes.ValidatorI) bool {
		consAddr, err := val.GetConsAddr()
		require.NoError(t, err)
		addrs = append(addrs, consAddr)
		return false
	})
	return addrs
}

// zeroHeightValidators returns the consensus addresses that a zero-height export
// must contain: the strongest validators that are not jailed, up to
// max_validators. The set of the last block can differ, because a proposal in
// that block may have changed max_validators after x/staking ran.
func zeroHeightValidators(t *testing.T, simApp *app.NibiruApp, ctx sdk.Context) (addrs [][]byte) {
	powerReduction := simApp.StakingKeeper.PowerReduction(ctx)
	vals := slices.DeleteFunc(simApp.StakingKeeper.GetAllValidators(ctx), func(val stakingtypes.Validator) bool {
		return val.IsJailed() || val.PotentialConsensusPower(powerReduction) == 0
	})
	slices.SortFunc(vals, func(a, b stakingtypes.Validator) int {
		return bytes.Compare(
			stakingtypes.GetValidatorsByPowerIndexKey(b, powerReduction),
			stakingtypes.GetValidatorsByPowerIndexKey(a, powerReduction),
		)
	})
	for _, val := range vals[:min(len(vals), int(simApp.StakingKeeper.MaxValidators(ctx)))] {
		consAddr, err := val.GetConsAddr()
		require.NoError(t, err)
		addrs = append(addrs, consAddr)
	}
	return addrs
}

func exportedAddrs(vals []cmttypes.GenesisValidator) (addrs [][]byte) {
	for _, val := range vals {
		addrs = append(addrs, val.Address)
	}
	return addrs
}

// Only a zero-height export applies a max_validators change that no block applied yet.
func TestExportValidators(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to uint32
	}{
		{"unchanged", 3, 3},
		{"raised", 2, 4},
		{"lowered", 4, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			simApp := app.NewNibiruApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true,
				simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(SimAppChainID))
			vesting.RegisterInterfaces(simApp.InterfaceRegistry())

			r := rand.New(rand.NewSource(1))
			appState, _, chainID, genesisTime := AppStateFn(simApp.AppCodec(), simApp.SimulationManager())(
				r, simtypes.RandomAccounts(r, 10), simtypes.Config{ChainID: SimAppChainID})
			simApp.InitChain(abci.RequestInitChain{
				ChainId: chainID, Time: genesisTime, AppStateBytes: appState,
				ConsensusParams: simtestutil.DefaultConsensusParams,
			})
			simApp.Commit()

			ctx := simApp.NewContext(true, tmproto.Header{Height: simApp.LastBlockHeight()})
			setMaxValidators := func(maxValidators uint32) {
				params := simApp.StakingKeeper.GetParams(ctx)
				params.MaxValidators = maxValidators
				require.NoError(t, simApp.StakingKeeper.SetParams(ctx, params))
			}
			setMaxValidators(tc.from)
			_, err := simApp.StakingKeeper.ApplyAndReturnValidatorSetUpdates(ctx)
			require.NoError(t, err)
			require.Len(t, simApp.StakingKeeper.GetLastValidators(ctx), int(tc.from))
			setMaxValidators(tc.to)

			expected := lastValidators(t, simApp, ctx)
			require.Len(t, expected, int(tc.from))
			exported, err := simApp.ExportAppStateAndValidators(false, nil, nil)
			require.NoError(t, err)
			require.NotZero(t, exported.Height)
			require.ElementsMatch(t, expected, exportedAddrs(exported.Validators))

			expected = zeroHeightValidators(t, simApp, ctx)
			require.Len(t, expected, int(tc.to))
			exported, err = simApp.ExportAppStateAndValidators(true, nil, nil)
			require.NoError(t, err)
			require.Zero(t, exported.Height)
			require.ElementsMatch(t, expected, exportedAddrs(exported.Validators))
		})
	}
}
