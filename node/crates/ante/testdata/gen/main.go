// Command gen writes ante.json: signed transactions run through the Go node's
// ante handler, with the verdict, gas, events and store changes of each. Run
// from the repo root:
//
//	go run ./node/crates/ante/testdata/gen > node/crates/ante/testdata/ante.json
//	go run ./node/crates/ante/testdata/gen -json > node/crates/ante/testdata/contract_json.json
//
// With -random 3000 -seed 7 it writes random cases instead. Replay those by
// setting ANTE_VECTORS to the file, or CONTRACT_JSON with -json. When one
// differs, add it to main as a named case. mainnet.py uses -mainnet.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/big"
	"os"
	"strings"
	"time"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/legacy"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	kmultisig "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/multisig"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256r1"
	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types/multisig"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	txtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/signing"
	authante "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/ante"
	authsigning "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/signing"
	authtx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	staking "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/ante"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/eth/crypto/ethsecp256k1"
	"github.com/NibiruChain/nibiru/v2/eth/eip712"
	"github.com/NibiruChain/nibiru/v2/eth/encoding"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	chainID = "nibiru-localnet-1"
	mainnet = "cataclysm-1"
	height  = 10
)

type event struct {
	Kind       string      `json:"kind"`
	Attributes [][2]string `json:"attributes"`
}

type slot struct {
	Tx     string `json:"tx"` // sha256 of the bytes
	Sender string `json:"sender"`
	Nonce  uint64 `json:"nonce"`
}

type vector struct {
	Name          string             `json:"name"`
	Mode          string             `json:"mode"`
	ChainID       string             `json:"chain_id"`
	Height        int64              `json:"height"`
	LastCommitted int64              `json:"last_committed"`
	BlockMaxGas   int64              `json:"block_max_gas"`
	MinGasPrices  [][2]string        `json:"min_gas_prices"`
	Pool          []slot             `json:"pool"`
	EthTxIndex    uint64             `json:"eth_tx_index"`
	Tx            string             `json:"tx"`
	Setup         map[string]*string `json:"setup"`

	Codespace string             `json:"codespace"`
	Code      uint32             `json:"code"`
	Log       string             `json:"log"`
	GasWanted uint64             `json:"gas_wanted"`
	GasUsed   uint64             `json:"gas_used"`
	Priority  int64              `json:"priority"`
	TxCounter uint32             `json:"tx_counter"`
	Events    []event            `json:"events"`
	Changes   map[string]*string `json:"changes"`
}

// signer signs with one key, or with some members of a multisig.
type signer struct {
	priv    cryptotypes.PrivKey
	multi   *kmultisig.LegacyAminoPubKey
	members []signer // by position in multi; a zero signer does not sign
	mode    signing.SignMode
	typed   func([]byte) ([]byte, error) // converts sign bytes to EIP-712
}

func (s signer) pub() cryptotypes.PubKey {
	if s.multi != nil {
		return s.multi
	}
	return s.priv.PubKey()
}

func (s signer) addr() sdk.AccAddress { return sdk.AccAddress(s.pub().Address()) }

func (s signer) signMode() signing.SignMode {
	if s.mode == 0 {
		return signing.SignMode_SIGN_MODE_DIRECT
	}
	return s.mode
}

func (s signer) empty() signing.SignatureData {
	return s.data(func(signing.SignMode) []byte { return nil })
}

// data signs what bytes returns, or leaves signatures empty when it is nil.
func (s signer) data(bytes func(signing.SignMode) []byte) signing.SignatureData {
	if s.multi != nil {
		out := multisig.NewMultisig(len(s.members))
		for i, m := range s.members {
			if m.priv != nil || m.multi != nil {
				multisig.AddSignature(out, m.data(bytes), i)
			}
		}
		return out
	}
	single := &signing.SingleSignatureData{SignMode: s.signMode()}
	if msg := bytes(s.signMode()); msg != nil {
		if s.typed != nil {
			msg = must(s.typed(msg))
		}
		single.Signature = must(s.priv.Sign(msg))
	}
	return single
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

type gen struct {
	chain   *app.NibiruApp
	ctx     sdk.Context
	initial map[string]string
	out     []vector
	strict  bool // drop transactions the node refuses before the ante handler
}

// tc is one case. Zero fields mean the usual transaction: one bank send of
// 1unibi, gas 200000 and fee 5000unibi, delivered in block 10.
type tc struct {
	name    string
	mode    string // deliver, check, recheck, simulate
	signers []signer
	msgs    []sdk.Msg
	fee     sdk.Coins
	noFee   bool
	gas     uint64
	noGas   bool
	memo    string
	timeout uint64
	payer   sdk.AccAddress
	granter sdk.AccAddress

	seq      int64 // added to the right sequence
	accNum   uint64
	signID   string // chain ID that is signed
	unsigned bool
	noKeys   bool
	infos    func([]signing.SignatureV2) []signing.SignatureV2
	// edit changes the encoded transaction. resign then repeats the direct
	// signatures of single keys.
	edit   func(*txtypes.AuthInfo, *txtypes.TxRaw)
	resign bool

	eth  *evm.EvmTxArgs
	from *ethsecp256k1.PrivKey
	raw  func([]byte) []byte
	// pool lists nonces the sender already holds; own is this tx's slot.
	pool []uint64
	own  bool

	chainID string
	height  int64
	last    int64
	maxGas  int64
	prices  sdk.DecCoins
	index   uint64
	setup   func(sdk.Context)
}

// storeKey finds a store by name, whichever way the app wired it.
func storeKey(chain *app.NibiruApp, name string) storetypes.StoreKey {
	for _, key := range chain.GetStoreKeys() {
		if key.Name() == name {
			return key
		}
	}
	panic("no store " + name)
}

func (g *gen) dump(ctx sdk.Context) map[string]string {
	out := map[string]string{}
	for _, name := range []string{"acc", "bank", "sudo"} {
		it := ctx.KVStore(storeKey(g.chain, name)).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out[name+"/"+hex.EncodeToString(it.Key())] = hex.EncodeToString(it.Value())
		}
		_ = it.Close()
	}
	if bz := ctx.KVStore(storeKey(g.chain, "wasm")).Get(wasm.TXCounterPrefix); bz != nil {
		out["wasm/"+hex.EncodeToString(wasm.TXCounterPrefix)] = hex.EncodeToString(bz)
	}
	// Records of contracts, and the contracts that stand in for modules.
	for _, prefix := range []byte{0x03, 0x11} {
		it := ctx.KVStore(storeKey(g.chain, "wasm")).Iterator([]byte{prefix}, []byte{prefix + 1})
		for ; it.Valid(); it.Next() {
			out["wasm/"+hex.EncodeToString(it.Key())] = hex.EncodeToString(it.Value())
		}
		_ = it.Close()
	}
	return out
}

