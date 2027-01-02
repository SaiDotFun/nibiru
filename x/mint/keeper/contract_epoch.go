package keeper

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	sdkmath "cosmossdk.io/math"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// HostQuery retains mint_balance and unibi_supply for older bytecode at
// historical heights. The embedded contract only uses chain_params.
func (k Keeper) HostQuery(ctx sdk.Context, raw json.RawMessage) ([]byte, error) {
	if _, active := k.ContractAddr(ctx); !active {
		return wasmkeeper.NoCustomQuerier(ctx, raw)
	}
	var query struct {
		ChainParams *struct{ Sender string } `json:"chain_params"`
		MintBalance *struct{}                `json:"mint_balance"`
		Supply      *struct{}                `json:"unibi_supply"`
	}
	if err := json.Unmarshal(raw, &query); err != nil {
		return nil, err
	}
	switch {
	case query.ChainParams != nil:
		sender, err := sdk.AccAddressFromBech32(query.ChainParams.Sender)
		if err != nil {
			return nil, err
		}
		return json.Marshal(k.sudoKeeper.CheckPermissions(sender, ctx, sudo.RoleChainParams) == nil)
	case query.MintBalance != nil:
		return json.Marshal(k.bankKeeper.GetBalance(ctx, k.moduleAddr, appconst.DENOM_UNIBI).Amount)
	case query.Supply != nil:
		return json.Marshal(k.bankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount)
	default:
		return wasmkeeper.NoCustomQuerier(ctx, raw)
	}
}

// applyMintMessage fixes the source, denomination and destinations.
func (k Keeper) applyMintMessage(ctx sdk.Context, raw json.RawMessage) error {
	var operations map[string]json.RawMessage
	if err := json.Unmarshal(raw, &operations); err != nil {
		return err
	}
	if len(operations) != 1 {
		return wasmtypes.ErrUnknownMsg
	}
	for name, data := range operations {
		var op struct {
			Amount    sdkmath.Int       `json:"amount"`
			Epoch     uint64            `json:"epoch_number,string"`
			Provision sdkmath.LegacyDec `json:"provision"`
			Staking   sdkmath.Int       `json:"staking_rewards"`
			Community sdkmath.Int       `json:"community_pool"`
			Strategic sdkmath.Int       `json:"strategic_reserve"`
		}
		if err := json.Unmarshal(data, &op); err != nil {
			return err
		}
		if op.Amount.IsNil() || op.Amount.IsNegative() {
			return fmt.Errorf("invalid unibi amount")
		}
		coin := func(n sdkmath.Int) sdk.Coin { return sdk.NewCoin(appconst.DENOM_UNIBI, n) }
		minted := coin(op.Amount)
		coins := sdk.NewCoins(minted)
		switch name {
		case "mint_module":
			return k.bankKeeper.MintCoins(ctx, mint.ModuleName, coins)
		case "fund_staking":
			return k.bankKeeper.SendCoinsFromModuleToModule(ctx, mint.ModuleName, k.feeCollectorName, coins)
		case "fund_community":
			// Updating the native pool depends on its full balance. Charge it
			// separately while keeping the callback cache and events.
			ctx = ctx.WithGasMeter(sdk.NewInfiniteGasMeter())
			return k.distrKeeper.FundCommunityPool(ctx, coins, k.moduleAddr)
		case "fund_reserve":
			root, err := k.sudoKeeper.GetRootAddr(ctx)
			if err != nil {
				return err
			}
			return k.bankKeeper.SendCoinsFromModuleToAccount(ctx, mint.ModuleName, root, coins)
		case "inflation_event":
			if op.Provision.IsNil() || !op.Provision.IsPositive() {
				return fmt.Errorf("invalid provision")
			}
			for _, n := range []sdkmath.Int{op.Staking, op.Community, op.Strategic} {
				if n.IsNil() || n.IsNegative() {
					return fmt.Errorf("invalid allocation")
				}
			}
			staking, community, strategic := coin(op.Staking), coin(op.Community), coin(op.Strategic)
			if minted.IsPositive() {
				if err := ctx.EventManager().EmitTypedEvents(&mint.EventInflationDistribution{StakingRewards: staking, CommunityPool: community, StrategicReserve: strategic}); err != nil {
					return err
				}
			}
			emitInflationEvent(ctx, op.Epoch, op.Provision, minted)
			recordMintTelemetry(minted, staking, strategic, community)
			return nil
		}
	}
	return wasmtypes.ErrUnknownMsg
}

func (h Hooks) runContractEpoch(ctx sdk.Context, identifier string, number uint64) (uint64, error) {
	return h.K.runMintCallback(ctx, "after_epoch_end", map[string]string{
		"epoch_identifier": identifier, "epoch_number": strconv.FormatUint(number, 10),
	})
}

func (k Keeper) Harvest(ctx sdk.Context, epoch uint64, elapsed, duration time.Duration) (uint64, error) {
	return k.runMintCallback(ctx, "harvest", map[string]string{
		"epoch_number":   strconv.FormatUint(epoch, 10),
		"elapsed_nanos":  strconv.FormatInt(elapsed.Nanoseconds(), 10),
		"duration_nanos": strconv.FormatInt(duration.Nanoseconds(), 10),
	})
}

func (k Keeper) runMintCallback(ctx sdk.Context, operation string, fields map[string]string) (uint64, error) {
	msg, err := json.Marshal(map[string]map[string]string{operation: fields})
	if err != nil {
		return 0, err
	}
	return k.wasm.ExecuteXCallback(ctx, contractRole, ContractSender(), msg, contractGasLimit, k.applyMintMessage)
}
