// Prints ../messages.json: messages of staking, slashing, distribution, gov,
// tokenfactory, auth, bank and evidence, each with the codespace and code that Go gives when it decodes and checks it.
package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/NibiruChain/nibiru/v2/app"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
)

type f struct {
	n protowire.Number
	v any
}

func m(fields ...f) []byte {
	out := []byte{}
	for _, x := range fields {
		switch v := x.v.(type) {
		case string:
			out = protowire.AppendString(protowire.AppendTag(out, x.n, protowire.BytesType), v)
		case []byte:
			out = protowire.AppendBytes(protowire.AppendTag(out, x.n, protowire.BytesType), v)
		case int:
			out = protowire.AppendVarint(protowire.AppendTag(out, x.n, protowire.VarintType), uint64(v))
		case nil:
		}
	}
	return out
}

func main() {
	reg := app.MakeEncodingConfig().InterfaceRegistry
	acc := sdk.AccAddress(make([]byte, 20)).String()
	val := sdk.ValAddress(make([]byte, 20)).String()
	other := sdk.ValAddress(append(make([]byte, 19), 1)).String()
	gov := authtypes.NewModuleAddress("gov").String()
	coin := func(d, a string) []byte { return m(f{1, d}, f{2, a}) }
	rows := []string{}
	put := func(name string, value []byte) {
		url := "/cosmos." + name
		if strings.HasPrefix(name, "nibiru.") {
			url = "/" + name
		}
		space, code := "", uint32(0)
		func() {
			defer func() {
				if r := recover(); r != nil {
					space, code = "undefined", 111222
				}
			}()
			var msg sdk.Msg
			err := reg.UnpackAny(&codectypes.Any{TypeUrl: url, Value: value}, &msg)
			if err == nil {
				err = codectypes.UnpackInterfaces(msg, reg)
			}
			if err != nil {
				err = sdkerrors.ErrTxDecode.Wrap(err.Error())
			} else {
				err = msg.ValidateBasic()
			}
			if err != nil {
				space, code, _ = sdkerrors.ABCIInfo(err, true)
			}
		}()
		row, err := json.Marshal([]any{url, value, space, code})
		if err != nil {
			panic(err)
		}
		rows = append(rows, string(row))
	}

	addresses := []string{val, acc, "", " ", "x", other, strings.ToUpper(val), val[:len(val)-1] + "q"}
	for _, a := range addresses {
		put("slashing.v1beta1.MsgUnjail", m(f{1, a}))
		put("distribution.v1beta1.MsgWithdrawValidatorCommission", m(f{1, a}))
		put("distribution.v1beta1.MsgWithdrawDelegatorReward", m(f{1, acc}, f{2, a}))
		put("distribution.v1beta1.MsgSetWithdrawAddress", m(f{1, acc}, f{2, a}))
		put("staking.v1beta1.MsgDelegate", m(f{1, a}, f{2, val}, f{3, coin("unibi", "1")}))
		put("staking.v1beta1.MsgDelegate", m(f{1, acc}, f{2, a}, f{3, coin("unibi", "1")}))
	}
	amounts := []string{"1", "0", "-1", "", "x", "007", "010", "09", "0x10", "+5", "1_000", " 1", "1.0", strings.Repeat("9", 77), strings.Repeat("9", 78)}
	for _, a := range amounts {
		for _, d := range []string{"unibi", "", "a"} {
			c := coin(d, a)
			put("staking.v1beta1.MsgDelegate", m(f{1, acc}, f{2, val}, f{3, c}))
			put("staking.v1beta1.MsgUndelegate", m(f{1, acc}, f{2, val}, f{3, c}))
			put("staking.v1beta1.MsgBeginRedelegate", m(f{1, acc}, f{2, val}, f{3, val}, f{4, c}))
			put("staking.v1beta1.MsgCancelUnbondingDelegation", m(f{1, acc}, f{2, val}, f{3, c}, f{4, 1}))
			put("distribution.v1beta1.MsgFundCommunityPool", m(f{1, c}, f{2, acc}))
			put("distribution.v1beta1.MsgCommunityPoolSpend", m(f{1, gov}, f{2, acc}, f{3, c}))
			for _, v := range []string{"gov.v1.", "gov.v1beta1."} {
				put(v+"MsgDeposit", m(f{1, 1}, f{2, acc}, f{3, c}))
			}
			put("gov.v1.MsgSubmitProposal", m(f{2, c}, f{3, acc}, f{4, "m"}, f{5, "t"}, f{6, "s"}))
		}
	}
	put("staking.v1beta1.MsgDelegate", m(f{1, acc}, f{2, val}))
	put("staking.v1beta1.MsgCancelUnbondingDelegation", m(f{1, acc}, f{2, val}, f{3, coin("unibi", "1")}))
	for _, set := range [][2][]byte{{coin("aaa", "1"), coin("bbb", "1")}, {coin("bbb", "1"), coin("aaa", "1")}, {coin("aaa", "1"), coin("aaa", "1")}, {coin("aaa", "0"), coin("bbb", "1")}} {
		put("distribution.v1beta1.MsgFundCommunityPool", m(f{1, set[0]}, f{1, set[1]}, f{2, acc}))
		put("distribution.v1beta1.MsgCommunityPoolSpend", m(f{1, gov}, f{2, acc}, f{3, set[0]}, f{3, set[1]}))
		put("gov.v1.MsgDeposit", m(f{1, 1}, f{2, acc}, f{3, set[0]}, f{3, set[1]}))
		put("gov.v1beta1.MsgDeposit", m(f{1, 1}, f{2, acc}, f{3, set[0]}, f{3, set[1]}))
	}
	put("distribution.v1beta1.MsgFundCommunityPool", m(f{2, acc}))
	put("gov.v1.MsgDeposit", m(f{1, 1}, f{2, acc}))
	put("gov.v1beta1.MsgDeposit", m(f{1, 1}, f{2, acc}))

	one := "1000000000000000000"
	rates := []string{"", "0", "-1", one, one + "0", "500000000000000000", "0.5", "010", "x"}
	desc := m(f{1, "me"})
	pub := func(url string, n int) []byte { return m(f{1, url}, f{2, m(f{1, make([]byte, n)})}) }
	ed := pub("/cosmos.crypto.ed25519.PubKey", 32)
	create := func(d any, c any, min string, a, v string, k any, amount any) {
		put("staking.v1beta1.MsgCreateValidator", m(f{1, d}, f{2, c}, f{3, min}, f{4, a}, f{5, v}, f{6, k}, f{7, amount}))
	}
	good := m(f{1, "1"}, f{2, one}, f{3, "1"})
	ten := coin("unibi", "10")
	for _, a := range rates {
		for _, b := range []string{"", "500000000000000000", "-1", one + "0"} {
			create(desc, m(f{1, a}, f{2, b}, f{3, "1"}), "1", acc, val, ed, ten)
			create(desc, m(f{1, "1"}, f{2, b}, f{3, a}), "1", acc, val, ed, ten)
		}
		put("staking.v1beta1.MsgEditValidator", m(f{1, desc}, f{2, val}, f{3, a}))
		put("distribution.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, a})}))
		put("distribution.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, "1"}, f{2, a})}))
		second := m(f{1, 1})
		for i := 0; i < 3; i++ {
			s := []string{one, one, one}
			s[i] = a
			put("slashing.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, 5}, f{2, s[0]}, f{3, second}, f{4, s[1]}, f{5, s[2]})}))
		}
		put("staking.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, second}, f{2, 1}, f{3, 1}, f{4, 1}, f{5, "unibi"}, f{6, a})}))
		put("gov.v1beta1.MsgVoteWeighted", m(f{1, 1}, f{2, acc}, f{3, m(f{1, 1}, f{2, a})}))
	}
	for _, a := range amounts {
		create(desc, good, a, acc, val, ed, ten)
		put("staking.v1beta1.MsgEditValidator", m(f{1, desc}, f{2, val}, f{4, a}))
	}
	create(nil, good, "1", acc, val, ed, ten)
	create(desc, nil, "1", acc, val, ed, ten)
	create(desc, good, "1", acc, other, ed, ten)
	create(desc, good, "1", acc, val, nil, ten)
	create(desc, good, "1", acc, val, ed, nil)
	create(desc, good, "11", acc, val, ed, ten)
	create(desc, good, "1", acc, val, pub("/cosmos.crypto.secp256k1.PubKey", 33), ten)
	create(desc, good, "1", acc, val, pub("/cosmos.crypto.unknown", 33), ten)
	create(desc, good, "1", acc, val, pub("/cosmos.crypto.ed25519.PubKey", 5), ten)
	put("staking.v1beta1.MsgEditValidator", m(f{2, val}))

	dur := func(s, n int) []byte { return m(f{1, s}, f{2, n}) }
	durations := []any{nil, dur(0, 0), dur(1, 0), dur(0, 1), dur(-1, 0), dur(1, -1), dur(1, 1_000_000_000), dur(9223372036, 0), dur(9223372037, 0)}
	for _, d := range durations {
		put("staking.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, d}, f{2, 1}, f{3, 1}, f{4, 1}, f{5, "unibi"}, f{6, "1"})}))
		put("slashing.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, 5}, f{2, one}, f{3, d}, f{4, one}, f{5, one})}))
		put("gov.v1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, ten}, f{2, d}, f{3, dur(1, 0)}, f{4, "0.3"}, f{5, "0.5"}, f{6, "0.3"}, f{7, "0.1"})}))
	}
	for _, d := range []string{"", " ", "a", "unibi", "1abc", "a/b"} {
		put("staking.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, dur(1, 0)}, f{2, 1}, f{3, 1}, f{4, 1}, f{5, d}, f{6, "1"})}))
	}
	weights := []string{"", "0", "1", "1.0", "0.5", "-1", "1.1", ".5", "5.", "+1", "1_0", "01", "0.0000000000000000001", "x"}
	for _, w := range weights {
		put("gov.v1.MsgVoteWeighted", m(f{1, 1}, f{2, acc}, f{3, m(f{1, 1}, f{2, w})}))
		put("gov.v1.MsgVoteWeighted", m(f{1, 1}, f{2, acc}, f{3, m(f{1, 1}, f{2, w})}, f{3, m(f{1, 3}, f{2, "0.5"})}))
		for i := 0; i < 4; i++ {
			s := []string{"0.3", "0.5", "0.3", "0.1"}
			s[i] = w
			put("gov.v1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, ten}, f{2, dur(1, 0)}, f{3, dur(1, 0)}, f{4, s[0]}, f{5, s[1]}, f{6, s[2]}, f{7, s[3]})}))
		}
	}
	for _, v := range []string{"gov.v1.", "gov.v1beta1."} {
		for o := 0; o < 6; o++ {
			put(v+"MsgVote", m(f{1, 1}, f{2, acc}, f{3, o}))
		}
		put(v+"MsgVoteWeighted", m(f{1, 1}, f{2, acc}))
	}
	for _, authority := range []string{"", "x", acc} {
		for _, name := range []string{"staking", "slashing", "distribution"} {
			put(name+".v1beta1.MsgUpdateParams", m(f{1, authority}))
		}
		put("gov.v1.MsgUpdateParams", m(f{1, authority}))
		put("distribution.v1beta1.MsgCommunityPoolSpend", m(f{1, authority}, f{2, acc}, f{3, ten}))
	}
	inner := func(value []byte) []byte { return m(f{1, "/cosmos.staking.v1beta1.MsgDelegate"}, f{2, value}) }
	submit := func(title, summary, meta string, msgs ...[]byte) {
		out := m()
		for _, x := range msgs {
			out = append(out, m(f{1, x})...)
		}
		put("gov.v1.MsgSubmitProposal", append(out, m(f{2, ten}, f{3, acc}, f{4, meta}, f{5, title}, f{6, summary})...))
	}
	submit("", "s", "m")
	submit("t", "", "m")
	submit("t", "s", "")
	submit("t", "s", "m")
	submit("t", "s", "", inner(m(f{1, acc}, f{2, val}, f{3, ten})))
	submit("t", "s", "", inner(m(f{1, acc}, f{2, val}, f{3, coin("unibi", "0")})))
	submit("t", "s", "", inner(m(f{1, acc}, f{2, val}, f{3, coin("unibi", "x")})))
	system(put, acc, gov, amounts)
	fmt.Println("[\n" + strings.Join(rows, ",\n") + "\n]")
}

// system adds the messages of tokenfactory, auth, bank and evidence.
func system(put func(string, []byte), acc, gov string, amounts []string) {
	coin := func(d, a string) []byte { return m(f{1, d}, f{2, a}) }
	contract := sdk.AccAddress(make([]byte, 32)).String()
	hex := "0x" + strings.Repeat("0a", 20)
	accounts := []string{acc, "", " ", "x", strings.ToUpper(acc), contract, hex, hex[2:], strings.ToUpper(hex), hex[:41], acc[:len(acc)-1] + "q"}
	tf := "nibiru.tokenfactory.v1."
	good := "tf/" + acc + "/sub"
	meta := func(name, symbol, base, display string, units ...[]byte) []byte {
		out := m()
		for _, u := range units {
			out = append(out, m(f{2, u})...)
		}
		return append(out, m(f{3, base}, f{4, display}, f{5, name}, f{6, symbol})...)
	}
	unit := func(denom string, exponent int, aliases ...string) []byte {
		out := m(f{1, denom}, f{2, exponent})
		for _, a := range aliases {
			out = append(out, m(f{3, a})...)
		}
		return out
	}
	base := unit(good, 0)
	fine := meta("n", "s", good, good, base)
	for _, a := range accounts {
		put(tf+"MsgCreateDenom", m(f{1, a}, f{2, "sub"}))
		put(tf+"MsgChangeAdmin", m(f{1, a}, f{2, good}, f{3, acc}))
		put(tf+"MsgChangeAdmin", m(f{1, acc}, f{2, good}, f{3, a}))
		put(tf+"MsgUpdateModuleParams", m(f{1, a}, f{2, m(f{1, 5})}))
		for _, name := range []string{"MsgMint", "MsgBurn"} {
			put(tf+name, m(f{1, a}, f{2, coin(good, "1")}))
			put(tf+name, m(f{1, acc}, f{2, coin(good, "1")}, f{3, a}))
		}
		put(tf+"MsgBurnNative", m(f{1, a}, f{2, coin("unibi", "1")}))
		put(tf+"MsgSetDenomMetadata", m(f{1, a}, f{2, fine}))
		put(tf+"MsgSudoSetDenomMetadata", m(f{1, a}, f{2, fine}))

		put("auth.v1beta1.MsgUpdateParams", m(f{1, a}, f{2, m(f{1, 1}, f{2, 1}, f{3, 1}, f{4, 1}, f{5, 1})}))
		put("bank.v1beta1.MsgUpdateParams", m(f{1, a}, f{2, m(f{2, 1})}))
		put("bank.v1beta1.MsgSetSendEnabled", m(f{1, a}))
	}
	denoms := []string{good, "", "unibi", "tf/a/b", "tf/a", "tf//b", "tf/a/", "tf/a/b/c", "TF/a/b", "factory/a/b", "tf/a/b c", "tf/a/" + strings.Repeat("b", 122), "tf/a/" + strings.Repeat("b", 123), "ibc/A"}
	for _, d := range denoms {
		put(tf+"MsgChangeAdmin", m(f{1, acc}, f{2, d}, f{3, acc}))
		for _, name := range []string{"MsgMint", "MsgBurn", "MsgBurnNative"} {
			put(tf+name, m(f{1, acc}, f{2, coin(d, "1")}))
		}
		put(tf+"MsgSetDenomMetadata", m(f{1, acc}, f{2, meta("n", "s", d, d, unit(d, 0))}))
		put("bank.v1beta1.MsgSetSendEnabled", m(f{1, gov}, f{2, m(f{1, d}, f{2, 1})}))
		put("bank.v1beta1.MsgSetSendEnabled", m(f{1, gov}, f{3, d}, f{3, d}))
	}
	for _, d := range []string{"", "a/b", "/", " ", "sub", strings.Repeat("b", 200), "\u00e9"} {
		put(tf+"MsgCreateDenom", m(f{1, acc}, f{2, d}))
	}
	for _, a := range amounts {
		for _, d := range []string{good, "unibi", ""} {
			for _, name := range []string{"MsgMint", "MsgBurn", "MsgBurnNative"} {
				put(tf+name, m(f{1, acc}, f{2, coin(d, a)}))
			}
		}
	}
	for _, name := range []string{"MsgMint", "MsgBurn", "MsgBurnNative", "MsgSetDenomMetadata", "MsgSudoSetDenomMetadata"} {
		put(tf+name, m(f{1, acc}))
	}
	put(tf+"MsgUpdateModuleParams", m(f{1, gov}))
	put(tf+"MsgUpdateModuleParams", m(f{1, gov}, f{2, m(f{1, 0})}))
	for _, x := range [][]byte{
		fine,
		meta("", "s", good, good, base), meta(" ", "s", good, good, base), meta("\u00a0", "s", good, good, base), meta("n", "", good, good, base),
		meta("n", "s", "", good, base), meta("n", "s", good, "", base), meta("n", "s", good, good),
		meta("n", "s", good, "other", base), meta("n", "s", good, "other", base, unit("other", 6)),
		meta("n", "s", good, good, unit("other", 0)), meta("n", "s", good, good, unit(good, 1)),
		meta("n", "s", good, good, base, unit("other", 0)), meta("n", "s", good, good, base, unit("abc", 6), unit("abd", 3)),
		meta("n", "s", good, good, base, unit("abc", 3), unit("abc", 6)), meta("n", "s", good, good, base, unit(good, 6)),
		meta("n", "s", good, good, base, unit("", 6)), meta("n", "s", good, good, base, unit("1", 6)),
		meta("n", "s", good, good, unit(good, 0, "a", "b")), meta("n", "s", good, good, unit(good, 0, "a", "a")),
		meta("n", "s", good, good, unit(good, 0, "")), meta("n", "s", good, good, unit(good, 0, " ")),
	} {
		put(tf+"MsgSetDenomMetadata", m(f{1, acc}, f{2, x}))
		put(tf+"MsgSudoSetDenomMetadata", m(f{1, acc}, f{2, x}))
	}

	for i := 1; i <= 5; i++ {
		p := m()
		for n := 1; n <= 5; n++ {
			if n != i {
				p = append(p, m(f{protowire.Number(n), 1})...)
			}
		}
		put("auth.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, p}))
	}
	entry := m(f{1, "unibi"}, f{2, 1})
	put("bank.v1beta1.MsgUpdateParams", m(f{1, gov}, f{2, m(f{1, entry})}))
	put("bank.v1beta1.MsgUpdateParams", m(f{1, gov}))
	put("bank.v1beta1.MsgSetSendEnabled", m(f{1, gov}, f{2, entry}, f{2, entry}))
	put("bank.v1beta1.MsgSetSendEnabled", m(f{1, gov}, f{2, entry}, f{3, "unibi"}))

	double := func(height, seconds, power any, address string) []byte {
		var at any
		if seconds != nil {
			at = m(f{1, seconds})
		}
		return m(f{1, "/cosmos.evidence.v1beta1.Equivocation"}, f{2, m(f{1, height}, f{2, at}, f{3, power}, f{4, address})})
	}
	for _, a := range accounts {
		put("evidence.v1beta1.MsgSubmitEvidence", m(f{1, a}, f{2, double(1, 1, 1, "a")}))
	}
	for _, e := range []any{nil, double(0, 1, 1, "a"), double(-1, 1, 1, "a"), double(1, nil, 1, "a"), double(1, 0, 1, "a"), double(1, -1, 1, "a"), double(1, 1, 0, "a"), double(1, 1, 1, ""), m(f{1, "/cosmos.bank.v1beta1.MsgSend"}, f{2, m()}), m(f{1, "/x"})} {
		put("evidence.v1beta1.MsgSubmitEvidence", m(f{1, acc}, f{2, e}))
	}
}
