package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/cosmos/gogoproto/proto"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/evm"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// Chain describes a deterministic sequence of blocks. The body of every height
// depends only on the configuration and that height, so blocks can be generated
// in any order and never have to be held together in memory.
type Chain struct {
	ID       string
	Seed     uint64
	MeanTxs  int
	Contract int // number of distinct contracts
	Accounts int // number of distinct accounts
}

var genesisTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func blockTime(height int64) time.Time {
	return genesisTime.Add(time.Duration(height) * 1700 * time.Millisecond)
}

// tiers are the values of the `bench.every` attribute. A transaction carries
// value N with probability 1/N, so each step matches ten times more of them.
var tiers = []int{1000, 100, 10, 1}

const (
	txAttempts = "transaction"
	txBytesOf  = "bytes"
	blockBody  = "block"
)

func (c Chain) rng(purpose string, height int64, index int) *rand.Rand {
	h := sha256.New()
	fmt.Fprintf(h, "%s/%d/%s/%d/%d", c.ID, c.Seed, purpose, height, index)
	sum := h.Sum(nil)
	return rand.New(rand.NewPCG(binary.BigEndian.Uint64(sum), binary.BigEndian.Uint64(sum[8:])))
}

// Repeated transactions follow a cycle of heights. Block 37k includes the first
// transaction of block 37k-18 again, and block 37k+5 includes its own first
// transaction a second time. The outcomes cover each order of success and
// failure.
const repeatCycle = 37

func repeatOf(height int64) (origin int64, ok bool) {
	if height >= repeatCycle && height%repeatCycle == 0 {
		return height - 18, true
	}
	return 0, false
}

func isRepeated(height int64) bool { return height%repeatCycle == repeatCycle-18 }

func repeatsWithinBlock(height int64) bool { return height%repeatCycle == 5 }

// repeatFails says whether the earlier and later inclusion fail.
func repeatFails(cycle int64) (first, second bool) {
	return cycle&1 != 0, cycle&2 != 0
}

func (c Chain) txCount(height int64) int {
	n := 1 + c.rng(blockBody, height, 0).IntN(2*c.MeanTxs-1)
	if _, repeat := repeatOf(height); repeat || isRepeated(height) || repeatsWithinBlock(height) {
		return max(n, 2)
	}
	if height%11 == 0 {
		return 0
	}
	return n
}

func (c Chain) txBytes(height int64, index int) types.Tx {
	r := c.rng(txBytesOf, height, index)
	tx := make([]byte, 200+r.IntN(900))
	for i := range tx {
		tx[i] = byte(r.Uint32())
	}
	return tx
}

// Body returns the transactions of a block and the result of executing it.
func (c Chain) Body(height int64) (types.Txs, *abci.ResponseFinalizeBlock) {
	count := c.txCount(height)
	txs := make(types.Txs, count)
	response := &abci.ResponseFinalizeBlock{
		TxResults: make([]*abci.ExecTxResult, count),
		Events:    c.blockEvents(height),
	}
	appHash := sha256.Sum256(fmt.Appendf(nil, "%s/%d/%d", c.ID, c.Seed, height))
	response.AppHash = appHash[:]

	for i := range txs {
		r := c.rng(txAttempts, height, i)
		origin, index, failed := height, i, r.IntN(12) == 0
		switch {
		case i == 0 && isRepeated(height):
			failed, _ = repeatFails((height + 18) / repeatCycle)
		case i == 0 && repeatsWithinBlock(height):
			failed, _ = repeatFails(height / repeatCycle)
		case i == count-1 && repeatsWithinBlock(height):
			index = 0
			_, failed = repeatFails(height / repeatCycle)
		case i == 0:
			if o, ok := repeatOf(height); ok {
				origin = o
				_, failed = repeatFails(height / repeatCycle)
			}
		}
		txs[i] = c.txBytes(origin, index)
		response.TxResults[i] = c.result(r, txs[i], height, i, failed)
	}
	return txs, response
}

// BlockEvents returns all events of a random block.
func (c Chain) BlockEvents(r *rand.Rand, last int64) (int64, []abci.Event) {
	height := 1 + r.Int64N(last)
	_, response := c.Body(height)
	return height, response.Events
}

