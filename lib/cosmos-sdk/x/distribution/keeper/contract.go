package keeper

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

// ContractRole is the x/wasm role of the x-distribution contract. Once an
// instance is registered it owns the module's state, and this keeper passes
// messages, block hooks and queries to it.
const ContractRole = "x/distribution"

// WasmKeeper is the part of the x/wasm keeper that reaches the contract. An
// interface avoids an import cycle with the tests of x/wasm/keeper.
type WasmKeeper interface {
	XContract(ctx sdk.Context, role string) (sdk.AccAddress, bool)
	Sudo(ctx sdk.Context, contract sdk.AccAddress, msg []byte) ([]byte, error)
	QuerySmart(ctx sdk.Context, contract sdk.AccAddress, req []byte) ([]byte, error)
	QueryRaw(ctx sdk.Context, contract sdk.AccAddress, key []byte) []byte
	IterateContractState(ctx sdk.Context, contract sdk.AccAddress, cb func(key, value []byte) bool)
}

// WasmExecutor runs a contract on behalf of an account that has signed.
type WasmExecutor interface {
	Execute(ctx sdk.Context, contract, caller sdk.AccAddress, msg []byte, coins sdk.Coins) ([]byte, error)
}

// binding is shared by every copy of the keeper, because the Wasm keeper is
// built after the copies are handed out.
type binding struct {
	wasm WasmKeeper
	exec WasmExecutor
}

// BindWasm connects the keeper to the contract host. Nothing changes until an
// upgrade registers an instance for [ContractRole].
func (k Keeper) BindWasm(wasm WasmKeeper, exec WasmExecutor) {
	*k.contract = binding{wasm, exec}
}

type obj = map[string]any

// contractAddr returns the active contract. The lookup charges no gas, so
// transactions cost the same as before until activation.
func (k Keeper) contractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	if k.contract.wasm == nil {
		return nil, false
	}
	return k.contract.wasm.XContract(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), ContractRole)
}

// callContract runs one contract call and emits the module's own events. A nil
// sender means a host call.
func (k Keeper) callContract(ctx sdk.Context, addr, sender sdk.AccAddress, msg obj) ([]byte, error) {
	bz, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	cache, commit := ctx.CacheContext()
	cache = cache.WithEventManager(sdk.NewEventManager())
	var data []byte
	if sender == nil {
		data, err = k.contract.wasm.Sudo(cache, addr, bz)
	} else {
		data, err = k.contract.exec.Execute(cache, addr, sender, bz, nil)
	}
	if err != nil {
		return nil, moduleError(err)
	}
	commit()
	ctx.EventManager().EmitEvents(moduleEvents(cache.EventManager().Events()))
	return data, nil
}

// contractWithdraw returns the coins that a withdrawal paid.
func (k Keeper) contractWithdraw(ctx sdk.Context, addr, sender sdk.AccAddress, msg obj) (coins sdk.Coins, err error) {
	data, err := k.callContract(ctx, addr, sender, msg)
	switch err {
	case nil:
	// A withdrawal has always reported these two under other codes.
	case types.ErrNoValidatorExists:
		return nil, types.ErrNoValidatorDistInfo
	case types.ErrNoDelegationExists:
		return nil, types.ErrEmptyDelegationDistInfo
	default:
		return nil, err
	}
	return coins, json.Unmarshal(data, &coins)
}

func (k Keeper) queryContract(ctx sdk.Context, addr sdk.AccAddress, msg obj, res any) error {
	bz, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if bz, err = k.contract.wasm.QuerySmart(ctx, addr, bz); err != nil {
		return moduleError(err)
	}
	return json.Unmarshal(bz, res)
}

// moduleError restores the registered error that the contract reports as text,
// so clients keep the same codespace and code.
func moduleError(err error) error {
	for _, known := range []*sdkerrors.Error{
		types.ErrEmptyDelegationDistInfo, types.ErrNoValidatorDistInfo, types.ErrNoValidatorCommission,
		types.ErrSetWithdrawAddrDisabled, types.ErrBadDistribution, types.ErrNoValidatorExists,
		types.ErrNoDelegationExists,
	} {
		if strings.Contains(err.Error(), known.Error()) {
			return known
		}
	}
	return err
}

