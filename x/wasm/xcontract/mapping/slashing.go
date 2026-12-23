package mapping

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"math/bits"
	"slices"

	gogotypes "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/types"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
)

// MissedChunkBits is the number of window slots in one x-slashing
// "chunks" record (m10). Slot i is chunk i/256, bit i%8 of byte (i%256)/8.
// The value is the raw 32 bytes; chunks without a miss are not stored.
const MissedChunkBits = 256

// SlashingParams is x-slashing's "params" item.
type SlashingParams struct {
	SignedBlocksWindow      string `json:"signed_blocks_window"`
	MinSignedPerWindow      string `json:"min_signed_per_window"`
	DowntimeJailDurationNs  string `json:"downtime_jail_duration_ns"`
	SlashFractionDoubleSign string `json:"slash_fraction_double_sign"`
	SlashFractionDowntime   string `json:"slash_fraction_downtime"`
}

// SigningInfo is an x-slashing "info" entry, keyed by the raw consensus
// address. Integers are strings, as cosmwasm Int64 and Int128 write them.
type SigningInfo struct {
	StartHeight         string `json:"start_height"`
	IndexOffset         string `json:"index_offset"`
	JailedUntilNs       string `json:"jailed_until_ns"`
	Tombstoned          bool   `json:"tombstoned"`
	MissedBlocksCounter string `json:"missed_blocks_counter"`
}

// SlashingTotals holds what the slashing walk proves.
type SlashingTotals struct {
	SigningInfos uint64
	MissedSlots  uint64
	StaleSlots   uint64 // false slots at or past the window, not carried
}

type slashingMapper struct {
	out      Sink
	window   int64
	counters map[string]int64 // missed counter per consensus address
	cur      []byte           // consensus address whose bitmap is buffered
	bitmap   []byte
	totals   SlashingTotals
}

// MapSlashing streams the x/slashing store into x-slashing records. It packs
// each validator's missed-block slots into chunks and checks that the set
// bits match the validator's missed counter.
func MapSlashing(store storetypes.KVStore, out Sink) (SlashingTotals, error) {
	m := &slashingMapper{out: out, window: -1, counters: map[string]int64{}}
	if err := walk("slashing", store, m.prefixes()); err != nil {
		return SlashingTotals{}, err
	}
	if err := m.flush(); err != nil {
		return SlashingTotals{}, err
	}
	if err := emit(out, ItemKey("authority"), GovModuleAddr.String()); err != nil {
		return SlashingTotals{}, err
	}
	for _, cons := range slices.Sorted(maps.Keys(m.counters)) {
		n := m.counters[cons]
		if n != 0 {
			return SlashingTotals{}, fmt.Errorf("slashing: %s counts %d misses, no slots set", sdk.ConsAddress(cons), n)
		}
	}
	return m.totals, nil
}

func (m *slashingMapper) prefixes() []Prefix {
	return []Prefix{
		{Key: slashingtypes.ParamsKey, Exact: true, Action: Move, Target: "params",
			Meaning: "slashing.Params", handle: m.params},
		{Key: slashingtypes.ValidatorSigningInfoKeyPrefix, Name: "len|consaddr", Action: Move, Target: "info",
			Meaning: "liveness record per validator (ValidatorSigningInfo)", handle: m.signingInfo},
		{Key: slashingtypes.ValidatorMissedBlockBitArrayKeyPrefix, Name: "len|consaddr|index(u64 LE)", Action: Move, Target: "chunks",
			Meaning: "one window slot, true if missed (BoolValue); packed into 256-slot chunks", handle: m.missed},
		{Key: slashingtypes.AddrPubkeyRelationKeyPrefix, Name: "len|consaddr", Action: Drop,
			Meaning: "consensus public key by address (Any); x-staking's validators hold it", handle: m.pubkey},
	}
}

func (m *slashingMapper) params(_, value []byte) error {
	var p slashingtypes.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if p.SignedBlocksWindow <= 0 {
		return fmt.Errorf("signed blocks window %d", p.SignedBlocksWindow)
	}
	m.window = p.SignedBlocksWindow
	return emit(m.out, ItemKey("params"), SlashingParams{
		SignedBlocksWindow:      fmt.Sprint(p.SignedBlocksWindow),
		MinSignedPerWindow:      decString(p.MinSignedPerWindow),
		DowntimeJailDurationNs:  fmt.Sprint(p.DowntimeJailDuration.Nanoseconds()),
		SlashFractionDoubleSign: decString(p.SlashFractionDoubleSign),
		SlashFractionDowntime:   decString(p.SlashFractionDowntime),
	})
}

