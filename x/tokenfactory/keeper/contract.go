package keeper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
	"github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

// ContractRole is the Wasm registry role of the x-tokenfactory contract. Once
// an instance holds it, the contract owns the denoms, admins and parameters.
const ContractRole = "x/tokenfactory"

// contractGasCap bounds calls from contexts with an infinite gas meter. No
// transaction can pay for this much gas.
const contractGasCap uint64 = 1_000_000_000

// contractGrant covers accounts that execute the contract directly. Protobuf
// messages use applyContractMessage instead, which also lets sudo edit the
// metadata of any other denom. A signer may burn any of its own coins. A denom
// admin may burn from any account: Burn covers coins held by the contract
// itself, BurnFromAny every other account.
var contractGrant = wasmkeeper.XGrant{
	Module:         types.ModuleName,
	Mint:           []string{"tf/*"},
	Burn:           []string{"tf/*"},
	BurnFromAny:    []string{"tf/*"},
	Metadata:       []string{"tf/*", "ibc/*"},
	SendFromCaller: true,
}

// Raw storage keys of the x-tokenfactory contract. Reading them directly saves
// a VM call and works without a block timestamp.
var (
	contractParamsKey = []byte("params")
	// A cw_state Map key starts with the two-byte length of its namespace.
	contractAdminsPrefix = []byte("\x00\x06admins")
)

type contractParams struct {
	DenomCreationGasConsume uint64 `json:"denom_creation_gas_consume,string"`
}

// BindWasm lets the keeper find, call and activate the x-tokenfactory contract.
// The code is the contract's optimized Wasm.
func (k *Keeper) BindWasm(wasm *wasmkeeper.Keeper, code func() []byte) {
	k.wasm, k.contractCode = wasm, code
}

// ContractAddr returns the registered instance, if any. The lookup is free, so
// binding Wasm does not change the gas used while the native module is active.
func (k Keeper) ContractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	if k.wasm == nil {
		return nil, false
	}
	return k.wasm.XContract(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), ContractRole)
}

// ContractSender uploads and instantiates the contract.
func ContractSender() sdk.AccAddress {
	return authtypes.NewModuleAddress("x-tokenfactory-adapter")
}

// Contract describes the embedded x-tokenfactory contract, for upgrades that
// activate several contracts at once. Such an upgrade calls GrantContract next.
func (k Keeper) Contract() xcontract.Contract[xcontract.None] {
	return xcontract.Contract[xcontract.None]{
		Wasm:    k.wasm,
		Role:    ContractRole,
		Label:   "x-tokenfactory",
		Creator: ContractSender(),
		Code:    k.contractCode(),
		Fields:  []xcontract.Field{{Key: "authority", Value: k.authority}},
		Store:   k.storeKey,
		LegacyPrefixes: [][]byte{
			types.KeyPrefixDenom.Prefix(),
			types.KeyPrefixCreator.Prefix(),
			types.KeyPrefixModuleParams.Prefix(),
			types.KeyPrefixDenomAdmin.Prefix(),
			types.KeyPrefixCreatorIndexer.Prefix(),
		},
		Records: k.contractRecords,
	}
}

// contractRecords streams the module's own state in the contract's layout.
func (k Keeper) contractRecords(ctx sdk.Context, emit xcontract.Emit) error {
	params, err := k.Store.ModuleParams.Get(ctx)
	if err != nil {
		return fmt.Errorf("read tokenfactory params: %w", err)
	}
	value, err := json.Marshal(contractParams(params))
	if err != nil {
		return err
	}
	if err := emit(contractParamsKey, value); err != nil {
		return err
	}
	iter := k.Store.denomAdmins.Iterate(ctx, collections.Range[string]{})
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		value, err := json.Marshal(iter.Value().Admin)
		if err != nil {
			return err
		}
		if err := emit(contractAdminKey(iter.Key()), value); err != nil {
			return err
		}
	}
	return nil
}

// ActivateContract moves the module's state into the contract during the
// enabling upgrade.
func (k Keeper) ActivateContract(ctx sdk.Context) error {
	cache, commit := ctx.CacheContext()
	if err := k.Contract().Activate(cache); err != nil {
		return err
	}
	if err := k.GrantContract(cache); err != nil {
		return err
	}
	commit()
	return nil
}

// GrantContract lets the registered contract perform bank operations when
// accounts execute it directly.
func (k Keeper) GrantContract(ctx sdk.Context) error {
	return k.wasm.SetXGrant(ctx, ContractRole, contractGrant)
}

// InitContract checks an instance restored by Wasm genesis against the
// module's genesis. It installs the contract only when create is true.
func (k Keeper) InitContract(ctx sdk.Context, create bool) error {
	return k.Contract().Init(ctx, create)
}

