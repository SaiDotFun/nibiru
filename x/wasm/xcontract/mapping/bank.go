package mapping

import (
	"fmt"
	"math/big"

	sdkmath "cosmossdk.io/math"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/address"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
)

// NIBI moves to x-bank in wei: unibi balance * 10^12 + the wei remainder.
const nibiDenom = "unibi"

var (
	weiPerUnibi    = sdkmath.NewIntWithDecimal(1, 12)
	bankWeiPrefix  = []byte{15} // NAMESPACE_BALANCE_WEI in x/bank/keeper
	intValueLength = len(collections.IntValueEncoder.Encode(sdkmath.ZeroInt()))
)

// BankParams is x-bank's "params" item.
type BankParams struct {
	DefaultSendEnabled bool `json:"default_send_enabled"`
}

// DenomUnit and Metadata mirror the bank metadata fields.
type DenomUnit struct {
	Denom    string   `json:"denom"`
	Exponent uint32   `json:"exponent"`
	Aliases  []string `json:"aliases"`
}

type Metadata struct {
	Description string      `json:"description"`
	DenomUnits  []DenomUnit `json:"denom_units"`
	Base        string      `json:"base"`
	Display     string      `json:"display"`
	Name        string      `json:"name"`
	Symbol      string      `json:"symbol"`
	URI         string      `json:"uri"`
	URIHash     string      `json:"uri_hash"`
}

// BankTotals is what the bank walk proves and what other modules reconcile
// against.
type BankTotals struct {
	Supply     sdk.Coins // Go supply, unibi in unibi
	WeiSupply  sdkmath.Int
	Accounts   uint64 // balance records written
	WeiRemains uint64 // nonzero wei remainders seen
}

type bankMapper struct {
	store  storetypes.KVStore
	out    Sink
	supply map[string]sdkmath.Int
	sums   map[string]sdkmath.Int
	weiSum sdkmath.Int
	totals BankTotals
}

// MapBank streams the x/bank store into x-bank records and checks that every
// denom's balances add up to its supply.
func MapBank(store storetypes.KVStore, out Sink) (BankTotals, error) {
	m := &bankMapper{
		store: store, out: out,
		supply: map[string]sdkmath.Int{}, sums: map[string]sdkmath.Int{},
		weiSum: sdkmath.ZeroInt(),
	}
	if err := walk("bank", store, m.prefixes()); err != nil {
		return BankTotals{}, err
	}
	return m.finish()
}

func (m *bankMapper) prefixes() []Prefix {
	return []Prefix{
		{Key: banktypes.SupplyKey, Name: "denom", Action: Move, Target: "supply",
			Meaning: "total supply per denom (math.Int)", handle: m.supplyEntry},
		{Key: banktypes.DenomMetadataPrefix, Name: "denom", Action: Move, Target: "metadata",
			Meaning: "denom metadata (bank.Metadata)", handle: m.metadata},
		{Key: banktypes.BalancesPrefix, Name: "len|addr|denom", Action: Move, Target: "balances",
			Meaning: "account balance per denom (math.Int); unibi joins the wei remainder", handle: m.balance},
		{Key: banktypes.DenomAddressPrefix, Name: "denom|0x00|len|addr", Action: Check,
			Meaning: "reverse index of holders per denom; must match a balance", handle: m.denomAddr},
		{Key: banktypes.SendEnabledPrefix, Name: "denom", Action: Move, Target: "send_enabled",
			Meaning: "per-denom send flag (bool byte)", handle: m.sendEnabled},
		{Key: banktypes.ParamsKey, Exact: true, Action: Move, Target: "params",
			Meaning: "bank.Params", handle: m.params},
		{Key: bankWeiPrefix, Name: "bech32|0x00", Action: Move, Target: "balances",
			Meaning: "NIBI wei remainder below 10^12 per account (Nibiru)", handle: m.wei},
	}
}

