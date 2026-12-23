// Command gen writes block.json: the Go node's state at the start of a block's
// transactions, the transactions, their results, and the records they changed.
// With the argument "evm" it writes evm_block.json, a block of Ethereum
// transactions, and with "alias" alias_block.json, a block of the EVM module's
// other messages. With "halt" it writes halt.json, blocks before an upgrade.
// Run from the repo root:
//
//	go run ./node/crates/nibiru-node/testdata/gen > node/crates/nibiru-node/testdata/block.json
//	go run ./node/crates/nibiru-node/testdata/gen evm > node/crates/nibiru-node/testdata/evm_block.json
//	go run ./node/crates/nibiru-node/testdata/gen alias > node/crates/nibiru-node/testdata/alias_block.json
//	go run ./node/crates/nibiru-node/testdata/gen halt > node/crates/nibiru-node/testdata/halt.json
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

var stores = []string{
	"08-wasm", "acc", "authz", "bank", "capability", "consensus", "crisis", "devgas",
	"distribution", "epochs", "evidence", "evm", "feegrant", "feeibc", "gov", "ibc",
	"icacontroller", "icahost", "inflation", "oracle", "params", "slashing", "staking",
	"sudo", "tokenfactory", "transfer", "upgrade", "wasm",
}

type tx struct {
	Name   string `json:"name"`
	Tx     string `json:"tx"`
	Result string `json:"result"` // protobuf ExecTxResult
}

