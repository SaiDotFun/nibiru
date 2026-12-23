package mapping

import (
	"bytes"
	"encoding/binary"
	"fmt"

	sdkmath "cosmossdk.io/math"
	gogotypes "github.com/cosmos/gogoproto/types"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

// PubKey is a consensus or account public key: type "ed25519" or
// "secp256k1" and the raw key bytes, base64 in JSON.
type PubKey struct {
	Type string `json:"type"`
	Key  []byte `json:"key"`
}

func pubKeyFromAny(a *codectypes.Any) (PubKey, cryptotypes.PubKey, error) {
	if a == nil {
		return PubKey{}, nil, fmt.Errorf("missing public key")
	}
	switch a.TypeUrl {
	case "/cosmos.crypto.ed25519.PubKey":
		var pk ed25519.PubKey
		if err := pk.Unmarshal(a.Value); err != nil {
			return PubKey{}, nil, err
		}
		return PubKey{Type: "ed25519", Key: pk.Key}, &pk, nil
	case "/cosmos.crypto.secp256k1.PubKey":
		var pk secp256k1.PubKey
		if err := pk.Unmarshal(a.Value); err != nil {
			return PubKey{}, nil, err
		}
		return PubKey{Type: "secp256k1", Key: pk.Key}, &pk, nil
	}
	return PubKey{}, nil, fmt.Errorf("unsupported public key type %s", a.TypeUrl)
}

// StakingParams is x-staking's "params" item.
type StakingParams struct {
	UnbondingTimeNanos string `json:"unbonding_time_nanos"`
	MaxValidators      uint32 `json:"max_validators"`
	MaxEntries         uint32 `json:"max_entries"`
	HistoricalEntries  uint32 `json:"historical_entries"`
	BondDenom          string `json:"bond_denom"`
	MinCommissionRate  string `json:"min_commission_rate"`
}

type Description struct {
	Moniker         string `json:"moniker"`
	Identity        string `json:"identity"`
	Website         string `json:"website"`
	SecurityContact string `json:"security_contact"`
	Details         string `json:"details"`
}

type Commission struct {
	Rate          string `json:"rate"`
	MaxRate       string `json:"max_rate"`
	MaxChangeRate string `json:"max_change_rate"`
	UpdateTime    string `json:"update_time"`
}

// Validator is an x-staking "validators" entry, keyed by operator address.
type Validator struct {
	Operator                string      `json:"operator"`
	ConsensusPubkey         PubKey      `json:"consensus_pubkey"`
	ConsensusAddress        string      `json:"consensus_address"`
	Jailed                  bool        `json:"jailed"`
	Status                  string      `json:"status"`
	Tokens                  string      `json:"tokens"`
	DelegatorShares         string      `json:"delegator_shares"`
	Description             Description `json:"description"`
	UnbondingHeight         int64       `json:"unbonding_height"`
	UnbondingTime           string      `json:"unbonding_time"`
	Commission              Commission  `json:"commission"`
	MinSelfDelegation       string      `json:"min_self_delegation"`
	UnbondingOnHoldRefCount int64       `json:"unbonding_on_hold_ref_count"`
	UnbondingIDs            []uint64    `json:"unbonding_ids"`
}

type Delegation struct {
	Shares string `json:"shares"`
}

type UnbondingEntry struct {
	CreationHeight          int64  `json:"creation_height"`
	CompletionTime          string `json:"completion_time"`
	InitialBalance          string `json:"initial_balance"`
	Balance                 string `json:"balance"`
	UnbondingID             uint64 `json:"unbonding_id"`
	UnbondingOnHoldRefCount int64  `json:"unbonding_on_hold_ref_count"`
}

type RedelegationEntry struct {
	CreationHeight          int64  `json:"creation_height"`
	CompletionTime          string `json:"completion_time"`
	InitialBalance          string `json:"initial_balance"`
	SharesDst               string `json:"shares_dst"`
	UnbondingID             uint64 `json:"unbonding_id"`
	UnbondingOnHoldRefCount int64  `json:"unbonding_on_hold_ref_count"`
}

type DVPair struct {
	Delegator string `json:"delegator"`
	Validator string `json:"validator"`
}

type DVVTriplet struct {
	Delegator    string `json:"delegator"`
	ValidatorSrc string `json:"validator_src"`
	ValidatorDst string `json:"validator_dst"`
}

type ValidatorUpdate struct {
	PubKey PubKey `json:"pub_key"`
	Power  int64  `json:"power"`
}

// StakingTotals holds what the staking walk proves.
type StakingTotals struct {
	BondDenom      string
	Bonded         sdkmath.Int // tokens of bonded validators
	NotBonded      sdkmath.Int // tokens of other validators plus unbonding entries
	Validators     uint64
	Delegations    uint64
	LastTotalPower sdkmath.Int
}

type valSums struct {
	shares   sdk.Dec // from the validator record
	summed   sdk.Dec // sum of delegation shares
	seenVal  bool
	lastPow  int64
	hasPower bool
}

type stakingMapper struct {
	store     storetypes.KVStore
	out       Sink
	vals      map[string]*valSums
	params    *stakingtypes.Params
	lastTotal *sdkmath.Int
	powerSum  int64
	totals    StakingTotals
}

// MapStaking streams the x/staking store into x-staking records. It checks
// that delegation shares add up to each validator's shares, that last powers
// add up to the last total power, and returns pool totals for Reconcile.
func MapStaking(store storetypes.KVStore, out Sink) (StakingTotals, error) {
	m := &stakingMapper{store: store, out: out, vals: map[string]*valSums{}}
	m.totals.Bonded, m.totals.NotBonded = sdkmath.ZeroInt(), sdkmath.ZeroInt()
	if err := walk("staking", store, m.prefixes()); err != nil {
		return StakingTotals{}, err
	}
	return m.finish()
}

func (m *stakingMapper) prefixes() []Prefix {
	return []Prefix{
		{Key: stakingtypes.LastValidatorPowerKey, Name: "len|valoper", Action: Move, Target: "last_powers",
			Meaning: "power of each bonded validator at the last end block (Int64Value)", handle: m.lastPower},
		{Key: stakingtypes.LastTotalPowerKey, Exact: true, Action: Move, Target: "last_total_power",
			Meaning: "sum of last powers (IntProto)", handle: m.lastTotalPower},
		{Key: stakingtypes.ValidatorsKey, Name: "len|valoper", Action: Move, Target: "validators",
			Meaning: "validator record (staking.Validator)", handle: m.validator},
		{Key: stakingtypes.ValidatorsByConsAddrKey, Name: "len|consaddr", Action: Check,
			Meaning: "consensus address to operator; must match the validator's key", handle: m.byConsAddr},
		{Key: stakingtypes.ValidatorsByPowerIndexKey, Name: "power|len|^valoper", Action: Check,
			Meaning: "validators sorted by power; must name an unjailed validator", handle: m.byPower},
		{Key: stakingtypes.DelegationKey, Name: "len|delegator|len|valoper", Action: Move, Target: "delegations",
			Meaning: "delegation shares (staking.Delegation)", handle: m.delegation},
		{Key: stakingtypes.UnbondingDelegationKey, Name: "len|delegator|len|valoper", Action: Move, Target: "unbondings",
			Meaning: "unbonding delegation entries (staking.UnbondingDelegation)", handle: m.unbonding},
		{Key: stakingtypes.UnbondingDelegationByValIndexKey, Name: "len|valoper|len|delegator", Action: Check,
			Meaning: "unbondings by validator; must match an unbonding", handle: m.ubdByVal},
		{Key: stakingtypes.RedelegationKey, Name: "len|delegator|len|src|len|dst", Action: Move, Target: "redelegations",
			Meaning: "redelegation entries (staking.Redelegation)", handle: m.redelegation},
		{Key: stakingtypes.RedelegationByValSrcIndexKey, Name: "len|src|len|delegator|len|dst", Action: Check,
			Meaning: "redelegations by source; must match a redelegation", handle: m.redBySrc},
		{Key: stakingtypes.RedelegationByValDstIndexKey, Name: "len|dst|len|delegator|len|src", Action: Check,
			Meaning: "redelegations by destination; must match a redelegation", handle: m.redByDst},
		{Key: stakingtypes.UnbondingIDKey, Exact: true, Action: Move, Target: "last_unbonding_id",
			Meaning: "last unbonding operation id (uint64 big-endian)", handle: m.unbondingID},
		{Key: stakingtypes.UnbondingIndexKey, Name: "id", Action: Check,
			Meaning: "unbonding id to the key of its record; the record must exist", handle: m.unbondingIndex},
		{Key: stakingtypes.UnbondingTypeKey, Name: "id", Action: Check,
			Meaning: "unbonding id to its operation type; must have an index entry", handle: m.unbondingType},
		{Key: stakingtypes.UnbondingQueueKey, Name: "time", Action: Move, Target: "unbonding_queue",
			Meaning: "unbondings maturing at a time (DVPairs)", handle: m.unbondingQueue},
		{Key: stakingtypes.RedelegationQueueKey, Name: "time", Action: Move, Target: "redelegation_queue",
			Meaning: "redelegations maturing at a time (DVVTriplets)", handle: m.redelegationQueue},
		{Key: stakingtypes.ValidatorQueueKey, Name: "len(time)|time|height", Action: Move, Target: "validator_queue",
			Meaning: "validators finishing unbonding at a time and height (ValAddresses)", handle: m.validatorQueue},
		{Key: stakingtypes.HistoricalInfoKey, Name: "height", Action: Drop,
			Meaning: "recent headers and validator sets for IBC light clients; IBC is retired", handle: m.historical},
		{Key: stakingtypes.ParamsKey, Exact: true, Action: Move, Target: "params",
			Meaning: "staking.Params", handle: m.paramsEntry},
		{Key: stakingtypes.ValidatorUpdatesKey, Exact: true, Action: Move, Target: "validator_updates",
			Meaning: "validator updates returned by the last end block (ValidatorUpdates)", handle: m.validatorUpdates},
	}
}

func (m *stakingMapper) val(op []byte) *valSums {
	v, ok := m.vals[string(op)]
	if !ok {
		v = &valSums{summed: sdk.ZeroDec()}
		m.vals[string(op)] = v
	}
	return v
}

func valoper(b []byte) []byte { return []byte(sdk.ValAddress(b).String()) }
func accaddr(b []byte) []byte { return []byte(sdk.AccAddress(b).String()) }

func (m *stakingMapper) lastPower(rest, value []byte) error {
	op, tail, err := lpSplit(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	var p gogotypes.Int64Value
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if p.Value <= 0 {
		return fmt.Errorf("last power %d not positive", p.Value)
	}
	v := m.val(op)
	v.lastPow, v.hasPower = p.Value, true
	m.powerSum += p.Value
	return emit(m.out, MapKey("last_powers", valoper(op)), p.Value)
}

func (m *stakingMapper) lastTotalPower(_, value []byte) error {
	var ip sdk.IntProto
	if err := ip.Unmarshal(value); err != nil {
		return err
	}
	m.lastTotal = &ip.Int
	return emit(m.out, ItemKey("last_total_power"), ip.Int.String())
}

func statusName(s stakingtypes.BondStatus) (string, error) {
	switch s {
	case stakingtypes.Bonded:
		return "bonded", nil
	case stakingtypes.Unbonding:
		return "unbonding", nil
	case stakingtypes.Unbonded:
		return "unbonded", nil
	}
	return "", fmt.Errorf("unknown bond status %d", s)
}

func (m *stakingMapper) validator(rest, value []byte) error {
	op, tail, err := lpSplit(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	var v stakingtypes.Validator
	if err := v.Unmarshal(value); err != nil {
		return err
	}
	if v.OperatorAddress != sdk.ValAddress(op).String() {
		return fmt.Errorf("validator %s stored under %s", v.OperatorAddress, sdk.ValAddress(op))
	}
	pk, cpk, err := pubKeyFromAny(v.ConsensusPubkey)
	if err != nil {
		return err
	}
	status, err := statusName(v.Status)
	if err != nil {
		return err
	}
	if v.Tokens.IsNegative() || v.DelegatorShares.IsNegative() {
		return fmt.Errorf("negative tokens or shares")
	}
	sums := m.val(op)
	sums.shares, sums.seenVal = v.DelegatorShares, true
	if v.Status == stakingtypes.Bonded {
		m.totals.Bonded = m.totals.Bonded.Add(v.Tokens)
	} else {
		m.totals.NotBonded = m.totals.NotBonded.Add(v.Tokens)
	}
	m.totals.Validators++
	ids := v.UnbondingIds
	if ids == nil {
		ids = []uint64{}
	}
	ut, err := nanos(v.UnbondingTime)
	if err != nil {
		return err
	}
	ct, err := nanos(v.Commission.UpdateTime)
	if err != nil {
		return err
	}
	rec := Validator{
		Operator:         v.OperatorAddress,
		ConsensusPubkey:  pk,
		ConsensusAddress: sdk.ConsAddress(cpk.Address()).String(),
		Jailed:           v.Jailed,
		Status:           status,
		Tokens:           v.Tokens.String(),
		DelegatorShares:  decString(v.DelegatorShares),
		Description: Description{
			Moniker: v.Description.Moniker, Identity: v.Description.Identity,
			Website: v.Description.Website, SecurityContact: v.Description.SecurityContact,
			Details: v.Description.Details,
		},
		UnbondingHeight: v.UnbondingHeight,
		UnbondingTime:   ut,
		Commission: Commission{
			Rate:          decString(v.Commission.Rate),
			MaxRate:       decString(v.Commission.MaxRate),
			MaxChangeRate: decString(v.Commission.MaxChangeRate),
			UpdateTime:    ct,
		},
		MinSelfDelegation:       v.MinSelfDelegation.String(),
		UnbondingOnHoldRefCount: v.UnbondingOnHoldRefCount,
		UnbondingIDs:            ids,
	}
	return emit(m.out, MapKey("validators", valoper(op)), rec)
}

func (m *stakingMapper) getValidator(op []byte) (*stakingtypes.Validator, error) {
	bz := m.store.Get(stakingtypes.GetValidatorKey(op))
	if bz == nil {
		return nil, fmt.Errorf("no validator %s", sdk.ValAddress(op))
	}
	var v stakingtypes.Validator
	if err := v.Unmarshal(bz); err != nil {
		return nil, err
	}
	return &v, nil
}

func (m *stakingMapper) byConsAddr(rest, value []byte) error {
	cons, tail, err := lpSplit(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	v, err := m.getValidator(value)
	if err != nil {
		return err
	}
	_, cpk, err := pubKeyFromAny(v.ConsensusPubkey)
	if err != nil {
		return err
	}
	if !bytes.Equal(cpk.Address(), cons) {
		return fmt.Errorf("index names %s, validator key is %s", sdk.ConsAddress(cons), sdk.ConsAddress(cpk.Address()))
	}
	return nil
}

func (m *stakingMapper) byPower(rest, _ []byte) error {
	if len(rest) < 10 || int(rest[8]) != len(rest)-9 {
		return fmt.Errorf("bad power index key")
	}
	op := stakingtypes.ParseValidatorPowerRankKey(append(stakingtypes.ValidatorsByPowerIndexKey, rest...))
	v, err := m.getValidator(op)
	if err != nil {
		return err
	}
	if v.Jailed {
		return fmt.Errorf("jailed validator %s in the power index", v.OperatorAddress)
	}
	return nil
}

func splitTwo(rest []byte) (a, b []byte, err error) {
	a, tail, err := lpSplit(rest)
	if err != nil {
		return nil, nil, err
	}
	b, tail, err = lpSplit(tail)
	if err != nil {
		return nil, nil, err
	}
	return a, b, noRest(tail)
}

func splitThree(rest []byte) (a, b, c []byte, err error) {
	a, tail, err := lpSplit(rest)
	if err != nil {
		return nil, nil, nil, err
	}
	b, c, err = splitTwo(tail)
	return a, b, c, err
}

func (m *stakingMapper) delegation(rest, value []byte) error {
	del, op, err := splitTwo(rest)
	if err != nil {
		return err
	}
	var d stakingtypes.Delegation
	if err := d.Unmarshal(value); err != nil {
		return err
	}
	if d.DelegatorAddress != sdk.AccAddress(del).String() || d.ValidatorAddress != sdk.ValAddress(op).String() {
		return fmt.Errorf("delegation fields differ from its key")
	}
	if !d.Shares.IsPositive() {
		return fmt.Errorf("delegation with %s shares", d.Shares)
	}
	v := m.val(op)
	v.summed = v.summed.Add(d.Shares)
	m.totals.Delegations++
	return emit(m.out, MapKey("delegations", accaddr(del), valoper(op)), Delegation{Shares: decString(d.Shares)})
}

func (m *stakingMapper) unbonding(rest, value []byte) error {
	del, op, err := splitTwo(rest)
	if err != nil {
		return err
	}
	var u stakingtypes.UnbondingDelegation
	if err := u.Unmarshal(value); err != nil {
		return err
	}
	if u.DelegatorAddress != sdk.AccAddress(del).String() || u.ValidatorAddress != sdk.ValAddress(op).String() {
		return fmt.Errorf("unbonding fields differ from its key")
	}
	if len(u.Entries) == 0 {
		return fmt.Errorf("unbonding without entries")
	}
	entries := make([]UnbondingEntry, 0, len(u.Entries))
	for _, e := range u.Entries {
		if e.Balance.IsNegative() {
			return fmt.Errorf("negative unbonding balance")
		}
		m.totals.NotBonded = m.totals.NotBonded.Add(e.Balance)
		ct, err := nanos(e.CompletionTime)
		if err != nil {
			return err
		}
		entries = append(entries, UnbondingEntry{
			CreationHeight: e.CreationHeight, CompletionTime: ct,
			InitialBalance: e.InitialBalance.String(), Balance: e.Balance.String(),
			UnbondingID: e.UnbondingId, UnbondingOnHoldRefCount: e.UnbondingOnHoldRefCount,
		})
	}
	return emit(m.out, MapKey("unbondings", accaddr(del), valoper(op)), entries)
}

func (m *stakingMapper) ubdByVal(rest, _ []byte) error {
	op, del, err := splitTwo(rest)
	if err != nil {
		return err
	}
	if !m.store.Has(stakingtypes.GetUBDKey(del, op)) {
		return fmt.Errorf("index entry without an unbonding")
	}
	return nil
}

func (m *stakingMapper) redelegation(rest, value []byte) error {
	del, src, dst, err := splitThree(rest)
	if err != nil {
		return err
	}
	var r stakingtypes.Redelegation
	if err := r.Unmarshal(value); err != nil {
		return err
	}
	if r.DelegatorAddress != sdk.AccAddress(del).String() ||
		r.ValidatorSrcAddress != sdk.ValAddress(src).String() ||
		r.ValidatorDstAddress != sdk.ValAddress(dst).String() {
		return fmt.Errorf("redelegation fields differ from its key")
	}
	if len(r.Entries) == 0 {
		return fmt.Errorf("redelegation without entries")
	}
	entries := make([]RedelegationEntry, 0, len(r.Entries))
	for _, e := range r.Entries {
		ct, err := nanos(e.CompletionTime)
		if err != nil {
			return err
		}
		entries = append(entries, RedelegationEntry{
			CreationHeight: e.CreationHeight, CompletionTime: ct,
			InitialBalance: e.InitialBalance.String(), SharesDst: decString(e.SharesDst),
			UnbondingID: e.UnbondingId, UnbondingOnHoldRefCount: e.UnbondingOnHoldRefCount,
		})
	}
	return emit(m.out, MapKey("redelegations", accaddr(del), valoper(src), valoper(dst)), entries)
}

func (m *stakingMapper) redBySrc(rest, _ []byte) error {
	src, del, dst, err := splitThree(rest)
	if err != nil {
		return err
	}
	if !m.store.Has(stakingtypes.GetREDKey(del, src, dst)) {
		return fmt.Errorf("index entry without a redelegation")
	}
	return nil
}

func (m *stakingMapper) redByDst(rest, _ []byte) error {
	dst, del, src, err := splitThree(rest)
	if err != nil {
		return err
	}
	if !m.store.Has(stakingtypes.GetREDKey(del, src, dst)) {
		return fmt.Errorf("index entry without a redelegation")
	}
	return nil
}

func (m *stakingMapper) unbondingID(_, value []byte) error {
	if len(value) != 8 {
		return fmt.Errorf("unbonding id length %d", len(value))
	}
	return emit(m.out, ItemKey("last_unbonding_id"), binary.BigEndian.Uint64(value))
}

func (m *stakingMapper) unbondingIndex(rest, value []byte) error {
	if _, tail, err := be64(rest); err != nil || len(tail) != 0 {
		return fmt.Errorf("bad unbonding id key")
	}
	if len(value) == 0 || !m.store.Has(value) {
		return fmt.Errorf("unbonding index points at missing record %x", value)
	}
	return nil
}

func (m *stakingMapper) unbondingType(rest, value []byte) error {
	if _, tail, err := be64(rest); err != nil || len(tail) != 0 {
		return fmt.Errorf("bad unbonding id key")
	}
	if len(value) != 8 {
		return fmt.Errorf("unbonding type length %d", len(value))
	}
	t := stakingtypes.UnbondingType(binary.BigEndian.Uint64(value))
	if t < stakingtypes.UnbondingType_UnbondingDelegation || t > stakingtypes.UnbondingType_ValidatorUnbonding {
		return fmt.Errorf("unknown unbonding type %d", t)
	}
	if !m.store.Has(append(append([]byte{}, stakingtypes.UnbondingIndexKey...), rest...)) {
		return fmt.Errorf("unbonding type without an index entry")
	}
	return nil
}

// queueTime turns an SDK time key into a big-endian nanosecond key part.
func queueTime(rest []byte) ([]byte, error) {
	t, err := sdk.ParseTimeBytes(rest)
	if err != nil {
		return nil, err
	}
	if _, err := nanos(t); err != nil {
		return nil, err
	}
	return U64Key(uint64(t.UnixNano())), nil
}

func (m *stakingMapper) unbondingQueue(rest, value []byte) error {
	key, err := queueTime(rest)
	if err != nil {
		return err
	}
	var pairs stakingtypes.DVPairs
	if err := pairs.Unmarshal(value); err != nil {
		return err
	}
	out := make([]DVPair, 0, len(pairs.Pairs))
	for _, p := range pairs.Pairs {
		out = append(out, DVPair{Delegator: p.DelegatorAddress, Validator: p.ValidatorAddress})
	}
	return emit(m.out, MapKey("unbonding_queue", key), out)
}

func (m *stakingMapper) redelegationQueue(rest, value []byte) error {
	key, err := queueTime(rest)
	if err != nil {
		return err
	}
	var ts stakingtypes.DVVTriplets
	if err := ts.Unmarshal(value); err != nil {
		return err
	}
	out := make([]DVVTriplet, 0, len(ts.Triplets))
	for _, t := range ts.Triplets {
		out = append(out, DVVTriplet{Delegator: t.DelegatorAddress, ValidatorSrc: t.ValidatorSrcAddress, ValidatorDst: t.ValidatorDstAddress})
	}
	return emit(m.out, MapKey("redelegation_queue", key), out)
}

func (m *stakingMapper) validatorQueue(rest, value []byte) error {
	t, height, err := stakingtypes.ParseValidatorQueueKey(append(append([]byte{}, stakingtypes.ValidatorQueueKey...), rest...))
	if err != nil {
		return err
	}
	if height < 0 {
		return fmt.Errorf("negative queue height")
	}
	if _, err := nanos(t); err != nil {
		return err
	}
	var addrs stakingtypes.ValAddresses
	if err := addrs.Unmarshal(value); err != nil {
		return err
	}
	list := addrs.Addresses
	if list == nil {
		list = []string{}
	}
	return emit(m.out, MapKey("validator_queue", U64Key(uint64(t.UnixNano())), U64Key(uint64(height))), list)
}

func (m *stakingMapper) historical(rest, value []byte) error {
	if _, tail, err := be64(rest); err != nil || len(tail) != 0 {
		return fmt.Errorf("bad historical info key")
	}
	var h stakingtypes.HistoricalInfo
	return h.Unmarshal(value)
}

func (m *stakingMapper) paramsEntry(_, value []byte) error {
	var p stakingtypes.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if p.UnbondingTime < 0 {
		return fmt.Errorf("negative unbonding time")
	}
	m.params = &p
	return emit(m.out, ItemKey("params"), StakingParams{
		UnbondingTimeNanos: fmt.Sprint(p.UnbondingTime.Nanoseconds()),
		MaxValidators:      p.MaxValidators, MaxEntries: p.MaxEntries,
		HistoricalEntries: p.HistoricalEntries, BondDenom: p.BondDenom,
		MinCommissionRate: decString(p.MinCommissionRate),
	})
}

func (m *stakingMapper) validatorUpdates(_, value []byte) error {
	var u stakingtypes.ValidatorUpdates
	if err := u.Unmarshal(value); err != nil {
		return err
	}
	out := make([]ValidatorUpdate, 0, len(u.Updates))
	for _, up := range u.Updates {
		var pk PubKey
		switch {
		case up.PubKey.GetEd25519() != nil:
			pk = PubKey{Type: "ed25519", Key: up.PubKey.GetEd25519()}
		case up.PubKey.GetSecp256K1() != nil:
			pk = PubKey{Type: "secp256k1", Key: up.PubKey.GetSecp256K1()}
		default:
			return fmt.Errorf("validator update without a key")
		}
		out = append(out, ValidatorUpdate{PubKey: pk, Power: up.Power})
	}
	return emit(m.out, ItemKey("validator_updates"), out)
}

func (m *stakingMapper) finish() (StakingTotals, error) {
	if m.params == nil {
		return StakingTotals{}, fmt.Errorf("staking: no params")
	}
	m.totals.BondDenom = m.params.BondDenom
	for op, v := range m.vals {
		name := sdk.ValAddress(op).String()
		if !v.seenVal {
			return StakingTotals{}, fmt.Errorf("staking: delegations or power for missing validator %s", name)
		}
		if !v.summed.Equal(v.shares) {
			return StakingTotals{}, fmt.Errorf("staking: %s delegations hold %s shares, validator has %s", name, v.summed, v.shares)
		}
	}
	total := sdkmath.ZeroInt()
	if m.lastTotal != nil {
		total = *m.lastTotal
	}
	if !total.Equal(sdkmath.NewInt(m.powerSum)) {
		return StakingTotals{}, fmt.Errorf("staking: last powers sum to %d, last total power is %s", m.powerSum, total)
	}
	m.totals.LastTotalPower = total
	return m.totals, nil
}

// Pool addresses whose bank balances must match the staking totals.
var (
	BondedPoolAddr    = authtypes.NewModuleAddress(stakingtypes.BondedPoolName)
	NotBondedPoolAddr = authtypes.NewModuleAddress(stakingtypes.NotBondedPoolName)
)
