package types

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// coinTotals sums coins by denom. Adding to it costs only the coins added, where
// Coins.Add rebuilds the whole running total.
type coinTotals map[string]sdk.Int

func (t coinTotals) add(coins sdk.Coins) {
	for _, c := range coins {
		if total, ok := t[c.Denom]; ok {
			t[c.Denom] = total.Add(c.Amount)
		} else {
			t[c.Denom] = c.Amount
		}
	}
}

func (t coinTotals) coins() sdk.Coins {
	coins := make(sdk.Coins, 0, len(t))
	for denom, amount := range t { //#nosec G705 -- sorted below
		coins = append(coins, sdk.Coin{Denom: denom, Amount: amount})
	}
	return coins.Sort()
}
