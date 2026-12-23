package mapping

import (
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/address"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
)

const nibiDenom = "unibi"

var (
	weiPerUnibi    = sdkmath.NewIntWithDecimal(1, 12)
	bankWeiPrefix  = []byte{15} // NAMESPACE_BALANCE_WEI in x/bank/keeper
	intValueLength = len(collections.IntValueEncoder.Encode(sdkmath.ZeroInt()))
)

// BankPolicy is x-bank's "policy" item. It replaces the Go params (0x05) and
// send-enabled flags (0x04) and holds what Go keeps in memory.
type BankPolicy struct {
	Authority          string          `json:"authority"`
	DefaultSendEnabled bool            `json:"default_send_enabled"`
	SendEnabled        map[string]bool `json:"send_enabled"`
	Blocked            []string        `json:"blocked"`
}

// BankTotals is what the bank walk proves and what other modules reconcile
// against.
type BankTotals struct {
	Supply   sdk.Coins
	NetWei   sdkmath.Int // x-bank's "net_wei"; the EVM's NetWeiBlockDelta
	Balances uint64
}

type bankMapper struct {
	store   storetypes.KVStore
	out     Sink
	policy  BankPolicy
	params  bool
	supply  map[string]sdkmath.Int
	sums    map[string]sdkmath.Int
	weiSum  sdkmath.Int
	balance uint64
}