func (c Chain) result(r *rand.Rand, tx types.Tx, height int64, index int, failed bool) *abci.ExecTxResult {
	result := &abci.ExecTxResult{
		GasWanted: 100_000 + r.Int64N(2_000_000),
		Info:      "",
		Events:    c.feeEvents(r),
	}
	result.GasUsed = result.GasWanted * 3 / 5
	if failed {
		result.Code = 1 + r.Uint32N(20)
		result.Codespace = []string{"sdk", "wasm", "evm"}[r.IntN(3)]
		result.Log = "failed to execute message; message index: 0: \"quoted\" <reason> & more\n"
		return result
	}
	switch r.IntN(10) {
	case 0, 1, 2:
		result.Events = append(result.Events, c.transfer(r)...)
	case 3, 4, 5:
		result.Events = append(result.Events, c.evmEvents(r, tx, height, index)...)
	case 6, 7, 8:
		result.Events = append(result.Events, c.tradeEvents(r)...)
	default:
		result.Events = append(result.Events, unusualEvents(r)...)
	}
	for _, every := range tiers {
		if r.IntN(every) == 0 {
			result.Events = append(result.Events, event("bench", "every", strconv.Itoa(every)))
		}
	}
	result.Data = make([]byte, r.IntN(200))
	for i := range result.Data {
		result.Data[i] = byte(r.Uint32())
	}
	// SDK 0.47 repeats the events of a successful transaction in its log.
	log, _ := json.Marshal(result.Events)
	result.Log = string(log)
	return result
}

func event(kind string, pairs ...string) abci.Event {
	e := abci.Event{Type: kind}
	for i := 0; i < len(pairs); i += 2 {
		e.Attributes = append(e.Attributes, abci.EventAttribute{Key: pairs[i], Value: pairs[i+1], Index: true})
	}
	return e
}

func (c Chain) address(prefix string, n int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%d", c.ID, prefix, n))
	return prefix + hex.EncodeToString(sum[:20])
}

// skewed picks low numbers far more often, as a few accounts send most traffic.
func skewed(r *rand.Rand, n int) int {
	f := r.Float64()
	return int(f * f * f * float64(n))
}

func (c Chain) account(r *rand.Rand) string { return c.address("nibi1", skewed(r, c.Accounts)) }

func amount(r *rand.Rand) string { return strconv.Itoa(1+r.IntN(1_000_000)) + "unibi" }

func (c Chain) coins(from, to, amount string) []abci.Event {
	return []abci.Event{
		event("coin_spent", "spender", from, "amount", amount),
		event("coin_received", "receiver", to, "amount", amount),
		event("transfer", "recipient", to, "sender", from, "amount", amount),
		event("message", "sender", from),
	}
}

func (c Chain) feeEvents(r *rand.Rand) []abci.Event {
	payer, fee := c.account(r), amount(r)
	events := c.coins(payer, c.address("nibi1", -1), fee)
	return append(events,
		event("tx", "fee", fee, "fee_payer", payer),
		event("tx", "acc_seq", payer+"/"+strconv.Itoa(r.IntN(100_000))),
		event("tx", "signature", hex.EncodeToString(binary.BigEndian.AppendUint64(nil, r.Uint64()))+"+/=="),
	)
}

func (c Chain) transfer(r *rand.Rand) []abci.Event {
	from := c.account(r)
	events := []abci.Event{event("message", "action", "/cosmos.bank.v1beta1.MsgSend", "sender", from, "module", "bank")}
	return append(events, c.coins(from, c.account(r), amount(r))...)
}

// evmEvents come from the encoder the chain uses, which gives dotted event types
// and JSON attribute values with base64 bytes.
func (c Chain) evmEvents(r *rand.Rand, tx types.Tx, height int64, index int) []abci.Event {
	hash := func(purpose string) string {
		sum := sha256.Sum256(append([]byte(purpose), tx...))
		return "0x" + hex.EncodeToString(sum[:])
	}
	contract := c.address("0x", skewed(r, c.Contract))
	logs := &evm.EventTxLog{}
	for i := range r.IntN(4) {
		data := make([]byte, 32*r.IntN(4))
		for j := range data {
			data[j] = byte(r.Uint32())
		}
		logs.Logs = append(logs.Logs, evm.Log{
			Address: contract, Topics: []string{hash("topic"), hash(strconv.Itoa(r.IntN(9)))}, Data: data,
			BlockNumber: uint64(height), TxHash: hash("eth"), TxIndex: uint64(index),
			BlockHash: hash("block"), Index: uint64(i),
		})
	}
	return []abci.Event{
		event("message", "action", "/eth.evm.v1.MsgEthereumTx", "module", "evm"),
		typedEvent(&evm.EventEthereumTx{
			Amount: "0", EthHash: hash("eth"), Index: strconv.Itoa(index), GasUsed: strconv.Itoa(21_000 + r.IntN(900_000)),
			Hash: fmt.Sprintf("%X", tx.Hash()), Recipient: contract,
		}),
		typedEvent(logs),
	}
}

