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

// DistrParams is x-distribution's "params" item.
type DistrParams struct {
	CommunityTax        string `json:"community_tax"`
	BaseProposerReward  string `json:"base_proposer_reward"`
	BonusProposerReward string `json:"bonus_proposer_reward"`
	WithdrawAddrEnabled bool   `json:"withdraw_addr_enabled"`
}

type FeePool struct {
	CommunityPool []DecCoin `json:"community_pool"`
}

type StartingInfo struct {
	PreviousPeriod uint64 `json:"previous_period"`
	Stake          string `json:"stake"`
	Height         uint64 `json:"height"`
}

type HistoricalRewards struct {
	CumulativeRewardRatio []DecCoin `json:"cumulative_reward_ratio"`
	ReferenceCount        uint32    `json:"reference_count"`
}

type CurrentRewards struct {
	Rewards []DecCoin `json:"rewards"`
	Period  uint64    `json:"period"`
}

type SlashEvent struct {
	ValidatorPeriod uint64 `json:"validator_period"`
	Fraction        string `json:"fraction"`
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
	holders     uint64 // validators, delegators and slash events holding a reference
	totals      DistrTotals
}

// MapDistribution streams the x/distribution store into x-distribution
// records. It checks commission against outstanding rewards and historical
// reference counts against their holders, and returns the balance the
// module account must hold.
func MapDistribution(store storetypes.KVStore, out Sink) (DistrTotals, error) {
	m := &distrMapper{store: store, out: out, outstanding: sdk.DecCoins{}, pool: sdk.DecCoins{}}
	if err := walk("distribution", store, m.prefixes()); err != nil {
		return DistrTotals{}, err
	}
	if m.refs != m.holders {
		return DistrTotals{}, fmt.Errorf("distribution: reference counts sum to %d, %d holders", m.refs, m.holders)
	}
	expected, _ := m.outstanding.Add(m.pool...).TruncateDecimal()
	m.totals = DistrTotals{Outstanding: m.outstanding, CommunityPool: m.pool, Expected: expected}
	return m.totals, nil
}

func (m *distrMapper) prefixes() []Prefix {
	return []Prefix{
		{Key: distrtypes.FeePoolKey, Exact: true, Action: Move, Target: "fee_pool",
			Meaning: "community pool (FeePool)", handle: m.feePool},
		{Key: distrtypes.ProposerKey, Exact: true, Action: Move, Target: "previous_proposer",
			Meaning: "consensus address of the last block's proposer (BytesValue)", handle: m.proposer},
		{Key: distrtypes.ValidatorOutstandingRewardsPrefix, Name: "len|valoper", Action: Move, Target: "outstanding",
			Meaning: "rewards not yet withdrawn, commission included (ValidatorOutstandingRewards)", handle: m.outstandingEntry},
		{Key: distrtypes.DelegatorWithdrawAddrPrefix, Name: "len|delegator", Action: Move, Target: "withdraw_addrs",
			Meaning: "reward recipient address (raw bytes)", handle: m.withdrawAddr},
		{Key: distrtypes.DelegatorStartingInfoPrefix, Name: "len|valoper|len|delegator", Action: Move, Target: "starting_infos",
			Meaning: "period and stake when the delegation last claimed (DelegatorStartingInfo)", handle: m.startingInfo},
		{Key: distrtypes.ValidatorHistoricalRewardsPrefix, Name: "len|valoper|period(u64 LE)", Action: Move, Target: "historical_rewards",
			Meaning: "cumulative reward ratio per period (ValidatorHistoricalRewards)", handle: m.historical},
		{Key: distrtypes.ValidatorCurrentRewardsPrefix, Name: "len|valoper", Action: Move, Target: "current_rewards",
			Meaning: "rewards of the open period (ValidatorCurrentRewards)", handle: m.current},
		{Key: distrtypes.ValidatorAccumulatedCommissionPrefix, Name: "len|valoper", Action: Move, Target: "commission",
			Meaning: "commission not yet withdrawn (ValidatorAccumulatedCommission)", handle: m.commission},
		{Key: distrtypes.ValidatorSlashEventPrefix, Name: "len|valoper|height(u64 BE)|period(u64 BE)", Action: Move, Target: "slash_events",
			Meaning: "slash fraction applied at a height (ValidatorSlashEvent)", handle: m.slashEvent},
		{Key: distrtypes.ParamsKey, Exact: true, Action: Move, Target: "params",
			Meaning: "distribution.Params", handle: m.params},
	}
}

