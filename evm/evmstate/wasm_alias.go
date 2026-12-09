package evmstate

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/NibiruChain/nibiru/v2/evm"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const aliasNamespaceKey = "sai-wasm/v1/namespace"

// Optimized v1 registry built with Rust 1.86.0 and Binaryen 116.
const aliasRegistryCodeHash = "0a6c9a064e95e446153406f273ad658d75a2138f201dfe38a628647e46fe63f2"

var (
	ErrWasmAliasNotRegistered   = errors.New("Wasm recipient has no registered EVM alias")
	ErrWasmAliasRegistryInvalid = errors.New("invalid Wasm alias registry")
)

// WasmAliasStorage is the Wasm keeper boundary for the chain-owned registry.
type WasmAliasStorage interface {
	QueryRaw(sdk.Context, sdk.AccAddress, []byte) []byte
	Sudo(sdk.Context, sdk.AccAddress, []byte) ([]byte, error)
	GetContractInfo(sdk.Context, sdk.AccAddress) *wasmtypes.ContractInfo
	GetCodeInfo(sdk.Context, uint64) *wasmtypes.CodeInfo
}

func (k *Keeper) SetWasmAliasStorage(storage WasmAliasStorage) {
	k.wasmAliasStorage = storage
}

func (k Keeper) aliasRegistry(ctx sdk.Context) (sdk.AccAddress, error) {
	// Discovering the optional plugin is fixed consensus metadata work. Keep
	// this probe out of the SDK execution meter so chains with no registry
	// retain the existing gas available to EVM precompile calls.
	configCtx := ctx.WithGasMeter(sdk.NewInfiniteGasMeter())
	address, err := k.EvmState.WasmPlugins.Get(configCtx, evm.WasmPluginNameAliasRegistry)
	if errors.Is(err, collections.ErrNotFound) {
		return nil, nil
	}
	if err != nil || len(address) != 32 || k.wasmAliasStorage == nil {
		return nil, ErrWasmAliasRegistryInvalid
	}
	return address, nil
}

// ResolveEVMRecipient preserves 20-byte recipients and looks up a 32-byte Wasm recipient.
func (k Keeper) ResolveEVMRecipient(ctx sdk.Context, address sdk.AccAddress) (common.Address, error) {
	switch len(address) {
	case 20:
		return common.Address(address), nil
	case 32:
		registry, err := k.aliasRegistry(ctx)
		if err != nil {
			return common.Address{}, err
		}
		if registry == nil {
			return common.Address{}, ErrWasmAliasNotRegistered
		}
		record := k.wasmAliasStorage.QueryRaw(ctx, registry, aliasKey(1, address))
		if len(record) == 0 {
			if len(k.wasmAliasStorage.QueryRaw(ctx, registry, []byte(aliasNamespaceKey))) != 32 {
				return common.Address{}, ErrWasmAliasRegistryInvalid
			}
			return common.Address{}, ErrWasmAliasNotRegistered
		}
		if len(record) != 28 {
			return common.Address{}, ErrWasmAliasRegistryInvalid
		}
		alias := common.Address(record[:20])
		reverse := k.wasmAliasStorage.QueryRaw(ctx, registry, aliasKey(2, alias[:]))
		if alias == (common.Address{}) || !bytes.Equal(reverse, address) {
			return common.Address{}, ErrWasmAliasRegistryInvalid
		}
		return alias, nil
	default:
		return common.Address{}, fmt.Errorf("invalid recipient address length: %d", len(address))
	}
}

// ResolveBankRecipient resolves a registered EVM alias to its Wasm account.
func (k Keeper) ResolveBankRecipient(ctx sdk.Context, address sdk.AccAddress) (sdk.AccAddress, error) {
	switch len(address) {
	case 32:
		return address, nil
	case 20:
	default:
		return nil, fmt.Errorf("invalid recipient address length: %d", len(address))
	}
	registry, err := k.aliasRegistry(ctx)
	if err != nil {
		return nil, err
	}
	if registry == nil {
		return address, nil
	}
	wasmAddress := k.wasmAliasStorage.QueryRaw(ctx, registry, aliasKey(2, address))
	switch len(wasmAddress) {
	case 0:
		return address, nil
	case 32:
		return sdk.AccAddress(wasmAddress), nil
	default:
		return nil, ErrWasmAliasRegistryInvalid
	}
}

