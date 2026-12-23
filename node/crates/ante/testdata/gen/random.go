package main

import (
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"strings"

	sdkmath "cosmossdk.io/math"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	txtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/signing"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"

	"github.com/NibiruChain/nibiru/v2/eth/crypto/ethsecp256k1"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/node/crates/fees/testdata/badaddr"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// world is what random cases draw from.
type world struct {
	singles  []signer
	multi    func(threshold int, all []signer, signing ...int) signer
	zero     func(sdk.Context)
	contract string
	target   gethcommon.Address
	eve      *ethsecp256k1.PrivKey

	fund    func(sdk.Context, sdk.AccAddress, int64) error
	account func(ctx sdk.Context, addr sdk.AccAddress, seq uint64, key cryptotypes.PubKey, known bool)
	addWei  func(sdk.Context, sdk.AccAddress, *uint256.Int)
}

// random adds n cases: usually valid transactions, each with up to three
// faults. Cases that Go refuses before the ante handler are not kept.
func (g *gen) random(n int, seed int64, w world) {
	r := rand.New(rand.NewSource(seed))
	g.out = nil
	skipped := map[string]int{}
	for i := 0; len(g.out) < n; i++ {
		var c tc
		if r.Intn(3) == 0 {
			c = w.randomEth(r)
		} else {
			c = w.randomCosmos(r)
		}
		c.name = fmt.Sprintf("seed %d case %d%s", seed, i, c.name)
		func() {
			defer func() {
				if p := recover(); p != nil {
					// "case: stage: reason" for a refusal. Any other text means that
					// the generator could not build the case.
					parts := strings.SplitN(fmt.Sprint(p), ": ", 3)
					if len(parts) == 3 && (parts[1] == "decoder" || parts[1] == "message") {
						skipped[parts[1]]++
					} else {
						skipped[fmt.Sprintf("not built: %.60v", p)]++
					}
				}
			}()
			g.add(c)
		}()
	}
	fmt.Fprintln(os.Stderr, "skipped before ante:", skipped)
}

func pick[T any](r *rand.Rand, options ...T) T { return options[r.Intn(len(options))] }

// common sets what both kinds of transaction share.
func (w world) common(r *rand.Rand, c *tc) {
	c.mode = pick(r, "deliver", "deliver", "deliver", "check", "recheck", "simulate")
	if r.Intn(8) == 0 {
		c.maxGas = pick(r, int64(-2), 40_000, 100_000, 199_999, 200_000, 3_000_000)
	}
	if r.Intn(6) == 0 {
		c.prices = pick(r,
			sdk.NewDecCoins(sdk.NewDecCoinFromDec("unibi", sdkmath.LegacyMustNewDecFromStr("0.025"))),
			sdk.NewDecCoins(sdk.NewInt64DecCoin("unibi", 2)),
			sdk.NewDecCoins(sdk.NewInt64DecCoin("ueth", 1), sdk.NewDecCoinFromDec("unibi", sdkmath.LegacyMustNewDecFromStr("0.001"))))
	}
	if r.Intn(12) == 0 {
		c.signID = "nibiru-testnet-1"
	}
	if r.Intn(10) == 0 {
		c.chainID = mainnet
	}
}

// member returns a signer in a random mode, or a multisig of random members.
// Go panics on the address of a multisig that holds a secp256r1 key, so those
// are included only when odd is set.
func (w world) member(r *rand.Rand, depth int, odd bool) signer {
	if depth < 3 && r.Intn(3) == 0 {
		all := make([]signer, 1+r.Intn(4))
		var signing []int
		for i := range all {
			all[i] = w.member(r, depth+1, odd)
			if r.Intn(3) > 0 {
				signing = append(signing, i)
			}
		}
		return w.multi(1+r.Intn(len(all)), all, signing...)
	}
	s := pick(r, w.singles...)
	for depth > 0 && !odd && s.pub().Type() == "secp256r1" {
		s = pick(r, w.singles...)
	}
	s.mode = pick(r, signing.SignMode_SIGN_MODE_DIRECT, signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON)
	return s
}

func (w world) message(r *rand.Rand, from sdk.AccAddress, depth int) sdk.Msg {
	msg := w.goodMessage(r, from, depth)
	if r.Intn(40) > 0 {
		return msg
	}
	switch m := msg.(type) {
	case *bank.MsgSend:
		m.FromAddress = badaddr.Random(r, from)
	case *wasm.MsgExecuteContract:
		m.Sender = badaddr.Random(r, from)
	case *authz.MsgExec:
		m.Grantee = badaddr.Random(r, from)
	case *govv1.MsgSubmitProposal:
		m.Proposer = badaddr.Random(r, from)
	}
	return msg
}

func (w world) goodMessage(r *rand.Rand, from sdk.AccAddress, depth int) sdk.Msg {
	switch r.Intn(9) {
	case 0, 1:
		if depth < 2 || r.Intn(4) == 0 {
			inner := make([]sdk.Msg, 1+r.Intn(3))
			for i := range inner {
				inner[i] = w.message(r, pick(r, w.singles...).addr(), depth+1)
			}
			if r.Intn(4) == 0 {
				return must(govv1.NewMsgSubmitProposal(inner, nil, from.String(), "", "t", "s"))
			}
			exec := authz.NewMsgExec(from, inner)
			return &exec
		}
	case 2, 3:
		json := pick(r, `{}`, `{"a":{"b":[1,{"c":null}]}}`, `{"a":[{"b":1},{"b":1}]}`)
		if r.Intn(25) == 0 {
			json = pick(r, `{"a":1,"a":2}`, `{"a":1,"\u0061":2}`, `{"a":"\ud800"}`)
		}
		return &wasm.MsgExecuteContract{
			Sender: pick(r, from.String(), from.String(), strings.ToUpper(from.String())), Contract: pick(r, w.contract, w.contract, sdk.AccAddress(strings.Repeat("d", 32)).String()),
			Msg: []byte(json),
		}
	case 4:
		if depth > 0 && r.Intn(10) == 0 {
			return evm.NewTx(&evm.EvmTxArgs{ChainID: big.NewInt(6931), GasLimit: 21000, GasPrice: big.NewInt(1e12), To: &w.target, Amount: big.NewInt(1)})
		}
		url := "/cosmos.bank.v1beta1.MsgSend"
		if r.Intn(25) == 0 {
			url = "/eth.evm.v1.MsgEthereumTx"
		}
		return must(authz.NewMsgGrant(from, sink, authz.NewGenericAuthorization(url), nil))
	}
	return send(from, 1+r.Int63n(9))
}

func (w world) randomCosmos(r *rand.Rand) tc {
	c := tc{gas: pick(r, uint64(200_000), 200_000, 200_000, 2_000_000, 65_000, uint64(1+r.Intn(120_000)))}
	w.common(r, &c)
	seen := map[string]bool{}
	for range pick(r, 1, 1, 1, 2, 3) {
		s := w.member(r, 0, false)
		if seen[string(s.addr())] {
			continue
		}
		seen[string(s.addr())] = true
		c.signers = append(c.signers, s)
		for range pick(r, 1, 1, 1, 1, 2, 2, 3, 35) {
			c.msgs = append(c.msgs, w.message(r, s.addr(), 0))
			if len(c.msgs) > 40 {
				break
			}
		}
	}
	// Accounts exist and can pay, except now and then.
	setups := []func(sdk.Context){}
	for _, s := range c.signers {
		addr, keep, seq := s.addr(), r.Intn(12) > 0, uint64(r.Intn(4))
		key, known := s.pub(), r.Intn(2) == 0
		setups = append(setups, func(ctx sdk.Context) {
			if !keep {
				return
			}
			if err := w.fund(ctx, addr, 100_000); err != nil {
				panic(err)
			}
			w.account(ctx, addr, seq, key, known)
		})
	}
	if r.Intn(4) == 0 {
		setups = append(setups, w.zero)
	}
	c.setup = func(ctx sdk.Context) {
		for _, f := range setups {
			f(ctx)
		}
	}
	for range r.Intn(4) {
		w.fault(r, &c)
	}
	return c
}

// fault breaks one thing. Some faults are applied to the encoded transaction,
// and then the direct signatures may be made again so that later checks run.
func (w world) fault(r *rand.Rand, c *tc) {
	edit := func(name string, f func(*txtypes.AuthInfo, *txtypes.TxRaw)) {
		c.name += ", " + name
		old := c.edit
		c.edit = func(info *txtypes.AuthInfo, raw *txtypes.TxRaw) {
			if old != nil {
				old(info, raw)
			}
			f(info, raw)
		}
		c.resign = c.resign || r.Intn(2) == 0
	}
	at := r.Intn(1 << 20)
	info := func(name string, f func(*txtypes.SignerInfo)) {
		edit(name, func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) {
			if n := len(a.SignerInfos); n > 0 {
				f(a.SignerInfos[at%n])
			}
		})
	}
	bitArray := func(name string, f func(*cryptotypes.CompactBitArray)) {
		info(name, func(s *txtypes.SignerInfo) {
			if m := s.ModeInfo.GetMulti(); m != nil && m.Bitarray != nil {
				f(m.Bitarray)
			}
		})
	}
	extra := uint32(r.Intn(10))
	flip := byte(1 << r.Intn(8))
	switch r.Intn(26) {
	case 22, 23:
		text := badaddr.Random(r, c.signers[at%len(c.signers)].addr())
		edit("payer "+text, func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.Fee.Payer = text })
	case 24, 25:
		text := badaddr.Random(r, pick(r, w.singles...).addr())
		edit("granter "+text, func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) { a.Fee.Granter = text })
	case 0:
		c.seq = pick(r, int64(1), -1, 5)
	case 1:
		c.accNum = 1
	case 2:
		c.fee = pick(r, sdk.Coins{}, unibi(1), unibi(100_001), sdk.Coins{sdk.NewInt64Coin("unibi", 1), sdk.NewInt64Coin("aaa", 1)},
			sdk.Coins{sdk.NewInt64Coin("unibi", 9), sdk.NewInt64Coin("unibi", 9)}, sdk.Coins{sdk.Coin{Denom: "unibi", Amount: sdk.ZeroInt()}},
			sdk.Coins{sdk.NewInt64Coin("ueth", 5000)}, sdk.Coins{sdk.Coin{Denom: "x", Amount: sdk.OneInt()}})
	case 3:
		c.payer = pick(r, w.singles...).addr()
	case 4:
		c.payer = c.signers[len(c.signers)-1].addr()
	case 5:
		c.granter = pick(r, w.singles...).addr()
	case 6:
		c.memo = strings.Repeat("m", pick(r, 1, 255, 256, 257, 4000))
	case 7:
		c.timeout = pick(r, uint64(9), 10, 11)
	case 8:
		c.noKeys = true
	case 9:
		c.unsigned = true
	case 10:
		c.signers = c.signers[:len(c.signers)-1+r.Intn(2)]
		if len(c.signers) == 0 {
			c.signers = []signer{pick(r, w.singles...)}
		}
	case 11:
		c.signers[0] = pick(r, w.singles...)
	case 12:
		c.msgs = append(c.msgs, w.message(r, pick(r, w.singles...).addr(), 0))
	case 13:
		bitArray("extra bits", func(b *cryptotypes.CompactBitArray) { b.ExtraBitsStored = extra })
	case 14:
		bitArray("bits flipped", func(b *cryptotypes.CompactBitArray) {
			if len(b.Elems) > 0 {
				b.Elems[0] ^= flip
			}
		})
	case 15:
		bitArray("bytes changed", func(b *cryptotypes.CompactBitArray) {
			if flip&0x55 != 0 {
				b.Elems = append(b.Elems, flip)
			} else {
				b.Elems = nil
			}
		})
	case 16:
		info("bit array missing", func(s *txtypes.SignerInfo) {
			if m := s.ModeInfo.GetMulti(); m != nil {
				m.Bitarray = nil
			}
		})
	case 17:
		info("mode info missing", func(s *txtypes.SignerInfo) { s.ModeInfo = nil })
	case 18:
		info("mode number", func(s *txtypes.SignerInfo) {
			if m := s.ModeInfo.GetSingle(); m != nil {
				m.Mode = signing.SignMode(extra)
			}
		})
	case 19:
		other := must(codectypes.NewAnyWithValue(w.member(r, 1, true).pub()))
		info("other key", func(s *txtypes.SignerInfo) { s.PublicKey = other })
	case 20:
		edit("signer infos", func(a *txtypes.AuthInfo, _ *txtypes.TxRaw) {
			if n := len(a.SignerInfos); at%2 == 0 && n > 0 {
				a.SignerInfos = a.SignerInfos[:n-1]
			} else if n > 0 {
				a.SignerInfos = append(a.SignerInfos, a.SignerInfos[0])
			}
		})
	case 21:
		edit("signature bytes", func(_ *txtypes.AuthInfo, raw *txtypes.TxRaw) {
			i := at % len(raw.Signatures)
			sig := append([]byte{}, raw.Signatures[i]...)
			switch {
			case len(sig) == 0:
				sig = []byte{1}
			case extra == 0:
				sig = sig[:len(sig)-1]
			case extra == 1:
				sig = append(sig, flip)
			case extra == 2:
				var m cryptotypes.MultiSignature
				if m.Unmarshal(sig) == nil && len(m.Signatures) > 0 {
					m.Signatures = append(m.Signatures, m.Signatures[0])
					sig = must(m.Marshal())
				}
			case extra == 3:
				var m cryptotypes.MultiSignature
				if m.Unmarshal(sig) == nil && len(m.Signatures) > 0 {
					m.Signatures = m.Signatures[1:]
					sig = must(m.Marshal())
				}
			default:
				sig[at%len(sig)] ^= flip
			}
			raw.Signatures[i] = sig
		})
	}
}