func typedEvent(message proto.Message) abci.Event {
	e, err := sdk.TypedEventToEvent(message)
	if err != nil {
		panic(err) // the generator only encodes messages it built
	}
	for i := range e.Attributes {
		e.Attributes[i].Index = true
	}
	return abci.Event(e)
}

func (c Chain) tradeEvents(r *rand.Rand) []abci.Event {
	contract, trader := c.address("nibi1contract", skewed(r, c.Contract)), c.account(r)
	price := fmt.Sprintf("%d.%02d", 1+r.IntN(90_000), r.IntN(100))
	market := "MarketIndex(" + strconv.Itoa(r.IntN(30)) + ")"
	events := []abci.Event{
		event("message", "action", "/cosmwasm.wasm.v1.MsgExecuteContract", "module", "wasm", "sender", trader),
		event("execute", "_contract_address", contract),
		event("wasm-sai/perp/trade", "_contract_address", contract, "action", "open_trade", "market", market,
			"price", price, "leverage", strconv.Itoa(1+r.IntN(50)), "trader", trader),
	}
	for i := range 3 + r.IntN(8) {
		events = append(events, event("wasm", "_contract_address", contract, "action", "update_state",
			"step", strconv.Itoa(i), "open_interest", strconv.Itoa(r.IntN(5_000_000)), "trader", trader))
	}
	return append(events, c.coins(trader, contract, amount(r))...)
}

// unusualEvents cover inputs whose handling is easy to get wrong.
func unusualEvents(r *rand.Rand) []abci.Event {
	hidden := event("odd", "shown", "yes", "hidden", "no")
	hidden.Attributes[1].Index = false
	at := genesisTime.Add(time.Duration(r.IntN(100)) * time.Hour)
	all := []abci.Event{
		hidden,
		{Type: "odd.no_attributes"},
		event("", "shown", "empty event type"),
		event("odd", "", "empty key", "empty_value", ""),
		event("odd", "path", "/a/b/"+strconv.Itoa(r.IntN(5)), "path/more", "1/2/3"),
		event("odd", "a.b", "dotted key"),
		event("odd.a", "b", "dotted type"),
		event("odd", "text", " spaced  out ", "unicode", "héllo 世界", "control", "line\nbreak\ttab"),
		event("odd", "repeated", "one", "repeated", "two", "repeated", "one"),
		event("odd", "json", ` "padded json" `, "json_escape", `"\u0041\"b"`),
		event("odd", "number", strconv.Itoa(r.IntN(20)-10), "padded_number", " "+strconv.Itoa(r.IntN(20))+" ",
			"decimal", fmt.Sprintf("%d.%d", r.IntN(4), r.IntN(10)), "huge", "123456789012345678901234567890"),
		event("odd", "date", at.Format("2006-01-02"), "time", at.Format(time.RFC3339), "quoted_time", strconv.Quote(at.Format(time.RFC3339))),
		event("odd", "separator", "x$es$7", "slash_end", "ends/"),
	}
	events := make([]abci.Event, 0, 6)
	for range 6 {
		events = append(events, all[r.IntN(len(all))])
	}
	return events
}

func (c Chain) blockEvents(height int64) []abci.Event {
	r := c.rng(blockBody, height, 1)
	phase := func(name string, events ...abci.Event) []abci.Event {
		for i := range events {
			// About a third of the block event attributes on mainnet are not indexed.
			if events[i].Type == "rewards" {
				events[i].Attributes[1].Index = false
			}
			events[i].Attributes = append(events[i].Attributes, abci.EventAttribute{Key: "mode", Value: name})
		}
		return events
	}
	pool := c.address("nibi1", -2)
	events := phase("BeginBlock", append(c.coins(pool, c.address("nibi1", -3), amount(r)),
		event("mint", "bonded_ratio", "0.41", "amount", strconv.Itoa(r.IntN(9_000_000))))...)
	for i := range 6 {
		validator := c.address("nibivaloper1", i)
		events = append(events, phase("BeginBlock",
			event("commission", "amount", amount(r), "validator", validator),
			event("rewards", "amount", amount(r), "validator", validator))...)
	}
	if r.IntN(5) == 0 {
		events = append(events, phase("BeginBlock", event("liveness", "address", c.address("nibivalcons1", r.IntN(6)), "missed_blocks", strconv.Itoa(r.IntN(50))))...)
	}
	if r.IntN(3) == 0 {
		events = append(events, phase("EndBlock", event("nibiru.epochs.v1.EventEpochEnd", "epoch_number", strconv.Quote(strconv.Itoa(int(height)/100))))...)
	}
	if r.IntN(10) == 0 {
		// An event without a phase belongs after the transactions.
		events = append(events, unusualEvents(r)...)
	}
	return events
}