func decodeInt(bz []byte) (sdkmath.Int, error) {
	var v sdkmath.Int
	if err := v.Unmarshal(bz); err != nil {
		return v, err
	}
	if v.IsNegative() {
		return v, fmt.Errorf("negative amount %s", v)
	}
	return v, nil
}

func (m *bankMapper) supplyEntry(rest, value []byte) error {
	denom := string(rest)
	if err := sdk.ValidateDenom(denom); err != nil {
		return err
	}
	amt, err := decodeInt(value)
	if err != nil {
		return err
	}
	m.supply[denom] = amt
	if denom == nibiDenom {
		return nil // written in finish, once the wei remainders are summed
	}
	return emit(m.out, MapKey("supply", []byte(denom)), amt.String())
}

func (m *bankMapper) metadata(rest, value []byte) error {
	var md banktypes.Metadata
	if err := md.Unmarshal(value); err != nil {
		return err
	}
	if md.Base != string(rest) {
		return fmt.Errorf("metadata base %q stored under %q", md.Base, rest)
	}
	out := Metadata{
		Description: md.Description, Base: md.Base, Display: md.Display,
		Name: md.Name, Symbol: md.Symbol, URI: md.URI, URIHash: md.URIHash,
		DenomUnits: []DenomUnit{},
	}
	for _, u := range md.DenomUnits {
		aliases := u.Aliases
		if aliases == nil {
			aliases = []string{}
		}
		out.DenomUnits = append(out.DenomUnits, DenomUnit{Denom: u.Denom, Exponent: u.Exponent, Aliases: aliases})
	}
	return emit(m.out, MapKey("metadata", rest), out)
}

func (m *bankMapper) balance(rest, value []byte) error {
	addr, denomBz, err := lpSplit(rest)
	if err != nil {
		return err
	}
	denom := string(denomBz)
	if err := sdk.ValidateDenom(denom); err != nil {
		return err
	}
	amt, err := decodeInt(value)
	if err != nil {
		return err
	}
	if amt.IsZero() {
		return fmt.Errorf("zero balance stored")
	}
	if !m.store.Has(denomAddrKey(denom, addr)) {
		return fmt.Errorf("balance has no denom-address index entry")
	}
	sum, ok := m.sums[denom]
	if !ok {
		sum = sdkmath.ZeroInt()
	}
	m.sums[denom] = sum.Add(amt)
	if denom == nibiDenom {
		wei, err := m.weiAt(addr)
		if err != nil {
			return err
		}
		amt = amt.Mul(weiPerUnibi).Add(wei)
	}
	m.totals.Accounts++
	return emit(m.out, MapKey("balances", []byte(sdk.AccAddress(addr).String()), denomBz), amt.String())
}

func denomAddrKey(denom string, addr []byte) []byte {
	key := append(banktypes.CreateDenomAddressPrefix(denom), address.MustLengthPrefix(addr)...)
	return key
}

func (m *bankMapper) denomAddr(rest, value []byte) error {
	i := 0
	for i < len(rest) && rest[i] != 0 {
		i++
	}
	if i == len(rest) {
		return fmt.Errorf("denom not terminated")
	}
	addr, tail, err := lpSplit(rest[i+1:])
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	if !m.store.Has(banktypes.CreatePrefixedAccountStoreKey(addr, rest[:i])) {
		return fmt.Errorf("index entry without a balance")
	}
	return nil
}

func (m *bankMapper) sendEnabled(rest, value []byte) error {
	if len(value) != 1 || value[0] > 1 {
		return fmt.Errorf("send-enabled value %x is not a bool", value)
	}
	return emit(m.out, MapKey("send_enabled", rest), value[0] == 1)
}

func (m *bankMapper) params(_, value []byte) error {
	var p banktypes.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if len(p.SendEnabled) != 0 {
		return fmt.Errorf("deprecated send_enabled list in params")
	}
	return emit(m.out, ItemKey("params"), BankParams{DefaultSendEnabled: p.DefaultSendEnabled})
}