func (w world) randomEth(r *rand.Rand) tc {
	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e9)) }
	price := func() *big.Int { return gwei(pick(r, int64(0), 1, 999, 1000, 1001, 1500, 2000, 5000)) }
	seq := uint64(r.Intn(4))
	args := &evm.EvmTxArgs{
		ChainID: big.NewInt(pick(r, int64(6931), 6931, 6931, 6931, 6931, 6900, 0)), Nonce: seq + pick(r, uint64(0), 0, 0, 0, 1, 7, 8),
		GasLimit: pick(r, uint64(50_000), 50_000, 100_000, uint64(20_990+r.Intn(20)), uint64(52_990+r.Intn(400))),
		GasPrice: price(), To: &w.target, Amount: big.NewInt(r.Int63n(3) * r.Int63n(1e18)),
	}
	c := tc{eth: args, from: w.eve, index: uint64(r.Intn(3))}
	if r.Intn(5) == 0 {
		args.To = nil
	}
	if r.Intn(3) == 0 {
		args.Input = make([]byte, r.Intn(80))
		r.Read(args.Input)
	}
	switch r.Intn(3) {
	case 0:
		list := gethcore.AccessList{}
		for range r.Intn(3) {
			list = append(list, gethcore.AccessTuple{Address: w.target, StorageKeys: make([]gethcommon.Hash, r.Intn(3))})
		}
		args.Accesses = &list
	case 1:
		args.GasPrice, args.GasFeeCap, args.GasTipCap, args.Accesses = nil, gwei(6000), price(), &gethcore.AccessList{}
		if cap := price(); cap.Cmp(args.GasTipCap) >= 0 {
			args.GasFeeCap = cap
		}
	}
	w.common(r, &c)
	if c.chainID == mainnet && r.Intn(3) > 0 {
		args.ChainID = big.NewInt(6900)
	}
	c.own = c.mode == "recheck" || r.Intn(6) == 0
	for n := args.Nonce - min(args.Nonce, uint64(r.Intn(9))); n < args.Nonce && r.Intn(3) > 0; n++ {
		c.pool = append(c.pool, n)
	}
	wei := new(big.Int).Mul(big.NewInt(r.Int63n(1e18)), big.NewInt(pick(r, int64(0), 1, 1, 4)))
	if r.Intn(4) == 0 && args.GasPrice != nil {
		// Around the exact cost.
		wei = new(big.Int).Add(new(big.Int).Mul(args.GasPrice, new(big.Int).SetUint64(args.GasLimit)), args.Amount)
		wei.Add(wei, big.NewInt(int64(r.Intn(3)-1)))
		wei.Abs(wei)
	}
	zeroGas := r.Intn(4) == 0
	addr := sdk.AccAddress(w.eve.PubKey().Address())
	c.setup = func(ctx sdk.Context) {
		if zeroGas {
			w.zero(ctx)
		}
		w.account(ctx, addr, seq, nil, false)
		w.addWei(ctx, addr, uint256.MustFromBig(wei))
	}
	return c
}