// moduleEvents restores the events of the Go module: bank transfers first, then
// the module's events without the Wasm prefix and contract address.
func moduleEvents(events sdk.Events) (out sdk.Events) {
	var own sdk.Events
	for i, e := range events {
		name, custom := strings.CutPrefix(e.Type, "wasm-")
		switch {
		case custom:
			restored := sdk.NewEvent(name)
			// The host rejects empty values, so the contract omits the amount
			// of an event without coins.
			hasAmount := name == types.EventTypeSetWithdrawAddress
			for _, a := range e.Attributes {
				hasAmount = hasAmount || a.Key == sdk.AttributeKeyAmount
			}
			if !hasAmount {
				restored = restored.AppendAttributes(sdk.NewAttribute(sdk.AttributeKeyAmount, ""))
			}
			for _, a := range e.Attributes {
				if a.Key != "_contract_address" {
					restored = restored.AppendAttributes(sdk.NewAttribute(a.Key, a.Value))
				}
			}
			own = append(own, restored)
		case e.Type == "wasm", e.Type == "execute", e.Type == "sudo", e.Type == "reply":
		default:
			out = append(out, e)
			if sender, ok := sendEnd(events, i); ok {
				out = append(out, sdk.NewEvent(sdk.EventTypeMessage, sdk.NewAttribute(banktypes.AttributeKeySender, sender)))
			}
		}
	}
	return append(out, own...)
}

// sendEnd reports whether events[i] ends a bank send, and its sender. Bank
// emits transfer, then wei_change when unibi moves, then a message event
// naming the sender; Wasm drops that message event from a contract's sends.
func sendEnd(events sdk.Events, i int) (string, bool) {
	if events[i].Type == banktypes.EventTypeWeiChange && i > 0 {
		i--
	} else if i+1 < len(events) && events[i+1].Type == banktypes.EventTypeWeiChange {
		return "", false
	}
	if events[i].Type != banktypes.EventTypeTransfer {
		return "", false
	}
	for _, a := range events[i].Attributes {
		if a.Key == banktypes.AttributeKeySender {
			return a.Value, true
		}
	}
	return "", false
}

// contractAllocate hands the block's fees, already moved to the distribution
// account, to the contract.
func (k Keeper) contractAllocate(ctx sdk.Context, addr sdk.AccAddress, fees sdk.Coins, votes []abci.VoteInfo) error {
	list := make([]obj, len(votes))
	for i, vote := range votes {
		list[i] = obj{"validator": sdk.ConsAddress(vote.Validator.Address).String(), "power": vote.Validator.Power}
	}
	_, err := k.callContract(ctx, addr, nil, obj{"begin_block": obj{"fees": fees, "votes": list}})
	return err
}

// RunContractHook passes one hook of the x-staking contract on unchanged.
func (k Keeper) RunContractHook(ctx sdk.Context, hook json.RawMessage) error {
	return k.RunContractHooks(ctx, []json.RawMessage{hook})
}

// RunContractHooks passes several hooks on in one contract call. Give it all
// hooks of one staking call in their order, before staking's own bank effects,
// because the rewards that a hook pays may fund the delegation.
func (k Keeper) RunContractHooks(ctx sdk.Context, hooks []json.RawMessage) error {
	addr, active := k.contractAddr(ctx)
	if !active {
		return fmt.Errorf("no contract registered for %s", ContractRole)
	}
	_, err := k.callContract(ctx, addr, nil, obj{"hooks": obj{"hooks": hooks}})
	return err
}

// ensureNative refuses hooks of the Go staking keeper once the contract owns
// the rewards. Staking and distribution must switch in the same upgrade.
func (k Keeper) ensureNative(ctx sdk.Context) error {
	if _, active := k.contractAddr(ctx); active {
		return fmt.Errorf("x/distribution state belongs to its contract")
	}
	return nil
}

