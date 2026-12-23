// Prints ../messages_sudo.json: messages of sudo and inflation, each with what
// Go answers when it decodes and checks it, and messages that Go ran on the
// contracts x-sudo and x-mint, with their gas, events and changed records.
// Run from the repo root:
//
//	go run ./node/crates/nibiru-node/testdata/messages_sudo > node/crates/nibiru-node/testdata/messages_sudo.json
package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"regexp"
	"strings"

	sdkioerrors "cosmossdk.io/errors"
	"google.golang.org/protobuf/encoding/protowire"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/bech32"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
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
		}
	}
	return out
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

type answer struct {
	Codespace string `json:"codespace,omitempty"`
	Code      uint32 `json:"code,omitempty"`
	Log       string `json:"log,omitempty"`
}

// Go adds the place of an error to some logs.
var goSource = regexp.MustCompile(` \[[^ \]]*\.go:\d+\]`)

func answerOf(err error) answer {
	space, code, log := sdkioerrors.ABCIInfo(err, false)
	return answer{space, code, goSource.ReplaceAllString(log, "")}
}

type checked struct {
	Type  string `json:"type"`
	Value []byte `json:"value"`
	answer
}

type event struct {
	Kind       string      `json:"kind"`
	Attributes [][2]string `json:"attributes"`
}

type ran struct {
	Type     string `json:"type"`
	Value    []byte `json:"value"`
	GasLimit uint64 `json:"gas_limit"`
	answer
	Gas     uint64             `json:"gas"`
	Events  []event            `json:"events,omitempty"`
	Changes map[string]*string `json:"changes,omitempty"`
}

type file struct {
	Height int64             `json:"height"`
	Time   int64             `json:"time"`
	State  map[string]string `json:"state"`
	Checks []checked         `json:"checks"`
	Runs   []ran             `json:"runs"`
}

const (
	editSudoers  = "/nibiru.sudo.v1.MsgEditSudoers"
	changeRoot   = "/nibiru.sudo.v1.MsgChangeRoot"
	updateRole   = "/nibiru.sudo.v1.MsgUpdateRoleMembers"
	editZeroGas  = "/nibiru.sudo.v1.MsgEditZeroGasActors"
	toggle       = "/nibiru.inflation.v1.MsgToggleInflation"
	editParams   = "/nibiru.inflation.v1.MsgEditInflationParams"
	hooks        = "edit_wasm_block_hooks_contract"
	one          = "1000000000000000000"
	enoughForRun = 10_000_000
)

type recorder struct {
	chain *testapp.HashChain
	out   file
}

func (r *recorder) dump(ctx sdk.Context) map[string]string {
	out := map[string]string{}
	for _, name := range []string{"sudo", "inflation", "wasm"} {
		it := ctx.KVStore(r.chain.App.GetKey(name)).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out[name+"/"+b64(it.Key())] = b64(it.Value())
		}
		check(it.Close())
	}
	return out
}

func (r *recorder) decode(url string, value []byte) (msg sdk.Msg, err error) {
	err = r.chain.App.InterfaceRegistry().UnpackAny(&codectypes.Any{TypeUrl: url, Value: value}, &msg)
	if err != nil {
		err = sdkerrors.ErrTxDecode.Wrap(err.Error())
	}
	return msg, err
}

// validate turns a panic into an error, as the node does for a transaction.
func validate(msg sdk.Msg) (err error) {
	defer func() {
		if e := recover(); e != nil {
			err = sdkerrors.ErrPanic.Wrapf("%v", e)
		}
	}()
	return msg.ValidateBasic()
}

func (r *recorder) check(url string, value []byte) {
	msg, err := r.decode(url, value)
	if err == nil {
		err = validate(msg)
	}
	r.out.Checks = append(r.out.Checks, checked{url, value, answerOf(err)})
}

func (r *recorder) run(url string, value []byte) { r.runWithGas(url, value, enoughForRun) }