// executeContract runs one action as the account that signed the protobuf
// message, and returns that account. The caller pays for the gas used.
func (k Keeper) executeContract(
	ctx sdk.Context, signer, action string, args map[string]any,
) (sdk.AccAddress, error) {
	sender, err := sdk.AccAddressFromBech32(signer)
	if err != nil {
		return nil, err
	}
	msg, err := json.Marshal(map[string]any{action: args})
	if err != nil {
		return nil, err
	}
	gas, err := k.wasm.ExecuteXCallback(
		ctx, ContractRole, sender, msg, min(ctx.GasMeter().GasRemaining(), contractGasCap),
		func(ctx sdk.Context, raw json.RawMessage) error {
			return k.applyContractMessage(ctx, sender, raw)
		},
	)
	ctx.GasMeter().ConsumeGas(gas, "x/tokenfactory contract")
	return sender, err
}

// applyContractMessage performs a bank operation for the contract. Minting is
// limited to token factory denoms, and other coins burn only from the signer.
func (k Keeper) applyContractMessage(
	ctx sdk.Context, signer sdk.AccAddress, raw json.RawMessage,
) error {
	var msg struct {
		Mint *struct {
			Denom  string      `json:"denom"`
			Amount sdkmath.Int `json:"amount"`
			To     string      `json:"to"`
		} `json:"mint"`
		Burn *struct {
			Denom  string      `json:"denom"`
			Amount sdkmath.Int `json:"amount"`
			From   string      `json:"from"`
		} `json:"burn"`
		SetDenomMetadata *struct {
			Metadata banktypes.Metadata `json:"metadata"`
		} `json:"set_denom_metadata"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return err
	}
	switch {
	case msg.Mint != nil:
		coin := sdk.Coin{Denom: msg.Mint.Denom, Amount: msg.Mint.Amount}
		if err := coin.Validate(); err != nil {
			return err
		}
		return k.mint(ctx, coin, msg.Mint.To)
	case msg.Burn != nil:
		coin := sdk.Coin{Denom: msg.Burn.Denom, Amount: msg.Burn.Amount}
		if err := coin.Validate(); err != nil {
			return err
		}
		if msg.Burn.From == signer.String() {
			return k.burnFrom(ctx, signer, sdk.NewCoins(coin))
		}
		from, err := k.burnSource(coin.Denom, msg.Burn.From)
		if err != nil {
			return err
		}
		return k.burnFrom(ctx, from, sdk.NewCoins(coin))
	case msg.SetDenomMetadata != nil:
		// Messages that carry metadata were validated by ValidateBasic. The
		// default metadata of a new denom is stored even if bank rejects its name.
		k.bankKeeper.SetDenomMetaData(ctx, msg.SetDenomMetadata.Metadata)
		return nil
	default:
		return wasmtypes.ErrUnknownMsg
	}
}

func (k Keeper) contractParamsAt(ctx sdk.Context, addr sdk.AccAddress) (types.ModuleParams, error) {
	var params contractParams
	if err := json.Unmarshal(k.wasm.QueryRaw(ctx, addr, contractParamsKey), &params); err != nil {
		return types.ModuleParams{}, fmt.Errorf("decode x-tokenfactory params: %w", err)
	}
	return types.ModuleParams(params), nil
}

func contractAdminKey(denom string) []byte {
	return append(bytes.Clone(contractAdminsPrefix), denom...)
}

func (k Keeper) contractAdmin(ctx sdk.Context, addr sdk.AccAddress, denom string) (admin string, err error) {
	data := k.wasm.QueryRaw(ctx, addr, contractAdminKey(denom))
	if data == nil {
		return "", types.ErrGetAdmin.Wrapf("denom not found: %s", denom)
	}
	err = json.Unmarshal(data, &admin)
	return admin, err
}

func (k Keeper) contractDenoms(ctx sdk.Context, addr sdk.AccAddress, creator string) (denoms []string, err error) {
	// Before the first block after a restart the query header has no time, but
	// Wasm requires one. The contract does not read it.
	if ctx.BlockTime().IsZero() {
		ctx = ctx.WithBlockTime(time.Unix(0, 1).UTC())
	}
	request, err := json.Marshal(map[string]any{"denoms": map[string]any{"creator": creator}})
	if err != nil {
		return nil, err
	}
	data, err := k.wasm.QueryFixedContract(ctx, addr, request)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(data, &denoms)
	return denoms, err
}

func (k Keeper) contractGenesis(ctx sdk.Context, addr sdk.AccAddress) (*types.GenesisState, error) {
	params, err := k.contractParamsAt(ctx, addr)
	if err != nil {
		return nil, err
	}
	genesis := &types.GenesisState{Params: params, FactoryDenoms: []types.GenesisDenom{}}
	k.wasm.IterateContractState(ctx, addr, func(key, value []byte) bool {
		denom, found := strings.CutPrefix(string(key), string(contractAdminsPrefix))
		if !found {
			return false
		}
		var admin string
		if err = json.Unmarshal(value, &admin); err != nil {
			err = fmt.Errorf("decode x-tokenfactory admin of %s: %w", denom, err)
			return true
		}
		genesis.FactoryDenoms = append(genesis.FactoryDenoms, types.GenesisDenom{
			Denom:             denom,
			AuthorityMetadata: types.DenomAuthorityMetadata{Admin: admin},
		})
		return false
	})
	return genesis, err
}