// HostQuery answers the contract's custom queries.
func (k Keeper) HostQuery(ctx sdk.Context, request json.RawMessage) ([]byte, error) {
	var query struct {
		XContract *struct {
			Role string `json:"role"`
		} `json:"x_contract"`
		BlockedAddr *struct {
			Address string `json:"address"`
		} `json:"blocked_addr"`
	}
	if err := json.Unmarshal(request, &query); err != nil {
		return nil, err
	}
	switch {
	case query.XContract != nil:
		if addr, ok := k.contract.wasm.XContract(ctx, query.XContract.Role); ok {
			return json.Marshal(addr.String())
		}
		return []byte("null"), nil
	case query.BlockedAddr != nil:
		addr, err := sdk.AccAddressFromBech32(query.BlockedAddr.Address)
		if err != nil {
			return nil, err
		}
		return json.Marshal(k.bankKeeper.BlockedAddr(addr))
	}
	return nil, sdkerrors.ErrUnknownRequest.Wrap("x-distribution query")
}

// The contract's storage records. The layout is in x-distribution's state.rs.
type (
	contractParams struct {
		CommunityTax        sdk.Dec `json:"community_tax"`
		WithdrawAddrEnabled bool    `json:"withdraw_addr_enabled"`
	}
	contractValidator struct {
		Period      uint64       `json:"period"`
		Current     sdk.DecCoins `json:"current"`
		Commission  sdk.DecCoins `json:"commission"`
		Outstanding sdk.DecCoins `json:"outstanding"`
	}
	contractHistorical struct {
		Ratio      sdk.DecCoins `json:"ratio"`
		References uint32       `json:"references"`
	}
	contractStart struct {
		PreviousPeriod uint64  `json:"previous_period"`
		Stake          sdk.Dec `json:"stake"`
		Height         uint64  `json:"height"`
	}
)

// readContract decodes one raw record and reports whether it exists.
func (k Keeper) readContract(ctx sdk.Context, addr sdk.AccAddress, key []byte, value any) bool {
	bz := k.contract.wasm.QueryRaw(ctx, addr, key)
	if bz == nil {
		return false
	}
	mustDecode(key, bz, value)
	return true
}

func mustDecode(key, bz []byte, value any) {
	if err := json.Unmarshal(bz, value); err != nil {
		panic(fmt.Errorf("decode x-distribution record %q: %w", key, err))
	}
}

// mapKey is the storage key of a contract map with one-letter name and a
// single key part.
func mapKey(name byte, part []byte) []byte {
	return append([]byte{0, 1, name}, part...)
}

func (k Keeper) contractValidator(ctx sdk.Context, addr sdk.AccAddress, val sdk.ValAddress) (v contractValidator) {
	k.readContract(ctx, addr, mapKey('v', val), &v)
	return v
}

func (k Keeper) contractParams(ctx sdk.Context, addr sdk.AccAddress) types.Params {
	var p contractParams
	k.readContract(ctx, addr, []byte("params"), &p)
	return types.Params{
		CommunityTax: p.CommunityTax, WithdrawAddrEnabled: p.WithdrawAddrEnabled,
		BaseProposerReward: sdk.ZeroDec(), BonusProposerReward: sdk.ZeroDec(),
	}
}

// contractRewards returns what a delegation would be paid now.
func (k Keeper) contractRewards(ctx sdk.Context, addr sdk.AccAddress, val stakingtypes.ValidatorI, del stakingtypes.DelegationI) (sdk.DecCoins, error) {
	var rewards sdk.DecCoins
	err := k.queryContract(ctx, addr, obj{"delegation_rewards": obj{
		"delegator": del.GetDelegatorAddr().String(), "validator": val.GetOperator().String(),
	}}, &rewards)
	return rewards, err
}

// contractSlashes calls handler for a validator's slashes in height order.
func (k Keeper) contractSlashes(ctx sdk.Context, addr sdk.AccAddress, val sdk.ValAddress, handler func(height uint64, event types.ValidatorSlashEvent)) error {
	var after *[2]uint64
	for {
		var page []struct {
			Height   uint64  `json:"height"`
			Period   uint64  `json:"period"`
			Fraction sdk.Dec `json:"fraction"`
		}
		if err := k.queryContract(ctx, addr, obj{"validator_slashes": obj{
			"validator": val.String(), "start_after": after,
		}}, &page); err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		for _, s := range page {
			handler(s.Height, types.NewValidatorSlashEvent(s.Period, s.Fraction))
			after = &[2]uint64{s.Height, s.Period}
		}
	}
}