func diff(before, after map[string]string) map[string]*string {
	out := map[string]*string{}
	for k := range before {
		if _, ok := after[k]; !ok {
			out[k] = nil
		}
	}
	for k, v := range after {
		if old, ok := before[k]; !ok || old != v {
			out[k] = &v
		}
	}
	return out
}

func (g *gen) cosmosTx(ctx sdk.Context, c tc) []byte {
	config := g.chain.GetTxConfig()
	b := config.NewTxBuilder()
	if c.msgs == nil {
		c.msgs = []sdk.Msg{send(c.signers[0].addr(), 1)}
	}
	if err := b.SetMsgs(c.msgs...); err != nil {
		panic(err)
	}
	b.SetGasLimit(c.gas)
	b.SetFeeAmount(c.fee)
	b.SetMemo(c.memo)
	b.SetTimeoutHeight(c.timeout)
	if c.payer != nil {
		b.SetFeePayer(c.payer)
	}
	if c.granter != nil {
		b.SetFeeGranter(c.granter)
	}
	sigs := make([]signing.SignatureV2, len(c.signers))
	nums := make([]uint64, len(c.signers))
	for i, s := range c.signers {
		var seq uint64
		if acc := g.chain.AccountKeeper.GetAccount(ctx, s.addr()); acc != nil {
			seq, nums[i] = acc.GetSequence(), acc.GetAccountNumber()
		}
		sigs[i] = signing.SignatureV2{PubKey: s.pub(), Data: s.empty(), Sequence: uint64(int64(seq) + c.seq)}
		if c.noKeys {
			sigs[i].PubKey = nil
		}
	}
	if c.infos != nil {
		sigs = c.infos(sigs)
	}
	if err := b.SetSignatures(sigs...); err != nil {
		panic(err)
	}
	if !c.unsigned {
		signed := append([]signing.SignatureV2{}, sigs...)
		for i, s := range c.signers {
			if i >= len(signed) {
				break
			}
			num := nums[i] + c.accNum
			if c.height == 0 {
				num = 0
			}
			signed[i].Data = s.data(func(mode signing.SignMode) []byte {
				return must(config.SignModeHandler().GetSignBytes(mode, authsigning.SignerData{
					Address: s.addr().String(), ChainID: c.signID, AccountNumber: num,
					Sequence: sigs[i].Sequence, PubKey: s.pub(),
				}, b.GetTx()))
			})
		}
		if err := b.SetSignatures(signed...); err != nil {
			panic(err)
		}
	}
	out := must(config.TxEncoder()(b.GetTx()))
	if c.edit == nil {
		return out
	}
	var raw txtypes.TxRaw
	var info txtypes.AuthInfo
	if err := raw.Unmarshal(out); err != nil {
		panic(err)
	}
	if err := info.Unmarshal(raw.AuthInfoBytes); err != nil {
		panic(err)
	}
	c.edit(&info, &raw)
	raw.AuthInfoBytes = must(info.Marshal())
	for i, s := range c.signers {
		if c.resign && s.priv != nil && s.signMode() == signing.SignMode_SIGN_MODE_DIRECT && i < len(raw.Signatures) {
			doc := must(authtx.DirectSignBytes(raw.BodyBytes, raw.AuthInfoBytes, c.signID, nums[i]))
			raw.Signatures[i] = must(s.priv.Sign(doc))
		}
	}
	return must(raw.Marshal())
}

func (g *gen) ethTx(c tc) []byte {
	msg := evm.NewTx(c.eth)
	msg.From = gethcommon.BytesToAddress(c.from.PubKey().Address()).Hex()
	id := g.chain.EvmKeeper.EthChainID(g.ctx.WithChainID(c.signID))
	if err := msg.Sign(gethcore.LatestSignerForChainID(id), evmtest.NewSigner(c.from)); err != nil {
		panic(err)
	}
	msg.From = ""
	config := g.chain.GetTxConfig()
	return must(config.TxEncoder()(must(msg.BuildTx(config.NewTxBuilder(), eth.EthBaseDenom))))
}

func (g *gen) add(c tc) {
	if c.mode == "" {
		c.mode = "deliver"
	}
	if c.chainID == "" {
		c.chainID = chainID
	}
	if c.signID == "" {
		c.signID = c.chainID
	}
	switch {
	case c.height == 0:
		c.height = height
	case c.height < 0:
		c.height = 0
	}
	if c.last == 0 {
		c.last = c.height
	}
	if c.maxGas == 0 {
		c.maxGas = -1
	}
	if c.gas == 0 && !c.noGas {
		c.gas = 200_000
	}
	if c.fee == nil && !c.noFee {
		c.fee = unibi(5000)
	}

	check := c.mode != "deliver"
	base := g.ctx.WithChainID(c.chainID).WithBlockHeight(c.height).
		WithEventManager(sdk.NewEventManager()).
		WithMinGasPrices(c.prices).
		WithIsCheckTx(check).
		WithConsensusParams(&tmproto.ConsensusParams{Block: &tmproto.BlockParams{MaxGas: c.maxGas}})
	if check {
		base = base.WithLastCommittedHeight(c.last)
	} else if c.maxGas > 0 {
		base = base.WithBlockGasMeter(storetypes.NewGasMeter(uint64(c.maxGas)))
	} else {
		base = base.WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
	}
	if c.mode == "recheck" {
		base = base.WithIsReCheckTx(true)
	}
	base, _ = base.CacheContext()
	if c.setup != nil {
		c.setup(base.WithGasMeter(sdk.NewInfiniteGasMeter()))
	}
	g.chain.EvmKeeper.EvmState.BlockTxIndex.Set(base, c.index)
	before := g.dump(base)

	var tx []byte
	if c.eth != nil {
		tx = g.ethTx(c)
	} else {
		tx = g.cosmosTx(base, c)
	}
	if c.raw != nil {
		tx = c.raw(tx)
	}
	v := vector{
		Name: c.name, Mode: c.mode, ChainID: c.chainID, Height: c.height, LastCommitted: c.last,
		BlockMaxGas: c.maxGas, EthTxIndex: c.index, Tx: hex.EncodeToString(tx),
		Setup: diff(g.initial, before), MinGasPrices: [][2]string{}, Pool: []slot{}, Events: []event{},
	}
	for _, p := range c.prices {
		v.MinGasPrices = append(v.MinGasPrices, [2]string{p.Denom, p.Amount.BigInt().String()})
	}

	pool := evm.NewMempool(8)
	if c.eth != nil {
		sender := gethcommon.BytesToAddress(c.from.PubKey().Address())
		hold := func(bytes []byte, nonce uint64) {
			args := *c.eth
			args.Nonce = nonce
			msg := evm.NewTx(&args)
			msg.From = sender.Hex()
			built := must(msg.BuildTx(g.chain.GetTxConfig().NewTxBuilder(), eth.EthBaseDenom))
			built.GetMsgs()[0].(*evm.MsgEthereumTx).From = sender.Hex()
			if err := pool.Insert(sdk.WrapSDKContext(base.WithTxBytes(bytes)), built); err != nil {
				panic(err)
			}
			key := sha256.Sum256(bytes)
			v.Pool = append(v.Pool, slot{hex.EncodeToString(key[:]), hex.EncodeToString(sender[:]), nonce})
		}
		for _, n := range c.pool {
			hold(fmt.Appendf(nil, "tx %d", n), n)
		}
		if c.own {
			hold(tx, c.eth.Nonce)
		}
	}
	g.run(base, tx, v, pool, before, nil)
}

