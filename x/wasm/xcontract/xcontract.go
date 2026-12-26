// Package xcontract moves a native module's state into its embedded Wasm
// contract. A module describes the contract with [Contract]; the package
// uploads and instantiates it at a predictable address, checks that the
// contract holds the same state as the Go store, deletes the legacy keys, and
// registers and pins the instance. Every step runs in one cache context, so a
// failure leaves no partial state.
//
// State moves in one of two ways, or both:
//   - Snapshot: a small state goes into the instantiate message under
//     "state", and the contract stores it as an Item of that name.
//   - Records: a large state streams as (key, value) records already in the
//     contract's storage layout. The helper writes them into the new
//     contract's store after instantiation, then replays the stream and
//     checks each record against the store.
package xcontract

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/NibiruChain/nibiru/v2/eth"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// StateKey is the contract's raw storage key for the imported state, as a
// cw-storage-plus Item named "state". The instantiate message carries the
// same state under this field name.
const StateKey = "state"

// State is the contract's JSON form of a module snapshot. Marshal returns
// the canonical bytes that must match between the legacy Go state and the
// state the contract stored.
type State interface {
	Marshal() ([]byte, error)
}

// None is the state type of a contract without a snapshot.
type None struct{}

func (None) Marshal() ([]byte, error) { return nil, nil }

// Emit receives one record in the contract's raw storage layout.
type Emit func(key, value []byte) error

// Field is a string the instantiate message sets and the contract stores
// under the raw key of the same name.
type Field struct {
	Key   string
	Value string
}

// Contract describes one module's protocol contract.
type Contract[S State] struct {
	Wasm *wasmkeeper.Keeper
	// Role is the x-contract registry role, such as "x/mint".
	Role string
	// Label is the contract label and the Instantiate2 salt, such as "x-mint".
	Label string
	// Creator uploads and instantiates the contract, and must create no
	// other contract.
	Creator sdk.AccAddress
	// Code is the embedded Wasm binary.
	Code []byte
	// Fields go into the instantiate message beside the state, and the
	// contract must hold each one unchanged.
	Fields []Field
	// Store holds LegacyKeys and every key under LegacyPrefixes, deleted
	// once the contract owns the state.
	Store          storetypes.StoreKey
	LegacyKeys     [][]byte
	LegacyPrefixes [][]byte
	// Snapshot reads the legacy Go state that goes into the instantiate
	// message. Nil means the message carries no state.
	Snapshot func(sdk.Context) (S, error)
	// Instantiate adds fields to the instantiate message when the contract
	// is created, for contracts that take their state as top-level fields
	// rather than one "state" object. Nil adds nothing.
	Instantiate func(sdk.Context) (map[string]any, error)
	// Records streams the legacy Go state as contract storage records. It
	// must emit the same records each time it runs on the same state, and
	// it runs before the legacy keys are deleted. Nil means no records.
	//
	// A record whose key instantiate already wrote must hold the same bytes.
	// Records bypass the contract's instantiate and execute code, so the
	// stream must hold every key the contract reads: secondary index entries
	// (cw-storage-plus IndexedMap) and stored totals included. All records
	// stay in one in-memory cache until the block commits.
	//
	// On restore (Init with create false) the stream runs over whatever
	// legacy state the module's InitGenesis wrote. A module whose genesis
	// writes no legacy state gets no record check there.
	Records func(sdk.Context, Emit) error
}

// Addr returns the registered instance, if any.
func (c Contract[S]) Addr(ctx sdk.Context) (sdk.AccAddress, bool) {
	return c.Wasm.XContract(ctx, c.Role)
}

// Activation is a contract that [ActivateAll] can switch on together with
// others. [Contract] implements it.
type Activation interface {
	stage(ctx sdk.Context, create bool) (finish func() error, err error)
}

// Activate installs the contract during the enabling upgrade. When the role
// is already registered it only validates the instance.
func (c Contract[S]) Activate(ctx sdk.Context) error {
	if addr, active := c.Addr(ctx); active {
		return c.Validate(ctx, addr)
	}
	return ActivateAll(ctx, c)
}

// ActivateAll installs several contracts in one block, all or nothing, as
// [Contract.Activate] does for one. Every check of every contract passes
// before any legacy key is deleted or any role is registered. Each contract
// needs its own Creator.
func ActivateAll(ctx sdk.Context, contracts ...Activation) error {
	cache, commit := ctx.CacheContext()
	var finishes []func() error
	for _, c := range contracts {
		finish, err := c.stage(cache, true)
		if err != nil {
			return err
		}
		finishes = append(finishes, finish)
	}
	for _, finish := range finishes {
		if finish == nil {
			continue
		}
		if err := finish(); err != nil {
			return err
		}
	}
	commit()
	return nil
}

// Init restores the binding after Wasm genesis, or installs the contract when
// create is true and it does not exist yet.
func (c Contract[S]) Init(ctx sdk.Context, create bool) error {
	cache, commit := ctx.CacheContext()
	finish, err := c.stage(cache, create)
	if err != nil {
		return err
	}
	if finish != nil {
		if err := finish(); err != nil {
			return err
		}
	}
	commit()
	return nil
}

