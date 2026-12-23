package mapping

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strconv"

	gogotypes "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/types"
	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

// Pool addresses whose bank balances must match the staking totals.
var (
	BondedPoolAddr    = authtypes.NewModuleAddress(stakingtypes.BondedPoolName)
	NotBondedPoolAddr = authtypes.NewModuleAddress(stakingtypes.NotBondedPoolName)
)

// pubKeyFromAny decodes the two consensus key types Nibiru validators use.
func pubKeyFromAny(a *codectypes.Any) (cryptotypes.PubKey, error) {
	if a == nil {
		return nil, fmt.Errorf("missing public key")
	}
	switch a.TypeUrl {
	case "/cosmos.crypto.ed25519.PubKey":
		var pk ed25519.PubKey
		return &pk, pk.Unmarshal(a.Value)
	case "/cosmos.crypto.secp256k1.PubKey":
		var pk secp256k1.PubKey
		return &pk, pk.Unmarshal(a.Value)
	}
	return nil, fmt.Errorf("unsupported public key type %s", a.TypeUrl)
}

// StakingTotals holds what the staking walk proves.
type StakingTotals struct {
	BondDenom      string
	Bonded         sdkmath.Int // tokens of bonded validators
	NotBonded      sdkmath.Int // tokens of other validators plus unbonding entries
	Validators     uint64
	Delegations    uint64
	LastTotalPower sdkmath.Int
	// StaleUnbondingIndex counts 0x38 entries whose record is gone:
	// CancelUnbondingDelegation removes an entry but not its index.
	StaleUnbondingIndex uint64
	// StaleUnbondingQueue counts queued pairs whose unbonding is gone, for
	// the same reason. They are copied; Go skips them at maturity.
	StaleUnbondingQueue uint64
}

type valSums struct {
	shares  sdk.Dec // from the validator record
	summed  sdk.Dec // sum of delegation shares
	seenVal bool
}

type stakingMapper struct {
	store     storetypes.KVStore
	out       Sink
	vals      map[string]*valSums
	bondDenom string
	lastTotal *sdkmath.Int
	powerSum  int64
	totals    StakingTotals
}

