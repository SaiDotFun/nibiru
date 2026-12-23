package keeper

import (
	"fmt"
	"time"

	"github.com/NibiruChain/nibiru/v2/x/collections"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/x/epochs"
)

// GetEpochInfo returns epoch info by identifier.
func (k Keeper) GetEpochInfo(ctx sdk.Context, identifier string) (epoch epochs.EpochInfo, err error) {
	if _, active := k.ContractAddr(ctx); active {
		for _, epoch := range k.AllEpochInfos(ctx) {
			if epoch.Identifier == identifier {
				return epoch, nil
			}
		}
		return epoch, fmt.Errorf("epoch with identifier %s not found", identifier)
	}
	epoch, err = k.Epochs.Get(ctx, identifier)
	if err != nil {
		err = fmt.Errorf("epoch with identifier %s not found", identifier)
		return
	}

	return
}

// EpochExists checks if the epoch exists
func (k Keeper) EpochExists(ctx sdk.Context, identifier string) bool {
	_, err := k.GetEpochInfo(ctx, identifier)
	return err == nil
}

// AddEpochInfo adds a new epoch info. Will return an error if the epoch fails validation,
// or re-uses an existing identifier.
// This method also sets the start time if left unset, and sets the epoch start height.
func (k Keeper) AddEpochInfo(ctx sdk.Context, epoch epochs.EpochInfo) error {
	if err := epoch.Validate(); err != nil {
		return err
	}

	if k.EpochExists(ctx, epoch.Identifier) {
		return fmt.Errorf("epoch with identifier %s already exists", epoch.Identifier)
	}

	// Initialize empty and default epoch values
	if epoch.StartTime.Equal(time.Time{}) {
		epoch.StartTime = ctx.BlockTime()
	}

	epoch.CurrentEpochStartHeight = ctx.BlockHeight()

	k.Epochs.Insert(ctx, epoch.Identifier, epoch)

	return nil
}

// DeleteEpochInfo delete epoch info.
func (k Keeper) DeleteEpochInfo(ctx sdk.Context, identifier string) (err error) {
	err = k.Epochs.Delete(ctx, identifier)
	return
}

// IterateEpochInfo iterate through epochs.
func (k Keeper) IterateEpochInfo(
	ctx sdk.Context,
	fn func(index int64, epochInfo epochs.EpochInfo) (stop bool),
) {
	iterate := k.Epochs.Iterate(ctx, &collections.Range[string]{})
	i := int64(0)

	defer iterate.Close()
	for ; iterate.Valid(); iterate.Next() {
		epoch := iterate.Value()
		stop := fn(i, epoch)

		if stop {
			break
		}
		i++
	}
}

// AllEpochInfos returns every schedule in identifier order, from the contract
// once it is active.
func (k Keeper) AllEpochInfos(ctx sdk.Context) []epochs.EpochInfo {
	if addr, active := k.ContractAddr(ctx); active {
		infos, err := k.contractEpochs(ctx, addr)
		if err != nil {
			panic(err)
		}
		return infos
	}
	var infos []epochs.EpochInfo
	k.IterateEpochInfo(ctx, func(index int64, epochInfo epochs.EpochInfo) (stop bool) {
		infos = append(infos, epochInfo)
		return false
	})
	return infos
}
