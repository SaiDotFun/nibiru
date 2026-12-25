package keeper

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func TestDeleteModuleVersions(t *testing.T) {
	key := sdk.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContext(key, sdk.NewTransientStoreKey("transient"))
	k := Keeper{storeKey: key}
	k.SetModuleVersionMap(ctx, module.VersionMap{"authz": 2, "feegrant": 1})
	k.SetModuleVersionMap(ctx, module.VersionMap{"bank": 0})
	initial := module.VersionMap{"authz": 2, "feegrant": 1, "bank": 0}
	for _, bad := range []string{"", "\xff"} {
		require.Error(t, k.DeleteModuleVersions(ctx, []string{"authz", bad}))
		require.Equal(t, initial, k.GetModuleVersionMap(ctx))
	}
	require.NoError(t, k.DeleteModuleVersions(ctx, nil))
	require.Equal(t, initial, k.GetModuleVersionMap(ctx))

	names := []string{"feegrant", "authz", "authz", "missing"}
	for range 2 {
		require.NoError(t, k.DeleteModuleVersions(ctx, names))
		require.Equal(t, module.VersionMap{"bank": 0}, k.GetModuleVersionMap(ctx))
		res, err := k.ModuleVersions(sdk.WrapSDKContext(ctx), &types.QueryModuleVersionsRequest{})
		require.NoError(t, err)
		require.Equal(t, []*types.ModuleVersion{{Name: "bank", Version: 0}}, res.ModuleVersions)
		_, err = k.ModuleVersions(sdk.WrapSDKContext(ctx), &types.QueryModuleVersionsRequest{ModuleName: "authz"})
		require.ErrorContains(t, err, "not found")
	}
	require.Equal(t, []string{"feegrant", "authz", "authz", "missing"}, names)
}

// Use the context's KV store so tests can observe rollback after a bad sudo.
type versionContract struct {
	ContractAdapter
	key     *storetypes.KVStoreKey
	reply   string
	sudoErr error
	request string
}

func (c *versionContract) QuerySmartBounded(ctx sdk.Context, _ sdk.AccAddress, _ []byte, _ uint64) ([]byte, uint64, error) {
	return ctx.KVStore(c.key).Get([]byte("versions")), 0, nil
}

func (c *versionContract) Sudo(ctx sdk.Context, _ sdk.AccAddress, msg []byte) ([]byte, error) {
	c.request = string(msg)
	ctx.KVStore(c.key).Set([]byte("versions"), []byte(c.reply))
	return nil, c.sudoErr
}

func TestDeleteContractModuleVersions(t *testing.T) {
	const before = `[{"name":"authz","version":"2"},{"name":"bank","version":"0"}]`
	const after = `[{"name":"bank","version":"0"}]`
	for _, tc := range []struct {
		name, reply string
		sudoErr     error
	}{
		{"unsupported sudo", after, errors.New("unknown variant")},
		{"ignored sudo", before, nil},
		{"lost retained version", "[]", nil},
		{"invalid readback", "null", nil},
		{"success", after, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := sdk.NewKVStoreKey(types.StoreKey)
			ctx := testutil.DefaultContext(key, sdk.NewTransientStoreKey("transient"))
			c := &versionContract{key: key, reply: tc.reply, sudoErr: tc.sudoErr}
			k := Keeper{storeKey: key, wasm: c}
			ctx.KVStore(key).Set(contractAddressKey, make([]byte, wasmtypes.ContractAddrLen))
			ctx.KVStore(key).Set([]byte("versions"), []byte(before))
			require.NoError(t, k.DeleteModuleVersions(ctx, []string{"missing"}))
			require.Empty(t, c.request)
			err := k.DeleteModuleVersions(ctx, []string{"missing", "authz", "authz"})
			require.JSONEq(t, `{"delete_module_versions":{"names":["authz","missing"]}}`, c.request)
			if tc.sudoErr != nil || tc.reply != after {
				require.Error(t, err)
				require.Equal(t, module.VersionMap{"authz": 2, "bank": 0}, k.GetModuleVersionMap(ctx))
				return
			}
			require.NoError(t, err)
			require.Equal(t, module.VersionMap{"bank": 0}, k.GetModuleVersionMap(ctx))
			c.request = ""
			require.NoError(t, k.DeleteModuleVersions(ctx, []string{"authz"}))
			require.Empty(t, c.request)
		})
	}
}