// runWithGas runs the message on the recorded state, not after the others.
func (r *recorder) runWithGas(url string, value []byte, limit uint64) {
	msg := must(r.decode(url, value))
	ctx, _ := r.chain.Ctx().CacheContext()
	ctx = ctx.WithGasMeter(sdk.NewGasMeter(limit))
	row := ran{Type: url, Value: value, GasLimit: limit, Changes: map[string]*string{}}
	run, commit := ctx.CacheContext()
	func() {
		defer func() {
			if e := recover(); e != nil {
				if _, ok := e.(sdk.ErrorOutOfGas); !ok {
					panic(e)
				}
				row.answer = answerOf(sdkerrors.ErrOutOfGas)
			}
		}()
		res, err := r.chain.App.MsgServiceRouter().Handler(msg)(run, msg)
		row.answer = answerOf(err)
		if err != nil {
			return
		}
		commit()
		for _, e := range res.Events {
			out := event{Kind: e.Type}
			for _, a := range e.Attributes {
				out.Attributes = append(out.Attributes, [2]string{a.Key, a.Value})
			}
			row.Events = append(row.Events, out)
		}
	}()
	row.Gas = ctx.GasMeter().GasConsumed()
	after := r.dump(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()))
	for key, value := range after {
		if r.out.State[key] != value {
			row.Changes[key] = &value
		}
	}
	for key := range r.out.State {
		if _, ok := after[key]; !ok {
			row.Changes[key] = nil
		}
	}
	r.out.Runs = append(r.out.Runs, row)
}

func main() {
	r := recorder{chain: must(testapp.NewHashChain(4))}
	app, ctx := r.chain.App, r.chain.Ctx()
	root, member := r.chain.Addr(0).String(), r.chain.Addr(1).String()
	other, stranger := r.chain.Addr(2).String(), r.chain.Addr(3).String()
	app.SudoKeeper.Sudoers.Set(ctx, sudo.Sudoers{
		Root: root,
		Roles: []sudo.RoleMembers{
			{Role: sudo.RoleChainParams, Members: []string{member}},
			{Role: sudo.RoleTFOper, Members: []string{member, other}},
		},
	})
	if _, active := app.SudoKeeper.ContractAddr(ctx); !active {
		check(app.SudoKeeper.ActivateContract(ctx))
	}
	if _, active := app.InflationKeeper.ContractAddr(ctx); !active {
		check(app.InflationKeeper.ActivateContract(ctx))
	}
	r.out.Height, r.out.Time = ctx.BlockHeight(), ctx.BlockTime().UnixNano()
	r.out.State = r.dump(ctx)

	contract := sdk.AccAddress(make([]byte, 32)).String()
	hex := "0x" + strings.Repeat("0a", 20)
	sameAsHex := sdk.AccAddress([]byte(strings.Repeat("\x0a", 20))).String()
	r.checks(root, contract, hex, sameAsHex)

	for _, sender := range []string{root, strings.ToUpper(root), member, stranger} {
		r.run(editSudoers, m(f{1, hooks}, f{2, contract}, f{3, sender}))
		r.run(changeRoot, m(f{1, sender}, f{2, other}))
		r.run(updateRole, m(f{1, sender}, f{2, "tf_oper"}, f{3, stranger}))
		r.run(editZeroGas, m(f{1, m(f{1, other})}, f{2, sender}))
		r.run(toggle, m(f{1, sender}, f{2, 1}))
		r.run(editParams, m(f{1, sender}, f{5, "31"}))
	}
	r.run(editSudoers, m(f{1, hooks}, f{2, strings.ToUpper(contract)}, f{3, root}))
	r.run(editSudoers, m(f{1, hooks}, f{2, ""}, f{3, root}))
	r.run(changeRoot, m(f{1, root}, f{2, strings.ToUpper(other)}))
	r.run(updateRole, m(f{1, root}, f{2, "tf_oper"}))
	r.run(updateRole, m(f{1, root}, f{2, "tf_oper"}, f{4, member}, f{4, other}))
	r.run(updateRole, m(f{1, root}, f{2, "<new> & \"role\""}, f{3, hex}, f{3, stranger}, f{3, sameAsHex}))
	r.run(editZeroGas, m(f{2, root}))
	r.run(editZeroGas, m(f{1, m(f{1, other}, f{1, other}, f{2, hex}, f{2, contract}, f{3, hex}, f{3, hex[2:]})}, f{2, member}))
	r.run(toggle, m(f{1, root}))
	half, none := "500000000000000000", "0"
	r.run(editParams, m(f{1, root}))
	r.run(editParams, m(f{1, root}, f{4, m(f{1, half}, f{2, half}, f{3, none})}, f{5, "007"}, f{6, "11"}, f{7, "97"}))
	r.run(editParams, m(f{1, root}, f{3, one}, f{3, "-1"}, f{3, half}, f{3, none}, f{3, none}, f{3, "1"}))
	r.run(editParams, m(f{1, root}, f{3, one}, f{3, ""}, f{3, half}, f{3, none}, f{3, none}, f{3, "1"}))
	r.run(editParams, m(f{1, root}, f{4, m(f{1, "-" + half}, f{2, one}, f{3, half})}))
	for _, n := range []protowire.Number{5, 6, 7} {
		for _, number := range []string{"", "0", "-1", "18446744073709551616"} {
			r.run(editParams, m(f{1, root}, f{n, number}))
		}
	}
	// The gas ends in the contract, and before it.
	r.runWithGas(changeRoot, m(f{1, root}, f{2, other}), 15_000)
	r.runWithGas(toggle, m(f{1, root}, f{2, 1}), 7_000)
	r.runWithGas(changeRoot, m(f{1, root}, f{2, other}), 500)
	r.runWithGas(toggle, m(f{1, root}, f{2, 1}), 500)

	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	check(enc.Encode(r.out))
}

