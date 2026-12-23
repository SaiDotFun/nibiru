package keeper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sdkmath "cosmossdk.io/math"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractRole is the Wasm registry role of the x-tokenfactory contract. Once
// an instance holds it, the contract owns the denoms, admins and parameters.
const ContractRole = "x/tokenfactory"

// contractGasCap bounds calls from contexts with an infinite gas meter. No
// transaction can pay for this much gas.
const contractGasCap uint64 = 1_000_000_000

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

type contractDenom struct {
	Denom string `json:"denom"`
	Admin string `json:"admin"`
}

// ContractInstantiateMsg carries the module's state into a new instance.
type ContractInstantiateMsg struct {
	Authority string          `json:"authority"`
	Params    contractParams  `json:"params"`
	Denoms    []contractDenom `json:"denoms"`
}

// BindWasm lets the keeper find and call the x-tokenfactory contract.
func (k *Keeper) BindWasm(wasm *wasmkeeper.Keeper) { k.wasm = wasm }

// ContractAddr returns the registered instance, if any. The lookup is free, so
// binding Wasm does not change the gas used while the native module is active.
func (k Keeper) ContractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	if k.wasm == nil {
		return nil, false
	}
	return k.wasm.XContract(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), ContractRole)
}

// ContractSnapshot returns the message that moves this state to a contract.
func (k Keeper) ContractSnapshot(ctx sdk.Context) ContractInstantiateMsg {
	genesis := k.ExportGenesis(ctx)
	msg := ContractInstantiateMsg{
		Authority: k.authority,
		Params:    contractParams(genesis.Params),
		Denoms:    make([]contractDenom, len(genesis.FactoryDenoms)),
	}
	for i, denom := range genesis.FactoryDenoms {
		msg.Denoms[i] = contractDenom{Denom: denom.Denom, Admin: denom.AuthorityMetadata.Admin}
	}
	return msg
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
		return k.burn(ctx, coin, msg.Burn.From)
	case msg.SetDenomMetadata != nil:
		metadata := msg.SetDenomMetadata.Metadata
		if err := metadata.Validate(); err != nil {
			return err
		}
		k.bankKeeper.SetDenomMetaData(ctx, metadata)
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

func (k Keeper) contractAdmin(ctx sdk.Context, addr sdk.AccAddress, denom string) (admin string, err error) {
	key := append(bytes.Clone(contractAdminsPrefix), denom...)
	data := k.wasm.QueryRaw(ctx, addr, key)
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
