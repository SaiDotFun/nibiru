//go:build sudo_contract

// This file needs the x/sudo contract, which is on the branch ud/rome-m4 at
// 8c0ca1bde. In a copy of that tree with this folder in it:
//
//	go run -tags sudo_contract ./node/crates/ante/testdata/gen > sudo_contract.json
package main

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/holiman/uint256"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func init() { contractCases = sudoContract }

// sudoContract adds cases in which the contract holds the zero-gas actors.
func sudoContract(g *gen, w world) {
	alice, bob := w.singles[0], w.singles[1]
	actors := sudo.ZeroGasActors{
		Senders: []string{alice.addr().String()}, Contracts: []string{w.contract},
		AlwaysZeroGasContracts: []string{w.target.Hex()},
	}
	k := g.chain.SudoKeeper
	activate := func(actors sudo.ZeroGasActors) func(sdk.Context) {
		return func(ctx sdk.Context) {
			k.ZeroGasActors.Set(ctx, actors)
			if err := k.ActivateContract(ctx); err != nil {
				panic(err)
			}
		}
	}
	// both leaves another list in the module's own record.
	both := func(ctx sdk.Context) {
		activate(actors)(ctx)
		k.ZeroGasActors.Set(ctx, sudo.ZeroGasActors{Senders: []string{bob.addr().String()}, Contracts: []string{w.contract}})
	}
	call := func(name string, from signer, contract string, setup func(sdk.Context)) {
		msg := &wasm.MsgExecuteContract{Sender: from.addr().String(), Contract: contract, Msg: []byte(`{}`)}
		g.add(tc{name: name, signers: []signer{from}, msgs: []sdk.Msg{msg}, setup: setup})
	}
	call("listed sender", alice, w.contract, activate(actors))
	call("unlisted sender", bob, w.contract, activate(actors))
	call("unlisted contract", alice, sdk.AccAddress(strings.Repeat("d", 32)).String(), activate(actors))
	call("empty list", alice, w.contract, activate(sudo.ZeroGasActors{}))
	call("both filled, sender in the contract's list", alice, w.contract, both)
	call("both filled, sender in the module's list", bob, w.contract, both)
	record := func(edit func(store sdk.KVStore, key []byte)) func(sdk.Context) {
		return func(ctx sdk.Context) {
			activate(actors)(ctx)
			addr, _ := k.ContractAddr(ctx)
			key := append(wasm.GetContractStorePrefix(addr), "zero_gas_actors"...)
			edit(ctx.KVStore(storeKey(g.chain, "wasm")), key)
		}
	}
	call("no record", alice, w.contract, record(func(store sdk.KVStore, key []byte) { store.Delete(key) }))
	// Go reads what it can of a record that the contract would not write.
	for _, c := range [][2]string{
		{"malformed record", `{`},
		{"record without a list", `{"senders":[%q],"contracts":[%q]}`},
		{"record with a null list", `{"senders":[%q],"contracts":[%q],"always_zero_gas_contracts":null}`},
		{"record with another field", `{"senders":[%q],"contracts":[%q],"always_zero_gas_contracts":[],"more":{"a":1}}`},
		{"record with a key in capitals", `{"SENDERS":[%q],"contracts":[%q],"always_zero_gas_contracts":[]}`},
	} {
		text := c[1]
		if strings.Contains(text, "%q") {
			text = fmt.Sprintf(text, alice.addr().String(), w.contract)
		}
		call(c[0], alice, w.contract, record(func(store sdk.KVStore, key []byte) { store.Set(key, []byte(text)) }))
	}

	eve := sdk.AccAddress(w.eve.PubKey().Address())
	ethCall := func(name string, setup func(sdk.Context)) {
		price := new(big.Int).Mul(big.NewInt(2000), big.NewInt(1e9))
		args := &evm.EvmTxArgs{ChainID: big.NewInt(6931), Nonce: 3, GasLimit: 50_000, GasPrice: price, To: &w.target, Amount: big.NewInt(0)}
		g.add(tc{name: name, eth: args, from: w.eve, setup: func(ctx sdk.Context) {
			setup(ctx)
			w.account(ctx, eve, 3, nil, false)
			w.addWei(ctx, eve, uint256.NewInt(1e18))
		}})
	}
	ethCall("eth listed contract", activate(actors))
	ethCall("eth empty list", activate(sudo.ZeroGasActors{}))
}