func (m *bankMapper) weiAt(addr sdk.AccAddress) (sdkmath.Int, error) {
	bz := m.store.Get(append(append([]byte{}, bankWeiPrefix...), collections.AccAddressKeyEncoder.Encode(addr)...))
	if bz == nil {
		return sdkmath.ZeroInt(), nil
	}
	return decodeWei(bz)
}

func decodeWei(bz []byte) (sdkmath.Int, error) {
	if len(bz) != intValueLength {
		return sdkmath.Int{}, fmt.Errorf("wei value length %d", len(bz))
	}
	v := sdkmath.NewIntFromBigInt(new(big.Int).SetBytes(bz))
	if v.GTE(weiPerUnibi) {
		return v, fmt.Errorf("wei remainder %s not below 10^12", v)
	}
	return v, nil
}

// wei handles the remainder store. Accounts that also hold unibi were
// written by balance; the rest get a NIBI balance of the remainder alone.
func (m *bankMapper) wei(rest, value []byte) error {
	bech, tail, err := cstrSplit(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	addr, err := sdk.AccAddressFromBech32(bech)
	if err != nil {
		return err
	}
	wei, err := decodeWei(value)
	if err != nil {
		return err
	}
	m.weiSum = m.weiSum.Add(wei)
	if wei.IsZero() {
		return nil
	}
	m.totals.WeiRemains++
	if m.store.Has(banktypes.CreatePrefixedAccountStoreKey(addr, []byte(nibiDenom))) {
		return nil
	}
	m.totals.Accounts++
	return emit(m.out, MapKey("balances", []byte(bech), []byte(nibiDenom)), wei.String())
}

func (m *bankMapper) finish() (BankTotals, error) {
	for denom, sum := range m.sums {
		if s, ok := m.supply[denom]; !ok || !s.Equal(sum) {
			return BankTotals{}, fmt.Errorf("bank: %s balances sum to %s, supply is %v", denom, sum, m.supply[denom])
		}
	}
	coins := sdk.Coins{}
	for denom, s := range m.supply {
		if _, ok := m.sums[denom]; !ok && !s.IsZero() {
			return BankTotals{}, fmt.Errorf("bank: %s has supply %s and no balances", denom, s)
		}
		coins = append(coins, sdk.NewCoin(denom, s))
	}
	m.totals.Supply = coins.Sort()
	unibi, ok := m.supply[nibiDenom]
	if !ok {
		unibi = sdkmath.ZeroInt()
	}
	m.totals.WeiSupply = unibi.Mul(weiPerUnibi).Add(m.weiSum)
	if ok || !m.weiSum.IsZero() {
		if err := emit(m.out, MapKey("supply", []byte(nibiDenom)), m.totals.WeiSupply.String()); err != nil {
			return BankTotals{}, err
		}
	}
	return m.totals, nil
}

// bankBalance reads one balance from the x/bank store by point lookup.
func bankBalance(store storetypes.KVStore, addr sdk.AccAddress, denom string) (sdkmath.Int, error) {
	bz := store.Get(banktypes.CreatePrefixedAccountStoreKey(addr, []byte(denom)))
	if bz == nil {
		return sdkmath.ZeroInt(), nil
	}
	return decodeInt(bz)
}

// bankCoins reads all balances of one account by a bounded prefix scan.
func bankCoins(store storetypes.KVStore, addr sdk.AccAddress) (sdk.Coins, error) {
	prefix := banktypes.CreateAccountBalancesPrefix(addr)
	it := storetypes.KVStorePrefixIterator(store, prefix)
	defer it.Close()
	coins := sdk.Coins{}
	for ; it.Valid(); it.Next() {
		amt, err := decodeInt(it.Value())
		if err != nil {
			return nil, err
		}
		coins = append(coins, sdk.NewCoin(string(it.Key()[len(prefix):]), amt))
	}
	return coins, nil
}
