package app_test

import (
	"bytes"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// TestActivateStakingFamily runs the upgrade's activation on a test app, then
// a few blocks with all four contracts registered.
func TestActivateStakingFamily(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	sk := nibiru.M4SlashingKeeper()
	before, err := sk.Params(ctx, &slashingtypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.NoError(t, nibiru.ActivateStakingFamily(ctx))
	// The native params record is gone; the query now reads the contract.
	require.Empty(t, ctx.KVStore(nibiru.UnsafeFindStoreKey("slashing")).Get(slashingtypes.ParamsKey))
	after, err := sk.Params(ctx, &slashingtypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.Equal(t, before.Params, after.Params)
	for _, role := range []string{"x/staking", "x/slashing", "x/distribution", "x/gov"} {
		_, ok := nibiru.WasmKeeper.XContract(ctx, role)
		require.True(t, ok, role)
	}
	vals := nibiru.StakingKeeper.GetBondedValidatorsByPower(ctx)
	require.NotEmpty(t, vals)
	for h := ctx.BlockHeight() + 1; h < ctx.BlockHeight()+4; h++ {
		bctx := ctx.WithBlockHeight(h)
		nibiru.BeginBlocker(bctx, sdk.RequestBeginBlock{})
		nibiru.EndBlocker(bctx, sdk.RequestEndBlock{Height: h})
	}
	require.Len(t, nibiru.StakingKeeper.GetBondedValidatorsByPower(ctx), len(vals))
}

// TestStakingFamilyRefusesPartialSwitch: x/staking without x/slashing panics
// at the first jail, so the handler must fail cleanly and write nothing.
func TestStakingFamilyRefusesPartialSwitch(t *testing.T) {
	for _, role := range []string{"x/staking", "x/slashing", "x/distribution"} {
		nibiru, ctx := testapp.NewNibiruTestAppAndContext()
		err := nibiru.M4ActivateStakingFamilyWithout(ctx, role)
		require.ErrorContains(t, err, "without "+role)
		for _, r := range []string{"x/staking", "x/slashing", "x/distribution", "x/gov"} {
			_, ok := nibiru.WasmKeeper.XContract(ctx, r)
			require.False(t, ok, r)
		}
	}
}

var eightRoles = []string{"x/sudo", "x/epochs", "x/mint", "x/tokenfactory",
	"x/staking", "x/slashing", "x/distribution", "x/gov"}

// TestAllEightUpgrade runs the x-all-eight plan: every system role of the
// leaf and staking-family upgrades is registered afterwards.
func TestAllEightUpgrade(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	plan := upgradetypes.Plan{Name: app.UpgradeAllEight, Height: ctx.BlockHeight()}
	require.NoError(t, nibiru.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	nibiru.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
	for _, role := range eightRoles {
		_, ok := nibiru.WasmKeeper.XContract(ctx, role)
		require.True(t, ok, role)
	}

	// Export, import: every role comes back and slashing still answers.
	params, err := nibiru.M4SlashingKeeper().Params(ctx, &slashingtypes.QueryParamsRequest{})
	require.NoError(t, err)
	imported, importedCtx := restoreUpgradeTestGenesis(t, nibiru, ctx)
	for _, role := range eightRoles {
		_, ok := imported.WasmKeeper.XContract(importedCtx, role)
		require.True(t, ok, "imported "+role)
	}
	got, err := imported.M4SlashingKeeper().Params(importedCtx, &slashingtypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.Equal(t, params, got)
	require.Empty(t, importedCtx.KVStore(imported.UnsafeFindStoreKey("slashing")).Get(slashingtypes.ParamsKey))
}

// TestActivationMovesEvidence: a mainnet-shaped Equivocation in x/evidence
// moves into x-slashing, the native record is removed, and both evidence
// queries return it unchanged from the contract.
func TestActivationMovesEvidence(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	ek := nibiru.M4EvidenceKeeper()
	ev := &evidencetypes.Equivocation{
		Height: 12_345_678, Time: time.Unix(1_700_000_000, 123).UTC(), Power: 4_200_000,
		ConsensusAddress: sdk.ConsAddress(bytes.Repeat([]byte{7}, 20)).String(),
	}
	ek.SetEvidence(ctx, ev)
	require.NoError(t, nibiru.ActivateStakingFamily(ctx))
	require.Empty(t, ek.GetAllEvidence(ctx), "native evidence store emptied")

	hash := hex.EncodeToString(ev.Hash())
	one, err := ek.Evidence(ctx, &evidencetypes.QueryEvidenceRequest{Hash: hash})
	require.NoError(t, err)
	var got evidencetypes.Equivocation
	require.NoError(t, got.Unmarshal(one.Evidence.Value))
	require.Equal(t, *ev, got)

	all, err := ek.AllEvidence(ctx, &evidencetypes.QueryAllEvidenceRequest{})
	require.NoError(t, err)
	require.Len(t, all.Evidence, 1)
	require.Equal(t, one.Evidence.Value, all.Evidence[0].Value)
}
