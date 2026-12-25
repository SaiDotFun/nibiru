// Package slashing answers the native x/slashing and x/evidence calls with the
// x-slashing contract once a contract is registered for its role.
package slashing

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// Role is the system contract role that replaces both native modules.
const Role = "x/slashing"

// WasmKeeper is the part of the Wasm keeper the adapter calls.
type WasmKeeper interface {
	XContract(ctx sdk.Context, role string) (sdk.AccAddress, bool)
	Sudo(ctx sdk.Context, contract sdk.AccAddress, msg []byte) ([]byte, error)
	QuerySmart(ctx sdk.Context, contract sdk.AccAddress, req []byte) ([]byte, error)
}

// ContractExecutor runs a contract with a sender that the caller has checked.
type ContractExecutor interface {
	Execute(ctx sdk.Context, contract, sender sdk.AccAddress, msg []byte, coins sdk.Coins) ([]byte, error)
}

// Contract translates between the native modules and the x-slashing contract.
type Contract struct {
	wasm     WasmKeeper
	executor ContractExecutor
}

func NewContract(wasm WasmKeeper, executor ContractExecutor) Contract {
	return Contract{wasm, executor}
}

// address reads the role on a separate gas meter, so that transactions use the
// same gas as before while no contract is registered.
func (c Contract) address(ctx sdk.Context) (sdk.AccAddress, bool) {
	return c.wasm.XContract(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), Role)
}

// Active reports whether the contract has replaced the native modules.
func (c Contract) Active(ctx sdk.Context) bool {
	_, active := c.address(ctx)
	return active
}

type vote struct {
	Address []byte `json:"address"`
	Power   int64  `json:"power,string"`
	Signed  bool   `json:"signed"`
}

type equivocation struct {
	ConsensusAddress []byte      `json:"consensus_address"`
	Height           int64       `json:"height,string"`
	TimeNs           sdkmath.Int `json:"time_ns"`
	Power            int64       `json:"power,string"`
}

type evidenceMaxAge struct {
	Blocks     int64 `json:"blocks,string"`
	DurationNs int64 `json:"duration_ns,string"`
}

type beginBlock struct {
	Votes          []vote          `json:"votes"`
	Evidence       []equivocation  `json:"evidence"`
	EvidenceMaxAge *evidenceMaxAge `json:"evidence_max_age"`
}

// BeginBlock counts the last commit's votes and punishes misbehavior. Like the
// native modules, it panics on failure, because the block cannot continue.
func (c Contract) BeginBlock(ctx sdk.Context, req sdk.RequestBeginBlock) {
	if err := c.sudo(ctx, "begin_block", newBeginBlock(ctx, req)); err != nil {
		panic(fmt.Errorf("x-slashing begin block: %w", err))
	}
}

func newBeginBlock(ctx sdk.Context, req sdk.RequestBeginBlock) beginBlock {
	msg := beginBlock{Votes: []vote{}, Evidence: []equivocation{}}
	for _, info := range req.LastCommitInfo.GetVotes() {
		msg.Votes = append(msg.Votes, vote{
			Address: info.Validator.Address,
			Power:   info.Validator.Power,
			Signed: info.BlockIdFlag == tmproto.BlockIDFlagCommit ||
				info.BlockIdFlag == tmproto.BlockIDFlagNil,
		})
	}
	for _, item := range req.ByzantineValidators {
		switch item.Type {
		case abci.MisbehaviorType_DUPLICATE_VOTE, abci.MisbehaviorType_LIGHT_CLIENT_ATTACK:
			msg.Evidence = append(msg.Evidence, equivocation{
				ConsensusAddress: item.Validator.Address,
				Height:           item.Height,
				TimeNs:           toNanoseconds(item.Time),
				Power:            item.Validator.Power,
			})
		default:
			ctx.Logger().Error("ignored unknown evidence type", "type", item.Type)
		}
	}
	if params := ctx.ConsensusParams(); params != nil && params.Evidence != nil {
		msg.EvidenceMaxAge = &evidenceMaxAge{
			params.Evidence.MaxAgeNumBlocks, int64(params.Evidence.MaxAgeDuration),
		}
	}
	return msg
}

// StakingHooks passes on the one x-staking hook that affects slashing.
func (c Contract) StakingHooks(ctx sdk.Context, hooks []json.RawMessage) error {
	for _, hook := range hooks {
		var name struct {
			AfterValidatorBonded json.RawMessage `json:"after_validator_bonded"`
		}
		if err := json.Unmarshal(hook, &name); err != nil {
			return err
		}
		if name.AfterValidatorBonded == nil {
			continue
		}
		if err := c.sudo(ctx, "hook", hook); err != nil {
			return err
		}
	}
	return nil
}