// stage installs or finds the instance and runs every check in cache. The
// returned finish deletes the legacy keys, registers the role and pins the
// code. A nil finish means there is nothing to do.
func (c Contract[S]) stage(cache sdk.Context, create bool) (func() error, error) {
	wasm := c.Wasm
	registered, active := c.Addr(cache)
	if active && create {
		// An activated contract is only validated; genesis restore (create
		// false) also checks the state and deletes the legacy keys again.
		return nil, c.Validate(cache, registered)
	}
	hash := sha256.Sum256(c.Code)
	salt := []byte(c.Label)
	addr := wasmkeeper.BuildContractAddressPredictable(hash[:], c.Creator, salt, nil)
	if active {
		addr = registered
	}
	var unexpected sdk.AccAddress
	wasm.IterateContractsByCreator(cache, c.Creator, func(existing sdk.AccAddress) bool {
		if !existing.Equals(addr) {
			unexpected = existing
			return true
		}
		return false
	})
	if unexpected != nil {
		return nil, fmt.Errorf("unexpected %s contract at %s", c.Label, unexpected)
	}
	info := wasm.GetContractInfo(cache, addr)
	if active && info == nil {
		return nil, fmt.Errorf("missing registered %s instance", c.Role)
	}
	if info == nil && !create {
		return nil, nil
	}

	var snapshot S
	if c.Snapshot != nil {
		var err error
		if snapshot, err = c.Snapshot(cache); err != nil {
			return nil, err
		}
	}

	if info == nil {
		bootstrap := wasmkeeper.NewGovPermissionKeeper(wasm)
		codeID, _, err := bootstrap.Create(cache, c.Creator, c.Code, &wasmtypes.AccessConfig{
			Permission: wasmtypes.AccessTypeNobody,
		})
		if err != nil {
			return nil, fmt.Errorf("store %s code: %w", c.Label, err)
		}
		fields := map[string]any{}
		if c.Instantiate != nil {
			extra, err := c.Instantiate(cache)
			if err != nil {
				return nil, err
			}
			for key, value := range extra {
				fields[key] = value
			}
		}
		if c.Snapshot != nil {
			fields[StateKey] = snapshot
		}
		for _, field := range c.Fields {
			fields[field.Key] = field.Value
		}
		msg, err := json.Marshal(fields)
		if err != nil {
			return nil, fmt.Errorf("encode %s instantiate message: %w", c.Label, err)
		}
		restore, err := c.takeEmptyAccount(cache, addr)
		if err != nil {
			return nil, err
		}
		restore, err := c.takeEmptyAccount(cache, addr)
		if err != nil {
			return err
		}
		created, _, err := bootstrap.Instantiate2(cache, codeID, c.Creator, nil, msg, c.Label, nil, salt, false)
		if err != nil {
			return nil, fmt.Errorf("instantiate %s: %w", c.Label, err)
		}
		restore()
		if !created.Equals(addr) {
			return nil, fmt.Errorf("%s address differs from prediction", c.Label)
		}
		if c.Records != nil {
			err := c.Records(cache, func(key, value []byte) error {
				// Instantiate may already have written a key, such as the
				// params it was given; the record must agree with it.
				if have := wasm.QueryRaw(cache, addr, key); have != nil {
					if !bytes.Equal(have, value) {
						return fmt.Errorf("record %x = %q differs from instantiate's %q", key, value, have)
					}
					return nil
				}
				return wasm.ImportXContractState(cache, addr, key, value)
			})
			if err != nil {
				return nil, fmt.Errorf("import %s records: %w", c.Label, err)
			}
		}
	} else if !active {
		return nil, fmt.Errorf("unregistered %s contract at %s", c.Label, addr)
	}
	if err := c.Validate(cache, addr); err != nil {
		return nil, err
	}
	if err := c.checkSnapshot(cache, addr, snapshot); err != nil {
		return nil, err
	}
	if c.Records != nil {
		err := c.Records(cache, func(key, value []byte) error {
			if !bytes.Equal(wasm.QueryRaw(cache, addr, key), value) {
				return fmt.Errorf("record %x differs from legacy state", key)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("check %s records: %w", c.Label, err)
		}
	}

	return func() error { return c.finish(cache, addr, active) }, nil
}

func (c Contract[S]) finish(cache sdk.Context, addr sdk.AccAddress, active bool) error {
	wasm := c.Wasm
	// Drop the legacy data once the contract owns it. Keep the store and
	// account identities, and let older heights read their own store contents.
	store := cache.KVStore(c.Store)
	for _, key := range c.LegacyKeys {
		store.Delete(key)
	}
	for _, prefix := range c.LegacyPrefixes {
		var keys [][]byte
		iter := storetypes.KVStorePrefixIterator(store, prefix)
		for ; iter.Valid(); iter.Next() {
			keys = append(keys, bytes.Clone(iter.Key()))
		}
		iter.Close()
		for _, key := range keys {
			store.Delete(key)
		}
	}
	if !active {
		if err := wasm.RegisterXContract(cache, c.Role, addr); err != nil {
			return err
		}
	}
	codeID := wasm.GetContractInfo(cache, addr).CodeID
	if !wasm.IsPinnedCode(cache, codeID) {
		if err := wasmkeeper.NewGovPermissionKeeper(wasm).PinCode(cache, codeID); err != nil {
			return fmt.Errorf("pin %s: %w", c.Label, err)
		}
	}
	return nil
}

func (c Contract[S]) checkSnapshot(ctx sdk.Context, addr sdk.AccAddress, snapshot S) error {
	if c.Snapshot == nil {
		return nil
	}
	actual, err := StateAt[S](ctx, c.Wasm, c.Role, addr)
	if err != nil {
		return fmt.Errorf("read back %s contract state: %w", c.Label, err)
	}
	want, err := snapshot.Marshal()
	if err != nil {
		return fmt.Errorf("encode legacy %s state: %w", c.Label, err)
	}
	got, err := actual.Marshal()
	if err != nil {
		return fmt.Errorf("encode imported %s state: %w", c.Label, err)
	}
	if !bytes.Equal(want, got) {
		return fmt.Errorf("%s contract state differs from legacy state", c.Label)
	}
	return nil
}

// takeEmptyAccount lets the contract take over an existing account at addr
// that has sequence 0, no public key and no code, keeping its account and
// balance. The returned function puts the original account back.
func (c Contract[S]) takeEmptyAccount(ctx sdk.Context, addr sdk.AccAddress) (func(), error) {
	accounts := c.Wasm.AccountKeeper()
	acc := accounts.GetAccount(ctx, addr)
	if acc == nil {
		return func() {}, nil
	}
	ethAcc, isEth := acc.(eth.EthAccountI)
	if acc.GetSequence() != 0 || acc.GetPubKey() != nil || (isEth && ethAcc.Type() != eth.EthAccType_EOA) {
		return nil, fmt.Errorf("account in use at %s address %s", c.Label, addr)
	}
	accounts.SetAccount(ctx, authtypes.NewBaseAccount(addr, nil, acc.GetAccountNumber(), 0))
	return func() { accounts.SetAccount(ctx, acc) }, nil
}

// StateAt decodes the state stored by the instance at addr for role. It is
// a function, not a method, so hot read paths need no Contract or code bytes.
func StateAt[S any](ctx sdk.Context, wasm *wasmkeeper.Keeper, role string, addr sdk.AccAddress) (S, error) {
	var state S
	if err := json.Unmarshal(wasm.QueryRaw(ctx, addr, []byte(StateKey)), &state); err != nil {
		return state, fmt.Errorf("decode %s state: %w", role, err)
	}
	return state, nil
}

// Validate checks that the instance runs the embedded code, has no admin,
// and holds every field. An adminless draft instance needs a separate
// migration: registration alone cannot prove that the instance understands
// the current code.
func (c Contract[S]) Validate(ctx sdk.Context, addr sdk.AccAddress) error {
	info := c.Wasm.GetContractInfo(ctx, addr)
	if info == nil {
		return fmt.Errorf("missing registered %s instance", c.Role)
	}
	hash := sha256.Sum256(c.Code)
	code := c.Wasm.GetCodeInfo(ctx, info.CodeID)
	if info.Creator != c.Creator.String() || info.Admin != "" ||
		code == nil || !bytes.Equal(code.CodeHash, hash[:]) {
		return fmt.Errorf("incompatible %s contract metadata, migration required", c.Label)
	}
	for _, field := range c.Fields {
		name := strings.ReplaceAll(field.Key, "_", " ")
		var value string
		if err := json.Unmarshal(c.Wasm.QueryRaw(ctx, addr, []byte(field.Key)), &value); err != nil {
			return fmt.Errorf("read %s %s: %w", c.Label, name, err)
		}
		if value != field.Value {
			return fmt.Errorf("invalid %s %s at %s", c.Label, name, addr)
		}
	}
	return nil
}

func (c Contract[S]) takeEmptyAccount(ctx sdk.Context, addr sdk.AccAddress) (func(), error) {
	accounts := c.Wasm.AccountKeeper()
	acc := accounts.GetAccount(ctx, addr)
	if acc == nil {
		return func() {}, nil
	}
	ethAcc, isEth := acc.(eth.EthAccountI)
	if acc.GetSequence() != 0 || acc.GetPubKey() != nil || (isEth && ethAcc.Type() != eth.EthAccType_EOA) {
		return nil, fmt.Errorf("account in use at %s address %s", c.Label, addr)
	}
	accounts.SetAccount(ctx, authtypes.NewBaseAccount(addr, nil, acc.GetAccountNumber(), 0))
	return func() { accounts.SetAccount(ctx, acc) }, nil
}