func (m *slashingMapper) signingInfo(rest, value []byte) error {
	cons, tail, err := lpSplit(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	var s slashingtypes.ValidatorSigningInfo
	if err := s.Unmarshal(value); err != nil {
		return err
	}
	if len(cons) != 20 {
		return fmt.Errorf("consensus address of %d bytes", len(cons))
	}
	if s.Address != sdk.ConsAddress(cons).String() {
		return fmt.Errorf("signing info for %s stored under %s", s.Address, sdk.ConsAddress(cons))
	}
	if s.MissedBlocksCounter < 0 || s.IndexOffset < 0 {
		return fmt.Errorf("negative counter or offset")
	}
	m.counters[string(cons)] = s.MissedBlocksCounter
	m.totals.SigningInfos++
	return emit(m.out, MapKey("info", cons), SigningInfo{
		StartHeight: fmt.Sprint(s.StartHeight), IndexOffset: fmt.Sprint(s.IndexOffset),
		JailedUntilNs: unixNanos(s.JailedUntil), Tombstoned: s.Tombstoned,
		MissedBlocksCounter: fmt.Sprint(s.MissedBlocksCounter),
	})
}

func (m *slashingMapper) missed(rest, value []byte) error {
	cons, tail, err := lpSplit(rest)
	if err != nil {
		return err
	}
	if len(tail) != 8 {
		return fmt.Errorf("missed slot index length %d", len(tail))
	}
	if m.window < 0 {
		return fmt.Errorf("missed slot before params")
	}
	var b gogotypes.BoolValue
	if err := b.Unmarshal(value); err != nil {
		return err
	}
	if !bytes.Equal(cons, m.cur) {
		if err := m.flush(); err != nil {
			return err
		}
		m.cur = append([]byte{}, cons...)
		m.bitmap = make([]byte, (m.window+7)/8)
	}
	idx := binary.LittleEndian.Uint64(tail)
	if idx >= uint64(m.window) {
		if b.Value {
			return fmt.Errorf("missed slot %d outside window %d", idx, m.window)
		}
		m.totals.StaleSlots++
		return nil
	}
	if b.Value {
		m.bitmap[idx/8] |= 1 << (idx % 8)
	}
	return nil
}

// flush writes the buffered validator's nonzero chunks and checks its count.
func (m *slashingMapper) flush() error {
	if m.cur == nil {
		return nil
	}
	cons := sdk.ConsAddress(m.cur)
	want, ok := m.counters[string(m.cur)]
	if !ok {
		return fmt.Errorf("slashing: missed slots for %s without signing info", cons)
	}
	set := 0
	for _, b := range m.bitmap {
		set += bits.OnesCount8(b)
	}
	if int64(set) != want {
		return fmt.Errorf("slashing: %s has %d missed slots, counter says %d", cons, set, want)
	}
	m.counters[string(m.cur)] = 0
	m.totals.MissedSlots += uint64(set)
	const chunkBytes = MissedChunkBits / 8
	for i := 0; i < len(m.bitmap); i += chunkBytes {
		chunk := make([]byte, chunkBytes)
		copy(chunk, m.bitmap[i:min(i+chunkBytes, len(m.bitmap))])
		if bytes.Count(chunk, []byte{0}) == chunkBytes {
			continue
		}
		key := MapKey("chunks", m.cur, U32Key(uint32(i/chunkBytes)))
		if err := m.out(key, chunk); err != nil {
			return err
		}
	}
	m.cur = nil
	return nil
}

func (m *slashingMapper) pubkey(rest, value []byte) error {
	cons, tail, err := lpSplit(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	var a codectypes.Any
	if err := a.Unmarshal(value); err != nil {
		return err
	}
	pk, err := pubKeyFromAny(&a)
	if err != nil {
		return err
	}
	if !bytes.Equal(pk.Address(), cons) {
		return fmt.Errorf("public key address differs from its key")
	}
	return nil
}
