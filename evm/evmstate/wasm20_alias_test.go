package evmstate_test

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmstate"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
)

func (s *Suite) TestWasm20AliasRegistry() {
	deps := evmtest.SharedTestDeps()
	ctx := deps.Ctx()
	wasm := wasmkeeper.NewDefaultPermissionKeeper(deps.App.WasmKeeper)
	creator := deps.Sender.NibiruAddr
	reflectCode, _, err := wasm.Create(ctx, creator, wasmtestdata.ReflectContractWasm, nil)
	s.Require().NoError(err)
	legacy, _, err := wasm.Instantiate(ctx, reflectCode, creator, nil, []byte("{}"), "legacy", nil)
	s.Require().NoError(err)
	_, err = deps.EvmKeeper.ResolveEVMAddr(ctx, legacy)
	s.Require().ErrorIs(err, evmstate.ErrWasm20AliasNotRegistered)

	var chainID [32]byte
	deps.EvmKeeper.EthChainID(ctx).FillBytes(chainID[:])
	registryCode, _, err := wasm.Create(ctx, creator, evmtest.Wasm20AliasRegistryFixture, nil)
	s.Require().NoError(err)
	registryAddr, _, err := wasm.Instantiate(ctx, registryCode, creator, nil,
		[]byte("{}"), "alias registry", nil)
	s.Require().NoError(err)
	params := deps.EvmKeeper.GetParams(ctx)
	params.WasmPlugins = append(params.WasmPlugins, evm.WasmPlugin{
		Name: evm.WasmPluginNameWasm20Registry, Addr: registryAddr.String(),
	})
	s.Require().NoError(deps.EvmKeeper.SetParams(ctx, params))

	candidate := func(chainID [32]byte, address sdk.AccAddress, counter uint64) common.Address {
		var salt [8]byte
		binary.BigEndian.PutUint64(salt[:], counter)
		digest := crypto.Keccak256([]byte("sai-wasm"), chainID[:], address, salt[:])
		return common.BytesToAddress(digest[12:])
	}
	// Pin the reference derivation against the same vectors as the Foundry test.
	var vectorChainID [32]byte
	binary.BigEndian.PutUint64(vectorChainID[24:], 6900)
	vectorAddr := make(sdk.AccAddress, 32)
	for i := range vectorAddr {
		vectorAddr[i] = byte(i)
	}
	s.Require().Equal(common.HexToAddress("0xb5f40e5ee2cab16ba334c9e2d1da0dc5a06d1fb4"), candidate(vectorChainID, vectorAddr, 0))
	s.Require().Equal(common.HexToAddress("0x8435de77b699220f45fccb55ff51cd9c5729cdbb"), candidate(vectorChainID, vectorAddr, 1))

	occupied := sdk.AccAddress(candidate(chainID, legacy, 0).Bytes())
	account := deps.App.AccountKeeper.NewAccountWithAddress(ctx, occupied)
	deps.App.AccountKeeper.SetAccount(ctx, account)

	cache, _ := ctx.CacheContext()
	cachedAlias, err := deps.EvmKeeper.RegisterWasm20AliasForContract(cache, legacy)
	s.Require().NoError(err)
	s.Require().Equal(candidate(chainID, legacy, 1), cachedAlias)
	_, err = deps.EvmKeeper.ResolveEVMAddr(ctx, legacy)
	s.Require().ErrorIs(err, evmstate.ErrWasm20AliasNotRegistered)

	alias, err := deps.EvmKeeper.RegisterWasm20AliasForContract(ctx, legacy)
	s.Require().NoError(err)
	s.Require().Equal(cachedAlias, alias)
	s.Require().Equal(uint64(1), deps.EvmKeeper.GetAccNonce(ctx, alias))
	retry, err := deps.EvmKeeper.RegisterWasm20AliasForContract(ctx, legacy)
	s.Require().NoError(err)
	s.Require().Equal(alias, retry)
	reverse, err := deps.EvmKeeper.ResolveBankAddr(ctx, sdk.AccAddress(alias.Bytes()))
	s.Require().NoError(err)
	s.Require().Equal(legacy, reverse)

	created, _, err := wasm.Instantiate(ctx, reflectCode, creator, nil, []byte("{}"), "new", nil)
	s.Require().NoError(err)
	autoAlias, err := deps.EvmKeeper.ResolveEVMAddr(ctx, created)
	s.Require().NoError(err)
	s.Require().Equal(candidate(chainID, created, 0), autoAlias)

	params.WasmPlugins = nil
	s.Require().ErrorContains(deps.EvmKeeper.SetParams(ctx, params), "cannot change")
}
