package keeper

import (
	"encoding/json"
	"fmt"

	sdkmath "cosmossdk.io/math"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

type epochAllocation struct {
	Provision sdkmath.LegacyDec `json:"provision"`
	Amount    sdkmath.Int       `json:"amount"`
	Staking   sdkmath.Int       `json:"staking_rewards"`
	Community sdkmath.Int       `json:"community_pool"`
}

type completeEpoch struct {
	Identifier string `json:"epoch_identifier"`
	Number     uint64 `json:"epoch_number,string"`
	Allocated  bool   `json:"allocation_succeeded"`
}

type completedEpoch struct {
	Number    uint64            `json:"epoch_number,string"`
	Provision sdkmath.LegacyDec `json:"provision"`
	Amount    sdkmath.Int       `json:"amount"`
}

func (h Hooks) runContractEpoch(ctx sdk.Context, addr sdk.AccAddress, identifier string, number uint64) error {
	request, err := json.Marshal(map[string]map[string]string{
		"plan_epoch": {"epoch_identifier": identifier},
	})
	if err != nil {
		return err
	}
	var plan json.RawMessage
	if err := h.K.queryContractBounded(ctx, addr, request, &plan); err != nil {
		return err
	}

	completion := completeEpoch{Identifier: identifier, Number: number}
	cache, write := ctx.CacheContext()
	switch string(plan) {
	case `"ignore"`, `"no_provision"`:
		return nil
	case `"count_skipped"`:
		if _, err := h.K.completeContractEpoch(cache, addr, completion); err != nil {
			return err
		}
		write()
		return nil
	}

	var response struct {
		Allocate *epochAllocation `json:"allocate"`
	}
	if err := json.Unmarshal(plan, &response); err != nil {
		return err
	}
	value := response.Allocate
	if value == nil || value.Provision.IsNil() || !value.Provision.IsPositive() ||
		value.Amount.IsNil() || value.Amount.IsNegative() ||
		value.Staking.IsNil() || value.Staking.IsNegative() ||
		value.Community.IsNil() || value.Community.IsNegative() {
		return fmt.Errorf("invalid allocation plan from x/mint contract")
	}

	denom := appconst.DENOM_UNIBI
	minted := sdk.NewCoin(denom, value.Amount)
	staking := sdk.NewCoin(denom, value.Staking)
	community := sdk.NewCoin(denom, value.Community)
	strategic := sdk.NewCoin(denom, sdkmath.ZeroInt())
	if minted.IsPositive() {
		if err := h.K.MintCoins(cache, minted); err != nil {
			write()
			return err
		}
		staking, strategic, community, err = h.K.allocateMintedCoins(cache, staking, community)
		if err != nil {
			// Earlier native writes survive a later allocation failure.
			write()
			return err
		}
	}

	completion.Allocated = true
	data, err := h.K.completeContractEpoch(cache, addr, completion)
	if err != nil {
		return err
	}
	var result completedEpoch
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if result.Provision.IsNil() || !result.Provision.Equal(value.Provision) ||
		result.Amount.IsNil() || !result.Amount.Equal(value.Amount) {
		return fmt.Errorf("x/mint completion differs from allocation plan")
	}

	emitInflationEvent(cache, result.Number, result.Provision, minted)
	write()
	recordMintTelemetry(minted, staking, strategic, community)
	return nil
}

// The block gas meter is infinite. Use a finite limit for the internal execution.
func (k Keeper) completeContractEpoch(ctx sdk.Context, addr sdk.AccAddress, completion completeEpoch) (data []byte, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if _, ok := recovered.(sdk.ErrorOutOfGas); !ok {
				panic(recovered)
			}
			err = fmt.Errorf("x/mint epoch completion exceeded gas limit %d", contractGasLimit)
		}
	}()
	return k.executeContract(
		ctx.WithGasMeter(sdk.NewGasMeter(contractGasLimit)),
		addr,
		map[string]completeEpoch{"complete_epoch": completion},
	)
}
