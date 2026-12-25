package keeper

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/NibiruChain/nibiru/v2/eth"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const contractSalt = "x-mint"

// ActivateContract installs the embedded policy during the enabling upgrade.
func (k Keeper) ActivateContract(ctx sdk.Context) error {
	if addr, active := k.ContractAddr(ctx); active {
		return k.validateMintContract(ctx, addr, sha256.Sum256(mint.ContractWasm()))
	}
	return k.InitContract(ctx, true)
}

// InitContract restores the mint binding after Wasm genesis, or installs the
// policy when creating is enabled and the contract does not exist yet.
func (k Keeper) InitContract(ctx sdk.Context, create bool) error {
	wasm := k.wasm
	registered, active := k.ContractAddr(ctx)

	cache, commit := ctx.CacheContext()
	creator := ContractSender()
	code := mint.ContractWasm()
	hash := sha256.Sum256(code)
	addr := wasmkeeper.BuildContractAddressPredictable(hash[:], creator, []byte(contractSalt), nil)
	if active {
		addr = registered
	}
	var unexpected sdk.AccAddress
	wasm.IterateContractsByCreator(cache, creator, func(existing sdk.AccAddress) bool {
		if !existing.Equals(addr) {
			unexpected = existing
			return true
		}
		return false
	})
	if unexpected != nil {
		return fmt.Errorf("unexpected x-mint contract at %s", unexpected)
	}
	info := wasm.GetContractInfo(cache, addr)
	if active && info == nil {
		return fmt.Errorf("missing registered x/mint instance")
	}
	if info == nil && !create {
		return nil
	}

	params, err := k.Params.Get(cache)
	if err != nil {
		return fmt.Errorf("read legacy mint parameters: %w", err)
	}
	snapshot := mint.GenesisState{
		Params:        params,
		Period:        k.CurrentPeriod.Peek(cache),
		SkippedEpochs: k.NumSkippedEpochs.Peek(cache),
	}

	if info == nil {
		bootstrap := wasmkeeper.NewGovPermissionKeeper(wasm)
		codeID, _, err := bootstrap.Create(cache, creator, code, &wasmtypes.AccessConfig{
			Permission: wasmtypes.AccessTypeNobody,
		})
		if err != nil {
			return fmt.Errorf("store x-mint code: %w", err)
		}
		msg, err := json.Marshal(map[string]any{
			"adapter":           creator.String(),
			"inflation_account": k.moduleAddr.String(),
			"state":             ContractSnapshot(snapshot),
		})
		if err != nil {
			return fmt.Errorf("encode x-mint instantiate message: %w", err)
		}
		restore, err := takeEmptyAccount(wasm, cache, addr)
		if err != nil {
			return err
		}
		created, _, err := bootstrap.Instantiate2(cache, codeID, creator, nil, msg, "x-mint", nil, []byte(contractSalt), false)
		if err != nil {
			return fmt.Errorf("instantiate x-mint: %w", err)
		}
		restore()
		if !created.Equals(addr) {
			return fmt.Errorf("x-mint address differs from prediction")
		}
	} else if !active {
		return fmt.Errorf("unregistered x-mint contract at %s", addr)
	}
	if err := k.validateMintContract(cache, addr, hash); err != nil {
		return err
	}
	actual, err := k.contractStateAt(cache, addr)
	if err != nil {
		return fmt.Errorf("read back x-mint contract state: %w", err)
	}
	want, err := snapshot.Marshal()
	if err != nil {
		return fmt.Errorf("encode legacy x-mint state: %w", err)
	}
	got, err := actual.Marshal()
	if err != nil {
		return fmt.Errorf("encode imported x-mint state: %w", err)
	}
	if !bytes.Equal(want, got) {
		return fmt.Errorf("x-mint contract state differs from legacy state")
	}

	// Drop the policy data once the contract owns it. Keep the store and
	// account identities, and let older heights read their own store contents.
	store := cache.KVStore(k.storeKey)
	for _, namespace := range []collections.Namespace{0, 1, 2} {
		store.Delete(append(namespace.Prefix(), sdk.Uint64ToBigEndian(0)...))
	}
	if !active {
		if err := wasm.RegisterXContract(cache, contractRole, addr); err != nil {
			return err
		}
	}
	codeID := wasm.GetContractInfo(cache, addr).CodeID
	if !wasm.IsPinnedCode(cache, codeID) {
		if err := wasmkeeper.NewGovPermissionKeeper(wasm).PinCode(cache, codeID); err != nil {
			return fmt.Errorf("pin x-mint: %w", err)
		}
	}
	commit()
	return nil
}

func takeEmptyAccount(wasm *wasmkeeper.Keeper, ctx sdk.Context, addr sdk.AccAddress) (func(), error) {
	accounts := wasm.AccountKeeper()
	acc := accounts.GetAccount(ctx, addr)
	if acc == nil {
		return func() {}, nil
	}
	ethAcc, isEth := acc.(eth.EthAccountI)
	if acc.GetSequence() != 0 || acc.GetPubKey() != nil || (isEth && ethAcc.Type() != eth.EthAccType_EOA) {
		return nil, fmt.Errorf("account in use at x-mint address %s", addr)
	}
	accounts.SetAccount(ctx, authtypes.NewBaseAccount(addr, nil, acc.GetAccountNumber(), 0))
	return func() { accounts.SetAccount(ctx, acc) }, nil
}

// An adminless draft instance needs a separate migration. Registration
// alone cannot prove that the instance understands the current policy.
func (k Keeper) validateMintContract(ctx sdk.Context, addr sdk.AccAddress, hash [32]byte) error {
	info := k.wasm.GetContractInfo(ctx, addr)
	if info == nil {
		return fmt.Errorf("missing registered x/mint instance")
	}
	code := k.wasm.GetCodeInfo(ctx, info.CodeID)
	if info.Creator != ContractSender().String() || info.Admin != "" ||
		code == nil || !bytes.Equal(code.CodeHash, hash[:]) {
		return fmt.Errorf("incompatible x-mint contract metadata, migration required")
	}
	var adapter string
	if err := json.Unmarshal(k.wasm.QueryRaw(ctx, addr, []byte("adapter")), &adapter); err != nil {
		return fmt.Errorf("read x-mint adapter: %w", err)
	}
	if adapter != ContractSender().String() {
		return fmt.Errorf("invalid x-mint adapter at %s", addr)
	}
	var account string
	if err := json.Unmarshal(k.wasm.QueryRaw(ctx, addr, []byte("inflation_account")), &account); err != nil {
		return fmt.Errorf("read x-mint inflation account: %w", err)
	}
	if account != k.moduleAddr.String() {
		return fmt.Errorf("invalid x-mint inflation account at %s", addr)
	}
	return nil
}
