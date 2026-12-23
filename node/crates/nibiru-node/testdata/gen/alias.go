package main

import (
	"fmt"
	"math/rand"
	"os"

	sdkmath "cosmossdk.io/math"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// aliasBlock records a block that sets the EVM's parameters and gives Wasm
// contracts their EVM aliases.
func aliasBlock() {
	c := must(testapp.NewHashChain(3))
	coins := func(n int64) sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin("unibi", n)) }
	root, member, other := c.Addr(0), c.Addr(1), c.Addr(2)
	c.App.SudoKeeper.Sudoers.Set(c.Ctx(), sudo.Sudoers{
		Root:  root.String(),
		Roles: []sudo.RoleMembers{{Role: sudo.RoleChainParams, Members: []string{member.String()}}},
	})
	contracts := wasmkeeper.NewDefaultPermissionKeeper(&c.App.WasmKeeper)
	create := func(code []byte) uint64 {
		id, _, err := contracts.Create(c.Ctx(), root, code, nil)
		return must(id, err)
	}
	instantiate := func(id uint64, admin sdk.AccAddress, msg string) sdk.AccAddress {
		addr, _, err := contracts.Instantiate(c.Ctx(), id, root, admin, []byte(msg), "a contract", nil)
		return must(addr, err)
	}
	registryCode := create(evmtest.Wasm20AliasRegistryFixture)
	hackatom := create(must(os.ReadFile("x/wasm/testdata/hackatom.wasm")))
	init := fmt.Sprintf(`{"verifier":"%s","beneficiary":"%s"}`, root, member)
	registry := instantiate(registryCode, nil, "{}")
	withAdmin := instantiate(registryCode, root, "{}")
	first := instantiate(hackatom, nil, init)
	second := instantiate(hackatom, nil, init)
	third := instantiate(hackatom, nil, init)
	fourth := instantiate(hackatom, nil, init)

	// Candidates of the contracts that something uses already.
	candidate := func(contract sdk.AccAddress, counter byte) gethcommon.Address {
		id := gethcommon.BigToHash(c.App.EvmKeeper.EthChainID(c.Ctx()))
		salt := make([]byte, 8)
		salt[7] = counter
		return gethcommon.BytesToAddress(crypto.Keccak256([]byte("sai-wasm"), id[:], contract, salt)[12:])
	}
	taken := func(contract sdk.AccAddress, counter byte) sdk.AccAddress {
		addr := candidate(contract, counter)
		return addr[:]
	}
	account := c.App.AccountKeeper.NewAccountWithAddress(c.Ctx(), taken(second, 0))
	c.App.AccountKeeper.SetAccount(c.Ctx(), account)
	c.App.EvmKeeper.EvmState.SetAccState(c.Ctx(), candidate(second, 1), gethcommon.Hash{1}, []byte{1})
	// Coins and wei at an address without an account.
	for _, a := range []sdk.AccAddress{taken(third, 0), taken(third, 1)} {
		if err := c.App.BankKeeper.SendCoins(c.Ctx(), other, a, coins(5)); err != nil {
			panic(err)
		}
		c.App.AccountKeeper.RemoveAccount(c.Ctx(), c.App.AccountKeeper.GetAccount(c.Ctx(), a))
	}
	c.App.BankKeeper.AddWei(c.Ctx(), taken(third, 2), uint256.NewInt(7))
	c.Commit() // Begins block 2.

	header := c.Ctx().BlockHeader()
	out := &file{Header: b64(must(header.Marshal())), State: dump(c)}
	txConfig := c.App.GetTxConfig()
	rng := rand.New(rand.NewSource(4))
	deliver := func(name string, signer int, gas uint64, msg sdk.Msg) {
		acc := c.App.AccountKeeper.GetAccount(c.Ctx(), c.Addr(signer))
		signed := must(sims.GenSignedMockTx(rng, txConfig, []sdk.Msg{msg}, coins(5_000), gas,
			testapp.HashChainID, []uint64{acc.GetAccountNumber()},
			[]uint64{acc.GetSequence()}, c.Accounts[signer]))
		bz := must(txConfig.TxEncoder()(signed))
		res := c.App.DeliverTx(sdk.RequestDeliverTx{Tx: bz})
		out.Txs = append(out.Txs, tx{name, b64(bz), b64(must(res.Marshal()))})
	}
	register := func(name string, gas uint64, contract sdk.AccAddress) {
		deliver(name, 2, gas, &evm.MsgRegisterWasm20Alias{Sender: other.String(), WasmAddr: contract.String()})
	}
	current := c.App.EvmKeeper.GetParams(c.Ctx())
	params := func(name string, signer int, change func(*evm.Params)) {
		p := current
		p.EVMChannels = []string{"channel-7"}
		change(&p)
		deliver(name, signer, 2_000_000, &evm.MsgUpdateParams{Authority: c.Addr(signer).String(), Params: p})
	}
	plugins := func(addrs ...any) func(*evm.Params) {
		return func(p *evm.Params) {
			p.WasmPlugins = nil
			for i := 0; i < len(addrs); i += 2 {
				addr, _ := addrs[i+1].(sdk.AccAddress)
				p.WasmPlugins = append(p.WasmPlugins, evm.WasmPlugin{
					Name: addrs[i].(string), Addr: addr.String(),
				})
			}
		}
	}
	const name = evm.WasmPluginNameWasm20Registry
	missing := sdk.AccAddress(make([]byte, 32))

	register("an alias without a registry", 2_000_000, first)
	params("parameters from anyone", 2, func(*evm.Params) {})
	params("parameters from a member", 1, plugins("one", first, "two", other))
	params("parameters from the root", 0, plugins("two", first))
	params("a negative fee", 0, func(p *evm.Params) { p.CreateFuntokenFee = sdkmath.NewInt(-1) })
	params("a registry that is not there", 0, plugins(name, missing))
	params("a registry with an admin", 0, plugins(name, withAdmin))
	params("a registry with other code", 0, plugins(name, first))
	params("a registry with a short address", 0, plugins(name, other))
	params("a registry", 1, plugins("x", other, name, registry, "a", first))
	params("another registry", 0, plugins(name, withAdmin))
	params("no registry any more", 0, plugins())
	params("the same registry", 0, plugins(name, registry))
	register("an alias", 2_000_000, first)
	register("the same alias", 2_000_000, first)
	register("an alias after an account and storage", 2_000_000, second)
	register("an alias after coins and wei", 2_000_000, third)
	register("an alias of no contract", 2_000_000, missing)
	register("an alias out of gas", 130_000, fourth)
	contract := func(name string, gas uint64) {
		deliver(name, 0, gas, &wasm.MsgInstantiateContract{
			Sender: root.String(), CodeID: hackatom, Label: "with an alias", Msg: []byte(init),
		})
	}
	contract("a new contract gets an alias", 2_000_000)
	contract("a new contract out of gas", 250_000)

	// These fail before they have a gas meter, see main.
	register("an alias of an account", 2_000_000, other)
	params("an unknown EIP", 0, func(p *evm.Params) { p.ExtraEIPs = []int64{1} })
	params("an EIP twice", 0, func(p *evm.Params) { p.ExtraEIPs = []int64{3855, 3855} })
	params("a short channel", 0, func(p *evm.Params) { p.EVMChannels = []string{"channel"} })
	params("a channel with a slash", 0, func(p *evm.Params) { p.EVMChannels = []string{"channel/7"} })
	params("no WNIBI", 0, func(p *evm.Params) { p.CanonicalWnibi = eth.EIP55Addr{} })
	params("a plugin without a name", 0, plugins("", first))
	params("a plugin twice", 0, plugins("one", first, "one", first))
	params("a plugin without an address", 0, plugins("one", nil))

	out.finish(c)
	out.write()
}
