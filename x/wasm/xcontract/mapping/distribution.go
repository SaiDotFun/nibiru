package mapping

import (
	"encoding/binary"
	"fmt"

	gogotypes "github.com/cosmos/gogoproto/types"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
)

// DistributionModuleAddr holds outstanding rewards and the community pool.
var DistributionModuleAddr = authtypes.NewModuleAddress(distrtypes.ModuleName)

// x-distribution's layout (m11): raw address bytes in keys, JSON values,
// decimals as Go LegacyDec strings.

type DistrConfig struct {
	Authority     string `json:"authority"`
	ModuleAccount string `json:"module_account"`
	BaseDenom     string `json:"base_denom"`
}

type DistrParams struct {
	CommunityTax        string `json:"community_tax"`
	WithdrawAddrEnabled bool   `json:"withdraw_addr_enabled"`
}

// ValidatorRewards joins Go's current rewards, commission and outstanding
// rewards of one validator.
type ValidatorRewards struct {
	Period      uint64    `json:"period"`
	Current     []DecCoin `json:"current"`
	Commission  []DecCoin `json:"commission"`
	Outstanding []DecCoin `json:"outstanding"`
}

type HistoricalRewards struct {
	Ratio      []DecCoin `json:"ratio"`
	References uint32    `json:"references"`
}

type StartingInfo struct {
	PreviousPeriod uint64 `json:"previous_period"`
	Stake          string `json:"stake"`
	Height         uint64 `json:"height"`
}

// DistrTotals holds what the distribution walk proves.
type DistrTotals struct {
	Outstanding   sdk.DecCoins
	CommunityPool sdk.DecCoins
	// Expected is what the module account must hold: the integer part of
	// outstanding rewards plus the community pool.
	Expected sdk.Coins
}

type distrMapper struct {
	store       storetypes.KVStore
	out         Sink
	outstanding sdk.DecCoins
	pool        sdk.DecCoins
	refs        uint64 // sum of historical reference counts
	holders     uint64 // current periods, delegations and slash events holding one
}

// MapDistribution streams the x/distribution store into x-distribution
// records. bondDenom is the staking bond denom, which x-distribution names
// in its config. It checks commission against outstanding rewards and
// historical reference counts against their holders, and returns the
// balance the module account must hold.
func MapDistribution(store storetypes.KVStore, bondDenom string, out Sink) (DistrTotals, error) {
	m := &distrMapper{store: store, out: out, outstanding: sdk.DecCoins{}, pool: sdk.DecCoins{}}
	if err := walk("distribution", store, m.prefixes()); err != nil {
		return DistrTotals{}, err
	}
	if m.refs != m.holders {
		return DistrTotals{}, fmt.Errorf("distribution: reference counts sum to %d, %d holders", m.refs, m.holders)
	}
	if err := emit(out, ItemKey("config"), DistrConfig{
		Authority: GovModuleAddr.String(), ModuleAccount: DistributionModuleAddr.String(), BaseDenom: bondDenom,
	}); err != nil {
		return DistrTotals{}, err
	}
	expected, _ := m.outstanding.Add(m.pool...).TruncateDecimal()
	return DistrTotals{Outstanding: m.outstanding, CommunityPool: m.pool, Expected: expected}, nil
}