func validDecCoins(c sdk.DecCoins) error {
	if !c.IsValid() && !c.Empty() {
		return fmt.Errorf("invalid dec coins %s", c)
	}
	return nil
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
	return emit(m.out, ItemKey("fee_pool"), FeePool{CommunityPool: decCoinsJSON(p.CommunityPool)})
}

func (m *distrMapper) proposer(_, value []byte) error {
	var b gogotypes.BytesValue
	if err := b.Unmarshal(value); err != nil {
		return err
	}
	if len(b.Value) == 0 {
		return emit(m.out, ItemKey("previous_proposer"), "")
	}
	return emit(m.out, ItemKey("previous_proposer"), sdk.ConsAddress(b.Value).String())
}

func oneAddr(rest []byte) ([]byte, error) {
	a, tail, err := lpSplit(rest)
	if err != nil {
		return nil, err
	}
	return a, noRest(tail)
}

func (m *distrMapper) outstandingEntry(rest, value []byte) error {
	op, err := oneAddr(rest)
	if err != nil {
		return err
	}
	var r distrtypes.ValidatorOutstandingRewards
	if err := r.Unmarshal(value); err != nil {
		return err
	}
	if err := validDecCoins(r.Rewards); err != nil {
		return err
	}
	m.outstanding = m.outstanding.Add(r.Rewards...)
	return emit(m.out, MapKey("outstanding", valoper(op)), decCoinsJSON(r.Rewards))
}

func (m *distrMapper) withdrawAddr(rest, value []byte) error {
	del, err := oneAddr(rest)
	if err != nil {
		return err
	}
	if err := sdk.VerifyAddressFormat(value); err != nil {
		return err
	}
	return emit(m.out, MapKey("withdraw_addrs", accaddr(del)), sdk.AccAddress(value).String())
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
	return emit(m.out, MapKey("starting_infos", valoper(op), accaddr(del)), StartingInfo{
		PreviousPeriod: s.PreviousPeriod, Stake: decString(s.Stake), Height: s.Height,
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
	return emit(m.out, MapKey("historical_rewards", valoper(op), U64Key(period)), HistoricalRewards{
		CumulativeRewardRatio: decCoinsJSON(h.CumulativeRewardRatio), ReferenceCount: h.ReferenceCount,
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
	m.holders++ // the open period holds one reference to the previous one
	return emit(m.out, MapKey("current_rewards", valoper(op)), CurrentRewards{
		Rewards: decCoinsJSON(c.Rewards), Period: c.Period,
	})
}

func (m *distrMapper) commission(rest, value []byte) error {
	op, err := oneAddr(rest)
	if err != nil {
		return err
	}
	var c distrtypes.ValidatorAccumulatedCommission
	if err := c.Unmarshal(value); err != nil {
		return err
	}
	if err := validDecCoins(c.Commission); err != nil {
		return err
	}
	var o distrtypes.ValidatorOutstandingRewards
	if bz := m.store.Get(distrtypes.GetValidatorOutstandingRewardsKey(op)); bz != nil {
		if err := o.Unmarshal(bz); err != nil {
			return err
		}
	}
	if _, neg := o.Rewards.SafeSub(c.Commission); neg {
		return fmt.Errorf("commission %s exceeds outstanding %s", c.Commission, o.Rewards)
	}
	return emit(m.out, MapKey("commission", valoper(op)), decCoinsJSON(c.Commission))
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
	return emit(m.out, MapKey("slash_events", valoper(op), U64Key(height), U64Key(period)), SlashEvent{
		ValidatorPeriod: e.ValidatorPeriod, Fraction: decString(e.Fraction),
	})
}

func (m *distrMapper) params(_, value []byte) error {
	var p distrtypes.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	return emit(m.out, ItemKey("params"), DistrParams{
		CommunityTax:        decString(p.CommunityTax),
		BaseProposerReward:  decString(p.BaseProposerReward),
		BonusProposerReward: decString(p.BonusProposerReward),
		WithdrawAddrEnabled: p.WithdrawAddrEnabled,
	})
}
