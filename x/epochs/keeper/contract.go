package keeper

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"time"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	contractRole = "x/epochs"
	contractSalt = "x-epochs"
	// The contract walks a handful of schedules and writes only due ones.
	contractGasLimit uint64 = 3_000_000
)

var (
	// nextDueKey is the x-epochs raw key holding the next deadline as 8-byte
	// big-endian signed Unix nanoseconds.
	nextDueKey = []byte("next_due_v1")
	// epochsPrefix is the cw-storage-plus prefix of the contract's epochs Map.
	epochsPrefix  = append([]byte{0, byte(len("epochs"))}, "epochs"...)
	beginBlockMsg = []byte(`{"begin_block":{}}`)
	nanosPerSec   = big.NewInt(int64(time.Second))
)

// ContractSender creates and instantiates the x-epochs contract.
func ContractSender() sdk.AccAddress { return authtypes.NewModuleAddress("x-epochs-adapter") }

// ContractAddr returns the x-epochs instance once the enabling upgrade ran.
func (k Keeper) ContractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	if k.wasm == nil {
		return nil, false
	}
	return k.wasm.XContract(ctx, contractRole)
}

// ContractDue reads the contract's deadline without entering the VM. A
// missing or malformed key counts as due, so the contract repairs it.
func (k Keeper) ContractDue(ctx sdk.Context, addr sdk.AccAddress) bool {
	raw := k.wasm.QueryRaw(ctx, addr, nextDueKey)
	if len(raw) != 8 {
		return true
	}
	return ctx.BlockTime().UnixNano() >= int64(binary.BigEndian.Uint64(raw))
}