// MapStaking streams the x/staking store into x-staking, whose store is the
// Go store byte for byte (m8). It checks every record, that delegation
// shares add up to each validator's shares and last powers to the last
// total power, and returns pool totals for Reconcile. Records with an
// unbonding hold are rejected: x-staking cannot decode them.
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
		{Key: stakingtypes.LastValidatorPowerKey, Name: "len|valoper", Action: Copy,
			Meaning: "power of each bonded validator at the last end block (Int64Value)", handle: m.lastPower},
		{Key: stakingtypes.LastTotalPowerKey, Exact: true, Action: Copy,
			Meaning: "sum of last powers (IntProto)", handle: m.lastTotalPower},
		{Key: stakingtypes.ValidatorsKey, Name: "len|valoper", Action: Copy,
			Meaning: "validator record (staking.Validator)", handle: m.validator},
		{Key: stakingtypes.ValidatorsByConsAddrKey, Name: "len|consaddr", Action: Copy,
			Meaning: "consensus address to operator; must match the validator's key", handle: m.byConsAddr},
		{Key: stakingtypes.ValidatorsByPowerIndexKey, Name: "power|len|^valoper", Action: Copy,
			Meaning: "validators sorted by power; must name an unjailed validator", handle: m.byPower},
		{Key: stakingtypes.DelegationKey, Name: "len|delegator|len|valoper", Action: Copy,
			Meaning: "delegation shares (staking.Delegation)", handle: m.delegation},
		{Key: stakingtypes.UnbondingDelegationKey, Name: "len|delegator|len|valoper", Action: Copy,
			Meaning: "unbonding delegation entries (staking.UnbondingDelegation)", handle: m.unbonding},
		{Key: stakingtypes.UnbondingDelegationByValIndexKey, Name: "len|valoper|len|delegator", Action: Copy,
			Meaning: "unbondings by validator; must match an unbonding", handle: m.ubdByVal},
		{Key: stakingtypes.RedelegationKey, Name: "len|delegator|len|src|len|dst", Action: Copy,
			Meaning: "redelegation entries (staking.Redelegation)", handle: m.redelegation},
		{Key: stakingtypes.RedelegationByValSrcIndexKey, Name: "len|src|len|delegator|len|dst", Action: Copy,
			Meaning: "redelegations by source; must match a redelegation", handle: m.redBySrc},
		{Key: stakingtypes.RedelegationByValDstIndexKey, Name: "len|dst|len|delegator|len|src", Action: Copy,
			Meaning: "redelegations by destination; must match a redelegation", handle: m.redByDst},
		{Key: stakingtypes.UnbondingIDKey, Exact: true, Action: Copy,
			Meaning: "last unbonding operation id (uint64 big-endian)", handle: m.unbondingID},
		{Key: stakingtypes.UnbondingIndexKey, Name: "id", Action: Check,
			Meaning: "unbonding id to the key of its record; x-staking has no reader", handle: m.unbondingIndex},
		{Key: stakingtypes.UnbondingTypeKey, Name: "id", Action: Drop,
			Meaning: "unbonding id to its operation type; outlives the index, x-staking has no reader", handle: m.unbondingType},
		{Key: stakingtypes.UnbondingQueueKey, Name: "time", Action: Copy,
			Meaning: "unbondings maturing at a time (DVPairs)", handle: m.unbondingQueue},
		{Key: stakingtypes.RedelegationQueueKey, Name: "time", Action: Copy,
			Meaning: "redelegations maturing at a time (DVVTriplets)", handle: m.redelegationQueue},
		{Key: stakingtypes.ValidatorQueueKey, Name: "len(time)|time|height", Action: Copy,
			Meaning: "validators finishing unbonding at a time and height (ValAddresses)", handle: m.validatorQueue},
		{Key: stakingtypes.HistoricalInfoKey, Name: "height (decimal text)", Action: Keep,
			Meaning: "recent headers; the host keeps them for the EVM's BLOCKHASH (D10)", handle: m.historical},
		{Key: stakingtypes.ParamsKey, Exact: true, Action: Copy,
			Meaning: "staking.Params", handle: m.paramsEntry},
		{Key: stakingtypes.ValidatorUpdatesKey, Exact: true, Action: Drop,
			Meaning: "updates of the last end block, already returned to consensus", handle: m.validatorUpdates},
	}
}

func (m *stakingMapper) copyOf(prefix, rest, value []byte) error {
	return m.out(joinKey(prefix, rest), value)
}

func (m *stakingMapper) val(op []byte) *valSums {
	v, ok := m.vals[string(op)]
	if !ok {
		v = &valSums{summed: sdk.ZeroDec()}
		m.vals[string(op)] = v
	}
	return v
}

func (m *stakingMapper) lastPower(rest, value []byte) error {
	op, err := oneAddr(rest)
	if err != nil {
		return err
	}
	var p gogotypes.Int64Value
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if p.Value <= 0 {
		return fmt.Errorf("last power %d not positive", p.Value)
	}
	m.val(op)
	m.powerSum += p.Value
	return m.copyOf(stakingtypes.LastValidatorPowerKey, rest, value)
}

func (m *stakingMapper) lastTotalPower(rest, value []byte) error {
	var ip sdk.IntProto
	if err := ip.Unmarshal(value); err != nil {
		return err
	}
	m.lastTotal = &ip.Int
	return m.copyOf(stakingtypes.LastTotalPowerKey, rest, value)
}