func (r *recorder) checks(acc, contract, hex, sameAsHex string) {
	empty := must(bech32.ConvertAndEncode("nibi", nil))
	long := must(bech32.ConvertAndEncode("nibi", make([]byte, 256)))
	accounts := []string{
		acc, "", " ", "x", strings.ToUpper(acc), contract, hex, hex[2:],
		strings.ToUpper(hex), hex[:41], acc[:len(acc)-1] + "q", empty, long,
		sdk.ValAddress(make([]byte, 20)).String(),
	}
	for _, a := range accounts {
		r.check(editSudoers, m(f{1, hooks}, f{2, contract}, f{3, a}))
		r.check(editSudoers, m(f{1, hooks}, f{2, a}, f{3, acc}))
		r.check(changeRoot, m(f{1, a}, f{2, acc}))
		r.check(changeRoot, m(f{1, acc}, f{2, a}))
		r.check(updateRole, m(f{1, a}, f{2, "tf_oper"}))
		r.check(updateRole, m(f{1, acc}, f{2, "tf_oper"}, f{3, a}))
		r.check(updateRole, m(f{1, acc}, f{2, "tf_oper"}, f{4, a}))
		r.check(updateRole, m(f{1, acc}, f{2, "tf_oper"}, f{3, acc}, f{3, hex}, f{4, a}))
		r.check(editZeroGas, m(f{2, a}))
		for _, n := range []protowire.Number{1, 2, 3} {
			r.check(editZeroGas, m(f{1, m(f{n, a})}, f{2, acc}))
		}
		r.check(toggle, m(f{1, a}, f{2, 1}))
		r.check(editParams, m(f{1, a}))
	}
	r.check(updateRole, m(f{1, acc}, f{2, "tf_oper"}, f{3, hex}, f{4, sameAsHex}))
	for _, action := range []string{"", "add_contracts", "remove_contracts", hooks, "x"} {
		r.check(editSudoers, m(f{1, action}, f{3, acc}))
		r.check(editSudoers, m(f{1, action}, f{2, contract}, f{3, acc}))
		r.check(editSudoers, m(f{1, action}, f{2, contract}, f{2, contract}, f{3, acc}))
	}
	for _, role := range []string{"", " ", "a", " a", "a ", "a b", "\u00a0a"} {
		r.check(updateRole, m(f{1, acc}, f{2, role}, f{3, acc}))
	}
	big := "9" + strings.Repeat("0", 90)
	decimals := []string{
		"", "0", one, "-1", "x", "0.5", "010", "+1", "1_000", big,
		"9" + strings.Repeat("0", 95), strings.Repeat("9", 78),
	}
	for _, a := range decimals {
		for i := 0; i < 3; i++ {
			s := []string{"0", "0", "0"}
			s[i] = a
			r.check(editParams, m(f{1, acc}, f{4, m(f{1, s[0]}, f{2, s[1]}, f{3, s[2]})}))
		}
		r.check(editParams, m(f{1, acc}, f{3, a}, f{3, "1"}, f{3, "1"}, f{3, "1"}, f{3, "1"}, f{3, "1"}))
		r.check(editParams, m(f{1, acc}, f{4, m(f{1, a}, f{2, "-" + a}, f{3, one})}))
	}
	r.check(editParams, m(f{1, acc}, f{3, "1"}))
	r.check(editParams, m(f{1, acc}, f{4, m()}))
	r.check(editParams, m(f{1, acc}, f{4, m(f{1, "x"}, f{2, one})}, f{3, "1"}))
	// The first two overflow before the third is added.
	large := "6" + strings.Repeat("0", 94)
	r.check(editParams, m(f{1, acc}, f{4, m(f{1, large}, f{2, large}, f{3, "-" + large})}))
	numbers := []string{
		"1", "0", "-1", "", "x", "007", "010", "09", "0x10", "+5", "1_000", " 1",
		"1.0", strings.Repeat("9", 77), strings.Repeat("9", 78),
	}
	for _, a := range numbers {
		for _, n := range []protowire.Number{5, 6, 7} {
			r.check(editParams, m(f{1, acc}, f{n, a}))
		}
	}
}
