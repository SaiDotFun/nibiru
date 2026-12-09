package evmstate

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/NibiruChain/nibiru/v2/evm"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// These prefixes match the raw storage keys in the Wasm registry.
const (
	wasmTo20      byte = 1
	alias20ToWasm byte = 2
)

// Optimized v1 registry built with Rust 1.86.0 and Binaryen 116.
const aliasRegistryCodeHash = "4b941be3ed347f27c6c286be5b54c46d33bf838b419be0e2eea5dd6dedc353c5"

var (
	ErrWasm20AliasNotRegistered   = errors.New("Wasm address has no registered EVM alias")
	ErrWasm20AliasRegistryInvalid = errors.New("invalid Wasm alias registry")
)

// Wasm20AliasStorage is the Wasm keeper boundary for the chain-owned registry.
type Wasm20AliasStorage interface {
	QueryRaw(sdk.Context, sdk.AccAddress, []byte) []byte
	Sudo(sdk.Context, sdk.AccAddress, []byte) ([]byte, error)
	GetContractInfo(sdk.Context, sdk.AccAddress) *wasmtypes.ContractInfo
	GetCodeInfo(sdk.Context, uint64) *wasmtypes.CodeInfo
}

func (k *Keeper) SetWasm20AliasStorage(storage Wasm20AliasStorage) {
	k.wasm20AliasStorage = storage
}

func (k Keeper) aliasRegistry(ctx sdk.Context) (sdk.AccAddress, error) {
	// Discovering the optional plugin is fixed consensus metadata work. Keep
	// this probe out of the SDK execution meter so chains with no registry
	// retain the existing gas available to EVM precompile calls.
	configCtx := ctx.WithGasMeter(sdk.NewInfiniteGasMeter())
	address, err := k.EvmState.WasmPlugins.Get(configCtx, evm.WasmPluginNameWasm20Registry)
	if errors.Is(err, collections.ErrNotFound) {
		return nil, nil
	}
	if err != nil || len(address) != 32 || k.wasm20AliasStorage == nil {
		return nil, ErrWasm20AliasRegistryInvalid
	}
	return address, nil
}

// ResolveEVMAddr preserves a 20-byte address and looks up the alias of a 32-byte Wasm address.
func (k Keeper) ResolveEVMAddr(ctx sdk.Context, address sdk.AccAddress) (common.Address, error) {
	switch len(address) {
	case 20:
		return common.Address(address), nil
	case 32:
		registry, err := k.aliasRegistry(ctx)
		if err != nil {
			return common.Address{}, err
		}
		if registry == nil {
			return common.Address{}, ErrWasm20AliasNotRegistered
		}
		record := k.wasm20AliasStorage.QueryRaw(ctx, registry, aliasKey(wasmTo20, address))
		if len(record) == 0 {
			return common.Address{}, ErrWasm20AliasNotRegistered
		}
		if len(record) != 28 {
			return common.Address{}, ErrWasm20AliasRegistryInvalid
		}
		alias := common.Address(record[:20])
		reverse := k.wasm20AliasStorage.QueryRaw(ctx, registry, aliasKey(alias20ToWasm, alias[:]))
		if alias == (common.Address{}) || !bytes.Equal(reverse, address) {
			return common.Address{}, ErrWasm20AliasRegistryInvalid
		}
		return alias, nil
	default:
		return common.Address{}, fmt.Errorf("invalid address length: %d", len(address))
	}
}

// ResolveBankAddr resolves a registered EVM alias to its Wasm account.
func (k Keeper) ResolveBankAddr(ctx sdk.Context, address sdk.AccAddress) (sdk.AccAddress, error) {
	switch len(address) {
	case 32:
		return address, nil
	case 20:
	default:
		return nil, fmt.Errorf("invalid address length: %d", len(address))
	}
	registry, err := k.aliasRegistry(ctx)
	if err != nil {
		return nil, err
	}
	if registry == nil {
		return address, nil
	}
	wasmAddress := k.wasm20AliasStorage.QueryRaw(ctx, registry, aliasKey(alias20ToWasm, address))
	switch len(wasmAddress) {
	case 0:
		return address, nil
	case 32:
		return sdk.AccAddress(wasmAddress), nil
	default:
		return nil, ErrWasm20AliasRegistryInvalid
	}
}