func (m *stakingMapper) validator(rest, value []byte) error {
	op, err := oneAddr(rest)
	if err != nil {
		return err
	}
	var v stakingtypes.Validator
	if err := v.Unmarshal(value); err != nil {
		return err
	}
	if v.OperatorAddress != sdk.ValAddress(op).String() {
		return fmt.Errorf("validator %s stored under %s", v.OperatorAddress, sdk.ValAddress(op))
	}
	if _, err := pubKeyFromAny(v.ConsensusPubkey); err != nil {
		return err
	}
	if v.Status < stakingtypes.Unbonded || v.Status > stakingtypes.Bonded {
		return fmt.Errorf("unknown bond status %d", v.Status)
	}
	if v.Tokens.IsNegative() || v.DelegatorShares.IsNegative() {
		return fmt.Errorf("negative tokens or shares")
	}
	if v.UnbondingOnHoldRefCount != 0 {
		return fmt.Errorf("validator with an unbonding hold")
	}
	sums := m.val(op)
	sums.shares, sums.seenVal = v.DelegatorShares, true
	if v.Status == stakingtypes.Bonded {
		m.totals.Bonded = m.totals.Bonded.Add(v.Tokens)
	} else {
		m.totals.NotBonded = m.totals.NotBonded.Add(v.Tokens)
	}
	m.totals.Validators++
	return m.copyOf(stakingtypes.ValidatorsKey, rest, value)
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
	cons, err := oneAddr(rest)
	if err != nil {
		return err
	}
	v, err := m.getValidator(value)
	if err != nil {
		return err
	}
	pk, err := pubKeyFromAny(v.ConsensusPubkey)
	if err != nil {
		return err
	}
	if !bytes.Equal(pk.Address(), cons) {
		return fmt.Errorf("index names %s, validator key is %s", sdk.ConsAddress(cons), sdk.ConsAddress(pk.Address()))
	}
	return m.copyOf(stakingtypes.ValidatorsByConsAddrKey, rest, value)
}

func (m *stakingMapper) byPower(rest, value []byte) error {
	if len(rest) < 10 || int(rest[8]) != len(rest)-9 {
		return fmt.Errorf("bad power index key")
	}
	op := stakingtypes.ParseValidatorPowerRankKey(joinKey(stakingtypes.ValidatorsByPowerIndexKey, rest))
	if !bytes.Equal(value, op) {
		return fmt.Errorf("power index value differs from its key")
	}
	v, err := m.getValidator(op)
	if err != nil {
		return err
	}
	if v.Jailed {
		return fmt.Errorf("jailed validator %s in the power index", v.OperatorAddress)
	}
	return m.copyOf(stakingtypes.ValidatorsByPowerIndexKey, rest, value)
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
	return m.copyOf(stakingtypes.DelegationKey, rest, value)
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
	for _, e := range u.Entries {
		if e.Balance.IsNegative() {
			return fmt.Errorf("negative unbonding balance")
		}
		if e.UnbondingOnHoldRefCount != 0 {
			return fmt.Errorf("unbonding entry with a hold")
		}
		m.totals.NotBonded = m.totals.NotBonded.Add(e.Balance)
	}
	return m.copyOf(stakingtypes.UnbondingDelegationKey, rest, value)
}

func (m *stakingMapper) ubdByVal(rest, value []byte) error {
	op, del, err := splitTwo(rest)
	if err != nil {
		return err
	}
	if !m.store.Has(stakingtypes.GetUBDKey(del, op)) {
		return fmt.Errorf("index entry without an unbonding")
	}
	return m.copyOf(stakingtypes.UnbondingDelegationByValIndexKey, rest, value)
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
	for _, e := range r.Entries {
		if e.UnbondingOnHoldRefCount != 0 {
			return fmt.Errorf("redelegation entry with a hold")
		}
	}
	return m.copyOf(stakingtypes.RedelegationKey, rest, value)
}

func (m *stakingMapper) redBySrc(rest, value []byte) error {
	src, del, dst, err := splitThree(rest)
	if err != nil {
		return err
	}
	if !m.store.Has(stakingtypes.GetREDKey(del, src, dst)) {
		return fmt.Errorf("index entry without a redelegation")
	}
	return m.copyOf(stakingtypes.RedelegationByValSrcIndexKey, rest, value)
}

func (m *stakingMapper) redByDst(rest, value []byte) error {
	dst, del, src, err := splitThree(rest)
	if err != nil {
		return err
	}
	if !m.store.Has(stakingtypes.GetREDKey(del, src, dst)) {
		return fmt.Errorf("index entry without a redelegation")
	}
	return m.copyOf(stakingtypes.RedelegationByValDstIndexKey, rest, value)
}

func (m *stakingMapper) unbondingID(rest, value []byte) error {
	if len(value) != 8 {
		return fmt.Errorf("unbonding id length %d", len(value))
	}
	return m.copyOf(stakingtypes.UnbondingIDKey, rest, value)
}