// MapBank streams the x/bank store into x-bank records. Supply, metadata,
// balances, the holder index and wei remainders keep their Go keys and
// bytes; legacy protobuf balances become decimal text. The send flags and
// params fold into "policy" with the gov authority and the blocked
// addresses, which Go keeps in memory. Balances must add up to supply.
func MapBank(store storetypes.KVStore, blocked []string, out Sink) (BankTotals, error) {
	list := append([]string{}, blocked...)
	sort.Strings(list)
	m := &bankMapper{
		store: store, out: out,
		policy: BankPolicy{
			Authority: GovModuleAddr.String(), SendEnabled: map[string]bool{}, Blocked: list,
		},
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
		{Key: banktypes.SupplyKey, Name: "denom", Action: Copy,
			Meaning: "total supply per denom (decimal text)", handle: m.supplyEntry},
		{Key: banktypes.DenomMetadataPrefix, Name: "denom", Action: Copy,
			Meaning: "denom metadata (bank.Metadata)", handle: m.metadata},
		{Key: banktypes.BalancesPrefix, Name: "len|addr|denom", Action: Copy,
			Meaning: "account balance per denom (decimal text; legacy Coin rewritten)", handle: m.balanceEntry},
		{Key: banktypes.DenomAddressPrefix, Name: "denom|0x00|len|addr", Action: Copy,
			Meaning: "holders per denom; must match a balance", handle: m.denomAddr},
		{Key: banktypes.SendEnabledPrefix, Name: "denom", Action: Move, Target: "policy",
			Meaning: "per-denom send flag (bool byte)", handle: m.sendEnabled},
		{Key: banktypes.ParamsKey, Exact: true, Action: Move, Target: "policy",
			Meaning: "bank.Params", handle: m.paramsEntry},
		{Key: bankWeiPrefix, Name: "bech32|0x00", Action: Copy,
			Meaning: "NIBI wei below one unibi per account, 32-byte big endian", handle: m.wei},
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

func addTo(sums map[string]sdkmath.Int, denom string, amt sdkmath.Int) {
	if s, ok := sums[denom]; ok {
		amt = s.Add(amt)
	}
	sums[denom] = amt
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
	if amt.IsZero() {
		return fmt.Errorf("zero supply stored")
	}
	m.supply[denom] = amt
	return m.out(joinKey(banktypes.SupplyKey, rest), value)
}

func (m *bankMapper) metadata(rest, value []byte) error {
	var md banktypes.Metadata
	if err := md.Unmarshal(value); err != nil {
		return err
	}
	if md.Base != string(rest) {
		return fmt.Errorf("metadata base %q stored under %q", md.Base, rest)
	}
	return m.out(joinKey(banktypes.DenomMetadataPrefix, rest), value)
}

// balanceAmount decodes a balance, accepting the pre-0.46 Coin encoding.
func balanceAmount(bz []byte, denom string) (sdkmath.Int, error) {
	if amt, err := decodeInt(bz); err == nil {
		return amt, nil
	}
	var coin sdk.Coin
	if err := codec.NewProtoCodec(nil).Unmarshal(bz, &coin); err != nil || coin.Denom != denom || coin.Amount.IsNil() {
		return sdkmath.Int{}, fmt.Errorf("balance is neither decimal text nor a %s coin", denom)
	}
	if coin.Amount.IsNegative() {
		return sdkmath.Int{}, fmt.Errorf("negative amount %s", coin.Amount)
	}
	return coin.Amount, nil
}

func (m *bankMapper) balanceEntry(rest, value []byte) error {
	addr, denomBz, err := lpSplit(rest)
	if err != nil {
		return err
	}
	denom := string(denomBz)
	if err := sdk.ValidateDenom(denom); err != nil {
		return err
	}
	amt, err := balanceAmount(value, denom)
	if err != nil {
		return err
	}
	if amt.IsZero() {
		return fmt.Errorf("zero balance stored")
	}
	if !m.store.Has(denomAddrKey(denom, addr)) {
		return fmt.Errorf("balance has no holder index entry")
	}
	addTo(m.sums, denom, amt)
	m.balance++
	text, err := amt.Marshal()
	if err != nil {
		return err
	}
	return m.out(joinKey(banktypes.BalancesPrefix, rest), text)
}

func denomAddrKey(denom string, addr []byte) []byte {
	return append(banktypes.CreateDenomAddressPrefix(denom), address.MustLengthPrefix(addr)...)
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
	if len(value) != 1 || value[0] != 0 {
		return fmt.Errorf("holder index value %x", value)
	}
	if !m.store.Has(banktypes.CreatePrefixedAccountStoreKey(addr, rest[:i])) {
		return fmt.Errorf("holder index entry without a balance")
	}
	return m.out(joinKey(banktypes.DenomAddressPrefix, rest), value)
}

func (m *bankMapper) sendEnabled(rest, value []byte) error {
	if len(value) != 1 || value[0] > 1 {
		return fmt.Errorf("send-enabled value %x is not a bool", value)
	}
	if err := sdk.ValidateDenom(string(rest)); err != nil {
		return err
	}
	m.policy.SendEnabled[string(rest)] = value[0] == 1
	return nil
}

func (m *bankMapper) paramsEntry(_, value []byte) error {
	var p banktypes.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if len(p.SendEnabled) != 0 {
		return fmt.Errorf("deprecated send_enabled list in params")
	}
	m.policy.DefaultSendEnabled, m.params = p.DefaultSendEnabled, true
	return nil
}

func decodeWei(bz []byte) (sdkmath.Int, error) {
	if len(bz) != intValueLength {
		return sdkmath.Int{}, fmt.Errorf("wei value length %d", len(bz))
	}
	v := sdkmath.NewIntFromBigInt(new(big.Int).SetBytes(bz))
	if v.IsZero() || v.GTE(weiPerUnibi) {
		return v, fmt.Errorf("wei remainder %s not in (0, 10^12)", v)
	}
	return v, nil
}

func (m *bankMapper) wei(rest, value []byte) error {
	bech, tail, err := cstrSplit(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	if _, err := sdk.AccAddressFromBech32(bech); err != nil {
		return err
	}
	wei, err := decodeWei(value)
	if err != nil {
		return err
	}
	m.weiSum = m.weiSum.Add(wei)
	return m.out(joinKey(bankWeiPrefix, rest), value)
}

func (m *bankMapper) finish() (BankTotals, error) {
	if !m.params {
		return BankTotals{}, fmt.Errorf("bank: no params")
	}
	coins := sdk.Coins{}
	// Supply counts the unibi behind the wei remainders, so for unibi:
	// net_wei = sum(unibi)*10^12 + sum(wei) - supply*10^12, which the EVM also
	// records as NetWeiBlockDelta and is zero while the EVM balances.
	netWei := m.weiSum
	for _, denom := range slices.Sorted(maps.Keys(m.supply)) {
		s := m.supply[denom]
		sum, ok := m.sums[denom]
		if denom == nibiDenom {
			if !ok {
				sum = sdkmath.ZeroInt()
			}
			netWei = netWei.Add(sum.Sub(s).Mul(weiPerUnibi))
		} else if !ok || !sum.Equal(s) {
			return BankTotals{}, fmt.Errorf("bank: %s balances sum to %v, supply is %s", denom, m.sums[denom], s)
		}
		coins = append(coins, sdk.NewCoin(denom, s))
	}
	for _, denom := range slices.Sorted(maps.Keys(m.sums)) {
		sum := m.sums[denom]
		if _, ok := m.supply[denom]; !ok {
			return BankTotals{}, fmt.Errorf("bank: %s balances sum to %s, no supply", denom, sum)
		}
	}
	if err := emit(m.out, ItemKey("policy"), m.policy); err != nil {
		return BankTotals{}, err
	}
	if err := emit(m.out, ItemKey("net_wei"), netWei.String()); err != nil {
		return BankTotals{}, err
	}
	return BankTotals{Supply: coins.Sort(), NetWei: netWei, Balances: m.balance}, nil
}

// bankCoins reads all balances of one account by a bounded prefix scan.
func bankCoins(store storetypes.KVStore, addr sdk.AccAddress) (sdk.Coins, error) {
	prefix := banktypes.CreateAccountBalancesPrefix(addr)
	it := storetypes.KVStorePrefixIterator(store, prefix)
	defer it.Close()
	coins := sdk.Coins{}
	for ; it.Valid(); it.Next() {
		denom := string(it.Key()[len(prefix):])
		amt, err := balanceAmount(it.Value(), denom)
		if err != nil {
			return nil, err
		}
		coins = append(coins, sdk.NewCoin(denom, amt))
	}
	return coins, nil
}
