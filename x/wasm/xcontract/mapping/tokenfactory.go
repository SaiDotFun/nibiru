package mapping

import (
	"fmt"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
	tftypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
)

// TFParams is x-tokenfactory's "params" item (m7).
type TFParams struct {
	DenomCreationGasConsume string `json:"denom_creation_gas_consume"`
}

// TFTotals holds what the tokenfactory walk proves.
type TFTotals struct {
	Denoms uint64
}

type tfMapper struct {
	store, bank storetypes.KVStore
	out         Sink
	totals      TFTotals
}

// MapTokenFactory streams the x/tokenfactory store into x-tokenfactory
// records (m7): "params", "authority" and "admins" by full denom, where ""
// means nobody. The denom itself names its creator, so x-tokenfactory keeps
// no denom record. Every denom must have an admin record and bank metadata,
// and the creator set and index must match the denoms.
func MapTokenFactory(store, bank storetypes.KVStore, out Sink) (TFTotals, error) {
	m := &tfMapper{store: store, bank: bank, out: out}
	if err := walk("tokenfactory", store, m.prefixes()); err != nil {
		return TFTotals{}, err
	}
	return m.totals, emit(out, ItemKey("authority"), GovModuleAddr.String())
}

func ns(n collections.Namespace) []byte { return n.Prefix() }

// itemKey is where an x/collections Item lives: its namespace, then u64 0.
func itemKey(n collections.Namespace) []byte { return append(n.Prefix(), make([]byte, 8)...) }

func (m *tfMapper) prefixes() []Prefix {
	return []Prefix{
		{Key: ns(tftypes.KeyPrefixDenom), Name: "denom|0x00", Action: Check,
			Meaning: "creator and subdenom of each denom (TFDenom); the denom text holds both", handle: m.denom},
		{Key: ns(tftypes.KeyPrefixCreator), Name: "creator|0x00", Action: Check,
			Meaning: "set of creators; each must own a denom", handle: m.creator},
		{Key: itemKey(tftypes.KeyPrefixModuleParams), Exact: true, Action: Move, Target: "params",
			Meaning: "tokenfactory ModuleParams", handle: m.params},
		{Key: ns(tftypes.KeyPrefixDenomAdmin), Name: "denom|0x00", Action: Move, Target: "admins",
			Meaning: "admin of each denom (DenomAuthorityMetadata)", handle: m.admin},
		{Key: ns(tftypes.KeyPrefixCreatorIndexer), Name: "creator|0x00|denom|0x00", Action: Check,
			Meaning: "denoms by creator; must match the denom's creator", handle: m.index},
	}
}

func cstrOnly(rest []byte) (string, error) {
	s, tail, err := cstrSplit(rest)
	if err != nil {
		return "", err
	}
	return s, noRest(tail)
}

func (m *tfMapper) getDenom(denom string) (*tftypes.TFDenom, error) {
	bz := m.store.Get(joinKey(ns(tftypes.KeyPrefixDenom), collections.StringKeyEncoder.Encode(denom)))
	if bz == nil {
		return nil, fmt.Errorf("no denom %s", denom)
	}
	var d tftypes.TFDenom
	return &d, d.Unmarshal(bz)
}

func (m *tfMapper) denom(rest, value []byte) error {
	denom, err := cstrOnly(rest)
	if err != nil {
		return err
	}
	var d tftypes.TFDenom
	if err := d.Unmarshal(value); err != nil {
		return err
	}
	if err := d.Validate(); err != nil {
		return err
	}
	if d.Denom().String() != denom {
		return fmt.Errorf("denom %s stored under %s", d.Denom(), denom)
	}
	if !m.store.Has(joinKey(ns(tftypes.KeyPrefixDenomAdmin), rest)) {
		return fmt.Errorf("denom without an admin record")
	}
	if m.bank != nil && !m.bank.Has(append(append([]byte{}, banktypes.DenomMetadataPrefix...), denom...)) {
		return fmt.Errorf("denom without bank metadata")
	}
	if !m.store.Has(append(append(ns(tftypes.KeyPrefixCreatorIndexer),
		collections.StringKeyEncoder.Encode(d.Creator)...), rest...)) {
		return fmt.Errorf("denom missing from the creator index")
	}
	m.totals.Denoms++
	return nil
}

func (m *tfMapper) creator(rest, value []byte) error {
	creator, err := cstrOnly(rest)
	if err != nil {
		return err
	}
	if len(value) != 0 {
		return fmt.Errorf("creator set value %x", value)
	}
	it := storetypes.KVStorePrefixIterator(m.store,
		append(ns(tftypes.KeyPrefixCreatorIndexer), collections.StringKeyEncoder.Encode(creator)...))
	defer it.Close()
	if !it.Valid() {
		return fmt.Errorf("creator %s owns no denom", creator)
	}
	return nil
}

func (m *tfMapper) params(_, value []byte) error {
	var p tftypes.ModuleParams
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	return emit(m.out, ItemKey("params"), TFParams{DenomCreationGasConsume: fmt.Sprint(p.DenomCreationGasConsume)})
}

func (m *tfMapper) admin(rest, value []byte) error {
	denom, err := cstrOnly(rest)
	if err != nil {
		return err
	}
	var a tftypes.DenomAuthorityMetadata
	if err := a.Unmarshal(value); err != nil {
		return err
	}
	if _, err := m.getDenom(denom); err != nil {
		return fmt.Errorf("admin record without a denom: %w", err)
	}
	if a.Admin != "" {
		if _, err := sdk.AccAddressFromBech32(a.Admin); err != nil {
			return err
		}
	}
	return emit(m.out, MapKey("admins", []byte(denom)), a.Admin)
}

func (m *tfMapper) index(rest, value []byte) error {
	creator, tail, err := cstrSplit(rest)
	if err != nil {
		return err
	}
	denom, err := cstrOnly(tail)
	if err != nil {
		return err
	}
	d, err := m.getDenom(denom)
	if err != nil {
		return err
	}
	if d.Creator != creator {
		return fmt.Errorf("index names creator %s, denom has %s", creator, d.Creator)
	}
	return nil
}
