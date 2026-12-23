package mapping

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/bits"

	gogotypes "github.com/cosmos/gogoproto/types"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
)

// MissedChunkBits is the number of window slots in one "missed_chunks"
// record. Slot i is chunk i/1024, bit i%1024: byte (i%1024)/8, mask
// 1<<(i%8). All-zero chunks are not stored.
const MissedChunkBits = 1024

// SlashingParams is x-slashing's "params" item.
type SlashingParams struct {
	SignedBlocksWindow        int64  `json:"signed_blocks_window"`
	MinSignedPerWindow        string `json:"min_signed_per_window"`
	DowntimeJailDurationNanos string `json:"downtime_jail_duration_nanos"`
	SlashFractionDoubleSign   string `json:"slash_fraction_double_sign"`
	SlashFractionDowntime     string `json:"slash_fraction_downtime"`
}

// SigningInfo is an x-slashing "signing_infos" entry, keyed by consensus
// address.
type SigningInfo struct {
	StartHeight         int64  `json:"start_height"`
	IndexOffset         int64  `json:"index_offset"`
	JailedUntil         string `json:"jailed_until"`
	Tombstoned          bool   `json:"tombstoned"`
	MissedBlocksCounter int64  `json:"missed_blocks_counter"`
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
	for cons, n := range m.counters {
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
		{Key: slashingtypes.ValidatorSigningInfoKeyPrefix, Name: "len|consaddr", Action: Move, Target: "signing_infos",
			Meaning: "liveness record per validator (ValidatorSigningInfo)", handle: m.signingInfo},
		{Key: slashingtypes.ValidatorMissedBlockBitArrayKeyPrefix, Name: "len|consaddr|index(u64 LE)", Action: Move, Target: "missed_chunks",
			Meaning: "one window slot, true if missed (BoolValue); packed into 1024-bit chunks", handle: m.missed},
		{Key: slashingtypes.AddrPubkeyRelationKeyPrefix, Name: "len|consaddr", Action: Move, Target: "pubkeys",
			Meaning: "consensus public key by address (Any)", handle: m.pubkey},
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
		SignedBlocksWindow:        p.SignedBlocksWindow,
		MinSignedPerWindow:        decString(p.MinSignedPerWindow),
		DowntimeJailDurationNanos: fmt.Sprint(p.DowntimeJailDuration.Nanoseconds()),
		SlashFractionDoubleSign:   decString(p.SlashFractionDoubleSign),
		SlashFractionDowntime:     decString(p.SlashFractionDowntime),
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
	if s.Address != sdk.ConsAddress(cons).String() {
		return fmt.Errorf("signing info for %s stored under %s", s.Address, sdk.ConsAddress(cons))
	}
	if s.MissedBlocksCounter < 0 || s.IndexOffset < 0 {
		return fmt.Errorf("negative counter or offset")
	}
	jailed, err := nanos(s.JailedUntil)
	if err != nil {
		return err
	}
	m.counters[string(cons)] = s.MissedBlocksCounter
	m.totals.SigningInfos++
	return emit(m.out, MapKey("signing_infos", []byte(s.Address)), SigningInfo{
		StartHeight: s.StartHeight, IndexOffset: s.IndexOffset, JailedUntil: jailed,
		Tombstoned: s.Tombstoned, MissedBlocksCounter: s.MissedBlocksCounter,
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
		key := MapKey("missed_chunks", []byte(cons.String()), U64Key(uint64(i/chunkBytes)))
		if err := emit(m.out, key, chunk); err != nil {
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
	pk, cpk, err := pubKeyFromAny(&a)
	if err != nil {
		return err
	}
	if !bytes.Equal(cpk.Address(), cons) {
		return fmt.Errorf("public key address differs from its key")
	}
	return emit(m.out, MapKey("pubkeys", []byte(sdk.ConsAddress(cons).String())), pk)
}
