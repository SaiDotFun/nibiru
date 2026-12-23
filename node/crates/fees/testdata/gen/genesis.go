package main

import (
	"encoding/json"

	"github.com/holiman/uint256"

	kmultisig "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/multisig"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	auth "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// genesisVector exports the bank and auth state, adds accounts as genesis tools
// write them, and records what InitGenesis stores from that.
func genesisVector(chain *app.NibiruApp, ctx sdk.Context) map[string]any {
	key := func(name string) cryptotypes.PubKey { return secp256k1.GenPrivKeyFromSecret([]byte(name)).PubKey() }
	rich := sdk.AccAddress(key("rich").Address())
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 77), sdk.NewInt64Coin("tf/a", 5))
	if err := testapp.FundAccount(chain.BankKeeper, ctx, rich, coins); err != nil {
		panic(err)
	}
	chain.BankKeeper.AddWei(ctx, rich, uint256.NewInt(123))
	chain.BankKeeper.SetSendEnabled(ctx, "toff", false)
	chain.BankKeeper.SetSendEnabled(ctx, "ton", true)
	chain.BankKeeper.SetDenomMetaData(ctx, bank.Metadata{
		Description: "a token", Base: "tf/a", Display: "a", Name: "A", Symbol: "AAA", URI: "u", URIHash: "h",
		DenomUnits: []*bank.DenomUnit{{Denom: "tf/a"}, {Denom: "a", Exponent: 6, Aliases: []string{"aa"}}},
	})

	authState, bankState := chain.AccountKeeper.ExportGenesis(ctx), chain.BankKeeper.ExportGenesis(ctx)
	accounts, err := auth.UnpackAccounts(authState.Accounts)
	if err != nil {
		panic(err)
	}
	multi := kmultisig.NewLegacyAminoPubKey(1, []cryptotypes.PubKey{key("a"), key("b")})
	accounts = append(accounts,
		// Number 0 twice, and a gap before 90.
		auth.NewBaseAccount(sdk.AccAddress(key("x").Address()), key("x"), 0, 3),
		auth.NewBaseAccount(sdk.AccAddress(multi.Address()), multi, 0, 0),
		auth.NewBaseAccount(sdk.AccAddress(key("y").Address()), nil, 90, 0),
	)
	packed, err := auth.PackAccounts(accounts)
	if err != nil {
		panic(err)
	}
	authState.Accounts = packed
	cdc := chain.AppCodec()
	authJSON, bankJSON := cdc.MustMarshalJSON(authState), cdc.MustMarshalJSON(bankState)

	for _, name := range stores {
		store := ctx.KVStore(storeKey(chain, name))
		var keys [][]byte
		it := store.Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			keys = append(keys, it.Key())
		}
		_ = it.Close()
		for _, k := range keys {
			store.Delete(k)
		}
	}
	var authIn auth.GenesisState
	var bankIn bank.GenesisState
	cdc.MustUnmarshalJSON(authJSON, &authIn)
	cdc.MustUnmarshalJSON(bankJSON, &bankIn)
	chain.AccountKeeper.InitGenesis(ctx, authIn)
	chain.BankKeeper.InitGenesis(ctx, &bankIn)
	return map[string]any{
		"auth": json.RawMessage(authJSON), "bank": json.RawMessage(bankJSON), "records": dump(chain, ctx),
	}
}