func (m *distrMapper) prefixes() []Prefix {
	return []Prefix{
		{Key: distrtypes.FeePoolKey, Exact: true, Action: Move, Target: "pool",
			Meaning: "community pool (FeePool)", handle: m.feePool},
		{Key: distrtypes.ProposerKey, Exact: true, Action: Drop,
			Meaning: "last block's proposer (BytesValue); only genesis export read it", handle: m.proposer},
		{Key: distrtypes.ValidatorOutstandingRewardsPrefix, Name: "len|valoper", Action: Move, Target: "v",
			Meaning: "rewards not yet withdrawn, commission included; joined into v", handle: m.outstandingEntry},
		{Key: distrtypes.DelegatorWithdrawAddrPrefix, Name: "len|delegator", Action: Move, Target: "w",
			Meaning: "reward recipient address (raw bytes)", handle: m.withdrawAddr},
		{Key: distrtypes.DelegatorStartingInfoPrefix, Name: "len|valoper|len|delegator", Action: Move, Target: "d",
			Meaning: "period and stake when the delegation last claimed (DelegatorStartingInfo)", handle: m.startingInfo},
		{Key: distrtypes.ValidatorHistoricalRewardsPrefix, Name: "len|valoper|period(u64 LE)", Action: Move, Target: "h",
			Meaning: "cumulative reward ratio per period (ValidatorHistoricalRewards)", handle: m.historical},
		{Key: distrtypes.ValidatorCurrentRewardsPrefix, Name: "len|valoper", Action: Move, Target: "v",
			Meaning: "rewards of the open period; written to v with commission and outstanding", handle: m.current},
		{Key: distrtypes.ValidatorAccumulatedCommissionPrefix, Name: "len|valoper", Action: Move, Target: "v",
			Meaning: "commission not yet withdrawn; joined into v", handle: m.commission},
		{Key: distrtypes.ValidatorSlashEventPrefix, Name: "len|valoper|height(u64 BE)|period(u64 BE)", Action: Move, Target: "s",
			Meaning: "slash fraction applied at a height (ValidatorSlashEvent)", handle: m.slashEvent},
		{Key: distrtypes.ParamsKey, Exact: true, Action: Move, Target: "params",
			Meaning: "distribution.Params; the deprecated proposer rewards are dropped", handle: m.params},
	}
}

func validDecCoins(c sdk.DecCoins) error {
	if !c.IsValid() && !c.Empty() {
		return fmt.Errorf("invalid dec coins %s", c)
	}
	return nil
}

func oneAddr(rest []byte) ([]byte, error) {
	a, tail, err := lpSplit(rest)
	if err != nil {
		return nil, err
	}
	return a, noRest(tail)
}

func (m *distrMapper) feePool(_, value []byte) error {
	var p distrtypes.FeePool
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if err := validDecCoins(p.CommunityPool); err != nil {
		return err
	}
	m.pool = p.CommunityPool
	return emit(m.out, ItemKey("pool"), decCoinsJSON(p.CommunityPool))
}

func (m *distrMapper) proposer(_, value []byte) error {
	var b gogotypes.BytesValue
	return b.Unmarshal(value)
}

// decCoinsAt reads one per-validator DecCoins record; absent is empty.
func (m *distrMapper) decCoinsAt(key []byte, field func([]byte) (sdk.DecCoins, error)) (sdk.DecCoins, error) {
	bz := m.store.Get(key)
	if bz == nil {
		return sdk.DecCoins{}, nil
	}
	c, err := field(bz)
	if err != nil {
		return nil, err
	}
	return c, validDecCoins(c)
}

func outstandingOf(bz []byte) (sdk.DecCoins, error) {
	var r distrtypes.ValidatorOutstandingRewards
	return r.Rewards, r.Unmarshal(bz)
}

func commissionOf(bz []byte) (sdk.DecCoins, error) {
	var c distrtypes.ValidatorAccumulatedCommission
	return c.Commission, c.Unmarshal(bz)
}

func (m *distrMapper) outstandingEntry(rest, value []byte) error {
	op, err := oneAddr(rest)
	if err != nil {
		return err
	}
	r, err := outstandingOf(value)
	if err != nil {
		return err
	}
	if err := validDecCoins(r); err != nil {
		return err
	}
	if !m.store.Has(distrtypes.GetValidatorCurrentRewardsKey(op)) {
		return fmt.Errorf("outstanding rewards without current rewards")
	}
	m.outstanding = m.outstanding.Add(r...)
	return nil
}

