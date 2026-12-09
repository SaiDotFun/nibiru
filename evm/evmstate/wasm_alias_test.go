package evmstate_test

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmstate"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
)

func (s *Suite) TestWasmAliasRegistry() {
	deps := evmtest.NewTestDeps()
	ctx := deps.Ctx()
	wasm := wasmkeeper.NewDefaultPermissionKeeper(deps.App.WasmKeeper)
	creator := deps.Sender.NibiruAddr
	reflectCode, _, err := wasm.Create(ctx, creator, wasmtestdata.ReflectContractWasm, nil)
	s.Require().NoError(err)
	legacy, _, err := wasm.Instantiate(ctx, reflectCode, creator, nil, []byte("{}"), "legacy", nil)
	s.Require().NoError(err)
	_, err = deps.EvmKeeper.ResolveEVMRecipient(ctx, legacy)
	s.Require().ErrorIs(err, evmstate.ErrWasmAliasNotRegistered)

	var namespace [32]byte
	deps.EvmKeeper.EthChainID(ctx).FillBytes(namespace[:])
	registryCode, _, err := wasm.Create(ctx, creator, evmtest.WasmAliasRegistryFixture, nil)
	s.Require().NoError(err)
	registryAddr, _, err := wasm.Instantiate(ctx, registryCode, creator, nil,
		[]byte(fmt.Sprintf(`{"namespace":"%s"}`, hex.EncodeToString(namespace[:]))), "alias registry", nil)
	s.Require().NoError(err)
	params := deps.EvmKeeper.GetParams(ctx)
	params.WasmPlugins = append(params.WasmPlugins, evm.WasmPlugin{
		Name: evm.WasmPluginNameAliasRegistry, Addr: registryAddr.String(),
	})
	s.Require().NoError(deps.EvmKeeper.SetParams(ctx, params))

	candidate := func(address sdk.AccAddress, counter uint64) common.Address {
		var salt [8]byte
		binary.BigEndian.PutUint64(salt[:], counter)
		digest := crypto.Keccak256([]byte("sai-wasm"), namespace[:], address, salt[:])
		return common.BytesToAddress(digest[12:])
	}
	occupied := sdk.AccAddress(candidate(legacy, 0).Bytes())
	account := deps.App.AccountKeeper.NewAccountWithAddress(ctx, occupied)
	deps.App.AccountKeeper.SetAccount(ctx, account)

	cache, _ := ctx.CacheContext()
	cachedAlias, err := deps.EvmKeeper.BindWasmAlias(cache, legacy)
	s.Require().NoError(err)
	s.Require().Equal(candidate(legacy, 1), cachedAlias)
	_, err = deps.EvmKeeper.ResolveEVMRecipient(ctx, legacy)
	s.Require().ErrorIs(err, evmstate.ErrWasmAliasNotRegistered)

	alias, err := deps.EvmKeeper.BindWasmAlias(ctx, legacy)
	s.Require().NoError(err)
	s.Require().Equal(cachedAlias, alias)
	s.Require().Equal(uint64(1), deps.EvmKeeper.GetAccNonce(ctx, alias))
	retry, err := deps.EvmKeeper.BindWasmAlias(ctx, legacy)
	s.Require().NoError(err)
	s.Require().Equal(alias, retry)
	reverse, err := deps.EvmKeeper.ResolveBankRecipient(ctx, sdk.AccAddress(alias.Bytes()))
	s.Require().NoError(err)
	s.Require().Equal(legacy, reverse)

	created, _, err := wasm.Instantiate(ctx, reflectCode, creator, nil, []byte("{}"), "new", nil)
	s.Require().NoError(err)
	autoAlias, err := deps.EvmKeeper.ResolveEVMRecipient(ctx, created)
	s.Require().NoError(err)
	s.Require().Equal(candidate(created, 0), autoAlias)

	params.WasmPlugins = nil
	s.Require().ErrorContains(deps.EvmKeeper.SetParams(ctx, params), "cannot change")
}