// RunContractEpochs advances the contract's due schedules, then emits the
// legacy events and runs the hooks in the order of the native loop: for each
// schedule in identifier order, the end event, AfterEpochEnd, the start
// event and BeforeEpochStart. A failed call leaves every schedule unchanged.
func (k Keeper) RunContractEpochs(ctx sdk.Context, addr sdk.AccAddress) error {
	data, err := k.sudoContract(ctx, addr)
	if err != nil {
		return err
	}
	var res struct {
		Transitions []struct {
			Identifier   string  `json:"identifier"`
			EndedEpoch   *string `json:"ended_epoch"`
			StartedEpoch uint64  `json:"started_epoch,string"`
		} `json:"transitions"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return fmt.Errorf("decode x-epochs response: %w", err)
	}
	for _, t := range res.Transitions {
		if t.EndedEpoch != nil {
			ended, err := strconv.ParseUint(*t.EndedEpoch, 10, 64)
			if err != nil {
				return fmt.Errorf("decode x-epochs ended epoch: %w", err)
			}
			_ = ctx.EventManager().EmitTypedEvent(&epochs.EventEpochEnd{EpochNumber: ended})
			k.AfterEpochEnd(ctx, t.Identifier, ended)
		}
		_ = ctx.EventManager().EmitTypedEvent(&epochs.EventEpochStart{
			EpochNumber:    t.StartedEpoch,
			EpochStartTime: ctx.BlockTime(),
		})
		k.BeforeEpochStart(ctx, t.Identifier, t.StartedEpoch)
	}
	return nil
}

// sudoContract runs begin_block with its own gas budget, because the block
// meter is infinite, and drops the Wasm events so only legacy events remain.
func (k Keeper) sudoContract(ctx sdk.Context, addr sdk.AccAddress) (data []byte, err error) {
	meter := sdk.NewGasMeter(contractGasLimit)
	defer func() {
		if recovered := recover(); recovered != nil {
			if _, ok := recovered.(sdk.ErrorOutOfGas); !ok {
				panic(recovered)
			}
			err = fmt.Errorf("x-epochs exceeded gas limit %d", contractGasLimit)
		}
	}()
	cache, commit := ctx.WithGasMeter(meter).CacheContext()
	data, err = k.wasm.Sudo(cache.WithEventManager(sdk.NewEventManager()), addr, beginBlockMsg)
	if err != nil {
		return nil, fmt.Errorf("x-epochs begin_block: %w", err)
	}
	commit()
	return data, nil
}

// ActivateContract moves the schedules into the embedded contract during the
// enabling upgrade.
func (k Keeper) ActivateContract(ctx sdk.Context) error {
	if addr, active := k.ContractAddr(ctx); active {
		return k.validateContract(ctx, addr, sha256.Sum256(epochs.ContractWasm()))
	}
	return k.InitContract(ctx, true)
}

// InitContract runs after Wasm genesis. With a registered instance the
// contract's schedules win and module genesis records are dropped. Without
// one it installs the contract only when create is set.
func (k Keeper) InitContract(ctx sdk.Context, create bool) error {
	if k.wasm == nil {
		return nil
	}
	wasm := k.wasm
	code := epochs.ContractWasm()
	hash := sha256.Sum256(code)
	if addr, active := k.ContractAddr(ctx); active {
		if err := k.validateContract(ctx, addr, hash); err != nil {
			return err
		}
		k.clearRecords(ctx)
		return nil
	}
	if !create {
		return nil
	}

	cache, commit := ctx.CacheContext()
	creator := ContractSender()
	legacy := k.AllEpochInfos(cache)
	records := make([]contractEpoch, len(legacy))
	for i, epoch := range legacy {
		records[i] = toContract(epoch)
	}
	msg, err := json.Marshal(map[string]any{"epochs": records})
	if err != nil {
		return fmt.Errorf("encode x-epochs instantiate message: %w", err)
	}
	bootstrap := wasmkeeper.NewGovPermissionKeeper(wasm)
	codeID, _, err := bootstrap.Create(cache, creator, code, &wasmtypes.AccessConfig{
		Permission: wasmtypes.AccessTypeNobody,
	})
	if err != nil {
		return fmt.Errorf("store x-epochs code: %w", err)
	}
	addr, _, err := bootstrap.Instantiate2(cache, codeID, creator, nil, msg, "x-epochs", nil, []byte(contractSalt), false)
	if err != nil {
		return fmt.Errorf("instantiate x-epochs: %w", err)
	}
	if err := k.validateContract(cache, addr, hash); err != nil {
		return err
	}
	imported, err := k.contractEpochs(cache, addr)
	if err != nil {
		return err
	}
	if len(imported) != len(legacy) {
		return fmt.Errorf("x-epochs imported %d schedules, want %d", len(imported), len(legacy))
	}
	for i := range legacy {
		want, _ := legacy[i].Marshal()
		got, _ := imported[i].Marshal()
		if !bytes.Equal(want, got) {
			return fmt.Errorf("x-epochs schedule %q differs from legacy state", legacy[i].Identifier)
		}
	}
	k.clearRecords(cache)
	if err := wasm.RegisterXContract(cache, contractRole, addr); err != nil {
		return err
	}
	if err := bootstrap.PinCode(cache, codeID); err != nil {
		return fmt.Errorf("pin x-epochs: %w", err)
	}
	commit()
	return nil
}

func (k Keeper) clearRecords(ctx sdk.Context) {
	var ids []string
	k.IterateEpochInfo(ctx, func(_ int64, epoch epochs.EpochInfo) bool {
		ids = append(ids, epoch.Identifier)
		return false
	})
	for _, id := range ids {
		_ = k.Epochs.Delete(ctx, id)
	}
}

// A different code hash needs a migration that this adapter cannot verify.
func (k Keeper) validateContract(ctx sdk.Context, addr sdk.AccAddress, hash [32]byte) error {
	info := k.wasm.GetContractInfo(ctx, addr)
	if info == nil {
		return fmt.Errorf("missing registered x/epochs instance")
	}
	code := k.wasm.GetCodeInfo(ctx, info.CodeID)
	if info.Creator != ContractSender().String() || info.Admin != "" ||
		code == nil || !bytes.Equal(code.CodeHash, hash[:]) {
		return fmt.Errorf("incompatible x-epochs contract metadata, migration required")
	}
	return nil
}

// contractEpochs reads the schedules from contract storage in identifier
// order. Raw reads need no block time, so genesis export can use them.
func (k Keeper) contractEpochs(ctx sdk.Context, addr sdk.AccAddress) (out []epochs.EpochInfo, err error) {
	k.wasm.IterateContractState(ctx, addr, func(key, value []byte) bool {
		if !bytes.HasPrefix(key, epochsPrefix) {
			return false
		}
		var record contractEpoch
		if err = json.Unmarshal(value, &record); err != nil {
			err = fmt.Errorf("decode x-epochs schedule: %w", err)
			return true
		}
		var epoch epochs.EpochInfo
		if epoch, err = record.info(); err != nil {
			return true
		}
		out = append(out, epoch)
		return false
	})
	return out, err
}

// contractEpoch is the x-epochs EpochInfo JSON layout.
type contractEpoch struct {
	Identifier              string `json:"identifier"`
	StartTimeNs             string `json:"start_time_ns"`
	DurationNs              int64  `json:"duration_ns,string"`
	CurrentEpoch            uint64 `json:"current_epoch,string"`
	CurrentEpochStartTimeNs string `json:"current_epoch_start_time_ns"`
	EpochCountingStarted    bool   `json:"epoch_counting_started"`
	CurrentEpochStartHeight int64  `json:"current_epoch_start_height,string"`
}

func toContract(e epochs.EpochInfo) contractEpoch {
	return contractEpoch{
		Identifier:              e.Identifier,
		StartTimeNs:             unixNanos(e.StartTime),
		DurationNs:              int64(e.Duration),
		CurrentEpoch:            e.CurrentEpoch,
		CurrentEpochStartTimeNs: unixNanos(e.CurrentEpochStartTime),
		EpochCountingStarted:    e.EpochCountingStarted,
		CurrentEpochStartHeight: e.CurrentEpochStartHeight,
	}
}

func (c contractEpoch) info() (epochs.EpochInfo, error) {
	start, err := fromUnixNanos(c.StartTimeNs)
	if err != nil {
		return epochs.EpochInfo{}, err
	}
	current, err := fromUnixNanos(c.CurrentEpochStartTimeNs)
	if err != nil {
		return epochs.EpochInfo{}, err
	}
	return epochs.EpochInfo{
		Identifier:              c.Identifier,
		StartTime:               start,
		Duration:                time.Duration(c.DurationNs),
		CurrentEpoch:            c.CurrentEpoch,
		CurrentEpochStartTime:   current,
		EpochCountingStarted:    c.EpochCountingStarted,
		CurrentEpochStartHeight: c.CurrentEpochStartHeight,
	}, nil
}

// unixNanos covers the zero Go time, which time.Time.UnixNano cannot.
func unixNanos(t time.Time) string {
	n := new(big.Int).Mul(big.NewInt(t.Unix()), nanosPerSec)
	return n.Add(n, big.NewInt(int64(t.Nanosecond()))).String()
}

func fromUnixNanos(s string) (time.Time, error) {
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return time.Time{}, fmt.Errorf("invalid x-epochs timestamp %q", s)
	}
	sec, nsec := new(big.Int).DivMod(n, nanosPerSec, new(big.Int))
	if !sec.IsInt64() {
		return time.Time{}, fmt.Errorf("x-epochs timestamp %q out of range", s)
	}
	return time.Unix(sec.Int64(), nsec.Int64()).UTC(), nil
}
