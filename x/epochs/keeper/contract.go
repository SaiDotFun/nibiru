package keeper

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"time"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

const (
	contractRole = "x/epochs"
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
// The lookup is free, so callers pay the same gas before activation.
func (k Keeper) ContractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	if k.wasm == nil {
		return nil, false
	}
	// A separate meter keeps reads costing what they did before activation.
	return k.wasm.XContract(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), contractRole)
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
// It returns the gas the contract call used, which the block meter omits.
func (k Keeper) RunContractEpochs(ctx sdk.Context, addr sdk.AccAddress) (uint64, error) {
	data, gas, err := k.sudoContract(ctx, addr)
	if err != nil {
		return gas, err
	}
	var res struct {
		Transitions []struct {
			Identifier   string  `json:"identifier"`
			EndedEpoch   *string `json:"ended_epoch"`
			StartedEpoch uint64  `json:"started_epoch,string"`
		} `json:"transitions"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return gas, fmt.Errorf("decode x-epochs response: %w", err)
	}
	for _, t := range res.Transitions {
		if t.EndedEpoch != nil {
			ended, err := strconv.ParseUint(*t.EndedEpoch, 10, 64)
			if err != nil {
				return gas, fmt.Errorf("decode x-epochs ended epoch: %w", err)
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
	return gas, nil
}

// sudoContract runs begin_block with its own gas budget, because the block
// meter is infinite, and drops the Wasm events so only legacy events remain.
func (k Keeper) sudoContract(ctx sdk.Context, addr sdk.AccAddress) (data []byte, gas uint64, err error) {
	meter := sdk.NewGasMeter(contractGasLimit)
	defer func() {
		gas = meter.GasConsumedToLimit()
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
		return nil, 0, fmt.Errorf("x-epochs begin_block: %w", err)
	}
	commit()
	return data, 0, nil
}

// Contract describes the embedded x-epochs contract. It instantiates empty
// and takes the schedules as raw Map records, so the Go loop's records move
// byte for byte; the first block after activation writes the deadline key.
func (k Keeper) Contract() xcontract.Contract[xcontract.None] {
	return xcontract.Contract[xcontract.None]{
		Wasm:           k.wasm,
		Role:           contractRole,
		Label:          "x-epochs",
		Creator:        ContractSender(),
		Code:           epochs.ContractWasm(),
		Store:          k.storeKey,
		LegacyPrefixes: [][]byte{epochs.KeyPrefixEpoch},
		Records: func(ctx sdk.Context, emit xcontract.Emit) (err error) {
			k.IterateEpochInfo(ctx, func(_ int64, epoch epochs.EpochInfo) bool {
				var value []byte
				if err = epoch.Validate(); err == nil {
					value, err = json.Marshal(toContract(epoch))
				}
				if err == nil {
					err = emit(append(bytes.Clone(epochsPrefix), epoch.Identifier...), value)
				}
				return err != nil
			})
			return err
		},
	}
}

// ActivateContract moves the schedules into the embedded contract during the
// enabling upgrade.
func (k Keeper) ActivateContract(ctx sdk.Context) error {
	return k.Contract().Activate(ctx)
}

// InitContract restores the binding after Wasm genesis, or installs the
// contract when create is set and it does not exist yet.
func (k Keeper) InitContract(ctx sdk.Context, create bool) error {
	if k.wasm == nil {
		return nil
	}
	return k.Contract().Init(ctx, create)
}

// contractEpoch reads one schedule with a single raw read. Callers in
// BeginBlock get an error, never a panic.
func (k Keeper) contractEpoch(ctx sdk.Context, addr sdk.AccAddress, identifier string) (epochs.EpochInfo, error) {
	raw := k.wasm.QueryRaw(ctx, addr, append(bytes.Clone(epochsPrefix), identifier...))
	if raw == nil {
		return epochs.EpochInfo{}, fmt.Errorf("epoch with identifier %s not found", identifier)
	}
	var record contractEpoch
	if err := json.Unmarshal(raw, &record); err != nil {
		return epochs.EpochInfo{}, fmt.Errorf("decode x-epochs schedule: %w", err)
	}
	return record.info()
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