// Settle stores the live offset and missed count of every validator the
// contract is counting, so its records equal the native genesis. Call it
// once on a contract restored from genesis, before checking it against the
// native records: the import height is the export height plus one.
func (c Contract) Settle(ctx sdk.Context) error {
	return c.sudo(ctx, "settle", struct{}{})
}

func (c Contract) sudo(ctx sdk.Context, name string, body any) error {
	return c.call(ctx, name, body, func(ctx sdk.Context, contract sdk.AccAddress, msg []byte) error {
		_, err := c.wasm.Sudo(ctx, contract, msg)
		return err
	})
}

func (c Contract) execute(ctx sdk.Context, sender sdk.AccAddress, name string, body any) error {
	return c.call(ctx, name, body, func(ctx sdk.Context, contract sdk.AccAddress, msg []byte) error {
		_, err := c.executor.Execute(ctx, contract, sender, msg, nil)
		return err
	})
}

func (c Contract) call(
	ctx sdk.Context, name string, body any,
	run func(sdk.Context, sdk.AccAddress, []byte) error,
) error {
	contract, active := c.address(ctx)
	if !active {
		return fmt.Errorf("no contract is registered for %s", Role)
	}
	msg, err := json.Marshal(map[string]any{name: body})
	if err != nil {
		return err
	}
	events := sdk.NewEventManager()
	if err := run(ctx.WithEventManager(events), contract, msg); err != nil {
		return err
	}
	ctx.EventManager().EmitEvents(nativeEvents(contract, events.Events()))
	return nil
}

// nativeEvents gives the contract's slash and liveness events the type and
// attributes the native modules use. It drops the events of the Wasm module
// about the calls themselves, and passes the others through unchanged.
func nativeEvents(contract sdk.AccAddress, events sdk.Events) sdk.Events {
	out := make(sdk.Events, 0, len(events))
	for _, event := range events {
		switch event.Type {
		case wasmtypes.EventTypeSudo, wasmtypes.EventTypeExecute, wasmtypes.EventTypeReply:
			continue
		}
		name := strings.TrimPrefix(event.Type, wasmtypes.CustomContractEventPrefix)
		emitter, found := event.GetAttribute(wasmtypes.AttributeKeyContractAddr)
		native := name == slashingtypes.EventTypeSlash || name == slashingtypes.EventTypeLiveness
		if name != event.Type && native && found && emitter.Value == contract.String() {
			renamed := sdk.NewEvent(name)
			for _, attribute := range event.Attributes {
				if attribute.Key != wasmtypes.AttributeKeyContractAddr {
					renamed.Attributes = append(renamed.Attributes, attribute)
				}
			}
			event = renamed
		}
		out = append(out, event)
	}
	return out
}

func (c Contract) query(ctx sdk.Context, name string, body, response any) error {
	contract, active := c.address(ctx)
	if !active {
		return fmt.Errorf("no contract is registered for %s", Role)
	}
	msg, err := json.Marshal(map[string]any{name: body})
	if err != nil {
		return err
	}
	data, err := c.wasm.QuerySmart(ctx, contract, msg)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, response)
}

// sentinels are the errors whose text the contract repeats.
var sentinels = []error{
	slashingtypes.ErrNoValidatorForAddress,
	slashingtypes.ErrValidatorJailed,
	slashingtypes.ErrValidatorNotJailed,
	slashingtypes.ErrMissingSelfDelegation,
	slashingtypes.ErrSelfDelegationTooLowToUnjail,
}

// nativeError restores the native code of a contract error.
func nativeError(err error) error {
	for _, sentinel := range sentinels {
		if err != nil && strings.Contains(err.Error(), sentinel.Error()) {
			return sdkioerrors.Wrap(sentinel, "x-slashing")
		}
	}
	return err
}

var second = big.NewInt(int64(time.Second))

// toNanoseconds and fromNanoseconds also cover the year 9999, the end of a
// double-sign jail, which does not fit an int64 of nanoseconds.
func toNanoseconds(t time.Time) sdkmath.Int {
	ns := new(big.Int).Mul(big.NewInt(t.Unix()), second)
	return sdkmath.NewIntFromBigInt(ns.Add(ns, big.NewInt(int64(t.Nanosecond()))))
}

func fromNanoseconds(ns sdkmath.Int) time.Time {
	seconds, rest := new(big.Int).DivMod(ns.BigInt(), second, new(big.Int))
	return time.Unix(seconds.Int64(), rest.Int64()).UTC()
}
