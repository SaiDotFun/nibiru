package mapping_test

import (
	"encoding/json"
	"testing"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	gogotypes "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/types"
	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/dbadapter"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// These tests build Go records by hand in a memory store, so they run
// without the app or libwasmvm.

func memStore() *dbadapter.Store { return &dbadapter.Store{DB: dbm.NewMemDB()} }

func records(t *testing.T, run func(mapping.Sink) error) map[string][]byte {
	out := map[string][]byte{}
	require.NoError(t, run(func(k, v []byte) error {
		out[string(k)] = append([]byte{}, v...)
		return nil
	}))
	return out
}

func TestSlashingChunks(t *testing.T) {
	store := memStore()
	params := slashingtypes.NewParams(600, sdkmath.LegacyNewDecWithPrec(5, 1),
		time.Minute, sdkmath.LegacyNewDecWithPrec(5, 2), sdkmath.LegacyNewDecWithPrec(1, 2))
	bz, err := params.Marshal()
	require.NoError(t, err)
	store.Set(slashingtypes.ParamsKey, bz)

	cons := sdk.ConsAddress(make([]byte, 20))
	cons[0] = 7
	missed := []int64{1, 255, 256, 599}
	info := slashingtypes.NewValidatorSigningInfo(cons, 10, 3, time.Time{}, false, int64(len(missed)))
	bz, err = info.Marshal()
	require.NoError(t, err)
	store.Set(slashingtypes.ValidatorSigningInfoKey(cons), bz)
	for _, i := range append(missed, 4) { // slot 4 is stored as false
		v := gogotypes.BoolValue{Value: i != 4}
		bz, err := v.Marshal()
		require.NoError(t, err)
		store.Set(slashingtypes.ValidatorMissedBlockBitArrayKey(cons, i), bz)
	}

	got := records(t, func(out mapping.Sink) error {
		totals, err := mapping.MapSlashing(store, out)
		require.EqualValues(t, 4, totals.MissedSlots)
		return err
	})
	chunk := func(i uint32) []byte { return got[string(mapping.MapKey("chunks", cons, mapping.U32Key(i)))] }
	want0 := make([]byte, 32)
	want0[0] = 1 << 1  // slot 1
	want0[31] = 1 << 7 // slot 255
	want1 := make([]byte, 32)
	want1[0] = 1 // slot 256
	want2 := make([]byte, 32)
	want2[(599%256)/8] = 1 << (599 % 8)
	require.Equal(t, want0, chunk(0))
	require.Equal(t, want1, chunk(1))
	require.Equal(t, want2, chunk(2))

	var si mapping.SigningInfo
	require.NoError(t, json.Unmarshal(got[string(mapping.MapKey("info", cons))], &si))
	require.Equal(t, mapping.SigningInfo{
		StartHeight: "10", IndexOffset: "3", JailedUntilNs: "-62135596800000000000",
		MissedBlocksCounter: "4",
	}, si)
	var p mapping.SlashingParams
	require.NoError(t, json.Unmarshal(got["params"], &p))
	require.Equal(t, "600", p.SignedBlocksWindow)
	require.Equal(t, "0.5", p.MinSignedPerWindow)
	require.Equal(t, "60000000000", p.DowntimeJailDurationNs)

	// A missed slot past the window is an error.
	v := gogotypes.BoolValue{Value: true}
	bz, err = v.Marshal()
	require.NoError(t, err)
	store.Set(slashingtypes.ValidatorMissedBlockBitArrayKey(cons, 600), bz)
	_, err = mapping.MapSlashing(store, func(_, _ []byte) error { return nil })
	require.ErrorContains(t, err, "outside window")
}

func TestBankCopiesAndPolicy(t *testing.T) {
	store := memStore()
	addr := sdk.AccAddress(make([]byte, 20))
	text := func(n int64) []byte {
		bz, err := sdkmath.NewInt(n).Marshal()
		require.NoError(t, err)
		return bz
	}
	params := banktypes.Params{DefaultSendEnabled: true}
	bz, err := params.Marshal()
	require.NoError(t, err)
	store.Set(banktypes.ParamsKey, bz)
	store.Set(append(banktypes.SupplyKey, "unibi"...), text(50))
	store.Set(banktypes.CreateSendEnabledKey("foo"), []byte{0})
	// A legacy Coin balance must come out as decimal text.
	coin := sdk.NewInt64Coin("unibi", 50)
	bz, err = coin.Marshal()
	require.NoError(t, err)
	balKey := banktypes.CreatePrefixedAccountStoreKey(addr, []byte("unibi"))
	store.Set(balKey, bz)
	store.Set(append(banktypes.CreateDenomAddressPrefix("unibi"), append([]byte{20}, addr...)...), []byte{0})

	got := records(t, func(out mapping.Sink) error {
		_, err := mapping.MapBank(store, []string{"b", "a"}, out)
		return err
	})
	require.Equal(t, text(50), got[string(balKey)])
	require.Equal(t, `{"authority":"`+mapping.GovModuleAddr.String()+
		`","default_send_enabled":true,"send_enabled":{"foo":false},"blocked":["a","b"]}`, string(got["policy"]))
	require.Equal(t, `"0"`, string(got["net_wei"]))

	// unibi supply above the balances is unibi behind wei: negative net_wei.
	store.Set(append(banktypes.SupplyKey, "unibi"...), text(51))
	totals, err := mapping.MapBank(store, nil, func(_, _ []byte) error { return nil })
	require.NoError(t, err)
	require.Equal(t, "-1000000000000", totals.NetWei.String())

	// Any other denom's supply must equal its balances.
	store.Set(append(banktypes.SupplyKey, "foo"...), text(1))
	_, err = mapping.MapBank(store, nil, func(_, _ []byte) error { return nil })
	require.ErrorContains(t, err, "balances sum to")
}