func (m *distrMapper) withdrawAddr(rest, value []byte) error {
	del, err := oneAddr(rest)
	if err != nil {
		return err
	}
	if err := sdk.VerifyAddressFormat(value); err != nil {
		return err
	}
	// local m2 stand-in: the contract stores AccAddr as bech32, not base64 bytes
	return emit(m.out, MapKey("w", del), sdk.AccAddress(value).String())
}

func (m *distrMapper) startingInfo(rest, value []byte) error {
	op, del, err := splitTwo(rest)
	if err != nil {
		return err
	}
	var s distrtypes.DelegatorStartingInfo
	if err := s.Unmarshal(value); err != nil {
		return err
	}
	m.holders++
	return emit(m.out, MapKey("d", op, del), StartingInfo{
		PreviousPeriod: s.PreviousPeriod, Stake: s.Stake.String(), Height: s.Height,
	})
}

func (m *distrMapper) historical(rest, value []byte) error {
	op, tail, err := lpSplit(rest)
	if err != nil {
		return err
	}
	if len(tail) != 8 {
		return fmt.Errorf("period length %d", len(tail))
	}
	period := binary.LittleEndian.Uint64(tail)
	var h distrtypes.ValidatorHistoricalRewards
	if err := h.Unmarshal(value); err != nil {
		return err
	}
	if h.ReferenceCount == 0 || h.ReferenceCount > 2 {
		return fmt.Errorf("reference count %d", h.ReferenceCount)
	}
	m.refs += uint64(h.ReferenceCount)
	return emit(m.out, MapKey("h", op, U64Key(period)), HistoricalRewards{
		Ratio: decCoinsJSON(h.CumulativeRewardRatio), References: h.ReferenceCount,
	})
}

func (m *distrMapper) current(rest, value []byte) error {
	op, err := oneAddr(rest)
	if err != nil {
		return err
	}
	var c distrtypes.ValidatorCurrentRewards
	if err := c.Unmarshal(value); err != nil {
		return err
	}
	if err := validDecCoins(c.Rewards); err != nil {
		return err
	}
	out, err := m.decCoinsAt(distrtypes.GetValidatorOutstandingRewardsKey(op), outstandingOf)
	if err != nil {
		return err
	}
	com, err := m.decCoinsAt(distrtypes.GetValidatorAccumulatedCommissionKey(op), commissionOf)
	if err != nil {
		return err
	}
	if _, neg := out.SafeSub(com); neg {
		return fmt.Errorf("commission %s exceeds outstanding %s", com, out)
	}
	m.holders++ // the open period holds one reference to the previous one
	return emit(m.out, MapKey("v", op), ValidatorRewards{
		Period: c.Period, Current: decCoinsJSON(c.Rewards),
		Commission: decCoinsJSON(com), Outstanding: decCoinsJSON(out),
	})
}

func (m *distrMapper) commission(rest, value []byte) error {
	op, err := oneAddr(rest)
	if err != nil {
		return err
	}
	if _, err := commissionOf(value); err != nil {
		return err
	}
	if !m.store.Has(distrtypes.GetValidatorCurrentRewardsKey(op)) {
		return fmt.Errorf("commission without current rewards")
	}
	return nil
}

func (m *distrMapper) slashEvent(rest, value []byte) error {
	op, tail, err := lpSplit(rest)
	if err != nil {
		return err
	}
	height, tail, err := be64(tail)
	if err != nil {
		return err
	}
	period, tail, err := be64(tail)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	var e distrtypes.ValidatorSlashEvent
	if err := e.Unmarshal(value); err != nil {
		return err
	}
	if e.ValidatorPeriod != period {
		return fmt.Errorf("slash event period %d stored under %d", e.ValidatorPeriod, period)
	}
	m.holders++
	return emit(m.out, MapKey("s", op, U64Key(height), U64Key(period)), e.Fraction.String())
}

func (m *distrMapper) params(_, value []byte) error {
	var p distrtypes.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	return emit(m.out, ItemKey("params"), DistrParams{
		CommunityTax: p.CommunityTax.String(), WithdrawAddrEnabled: p.WithdrawAddrEnabled,
	})
}