// BindWasmAlias returns an existing binding or binds an available alias.
// With no configured registry it is a no-op, so instantiation can precede activation.
func (k Keeper) BindWasmAlias(ctx sdk.Context, address sdk.AccAddress) (common.Address, error) {
	registry, err := k.aliasRegistry(ctx)
	if err != nil || registry == nil {
		return common.Address{}, err
	}
	if len(address) != 32 || k.wasmAliasStorage.GetContractInfo(ctx, address) == nil {
		return common.Address{}, fmt.Errorf("alias registration requires a deployed Wasm contract")
	}
	existing, err := k.ResolveEVMRecipient(ctx, address)
	if !errors.Is(err, ErrWasmAliasNotRegistered) {
		return existing, err
	}
	namespace := k.wasmAliasStorage.QueryRaw(ctx, registry, []byte(aliasNamespaceKey))
	if len(namespace) != 32 || bytes.Equal(namespace, make([]byte, 32)) {
		return common.Address{}, ErrWasmAliasRegistryInvalid
	}

	for counter := uint64(0); ; counter++ {
		ctx.GasMeter().ConsumeGas(100, "Wasm alias derivation")
		candidate := deriveWasmAlias([32]byte(namespace), [32]byte(address), counter)
		if k.aliasAvailable(ctx, registry, candidate) {
			payload, err := json.Marshal(map[string]any{"bind": struct {
				WasmAddress string `json:"wasm_address"`
				Alias       string `json:"alias"`
				Counter     uint64 `json:"counter"`
			}{hex.EncodeToString(address), hex.EncodeToString(candidate[:]), counter}})
			if err != nil {
				return common.Address{}, err
			}
			cacheCtx, commit := ctx.CacheContext()
			if _, err := k.wasmAliasStorage.Sudo(cacheCtx, registry, payload); err != nil {
				return common.Address{}, fmt.Errorf("bind Wasm alias: %w", err)
			}
			// A nonzero nonce makes EVM contract creation reject the reserved address.
			account := k.accountKeeper.NewAccountWithAddress(cacheCtx, sdk.AccAddress(candidate.Bytes()))
			if err := account.SetSequence(1); err != nil {
				return common.Address{}, err
			}
			k.accountKeeper.SetAccount(cacheCtx, account)
			commit()
			return candidate, nil
		}
		if counter == math.MaxUint64 {
			return common.Address{}, errors.New("Wasm alias counter exhausted")
		}
	}
}

func (k Keeper) aliasAvailable(ctx sdk.Context, registry sdk.AccAddress, alias common.Address) bool {
	address := sdk.AccAddress(alias[:])
	if alias == (common.Address{}) || slices.Contains(evm.PRECOMPILE_ADDRS, alias) ||
		alias == evm.EVM_MODULE_ADDRESS || alias == evm.EVM_READONLY_ADDR ||
		k.Bank.BlockedAddr(address) || k.accountKeeper.GetAccount(ctx, address) != nil ||
		!k.Bank.GetAllBalances(ctx, address).IsZero() ||
		!k.Bank.GetWeiBalance(ctx, address).IsZero() ||
		k.wasmAliasStorage.QueryRaw(ctx, registry, aliasKey(2, address)) != nil {
		return false
	}
	hasStorage := false
	k.ForEachStorage(ctx, alias, func(_, _ common.Hash) bool {
		hasStorage = true
		return false
	})
	return !hasStorage
}

func deriveWasmAlias(namespace, address [32]byte, counter uint64) common.Address {
	var preimage [80]byte
	copy(preimage[:8], "sai-wasm")
	copy(preimage[8:40], namespace[:])
	copy(preimage[40:72], address[:])
	binary.BigEndian.PutUint64(preimage[72:], counter)
	hash := crypto.Keccak256(preimage[:])
	return common.Address(hash[12:])
}

func aliasKey(prefix byte, address []byte) []byte {
	return append([]byte{prefix}, address...)
}

func (k Keeper) validateNewAliasRegistry(ctx sdk.Context, params evm.Params) error {
	if _, err := k.EvmState.WasmPlugins.Get(ctx, evm.WasmPluginNameAliasRegistry); err == nil {
		return nil
	}
	for _, plugin := range params.WasmPlugins {
		if plugin.Name != evm.WasmPluginNameAliasRegistry {
			continue
		}
		registry, err := sdk.AccAddressFromBech32(plugin.Addr)
		if err != nil || len(registry) != 32 || k.wasmAliasStorage == nil {
			return ErrWasmAliasRegistryInvalid
		}
		info := k.wasmAliasStorage.GetContractInfo(ctx, registry)
		if info == nil || info.Admin != "" {
			return fmt.Errorf("%w: expected a deployed registry with no migration admin", ErrWasmAliasRegistryInvalid)
		}
		code := k.wasmAliasStorage.GetCodeInfo(ctx, info.CodeID)
		if code == nil || hex.EncodeToString(code.CodeHash) != aliasRegistryCodeHash {
			return fmt.Errorf("%w: unexpected registry code checksum", ErrWasmAliasRegistryInvalid)
		}
		var namespace [32]byte
		k.EthChainID(ctx).FillBytes(namespace[:])
		if !bytes.Equal(k.wasmAliasStorage.QueryRaw(ctx, registry, []byte(aliasNamespaceKey)), namespace[:]) {
			return fmt.Errorf("%w: mismatched EVM chain namespace", ErrWasmAliasRegistryInvalid)
		}
		return nil
	}
	return nil
}

// evmBalanceAccount maps native value only. Code, nonce, and ERC-20 storage
// continue to use the original EVM address.
func (k Keeper) evmBalanceAccount(ctx sdk.Context, address common.Address) sdk.AccAddress {
	bankAddress, err := k.ResolveBankRecipient(ctx, sdk.AccAddress(address.Bytes()))
	if err != nil {
		panic(sdbErrorf("%w", err))
	}
	return bankAddress
}
