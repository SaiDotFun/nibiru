package keeper

import (
	"context"

	"github.com/NibiruChain/nibiru/v2/x/sudo"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"

	"github.com/NibiruChain/nibiru/v2/x/nutil"

	"github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
)

var _ types.MsgServer = (*Keeper)(nil)

var errNilMsg error = nutil.ErrNilGrpcMsg

func (k Keeper) CreateDenom(
	goCtx context.Context, txMsg *types.MsgCreateDenom,
) (resp *types.MsgCreateDenomResponse, err error) {
	if txMsg == nil {
		return resp, errNilMsg
	}
	if err := txMsg.ValidateBasic(); err != nil {
		return resp, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, active := k.ContractAddr(ctx); active {
		sender, err := k.executeContract(ctx, txMsg.Sender, "create_denom", map[string]any{"subdenom": txMsg.Subdenom})
		if err != nil {
			return resp, err
		}
		denom := types.TFDenom{Creator: sender.String(), Subdenom: txMsg.Subdenom}.Denom().String()
		return &types.MsgCreateDenomResponse{NewTokenDenom: denom}, ctx.EventManager().EmitTypedEvent(
			&types.EventCreateDenom{Denom: denom, Creator: sender.String()},
		)
	}
	if err := k.checkCreateDenomPermission(ctx, txMsg.Sender); err != nil {
		return resp, err
	}

	denom := types.TFDenom{
		Creator:  txMsg.Sender,
		Subdenom: txMsg.Subdenom,
	}
	err = k.Store.InsertDenom(ctx, denom)
	if err != nil {
		return resp, err
	}

	return &types.MsgCreateDenomResponse{
		NewTokenDenom: denom.Denom().String(),
	}, err
}

func (k Keeper) checkCreateDenomPermission(ctx sdk.Context, sender string) error {
	if sender == k.authority {
		return nil
	}

	senderAddr, err := sdk.AccAddressFromBech32(sender)
	if err != nil {
		return err
	}
	if err := k.sudoKeeper.CheckPermissions(senderAddr, ctx, sudo.RoleTFOper); err == nil {
		return nil
	}

	return govtypes.ErrInvalidSigner.Wrapf(
		"invalid signing authority, expected governance account %s or x/sudo root/tf_oper member. Sender was %s",
		k.authority, sender,
	)
}

func (k Keeper) ChangeAdmin(
	goCtx context.Context, txMsg *types.MsgChangeAdmin,
) (resp *types.MsgChangeAdminResponse, err error) {
	if txMsg == nil {
		return resp, errNilMsg
	}
	if err := txMsg.ValidateBasic(); err != nil {
		return resp, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)
	admin, err := k.admin(ctx, txMsg.Denom)
	if err != nil {
		return resp, types.ErrGetAdmin.Wrap(err.Error())
	}
	if txMsg.Sender != admin {
		return resp, types.ErrInvalidSender.Wrapf(
			"only the current admin can set a new admin: current admin (%s), sender (%s)",
			admin, txMsg.Sender,
		)
	}

	if _, active := k.ContractAddr(ctx); active {
		if _, err := k.executeContract(ctx, txMsg.Sender, "change_admin", map[string]any{
			"denom": txMsg.Denom, "new_admin": txMsg.NewAdmin,
		}); err != nil {
			return resp, err
		}
	} else {
		k.Store.denomAdmins.Insert(ctx, txMsg.Denom, types.DenomAuthorityMetadata{Admin: txMsg.NewAdmin})
	}

	return &types.MsgChangeAdminResponse{}, ctx.EventManager().EmitTypedEvent(
		&types.EventChangeAdmin{
			Denom:    txMsg.Denom,
			OldAdmin: txMsg.Sender,
			NewAdmin: txMsg.NewAdmin,
		})
}

// UpdateModuleParams: Message handler for the abci.Msg: MsgUpdateModuleParams
func (k Keeper) UpdateModuleParams(
	goCtx context.Context, txMsg *types.MsgUpdateModuleParams,
) (resp *types.MsgUpdateModuleParamsResponse, err error) {
	if txMsg == nil {
		return resp, errNilMsg
	}
	if err := txMsg.ValidateBasic(); err != nil {
		return resp, err
	}

	if k.authority != txMsg.Authority {
		return nil, govtypes.ErrInvalidSigner.Wrapf("invalid authority; expected %s, got %s", k.authority, txMsg.Authority)
	}

	if err := txMsg.Params.Validate(); err != nil {
		return resp, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, active := k.ContractAddr(ctx); active {
		_, err := k.executeContract(ctx, txMsg.Authority, "update_params", map[string]any{
			"params": contractParams(txMsg.Params),
		})
		return &types.MsgUpdateModuleParamsResponse{}, err
	}
	k.Store.ModuleParams.Set(ctx, txMsg.Params)
	return &types.MsgUpdateModuleParamsResponse{}, err
}

// Mint: Message handler for the abci.Msg: MsgMint
func (k Keeper) Mint(
	goCtx context.Context, txMsg *types.MsgMint,
) (resp *types.MsgMintResponse, err error) {
	if txMsg == nil {
		return resp, errNilMsg
	}
	if err := txMsg.ValidateBasic(); err != nil {
		return resp, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)

	if txMsg.MintTo == "" {
		txMsg.MintTo = txMsg.Sender
	}

	if err := k.requireAdmin(ctx, txMsg.Coin.Denom, txMsg.Sender); err != nil {
		return resp, err
	}
	if _, active := k.ContractAddr(ctx); active {
		if _, err := k.executeContract(ctx, txMsg.Sender, "mint", map[string]any{
			"denom": txMsg.Coin.Denom, "amount": txMsg.Coin.Amount, "mint_to": txMsg.MintTo,
		}); err != nil {
			return resp, err
		}
	} else if err := k.mint(ctx, txMsg.Coin, txMsg.MintTo); err != nil {
		return resp, err
	}

	return &types.MsgMintResponse{
		MintTo: txMsg.MintTo,
	}, ctx.EventManager().EmitTypedEvent(
		&types.EventMint{
			Coin:   txMsg.Coin,
			ToAddr: txMsg.MintTo,
			Caller: txMsg.Sender,
		},
	)
}

func (k Keeper) mint(
	ctx sdk.Context, coin sdk.Coin, mintTo string,
) error {
	if err := types.DenomStr(coin.Denom).Validate(); err != nil {
		return err
	}

	mintToAddr, err := sdk.AccAddressFromBech32(mintTo)
	if err != nil {
		return err
	}

	if k.isConfiguredModuleAccount(mintToAddr) {
		return types.ErrBlockedAddress.Wrapf(
			"failed to mint to module account %s", mintToAddr)
	}

	if k.bankKeeper.BlockedAddr(mintToAddr) {
		return types.ErrBlockedAddress.Wrapf(
			"failed to mint to %s", mintToAddr)
	}

	coins := sdk.NewCoins(coin)
	if err := k.bankKeeper.MintCoins(ctx, types.ModuleName, coins); err != nil {
		return err
	}

	return k.bankKeeper.SendCoinsFromModuleToAccount(
		ctx, types.ModuleName, mintToAddr, coins,
	)
}

// Burn: Message handler for the abci.Msg: MsgBurn
func (k Keeper) Burn(
	goCtx context.Context, txMsg *types.MsgBurn,
) (resp *types.MsgBurnResponse, err error) {
	if txMsg == nil {
		return resp, errNilMsg
	}
	if err := txMsg.ValidateBasic(); err != nil {
		return resp, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)

	if txMsg.BurnFrom == "" {
		txMsg.BurnFrom = txMsg.Sender
	}

	if err := k.requireAdmin(ctx, txMsg.Coin.Denom, txMsg.Sender); err != nil {
		return resp, err
	}
	from, err := k.burnSource(txMsg.Coin.Denom, txMsg.BurnFrom)
	if err != nil {
		return resp, err
	}
	if _, active := k.ContractAddr(ctx); active {
		if _, err := k.executeContract(ctx, txMsg.Sender, "burn", map[string]any{
			"denom": txMsg.Coin.Denom, "amount": txMsg.Coin.Amount, "burn_from": txMsg.BurnFrom,
		}); err != nil {
			return resp, err
		}
	} else if err := k.burnFrom(ctx, from, sdk.NewCoins(txMsg.Coin)); err != nil {
		return resp, err
	}

	return &types.MsgBurnResponse{}, ctx.EventManager().EmitTypedEvent(
		&types.EventBurn{
			Coin:     txMsg.Coin,
			FromAddr: txMsg.BurnFrom,
			Caller:   txMsg.Sender,
		},
	)
}

// burnSource returns the account to burn a token factory denom from. Module
// and blocked accounts are refused.
func (k Keeper) burnSource(denom, burnFrom string) (sdk.AccAddress, error) {
	if err := types.DenomStr(denom).Validate(); err != nil {
		return nil, err
	}

	burnFromAddr, err := sdk.AccAddressFromBech32(burnFrom)
	if err != nil {
		return nil, err
	}

	if k.isConfiguredModuleAccount(burnFromAddr) {
		return nil, types.ErrBlockedAddress.Wrapf(
			"failed to burn from module account %s", burnFromAddr)
	}

	if k.bankKeeper.BlockedAddr(burnFromAddr) {
		return nil, types.ErrBlockedAddress.Wrapf(
			"failed to burn from %s", burnFromAddr)
	}

	return burnFromAddr, nil
}

func (k Keeper) burnFrom(ctx sdk.Context, from sdk.AccAddress, coins sdk.Coins) error {
	if err := k.bankKeeper.SendCoinsFromAccountToModule(
		ctx, from, types.ModuleName, coins,
	); err != nil {
		return err
	}

	return k.bankKeeper.BurnCoins(ctx, types.ModuleName, coins)
}

// admin returns the denom's admin exactly as it was stored.
func (k Keeper) admin(ctx sdk.Context, denom string) (string, error) {
	if addr, active := k.ContractAddr(ctx); active {
		return k.contractAdmin(ctx, addr, denom)
	}
	return k.Store.GetAdmin(ctx, denom)
}

func (k Keeper) requireAdmin(ctx sdk.Context, denom, sender string) error {
	admin, err := k.admin(ctx, denom)
	if err != nil {
		return err
	}
	if sender != admin {
		return types.ErrUnauthorized.Wrapf("sender (%s), admin (%s)", sender, admin)
	}
	return nil
}

func (k Keeper) isConfiguredModuleAccount(addr sdk.AccAddress) bool {
	for _, permAddr := range k.accountKeeper.GetModulePermissions() {
		if permAddr.GetAddress().Equals(addr) {
			return true
		}
	}

	return false
}

// SetDenomMetadata: Message handler for the abci.Msg: MsgSetDenomMetadata
func (k Keeper) SetDenomMetadata(
	goCtx context.Context, txMsg *types.MsgSetDenomMetadata,
) (resp *types.MsgSetDenomMetadataResponse, err error) {
	if txMsg == nil {
		return resp, errNilMsg
	}
	if err := txMsg.ValidateBasic(); err != nil {
		return resp, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)

	denom := txMsg.Metadata.Base
	if err := k.requireAdmin(ctx, denom, txMsg.Sender); err != nil {
		return resp, err
	}
	if _, active := k.ContractAddr(ctx); active {
		if _, err := k.executeContract(ctx, txMsg.Sender, "set_denom_metadata", map[string]any{
			"metadata": txMsg.Metadata,
		}); err != nil {
			return resp, err
		}
	} else {
		k.bankKeeper.SetDenomMetaData(ctx, txMsg.Metadata)
	}

	return &types.MsgSetDenomMetadataResponse{}, ctx.EventManager().
		EmitTypedEvent(&types.EventSetDenomMetadata{
			Denom:    denom,
			Metadata: txMsg.Metadata,
			Caller:   txMsg.Sender,
		})
}

func (k Keeper) BurnNative(
	goCtx context.Context, msg *types.MsgBurnNative,
) (resp *types.MsgBurnNativeResponse, err error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, active := k.ContractAddr(ctx); active {
		if err := msg.ValidateBasic(); err != nil {
			return nil, err
		}
		if _, err := k.executeContract(ctx, msg.Sender, "burn_native", map[string]any{
			"denom": msg.Coin.Denom, "amount": msg.Coin.Amount,
		}); err != nil {
			return nil, err
		}
		return &types.MsgBurnNativeResponse{}, nil
	}

	sender, err := sdk.AccAddressFromBech32(msg.Sender)
	if err != nil {
		return nil, err
	}
	if err := k.burnFrom(ctx, sender, sdk.NewCoins(msg.Coin)); err != nil {
		return nil, err
	}
	return &types.MsgBurnNativeResponse{}, nil
}

// SudoSetDenomMetadata: sdk.Msg (TxMsg) enabling Nibiru's "sudoers" to change
// bank metadata.
// [SUDO] Only callable by root or a tf_oper member.
//
// Use Cases:
//   - To define metadata for ICS20 assets brought
//     over to the chain via IBC, as they don't have metadata by default.
//   - To set metadata for Bank Coins created via the Token Factory
//     module in case the admin forgets to do so. This is important because of
//     the relationship Token Factory assets can have with ERC20s with the
//     [FunToken Mechanism].
//
// [FunToken Mechanism]: https://nibiru.fi/docs/evm/funtoken.html
func (k Keeper) SudoSetDenomMetadata(
	goCtx context.Context, txMsg *types.MsgSudoSetDenomMetadata,
) (resp *types.MsgSudoSetDenomMetadataResponse, err error) {
	if txMsg == nil {
		return resp, errNilMsg
	}
	if err := txMsg.ValidateBasic(); err != nil {
		return resp, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, active := k.ContractAddr(ctx); active {
		_, err := k.executeContract(ctx, txMsg.Sender, "sudo_set_denom_metadata", map[string]any{
			"metadata": txMsg.Metadata,
		})
		return &types.MsgSudoSetDenomMetadataResponse{}, err
	}
	// Stateless field validation was already performed in msg.ValidateBasic()
	senderAddr, _ := sdk.AccAddressFromBech32(txMsg.Sender)
	if err = k.sudoKeeper.CheckPermissions(senderAddr, ctx, sudo.RoleTFOper); err != nil {
		return resp, err
	}

	k.bankKeeper.SetDenomMetaData(ctx, txMsg.Metadata)

	return &types.MsgSudoSetDenomMetadataResponse{}, err
}