func (m *stakingMapper) unbondingIndex(rest, value []byte) error {
	if _, tail, err := be64(rest); err != nil || len(tail) != 0 {
		return fmt.Errorf("bad unbonding id key")
	}
	if len(value) == 0 {
		return fmt.Errorf("empty unbonding index value")
	}
	if !m.store.Has(value) {
		m.totals.StaleUnbondingIndex++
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
	return nil // Go deletes only the index when an unbonding completes
}

func (m *stakingMapper) unbondingQueue(rest, value []byte) error {
	if _, err := sdk.ParseTimeBytes(rest); err != nil {
		return err
	}
	var pairs stakingtypes.DVPairs
	if err := pairs.Unmarshal(value); err != nil {
		return err
	}
	for _, p := range pairs.Pairs {
		del, err1 := sdk.AccAddressFromBech32(p.DelegatorAddress)
		val, err2 := sdk.ValAddressFromBech32(p.ValidatorAddress)
		if err1 != nil || err2 != nil {
			return fmt.Errorf("bad queued unbonding %s/%s", p.DelegatorAddress, p.ValidatorAddress)
		}
		// A cancelled unbonding leaves its pair; Go's EndBlocker skips it.
		if !m.store.Has(stakingtypes.GetUBDKey(del, val)) {
			m.totals.StaleUnbondingQueue++
		}
	}
	return m.copyOf(stakingtypes.UnbondingQueueKey, rest, value)
}

func (m *stakingMapper) redelegationQueue(rest, value []byte) error {
	if _, err := sdk.ParseTimeBytes(rest); err != nil {
		return err
	}
	var ts stakingtypes.DVVTriplets
	if err := ts.Unmarshal(value); err != nil {
		return err
	}
	for _, t := range ts.Triplets {
		del, err1 := sdk.AccAddressFromBech32(t.DelegatorAddress)
		src, err2 := sdk.ValAddressFromBech32(t.ValidatorSrcAddress)
		dst, err3 := sdk.ValAddressFromBech32(t.ValidatorDstAddress)
		if err1 != nil || err2 != nil || err3 != nil || !m.store.Has(stakingtypes.GetREDKey(del, src, dst)) {
			return fmt.Errorf("queued redelegation of %s does not exist", t.DelegatorAddress)
		}
	}
	return m.copyOf(stakingtypes.RedelegationQueueKey, rest, value)
}

func (m *stakingMapper) validatorQueue(rest, value []byte) error {
	if len(rest) < 16 {
		return fmt.Errorf("short validator queue key")
	}
	if _, height, err := stakingtypes.ParseValidatorQueueKey(joinKey(stakingtypes.ValidatorQueueKey, rest)); err != nil || height < 0 {
		return fmt.Errorf("bad validator queue key")
	}
	var addrs stakingtypes.ValAddresses
	if err := addrs.Unmarshal(value); err != nil {
		return err
	}
	for _, a := range addrs.Addresses {
		op, err := sdk.ValAddressFromBech32(a)
		if err != nil {
			return err
		}
		if _, err := m.getValidator(op); err != nil {
			return fmt.Errorf("queued validator: %w", err)
		}
	}
	return m.copyOf(stakingtypes.ValidatorQueueKey, rest, value)
}

func (m *stakingMapper) historical(rest, value []byte) error {
	if h, err := strconv.ParseInt(string(rest), 10, 64); err != nil || h < 0 || strconv.FormatInt(h, 10) != string(rest) {
		return fmt.Errorf("bad historical info key")
	}
	var h stakingtypes.HistoricalInfo
	return h.Unmarshal(value)
}

func (m *stakingMapper) paramsEntry(rest, value []byte) error {
	var p stakingtypes.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if err := p.Validate(); err != nil {
		return err
	}
	m.bondDenom = p.BondDenom
	return m.copyOf(stakingtypes.ParamsKey, rest, value)
}

func (m *stakingMapper) validatorUpdates(_, value []byte) error {
	var u stakingtypes.ValidatorUpdates
	return u.Unmarshal(value)
}

func (m *stakingMapper) finish() (StakingTotals, error) {
	if m.bondDenom == "" {
		return StakingTotals{}, fmt.Errorf("staking: no params")
	}
	m.totals.BondDenom = m.bondDenom
	for _, op := range slices.Sorted(maps.Keys(m.vals)) {
		v := m.vals[op]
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