type file struct {
	Header  string             `json:"header"`
	State   map[string]string  `json:"state"`
	Txs     []tx               `json:"txs"`
	Changes map[string]*string `json:"changes"`           // before EndBlock
	End     string             `json:"end"`               // protobuf ResponseFinalizeBlock: events, validator updates
	Queries []query            `json:"queries,omitempty"` // of the committed state
	// Valid after the block. They call the Wasm precompile.
	WasmCalls []string `json:"wasm_calls,omitempty"`
	// Queries of contracts, on the state before the block.
	ContractQueries []contractQuery `json:"contract_queries,omitempty"`
	// The Wasm section of a genesis file exported from the state before the
	// block, without the codes' bytes. One contract also gets a role and a
	// grant, whose records are in RoleRecords.
	WasmGenesis string            `json:"wasm_genesis,omitempty"`
	RoleRecords map[string]string `json:"role_records,omitempty"`
	// Messages that governance sends to x-upgrade one after the other, on the
	// state before the block.
	Upgrades []upgradeMessage `json:"upgrades,omitempty"`
	// The EVM section exported after the transactions, and the EVM records then.
	EvmGenesis string            `json:"evm_genesis,omitempty"`
	EvmRecords map[string]string `json:"evm_records,omitempty"`
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func dump(c *testapp.HashChain) map[string]string { return dumpAt(c, c.Ctx()) }

func dumpAt(c *testapp.HashChain, ctx sdk.Context) map[string]string {
	out := map[string]string{}
	for _, name := range stores {
		it := ctx.KVStore(c.App.GetKey(name)).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out[name+"/"+b64(it.Key())] = b64(it.Value())
		}
		_ = it.Close()
	}
	return out
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "evm" {
		evmBlock()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "alias" {
		aliasBlock()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "halt" {
		haltBlocks()
		return
	}
	c := must(testapp.NewHashChain(3))
	coins := func(n int64) sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin("unibi", n)) }
	code := must(os.ReadFile("x/wasm/testdata/hackatom.wasm"))
	a, b, third := c.Addr(0), c.Addr(1), c.Addr(2)
	init := []byte(fmt.Sprintf(`{"verifier":"%s","beneficiary":"%s"}`, a, b))

	contracts := wasmkeeper.NewDefaultPermissionKeeper(&c.App.WasmKeeper)
	// The app's genesis already holds other codes.
	codeID, _, err := contracts.Create(c.Ctx(), a, code, nil)
	if err != nil {
		panic(err)
	}
	address, _, err := contracts.Instantiate(c.Ctx(), codeID, a, nil, init, "first", coins(100))
	contract := must(address, err).String()
	c.Commit() // Begins block 2.

	header := c.Ctx().BlockHeader()
	out := file{Header: b64(must(header.Marshal())), State: dump(c), ContractQueries: contractQueries(c)}
	out.upgradeMessages(c)
	out.exportWasm(c, sdk.MustAccAddressFromBech32(contract))
	txConfig := c.App.GetTxConfig()
	rng := rand.New(rand.NewSource(2))
	raw := func(name string, bz []byte) {
		res := c.App.DeliverTx(sdk.RequestDeliverTx{Tx: bz})
		out.Txs = append(out.Txs, tx{name, b64(bz), b64(must(res.Marshal()))})
	}
	// skip signs with a sequence that is off by that many.
	deliver := func(name string, signer int, gas, skip uint64, msgs ...sdk.Msg) []byte {
		acc := c.App.AccountKeeper.GetAccount(c.Ctx(), c.Addr(signer))
		signed := must(sims.GenSignedMockTx(rng, txConfig, msgs, coins(5_000), gas,
			testapp.HashChainID, []uint64{acc.GetAccountNumber()},
			[]uint64{acc.GetSequence() + skip}, c.Accounts[signer]))
		bz := must(txConfig.TxEncoder()(signed))
		raw(name, bz)
		return bz
	}
	send := func(from, to sdk.AccAddress, n int64) sdk.Msg {
		return &bank.MsgSend{FromAddress: from.String(), ToAddress: to.String(), Amount: coins(n)}
	}
	execute := func(from sdk.AccAddress, msg string, n int64) sdk.Msg {
		return &wasm.MsgExecuteContract{
			Sender: from.String(), Contract: contract, Msg: []byte(msg), Funds: coins(n),
		}
	}
	fresh := sdk.AccAddress(make([]byte, 20))

	sent := deliver("send", 0, 200_000, 0, send(a, b, 7))
	raw("the same bytes again", sent)
	deliver("send to a new account", 1, 200_000, 0, send(b, fresh, 9))
	deliver("two messages", 1, 300_000, 0, send(b, a, 1), send(b, third, 2))
	deliver("the second message fails", 1, 300_000, 0, send(b, a, 1), send(b, third, 1e17))
	deliver("a blocked recipient", 2, 200_000, 0,
		send(third, authtypes.NewModuleAddress("distribution"), 1))
	deliver("a sequence too high", 2, 200_000, 1, send(third, a, 1))
	deliver("out of gas before the messages", 2, 20_000, 0, send(third, a, 1))
	deliver("out of gas in a message", 2, 55_000, 0, send(third, a, 1))
	deliver("multi send", 2, 200_000, 0, bank.NewMsgMultiSend(
		[]bank.Input{bank.NewInput(third, coins(5))},
		[]bank.Output{bank.NewOutput(a, coins(2)), bank.NewOutput(b, coins(3))}))
	deliver("a contract error", 1, 400_000, 0, execute(b, `{"release":{}}`, 0))
	deliver("a contract panic", 1, 400_000, 0, execute(b, `{"panic":{}}`, 0))
	deliver("a contract out of gas", 1, 400_000, 0, execute(b, `{"cpu_loop":{}}`, 0))
	deliver("a contract pays out", 0, 400_000, 0, execute(a, `{"release":{}}`, 50))
	deliver("instantiate", 0, 600_000, 0, &wasm.MsgInstantiateContract{
		Sender: a.String(), Admin: a.String(), CodeID: codeID, Label: "second", Msg: init,
	})
	// These fail before they have a gas meter. Go then counts other gas for the
	// block than the Rust node, which moves the position that a contract created
	// after them would store, so they come last.
	raw("not a transaction", []byte{0xff, 0xff})
	deliver("no messages", 2, 200_000, 0)
	deliver("a wasm message with a bad address", 0, 200_000, 0, &wasm.MsgExecuteContract{
		Sender: a.String(), Contract: "nibi1nope", Msg: []byte("{}"),
	})

	out.finish(c)
	out.write()
}

// finish records what the transactions changed and ends the block.
func (out *file) finish(c *testapp.HashChain) {
	out.Changes = changes(out.State, dump(c))
	end := c.App.EndBlock(sdk.RequestEndBlock{Height: c.Ctx().BlockHeight()})
	out.End = b64(must((&abci.ResponseFinalizeBlock{
		Events: end.Events, ValidatorUpdates: end.ValidatorUpdates,
	}).Marshal()))
}

func (out *file) write() {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	if err := enc.Encode(out); err != nil {
		panic(err)
	}
}