// run gives the transaction to the ante handler and keeps the outcome in v.
// It resets reads, if given, to the keys read by the handler.
func (g *gen) run(base sdk.Context, tx []byte, v vector, pool *evm.Mempool, before map[string]string, reads *[]string) {
	handler := app.NewAnteHandler(g.chain.AppKeepers, ante.AnteHandlerOptions{
		HandlerOptions: authante.HandlerOptions{
			AccountKeeper:          g.chain.AccountKeeper,
			BankKeeper:             g.chain.BankKeeper,
			SignModeHandler:        g.chain.GetTxConfig().SignModeHandler(),
			ExtensionOptionChecker: func(*codectypes.Any) bool { return true },
		},
		IBCKeeper:         g.chain.IbcKeeper,
		TxCounterStoreKey: storeKey(g.chain, "wasm"),
		WasmConfig:        &wasm.WasmConfig{},
		EvmKeeper:         g.chain.EvmKeeper,
		EvmMempool:        pool,
		AccountKeeper:     g.chain.AccountKeeper,
	})

	decoded, err := g.chain.GetTxConfig().TxDecoder()(tx)
	if err != nil {
		panic(fmt.Errorf("%s: decoder: %w", v.Name, err))
	}
	// The node runs these before the ante handler.
	for _, msg := range decoded.GetMsgs() {
		if err := msg.ValidateBasic(); g.strict && err != nil {
			panic(fmt.Errorf("%s: message: %w", v.Name, err))
		}
	}
	branch, _ := base.WithTxBytes(tx).WithEventManager(sdk.NewEventManager()).
		WithGasMeter(sdk.NewInfiniteGasMeter()).CacheContext()
	newCtx, err := func() (out sdk.Context, err error) {
		defer func() {
			if r := recover(); r != nil {
				out = branch.WithGasMeter(sdk.NewGasMeter(0))
				err = sdkioerrors.Wrap(sdkioerrors.ErrPanic, fmt.Sprint(r))
			}
		}()
		return handler(branch, decoded, v.Mode == "simulate")
	}()
	var unknown []string
	if reads != nil {
		unknown, *reads = *reads, nil // the dump below reads everything
	}
	v.Codespace, v.Code, v.Log = sdkioerrors.ABCIInfo(err, false)
	v.GasWanted, v.GasUsed = newCtx.GasMeter().Limit(), newCtx.GasMeter().GasConsumed()
	if err == nil {
		v.Priority = newCtx.Priority()
		if n, ok := wasm.TXCounter(newCtx); ok {
			v.TxCounter = n
		}
		for _, e := range newCtx.EventManager().Events() {
			out := event{Kind: e.Type, Attributes: [][2]string{}}
			for _, a := range e.Attributes {
				out.Attributes = append(out.Attributes, [2]string{a.Key, a.Value})
			}
			v.Events = append(v.Events, out)
		}
		v.Changes = diff(before, g.dump(branch))
	}
	fmt.Fprintf(os.Stderr, "%-44s %s/%d gas %d/%d %.110s\n", v.Name, v.Codespace, v.Code, v.GasUsed, v.GasWanted, v.Log)
	if reads != nil {
		*reads = unknown
	}
	g.out = append(g.out, v)
}

func unibi(n int64) sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin("unibi", n)) }

var sink = sdk.AccAddress(strings.Repeat("s", 20))

func send(from sdk.AccAddress, n int64) sdk.Msg { return bank.NewMsgSend(from, sink, unibi(n)) }

func ethKey(name string) *ethsecp256k1.PrivKey {
	seed := sha256.Sum256([]byte(name))
	return &ethsecp256k1.PrivKey{Key: seed[:]}
}

// contractCases replaces the fixed cases when sudo_contract.go is built in.
var contractCases func(*gen, world)