// exportContract writes the contract's state in the module's genesis format.
// Importing it rebuilds the native records, so activation code can compare
// them with the contract restored by the Wasm genesis.
func (k Keeper) exportContract(ctx sdk.Context, addr sdk.AccAddress) *types.GenesisState {
	gs := types.NewGenesisState(
		k.GetParams(ctx), k.GetFeePool(ctx), []types.DelegatorWithdrawInfo{}, nil,
		[]types.ValidatorOutstandingRewardsRecord{}, []types.ValidatorAccumulatedCommissionRecord{},
		[]types.ValidatorHistoricalRewardsRecord{}, []types.ValidatorCurrentRewardsRecord{},
		[]types.DelegatorStartingInfoRecord{}, []types.ValidatorSlashEventRecord{},
	)
	k.contract.wasm.IterateContractState(ctx, addr, func(key, value []byte) bool {
		if len(key) < 4 || key[0] != 0 || key[1] != 1 {
			return false // params, pool and config are single records
		}
		name, rest := key[2], key[3:]
		// next cuts a length-prefixed key part. The last part has no length.
		next := func() (part []byte) {
			n := 2 + int(binary.BigEndian.Uint16(rest))
			part, rest = rest[2:n], rest[n:]
			return part
		}
		switch name {
		case 'w':
			var to sdk.AccAddress // bech32
			mustDecode(key, value, &to)
			gs.DelegatorWithdrawInfos = append(gs.DelegatorWithdrawInfos, types.DelegatorWithdrawInfo{
				DelegatorAddress: sdk.AccAddress(rest).String(), WithdrawAddress: to.String(),
			})
		case 'v':
			var v contractValidator
			mustDecode(key, value, &v)
			val := sdk.ValAddress(rest).String()
			gs.OutstandingRewards = append(gs.OutstandingRewards, types.ValidatorOutstandingRewardsRecord{
				ValidatorAddress: val, OutstandingRewards: v.Outstanding,
			})
			gs.ValidatorAccumulatedCommissions = append(gs.ValidatorAccumulatedCommissions, types.ValidatorAccumulatedCommissionRecord{
				ValidatorAddress: val, Accumulated: types.ValidatorAccumulatedCommission{Commission: v.Commission},
			})
			gs.ValidatorCurrentRewards = append(gs.ValidatorCurrentRewards, types.ValidatorCurrentRewardsRecord{
				ValidatorAddress: val, Rewards: types.NewValidatorCurrentRewards(v.Current, v.Period),
			})
		case 'h':
			var h contractHistorical
			mustDecode(key, value, &h)
			val := sdk.ValAddress(next()).String()
			gs.ValidatorHistoricalRewards = append(gs.ValidatorHistoricalRewards, types.ValidatorHistoricalRewardsRecord{
				ValidatorAddress: val, Period: binary.BigEndian.Uint64(rest),
				Rewards: types.NewValidatorHistoricalRewards(h.Ratio, h.References),
			})
		case 'd':
			var d contractStart
			mustDecode(key, value, &d)
			val := sdk.ValAddress(next()).String()
			gs.DelegatorStartingInfos = append(gs.DelegatorStartingInfos, types.DelegatorStartingInfoRecord{
				ValidatorAddress: val, DelegatorAddress: sdk.AccAddress(rest).String(),
				StartingInfo: types.NewDelegatorStartingInfo(d.PreviousPeriod, d.Stake, d.Height),
			})
		case 's':
			var fraction sdk.Dec
			mustDecode(key, value, &fraction)
			val := sdk.ValAddress(next()).String()
			height, period := binary.BigEndian.Uint64(next()), binary.BigEndian.Uint64(rest)
			gs.ValidatorSlashEvents = append(gs.ValidatorSlashEvents, types.ValidatorSlashEventRecord{
				ValidatorAddress: val, Height: height, Period: period,
				ValidatorSlashEvent: types.NewValidatorSlashEvent(period, fraction),
			})
		}
		return false
	})
	return gs
}