// RegisterWasm20AliasForContract returns an existing binding or binds an available alias.
// With no configured registry it is a no-op, so instantiation can precede activation.
func (k Keeper) RegisterWasm20AliasForContract(ctx sdk.Context, address sdk.AccAddress) (common.Address, error) {
	registry, err := k.aliasRegistry(ctx)
	if err != nil || registry == nil {
		return common.Address{}, err
	}
	if len(address) != 32 || k.wasm20AliasStorage.GetContractInfo(ctx, address) == nil {
		return common.Address{}, fmt.Errorf("alias registration requires a deployed Wasm contract")
	}
	existing, err := k.ResolveEVMAddr(ctx, address)
	if !errors.Is(err, ErrWasm20AliasNotRegistered) {
		return existing, err
	}
	var chainID [32]byte
	k.EthChainID(ctx).FillBytes(chainID[:])

	for counter := uint64(0); ; counter++ {
		ctx.GasMeter().ConsumeGas(100, "Wasm alias derivation")
		candidate := deriveWasm20Alias(chainID, [32]byte(address), counter)
		if k.aliasAvailable(ctx, registry, candidate) {
			payload, err := json.Marshal(map[string]any{"bind": struct {
				WasmAddr string `json:"wasm_addr"`
				Alias    string `json:"alias"`
				Counter  uint64 `json:"counter"`
			}{hex.EncodeToString(address), hex.EncodeToString(candidate[:]), counter}})
			if err != nil {
				return common.Address{}, err
			}
			cacheCtx, commit := ctx.CacheContext()
			if _, err := k.wasm20AliasStorage.Sudo(cacheCtx, registry, payload); err != nil {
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
		k.wasm20AliasStorage.QueryRaw(ctx, registry, aliasKey(alias20ToWasm, address)) != nil {
		return false
	}
	hasStorage := false
	k.ForEachStorage(ctx, alias, func(_, _ common.Hash) bool {
		hasStorage = true
		return false
	})
	return !hasStorage
}

func deriveWasm20Alias(chainID, address [32]byte, counter uint64) common.Address {
	var preimage [80]byte
	copy(preimage[:8], "sai-wasm")
	copy(preimage[8:40], chainID[:])
	copy(preimage[40:72], address[:])
	binary.BigEndian.PutUint64(preimage[72:], counter)
	hash := crypto.Keccak256(preimage[:])
	return common.Address(hash[12:])
}

func aliasKey(prefix byte, address []byte) []byte {
	return append([]byte{prefix}, address...)
}

func (k Keeper) validateNewAliasRegistry(ctx sdk.Context, params evm.Params) error {
	if _, err := k.EvmState.WasmPlugins.Get(ctx, evm.WasmPluginNameWasm20Registry); err == nil {
		return nil
	}
	for _, plugin := range params.WasmPlugins {
		if plugin.Name != evm.WasmPluginNameWasm20Registry {
			continue
		}
		registry, err := sdk.AccAddressFromBech32(plugin.Addr)
		if err != nil || len(registry) != 32 || k.wasm20AliasStorage == nil {
			return ErrWasm20AliasRegistryInvalid
		}
		info := k.wasm20AliasStorage.GetContractInfo(ctx, registry)
		if info == nil || info.Admin != "" {
			return fmt.Errorf("%w: expected a deployed registry with no migration admin", ErrWasm20AliasRegistryInvalid)
		}
		code := k.wasm20AliasStorage.GetCodeInfo(ctx, info.CodeID)
		if code == nil || hex.EncodeToString(code.CodeHash) != aliasRegistryCodeHash {
			return fmt.Errorf("%w: unexpected registry code checksum", ErrWasm20AliasRegistryInvalid)
		}
		return nil
	}
	return nil
}

// evmBalanceAccount maps native value only. Code, nonce, and ERC-20 storage
// continue to use the original EVM address.
func (k Keeper) evmBalanceAccount(ctx sdk.Context, address common.Address) sdk.AccAddress {
	bankAddress, err := k.ResolveBankAddr(ctx, sdk.AccAddress(address.Bytes()))
	if err != nil {
		panic(sdbErrorf("%w", err))
	}
	return bankAddress
}

func (k *Keeper) RegisterWasm20Alias(ctx context.Context, msg *evm.MsgRegisterWasm20Alias) (*evm.MsgRegisterWasm20AliasResponse, error) {
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	alias, err := k.RegisterWasm20AliasForContract(sdk.UnwrapSDKContext(ctx), sdk.MustAccAddressFromBech32(msg.WasmAddr))
	if err != nil {
		return nil, err
	}
	if alias == (common.Address{}) {
		return nil, ErrWasm20AliasNotRegistered
	}
	return &evm.MsgRegisterWasm20AliasResponse{Alias: alias.Hex()}, nil
}

func (k *Keeper) Wasm20TransferERC20(ctx context.Context, msg *evm.MsgWasm20TransferERC20) (*evm.MsgWasm20TransferERC20Response, error) {
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	if err := k.callAliasERC20(sdk.UnwrapSDKContext(ctx), "transfer", msg.Sender, msg.Token, msg.ToAddr, msg.Amount); err != nil {
		return nil, err
	}
	return &evm.MsgWasm20TransferERC20Response{}, nil
}

func (k *Keeper) Wasm20ApproveERC20(ctx context.Context, msg *evm.MsgWasm20ApproveERC20) (*evm.MsgWasm20ApproveERC20Response, error) {
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	if err := k.callAliasERC20(sdk.UnwrapSDKContext(ctx), "approve", msg.Sender, msg.Token, msg.Spender, msg.Amount); err != nil {
		return nil, err
	}
	return &evm.MsgWasm20ApproveERC20Response{}, nil
}

func (k *Keeper) callAliasERC20(ctx sdk.Context, method, sender, token, destination, amount string) error {
	from, err := k.ResolveEVMAddr(ctx, sdk.MustAccAddressFromBech32(sender))
	if err != nil {
		return err
	}
	address, err := evm.ParseBech32Addr(destination)
	if err != nil {
		return err
	}
	recipient, err := k.ResolveEVMAddr(ctx, address)
	if err != nil {
		return err
	}

	tokenAddr := common.HexToAddress(token)
	ctx = ctx.WithValue(evm.CtxKeyVMSenderGuard, true)
	sdb := k.NewSDB(ctx, k.TxConfig(ctx, ctx.EvmTxHash()))
	if sdb.GetCodeSize(tokenAddr) == 0 {
		return fmt.Errorf("ERC-20 target has no EVM code")
	}
	value, _ := new(big.Int).SetString(amount, 10)
	abi := k.ERC20().ABI
	input, err := abi.Pack(method, recipient, value)
	if err != nil {
		return err
	}
	evmObj := k.NewEVM(sdb.Ctx(), core.Message{From: from, To: &tokenAddr, GasPrice: big.NewInt(0)}, k.GetEVMConfig(sdb.Ctx()), nil, sdb)
	response, err := k.CallContract(evmObj, from, &tokenAddr, input,
		getCallGasLimit63_64(sdb.Ctx(), evm.Erc20GasLimitExecute), evm.COMMIT_READONLY, nil)
	if err != nil {
		return err
	}
	var result ERC20Bool
	if err := abi.UnpackIntoInterface(&result, method, response.Ret); err != nil {
		return err
	}
	if !result.Value {
		return fmt.Errorf("ERC-20 %s returned false", method)
	}
	sdb.Commit()
	return nil
}