func main() {
	count := flag.Int("random", 0, "write this many random cases instead of the fixed ones")
	seed := flag.Int64("seed", 1, "seed of the random cases")
	jsonOnly := flag.Bool("json", false, "write contract messages for contract_json.json instead")
	real := flag.String("mainnet", "", "replay the transactions of this file on their own records")
	flag.Parse()
	if *jsonOnly {
		if err := json.NewEncoder(os.Stdout).Encode(documents(*count, *seed)); err != nil {
			panic(err)
		}
		return
	}
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	ctx = ctx.WithBlockTime(time.Unix(1_700_000_000, 0))
	chain.UpgradeKeeper.EnableMessageValidation(ctx.WithBlockHeight(1))
	g := &gen{chain: chain, ctx: ctx}
	if *real != "" {
		missing := g.replay(*real)
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"initial": g.initial, "vectors": g.out, "missing": missing}); err != nil {
			panic(err)
		}
		return
	}

	key := func(name string) signer { return signer{priv: secp256k1.GenPrivKeyFromSecret([]byte(name))} }
	alice, bob, carol, poor, nobody := key("alice"), key("bob"), key("carol"), key("poor"), key("nobody")
	ethan := signer{priv: ethKey("ethan")}
	rita := signer{priv: must(secp256r1.GenPrivKey())}
	eddy := signer{priv: ed25519.GenPrivKeyFromSecret([]byte("eddy"))}
	multi := func(threshold int, all []signer, signing ...int) signer {
		out := signer{members: make([]signer, len(all))}
		keys := make([]cryptotypes.PubKey, len(all))
		for i, m := range all {
			keys[i] = m.pub()
		}
		out.multi = kmultisig.NewLegacyAminoPubKey(threshold, keys)
		for _, i := range signing {
			out.members[i] = all[i]
		}
		return out
	}
	trio := []signer{alice, bob, carol}
	inner := multi(1, []signer{alice, bob}, 1)
	nestedKeys := []signer{inner, carol}

	fund := func(a sdk.AccAddress, n int64) {
		if err := testapp.FundAccount(chain.BankKeeper, ctx, a, unibi(n)); err != nil {
			panic(err)
		}
	}
	for _, s := range []signer{alice, bob, carol, ethan, rita, eddy, multi(2, trio), multi(2, nestedKeys), multi(1, []signer{eddy, alice})} {
		fund(s.addr(), 1_000_000_000)
	}
	fund(poor.addr(), 10)
	// Alice has signed before, so her key and sequence are stored.
	known := chain.AccountKeeper.GetAccount(ctx, alice.addr())
	_ = known.SetPubKey(alice.pub())
	_ = known.SetSequence(5)
	chain.AccountKeeper.SetAccount(ctx, known)
	g.ctx = ctx
	g.initial = g.dump(ctx)

	amino := func(s signer) signer { s.mode = signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON; return s }
	// The node binary runs without the typed data codecs, so they are set only
	// while signing.
	// MakeConfig also replaces a global codec, which the binary keeps.
	binaryCodec := legacy.Cdc
	codecs := encoding.MakeConfig()
	legacy.Cdc = binaryCodec
	typed := func(s signer, f func([]byte) ([]byte, error)) signer {
		s.typed = func(doc []byte) ([]byte, error) {
			eip712.SetEncodingConfig(codecs)
			defer eip712.SetEncodingConfig(eip712.EncodingConfig{})
			return f(doc)
		}
		return s
	}
	one := func(s signer) []signer { return []signer{s} }
	sends := func(from sdk.AccAddress, n int) []sdk.Msg {
		out := make([]sdk.Msg, n)
		for i := range out {
			out[i] = send(from, int64(i+1))
		}
		return out
	}

	// Signatures and accounts.
	g.add(tc{name: "send", signers: one(alice)})
	g.add(tc{name: "send amino", signers: one(amino(alice))})
	g.add(tc{name: "first transaction stores the key", signers: one(bob)})
	g.add(tc{name: "two signers", signers: []signer{alice, bob}, msgs: []sdk.Msg{send(alice.addr(), 1), send(bob.addr(), 2)}})
	g.add(tc{name: "one signer signs two messages", signers: one(alice), msgs: sends(alice.addr(), 2)})
	g.add(tc{name: "eth key direct", signers: one(ethan)})
	g.add(tc{name: "eth key amino", signers: one(amino(ethan))})
	g.add(tc{name: "eth key typed data", signers: one(typed(amino(ethan), eip712.GetEIP712BytesForMsg))})
	g.add(tc{name: "eth key typed data direct", signers: one(typed(ethan, eip712.GetEIP712BytesForMsg))})
	g.add(tc{name: "eth key legacy typed data", signers: one(typed(amino(ethan), eip712.LegacyGetEIP712BytesForMsg))})
	g.add(tc{name: "eth key typed data 32 messages", gas: 2_000_000, signers: one(typed(amino(ethan), eip712.GetEIP712BytesForMsg)), msgs: sends(ethan.addr(), 32)})
	g.add(tc{name: "eth key typed data 33 messages", gas: 2_000_000, signers: one(typed(amino(ethan), eip712.GetEIP712BytesForMsg)), msgs: sends(ethan.addr(), 33)})
	g.add(tc{name: "eth key amino 33 messages", gas: 2_000_000, signers: one(amino(ethan)), msgs: sends(ethan.addr(), 33)})
	g.add(tc{name: "secp256r1", signers: one(rita)})
	g.add(tc{name: "ed25519", signers: one(eddy)})
	g.add(tc{name: "multisig 2 of 3", signers: one(amino(multi(2, []signer{amino(alice), amino(bob), amino(carol)}, 0, 2)))})
	g.add(tc{name: "multisig 3 of 3 signed", signers: one(multi(2, []signer{amino(alice), amino(bob), amino(carol)}, 0, 1, 2))})
	g.add(tc{name: "multisig below threshold", signers: one(multi(2, []signer{amino(alice), amino(bob), amino(carol)}, 1))})
	g.add(tc{name: "multisig wrong member", signers: one(signer{multi: multi(2, trio).multi, members: []signer{amino(alice), {}, amino(poor)}})})
	g.add(tc{name: "multisig nested", signers: one(multi(2, []signer{multi(1, []signer{amino(alice), amino(bob)}, 1), amino(carol)}, 0, 1))})
	g.add(tc{name: "multisig with ed25519 member unused", signers: one(multi(1, []signer{amino(eddy), amino(alice)}, 1))})
	g.add(tc{name: "multisig with ed25519 member signing", signers: one(multi(1, []signer{amino(eddy), amino(alice)}, 0))})
	g.add(tc{name: "wrong key for the signer", signers: one(bob), msgs: []sdk.Msg{send(alice.addr(), 1)}})
	g.add(tc{name: "account does not exist", signers: one(nobody)})
	g.add(tc{name: "missing key, not stored", signers: one(bob), noKeys: true})
	g.add(tc{name: "missing key, stored", signers: one(alice), noKeys: true})
	g.add(tc{name: "missing second signer", signers: one(alice), msgs: []sdk.Msg{send(alice.addr(), 1), send(bob.addr(), 1)}})
	g.add(tc{name: "sequence too high", signers: one(alice), seq: 1})
	g.add(tc{name: "sequence too low", signers: one(alice), seq: -1})
	g.add(tc{name: "wrong account number direct", signers: one(alice), accNum: 1})
	g.add(tc{name: "wrong account number amino", signers: one(amino(alice)), accNum: 1})
	g.add(tc{name: "wrong chain id", signers: one(alice), signID: "nibiru-testnet-1"})
	g.add(tc{name: "unsigned", signers: one(alice), unsigned: true})
	g.add(tc{name: "no mode info", signers: one(alice), edit: func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.SignerInfos[0].ModeInfo = nil }})
	// Found by random cases.
	withEth := []signer{amino(alice), amino(ethan)}
	for _, s := range []signer{multi(1, withEth), multi(1, []signer{multi(1, withEth, 0), amino(bob)})} {
		fund(s.addr(), 1_000_000)
	}
	g.initial = g.dump(ctx)
	stored := func(s signer) func(sdk.Context) {
		return func(ctx sdk.Context) {
			acc := chain.AccountKeeper.GetAccount(ctx, s.addr())
			_ = acc.SetPubKey(s.pub())
			chain.AccountKeeper.SetAccount(ctx, acc)
		}
	}
	g.add(tc{name: "multisig with eth member unused", signers: one(multi(1, withEth, 0))})
	g.add(tc{name: "multisig with eth member signing", signers: one(multi(1, withEth, 1))})
	// The account keeps the member's key as it was sent: here an empty key
	// comes before the real one.
	g.add(tc{name: "multisig stores its member as sent", signers: one(multi(1, []signer{amino(bob)}, 0)), setup: func(ctx sdk.Context) {
		if err := testapp.FundAccount(chain.BankKeeper, ctx, multi(1, []signer{bob}).addr(), unibi(1_000_000)); err != nil {
			panic(err)
		}
	}, edit: func(info *txtypes.AuthInfo, _ *txtypes.TxRaw) {
		var key kmultisig.LegacyAminoPubKey
		if err := key.Unmarshal(info.SignerInfos[0].PublicKey.Value); err != nil {
			panic(err)
		}
		key.PubKeys[0].Value = append([]byte{0x0a, 0}, key.PubKeys[0].Value...)
		info.SignerInfos[0].PublicKey.Value = must(key.Marshal())
	}})
	g.add(tc{name: "multisig with nested eth member unused", signers: one(multi(1, []signer{multi(1, withEth, 0), amino(bob)}, 0))})
	g.add(tc{name: "simulate unsigned multisig with eth member", mode: "simulate", signers: one(multi(1, withEth)), setup: stored(multi(1, withEth)), unsigned: true, noGas: true, noFee: true})
	g.add(tc{name: "simulate unsigned secp256r1 key", mode: "simulate", signers: one(rita), setup: stored(rita), unsigned: true, noGas: true, noFee: true})
	g.add(tc{name: "simulate extra bits after ed25519 member", mode: "simulate", signers: one(multi(1, []signer{amino(eddy), amino(alice)}, 0)), edit: func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) {
		a.SignerInfos[0].ModeInfo.GetMulti().Bitarray.ExtraBitsStored = 9
	}})
	extraInfo := func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.SignerInfos = append(a.SignerInfos, a.SignerInfos[0]) }
	g.add(tc{name: "more keys than signers", mode: "recheck", signers: one(bob), edit: extraInfo})
	// The payer of a recheck is read after the size gas and the minimum fee.
	badPayer := func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.Fee.Payer = "nibi1" }
	g.add(tc{name: "recheck bad payer", mode: "recheck", signers: one(bob), edit: badPayer})
	g.add(tc{name: "recheck bad payer, low fee", mode: "recheck", signers: one(bob), edit: badPayer, prices: sdk.DecCoins{sdk.NewDecCoinFromDec("unibi", sdk.NewDec(1))}})
	g.add(tc{name: "recheck bad payer, low gas", mode: "recheck", signers: one(bob), edit: badPayer, gas: 3000})
	g.add(tc{name: "recheck bad payer, granter", mode: "recheck", signers: one(bob), edit: badPayer, granter: alice.addr()})
	g.add(tc{name: "bad payer", signers: one(bob), edit: badPayer})
	g.add(tc{name: "bad granter", signers: one(bob), edit: func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.Fee.Granter = "nibi1" }})
	g.add(tc{name: "more keys than signers, first is wrong", mode: "recheck", signers: one(bob), msgs: []sdk.Msg{send(alice.addr(), 1)}, edit: extraInfo})
	g.add(tc{name: "bad fee denom recheck", mode: "recheck", signers: one(alice), fee: sdk.Coins{sdk.Coin{Denom: "x", Amount: sdk.OneInt()}},
		prices: sdk.NewDecCoins(sdk.NewInt64DecCoin("unibi", 1))})
	extraSignature := func(_ *txtypes.AuthInfo, raw *txtypes.TxRaw) {
		var m cryptotypes.MultiSignature
		if err := m.Unmarshal(raw.Signatures[0]); err != nil {
			panic(err)
		}
		m.Signatures = append(m.Signatures, m.Signatures[0])
		raw.Signatures[0] = must(m.Marshal())
	}
	g.add(tc{name: "multisig signature without a mode", signers: one(multi(2, trio, 0, 1)), edit: extraSignature})
	for _, n := range []int{32, 33} {
		msgs := make([]sdk.Msg, n)
		for i := range msgs {
			msgs[i] = send(alice.addr(), 1)
		}
		g.add(tc{name: fmt.Sprintf("bad signature recheck, %d messages", n), mode: "recheck", gas: 1_000_000, signers: one(alice), msgs: msgs, accNum: 1})
	}
	seven := []signer{alice, bob, carol, key("d"), key("e"), key("f"), key("g"), key("h")}
	fund(multi(1, seven).addr(), 1_000_000)
	g.initial = g.dump(ctx)
	g.add(tc{name: "too many keys", signers: one(multi(1, seven, 0))})

	// Modes and height zero.
	price := sdk.NewDecCoins(sdk.NewDecCoinFromDec("unibi", sdkmath.LegacyMustNewDecFromStr("0.025")))
	for _, mode := range []string{"check", "recheck", "simulate"} {
		g.add(tc{name: "send " + mode, mode: mode, signers: one(alice), prices: price})
		g.add(tc{name: "bad signature " + mode, mode: mode, signers: one(alice), accNum: 1, prices: price})
		g.add(tc{name: "low fee " + mode, mode: mode, signers: one(alice), fee: unibi(4999), prices: price})
		g.add(tc{name: "wrong sequence " + mode, mode: mode, signers: one(alice), seq: 1})
	}
	g.add(tc{name: "simulate without keys", mode: "simulate", signers: one(bob), noKeys: true, unsigned: true, noGas: true, noFee: true})
	g.add(tc{name: "simulate unsigned stored key", mode: "simulate", signers: one(alice), unsigned: true, noGas: true, noFee: true})
	g.add(tc{name: "simulate unsigned eth key", mode: "simulate", signers: one(ethan), unsigned: true, noGas: true, noFee: true})
	g.add(tc{name: "simulate unsigned multisig", mode: "simulate", signers: one(multi(2, trio)), unsigned: true, noGas: true, noFee: true})
	g.add(tc{name: "simulate with block gas limit", mode: "simulate", signers: one(alice), unsigned: true, noGas: true, noFee: true, maxGas: 1_000_000})
	g.add(tc{name: "genesis height", height: -1, signers: one(alice)})
	g.add(tc{name: "other price denom", mode: "check", signers: one(alice), prices: sdk.NewDecCoins(sdk.NewInt64DecCoin("ueth", 1))})

	// Gas.
	g.add(tc{name: "no gas", signers: one(alice), noGas: true})
	for _, gas := range []uint64{1, 900, 1100, 3000, 6000, 12000, 20000, 30000, 40000, 50000, 60000, 65000, 70000, 80000} {
		g.add(tc{name: fmt.Sprintf("gas limit %d", gas), signers: one(bob), gas: gas})
	}
	g.add(tc{name: "gas above block limit", signers: one(alice), maxGas: 100_000})
	g.add(tc{name: "gas at block limit", signers: one(alice), maxGas: 200_000})
	g.add(tc{name: "gas above block limit check", mode: "check", signers: one(alice), maxGas: 100_000})
	g.add(tc{name: "block limit zero in check", mode: "check", signers: one(alice), maxGas: -2})

	// Fees.
	g.add(tc{name: "no fee", signers: one(alice), noFee: true})
	g.add(tc{name: "cannot pay", signers: one(poor)})
	g.add(tc{name: "pays all", signers: one(poor), fee: unibi(10)})
	g.add(tc{name: "unsorted fee", signers: one(alice), fee: sdk.Coins{sdk.NewInt64Coin("unibi", 1), sdk.NewInt64Coin("aaa", 1)}})
	g.add(tc{name: "zero coin fee", signers: one(alice), fee: sdk.Coins{sdk.Coin{Denom: "unibi", Amount: sdk.ZeroInt()}}})
	g.add(tc{name: "separate fee payer", signers: []signer{alice, bob}, payer: bob.addr(), msgs: []sdk.Msg{send(alice.addr(), 1)}})
	g.add(tc{name: "fee granter", signers: one(alice), granter: bob.addr()})

	// Memo, timeout, message guards.
	g.add(tc{name: "memo at limit", signers: one(alice), memo: strings.Repeat("m", 256)})
	g.add(tc{name: "memo too long", signers: one(alice), memo: strings.Repeat("m", 257)})
	g.add(tc{name: "timeout now", signers: one(alice), timeout: height})
	g.add(tc{name: "timeout passed", signers: one(alice), timeout: height - 1})
	g.add(tc{name: "timeout next block in check", mode: "check", signers: one(alice), timeout: height})
	g.add(tc{name: "timeout ignored in simulate", mode: "simulate", signers: one(alice), timeout: height})

	target := gethcommon.HexToAddress("0x2222222222222222222222222222222222222222")
	ethMsg := evm.NewTx(&evm.EvmTxArgs{ChainID: big.NewInt(6931), GasLimit: 21000, GasPrice: big.NewInt(1e12), To: &target, Amount: big.NewInt(1)})
	exec := func(msgs ...sdk.Msg) sdk.Msg { m := authz.NewMsgExec(alice.addr(), msgs); return &m }
	generic := must(authz.NewMsgGrant(alice.addr(), bob.addr(), authz.NewGenericAuthorization(sdk.MsgTypeURL(ethMsg)), nil))
	harmless := must(authz.NewMsgGrant(alice.addr(), bob.addr(), authz.NewGenericAuthorization("/cosmos.bank.v1beta1.MsgSend"), nil))
	g.add(tc{name: "grant for eth transactions", signers: one(alice), msgs: []sdk.Msg{generic}})
	g.add(tc{name: "grant for sends", signers: one(alice), msgs: []sdk.Msg{harmless}})
	g.add(tc{name: "exec", signers: one(alice), msgs: []sdk.Msg{exec(send(bob.addr(), 1))}})
	g.add(tc{name: "exec with eth transaction", signers: one(alice), msgs: []sdk.Msg{exec(ethMsg)}})
	g.add(tc{name: "exec in exec", signers: one(alice), msgs: []sdk.Msg{exec(exec(send(bob.addr(), 1)))}})
	g.add(tc{name: "exec three deep", signers: one(alice), msgs: []sdk.Msg{exec(exec(exec(send(bob.addr(), 1))))}})

	frozen := sdk.AccAddress(gethcommon.HexToAddress("0x947Be8Ce20F2b6deFC3ed8593aaebF5E9974841B").Bytes())
	for _, id := range []string{chainID, mainnet} {
		g.add(tc{name: "exec for frozen account on " + id, chainID: id, signers: one(alice), msgs: []sdk.Msg{exec(send(frozen, 1))}})
		g.add(tc{name: "frozen granter on " + id, chainID: id, signers: one(alice), granter: frozen})
	}
	commission := func(rate string) sdk.Msg {
		return must(staking.NewMsgCreateValidator(sdk.ValAddress(alice.addr()), ed25519.GenPrivKeyFromSecret([]byte("v")).PubKey(),
			sdk.NewInt64Coin("unibi", 10), staking.Description{Moniker: "v"},
			staking.NewCommissionRates(sdk.MustNewDecFromStr(rate), sdk.OneDec(), sdk.OneDec()), sdk.OneInt()))
	}
	g.add(tc{name: "commission 25%", signers: one(alice), msgs: []sdk.Msg{commission("0.25")}})
	g.add(tc{name: "commission above 25%", signers: one(alice), msgs: []sdk.Msg{commission("0.250000000000000001")}})
	rate := sdk.MustNewDecFromStr("0.3")
	g.add(tc{name: "edit commission above 25%", signers: one(alice), msgs: []sdk.Msg{staking.NewMsgEditValidator(sdk.ValAddress(alice.addr()), staking.Description{}, &rate, nil)}})
	g.add(tc{name: "edit without commission", signers: one(alice), msgs: []sdk.Msg{staking.NewMsgEditValidator(sdk.ValAddress(alice.addr()), staking.Description{}, nil, nil)}})

	odd := commission("0.1").(*staking.MsgCreateValidator)
	odd.Description.Moniker = "v\xff"
	g.add(tc{name: "moniker is not UTF-8", signers: one(alice), msgs: []sdk.Msg{odd}})
	titled := must(govv1.NewMsgSubmitProposal([]sdk.Msg{exec(send(bob.addr(), 1))}, nil, alice.addr().String(), "", "t\xff", "s"))
	g.add(tc{name: "proposal title is not UTF-8", signers: one(alice), msgs: []sdk.Msg{titled}})

	contract := sdk.AccAddress(strings.Repeat("c", 32)).String()
	call := func(from signer, to, json string) sdk.Msg {
		return &wasm.MsgExecuteContract{Sender: from.addr().String(), Contract: to, Msg: []byte(json)}
	}
	g.add(tc{name: "contract call", signers: one(alice), msgs: []sdk.Msg{call(alice, contract, `{"a":{"b":1}}`)}})
	g.add(tc{name: "contract call with duplicate key", signers: one(alice), msgs: []sdk.Msg{call(alice, contract, `{"a":1,"a":2}`)}})
	proposal := must(govv1.NewMsgSubmitProposal([]sdk.Msg{exec(call(alice, contract, `{"a":1,"a":2}`))}, nil, alice.addr().String(), "", "t", "s"))
	g.add(tc{name: "proposal with duplicate key", signers: one(alice), msgs: []sdk.Msg{proposal}})
	zero := func(ctx sdk.Context) {
		chain.SudoKeeper.ZeroGasActors.Set(ctx, sudo.ZeroGasActors{
			Senders: []string{alice.addr().String()}, Contracts: []string{contract},
			AlwaysZeroGasContracts: []string{target.Hex()},
		})
	}
	other := sdk.AccAddress(strings.Repeat("d", 32)).String()
	for _, mode := range []string{"deliver", "check", "simulate"} {
		g.add(tc{name: "zero gas call " + mode, mode: mode, setup: zero, prices: price, noFee: true, signers: one(alice), msgs: []sdk.Msg{call(alice, contract, `{}`), call(alice, contract, `{}`)}})
	}
	g.add(tc{name: "zero gas call without gas limit", setup: zero, noFee: true, noGas: true, signers: one(alice), msgs: []sdk.Msg{call(alice, contract, `{}`)}})
	g.add(tc{name: "zero gas sender, other contract", setup: zero, signers: one(alice), msgs: []sdk.Msg{call(alice, contract, `{}`), call(alice, other, `{}`)}})
	g.add(tc{name: "zero gas contract, other sender", setup: zero, signers: one(bob), msgs: []sdk.Msg{call(bob, contract, `{}`)}})
	// Go compares the signer's address, not the text in the message.
	capitals := &wasm.MsgExecuteContract{Sender: strings.ToUpper(alice.addr().String()), Contract: contract, Msg: []byte(`{}`)}
	g.add(tc{name: "zero gas sender in capitals", setup: zero, noFee: true, signers: one(alice), msgs: []sdk.Msg{capitals}})
	g.add(tc{name: "zero gas contract in capitals", setup: zero, signers: one(alice), msgs: []sdk.Msg{call(alice, strings.ToUpper(contract), `{}`)}})
	g.add(tc{name: "zero gas list in capitals", signers: one(alice), msgs: []sdk.Msg{call(alice, contract, `{}`)}, setup: func(ctx sdk.Context) {
		chain.SudoKeeper.ZeroGasActors.Set(ctx, sudo.ZeroGasActors{Senders: []string{capitals.Sender}, Contracts: []string{contract}})
	}})
	g.add(tc{name: "fee collector balance overflows", signers: one(alice), setup: func(ctx sdk.Context) {
		most := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
		key := append(bank.CreateAccountBalancesPrefix(authtypes.NewModuleAddress(authtypes.FeeCollectorName)), "unibi"...)
		ctx.KVStore(storeKey(chain, "bank")).Set(key, []byte(most.String()))
	}})
	limits := func(perByte, signatures uint64) func(sdk.Context) {
		return func(ctx sdk.Context) {
			stored(multi(2, trio))(ctx)
			params := chain.AccountKeeper.GetParams(ctx)
			params.TxSizeCostPerByte, params.TxSigLimit = perByte, signatures
			if err := chain.AccountKeeper.SetParams(ctx, params); err != nil {
				panic(err)
			}
		}
	}
	for _, perByte := range []uint64{10, 1<<63 + 10, 1 << 62, math.MaxUint64} {
		for _, signatures := range []uint64{7, 1 << 63, math.MaxUint64} {
			g.add(tc{name: fmt.Sprintf("simulate %d per byte, %d signatures", perByte, signatures), mode: "simulate", signers: one(multi(2, trio)), unsigned: true, noGas: true, noFee: true, setup: limits(perByte, signatures)})
		}
		g.add(tc{name: fmt.Sprintf("%d per byte", perByte), signers: one(alice), setup: limits(perByte, 7)})
	}
	g.add(tc{name: "zero gas call and a send", setup: zero, signers: one(alice), msgs: []sdk.Msg{call(alice, contract, `{}`), send(alice.addr(), 1)}})
	g.add(tc{name: "second transaction of the block", signers: one(alice), setup: func(ctx sdk.Context) {
		ctx.KVStore(storeKey(chain, "wasm")).Set(wasm.TXCounterPrefix, append(sdk.Uint64ToBigEndian(height), 0, 0, 0, 7))
	}})

	// Ethereum transactions.
	eve := ethKey("eve")
	eveAddr := sdk.AccAddress(eve.PubKey().Address())
	nibi := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e18)) }
	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e9)) }
	seeded := func(seq uint64, wei *big.Int) func(sdk.Context) {
		return func(ctx sdk.Context) {
			acc := chain.AccountKeeper.NewAccountWithAddress(ctx, eveAddr)
			_ = acc.SetSequence(seq)
			chain.AccountKeeper.SetAccount(ctx, acc)
			chain.BankKeeper.AddWei(ctx, eveAddr, uint256.MustFromBig(wei))
		}
	}
	plain := func(f func(*evm.EvmTxArgs)) *evm.EvmTxArgs {
		args := &evm.EvmTxArgs{ChainID: big.NewInt(6931), Nonce: 3, GasLimit: 50_000, GasPrice: gwei(2000), To: &target, Amount: big.NewInt(7)}
		if f != nil {
			f(args)
		}
		return args
	}
	dynamic := func(tip, cap *big.Int) *evm.EvmTxArgs {
		return plain(func(a *evm.EvmTxArgs) {
			a.GasPrice, a.GasTipCap, a.GasFeeCap, a.Accesses = nil, tip, cap, &gethcore.AccessList{}
		})
	}
	modes := []string{"deliver", "check", "recheck", "simulate"}
	for _, mode := range modes {
		recheck := mode == "recheck"
		c := func(name string, args *evm.EvmTxArgs) tc {
			return tc{name: "eth " + name + " " + mode, mode: mode, eth: args, from: eve, setup: seeded(3, nibi(1)), own: recheck, index: 4}
		}
		g.add(c("legacy", plain(nil)))
		g.add(c("dynamic fee", dynamic(gwei(500), gwei(3000))))
		g.add(c("dynamic fee cap binds", dynamic(gwei(500), gwei(1200))))
		g.add(c("cap below base fee", dynamic(gwei(1), gwei(1))))
		withList := plain(func(a *evm.EvmTxArgs) {
			a.Accesses = &gethcore.AccessList{{Address: target, StorageKeys: []gethcommon.Hash{{1}, {2}}}}
		})
		g.add(c("access list", withList))
		g.add(c("create", plain(func(a *evm.EvmTxArgs) { a.To, a.Input, a.GasLimit = nil, []byte{0, 1, 2, 0}, 60_000 })))
		low := plain(func(a *evm.EvmTxArgs) { a.To, a.Input, a.GasLimit = nil, make([]byte, 33), 53_131 })
		g.add(c("create below intrinsic gas", low))
		y := c("create below intrinsic gas, cannot pay", low)
		y.setup = seeded(3, big.NewInt(1))
		g.add(y)
		g.add(c("create at intrinsic gas", plain(func(a *evm.EvmTxArgs) { a.To, a.Input, a.GasLimit = nil, make([]byte, 33), 53_132 })))
		g.add(c("value above balance", plain(func(a *evm.EvmTxArgs) { a.Amount = nibi(2) })))
		g.add(c("nonce too low", plain(func(a *evm.EvmTxArgs) { a.Nonce = 2 })))
		g.add(c("nonce one ahead", plain(func(a *evm.EvmTxArgs) { a.Nonce = 4 })))

		x := c("exact balance", plain(nil))
		x.setup = seeded(3, new(big.Int).Add(new(big.Int).Mul(gwei(2000), big.NewInt(50_000)), big.NewInt(7)))
		g.add(x)
		x = c("one wei short", plain(nil))
		x.setup = seeded(3, new(big.Int).Add(new(big.Int).Mul(gwei(2000), big.NewInt(50_000)), big.NewInt(6)))
		g.add(x)
		x = c("effective fee above balance", dynamic(gwei(1), gwei(1)))
		x.setup = seeded(3, new(big.Int).Mul(gwei(1), big.NewInt(60_000)))
		g.add(x)
		x = c("no account", plain(func(a *evm.EvmTxArgs) { a.Nonce = 0 }))
		x.setup = nil
		g.add(x)
		x = c("zero gas contract", plain(func(a *evm.EvmTxArgs) { a.Amount = big.NewInt(0) }))
		x.setup = func(ctx sdk.Context) { zero(ctx); seeded(3, big.NewInt(0))(ctx) }
		x.prices = price
		g.add(x)
		x = c("zero gas contract, no account", plain(func(a *evm.EvmTxArgs) { a.Amount, a.Nonce = big.NewInt(0), 0 }))
		x.setup = zero
		g.add(x)
		x = c("zero gas contract, value too high", plain(nil))
		x.setup = func(ctx sdk.Context) { zero(ctx); seeded(3, big.NewInt(6))(ctx) }
		g.add(x)
		x = c("operator price", plain(nil))
		x.prices = sdk.NewDecCoins(sdk.NewInt64DecCoin("unibi", 2))
		g.add(x)
		x = c("below operator price", plain(nil))
		x.prices = sdk.NewDecCoins(sdk.NewInt64DecCoin("unibi", 3))
		g.add(x)
		x = c("above block gas limit", plain(nil))
		x.maxGas = 49_999
		g.add(x)
		x = c("other chain id", plain(nil))
		x.signID = "nibiru-localnet-2"
		g.add(x)
		x = c("slots held", plain(func(a *evm.EvmTxArgs) { a.Nonce = 5 }))
		x.pool = []uint64{3, 4}
		g.add(x)
		if !recheck {
			x = c("slot taken", plain(nil))
			x.pool = []uint64{3}
			g.add(x)
			x = c("sender limit", plain(func(a *evm.EvmTxArgs) { a.Nonce = 10 }))
			x.pool = []uint64{2, 3, 4, 5, 6, 7, 8, 9}
			g.add(x)
		}
		g.add(c("nonce gap 7", plain(func(a *evm.EvmTxArgs) { a.Nonce = 10 })))
		g.add(c("nonce gap 8", plain(func(a *evm.EvmTxArgs) { a.Nonce = 11 })))
		g.add(c("huge price", plain(func(a *evm.EvmTxArgs) { a.GasPrice = new(big.Int).Lsh(big.NewInt(1), 200) })))
	}
	g.add(tc{name: "eth max gas limit", eth: plain(func(a *evm.EvmTxArgs) { a.GasLimit = math.MaxInt64 }), from: eve, setup: seeded(3, nibi(1))})

	w := world{
		singles: []signer{alice, bob, carol, ethan, rita, eddy, poor}, multi: multi, zero: zero,
		contract: contract, target: target, eve: eve,
		fund: func(ctx sdk.Context, a sdk.AccAddress, n int64) error {
			return testapp.FundAccount(chain.BankKeeper, ctx, a, unibi(n))
		},
		account: func(ctx sdk.Context, a sdk.AccAddress, seq uint64, key cryptotypes.PubKey, known bool) {
			acc := chain.AccountKeeper.GetAccount(ctx, a)
			if acc == nil {
				acc = chain.AccountKeeper.NewAccountWithAddress(ctx, a)
			}
			_ = acc.SetSequence(seq)
			if known && acc.GetPubKey() == nil {
				_ = acc.SetPubKey(key)
			}
			chain.AccountKeeper.SetAccount(ctx, acc)
		},
		addWei: func(ctx sdk.Context, a sdk.AccAddress, wei *uint256.Int) { chain.BankKeeper.AddWei(ctx, a, wei) },
	}
	if contractCases != nil {
		g.out = nil
		contractCases(g, w)
	}
	if *count > 0 {
		g.strict = true
		g.random(*count, *seed, w)
	}
	enc := json.NewEncoder(os.Stdout)
	if err := enc.Encode(map[string]any{"initial": g.initial, "vectors": g.out}); err != nil {
		panic(err)
	}
}
