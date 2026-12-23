// Package convert maps the Go x/staking store to the JSON store of the
// x-staking-json contract, one record at a time, and back.
//
// Bech32 text uses the prefixes in sdk.GetConfig().
package convert

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	sdkmath "cosmossdk.io/math"
	gogotypes "github.com/cosmos/gogoproto/types"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

// The contract's storage names. See src/state.rs.
const (
	params             = "params"
	lastTotalPower     = "last_total_power"
	lastUnbondingID    = "last_unbonding_id"
	lastPowers         = "last_powers"
	validators         = "validators"
	operators          = "operators"
	byPower            = "validators_by_power"
	delegations        = "delegations"
	unbondings         = "unbondings"
	unbondingsByVal    = "unbondings_by_validator"
	redelegations      = "redelegations"
	redelegationsBySrc = "redelegations_by_src"
	redelegationsByDst = "redelegations_by_dst"
	unbondingQueue     = "unbonding_queue"
	redelegationQueue  = "redelegation_queue"
	validatorQueue     = "validator_queue"
)

// indexes have the same address order in both stores and no value.
var indexes = map[byte]string{
	types.UnbondingDelegationByValIndexKey[0]: unbondingsByVal,
	types.RedelegationByValSrcIndexKey[0]:     redelegationsBySrc,
	types.RedelegationByValDstIndexKey[0]:     redelegationsByDst,
}

var status = map[types.BondStatus]string{
	types.Unbonded:  "unbonded",
	types.Unbonding: "unbonding",
	types.Bonded:    "bonded",
}

type paramsJSON struct {
	UnbondingTime     int64             `json:"unbonding_time,string"`
	MaxValidators     uint32            `json:"max_validators"`
	MaxEntries        uint32            `json:"max_entries"`
	HistoricalEntries uint32            `json:"historical_entries"`
	BondDenom         string            `json:"bond_denom"`
	MinCommissionRate sdkmath.LegacyDec `json:"min_commission_rate"`
}

type descriptionJSON struct {
	Moniker         string `json:"moniker"`
	Identity        string `json:"identity"`
	Website         string `json:"website"`
	SecurityContact string `json:"security_contact"`
	Details         string `json:"details"`
}

type ratesJSON struct {
	Rate          sdkmath.LegacyDec `json:"rate"`
	MaxRate       sdkmath.LegacyDec `json:"max_rate"`
	MaxChangeRate sdkmath.LegacyDec `json:"max_change_rate"`
}

type commissionJSON struct {
	Rates      ratesJSON `json:"commission_rates"`
	UpdateTime int64     `json:"update_time,string"`
}

type validatorJSON struct {
	Operator          string            `json:"operator"`
	ConsensusPubkey   [32]byte          `json:"consensus_pubkey"`
	Jailed            bool              `json:"jailed"`
	Status            string            `json:"status"`
	Tokens            sdkmath.Int       `json:"tokens"`
	DelegatorShares   sdkmath.LegacyDec `json:"delegator_shares"`
	Description       descriptionJSON   `json:"description"`
	UnbondingHeight   int64             `json:"unbonding_height"`
	UnbondingTime     int64             `json:"unbonding_time,string"`
	Commission        commissionJSON    `json:"commission"`
	MinSelfDelegation sdkmath.Int       `json:"min_self_delegation"`
	UnbondingIDs      []uint64          `json:"unbonding_ids"`
}

type unbondingJSON struct {
	CreationHeight int64       `json:"creation_height"`
	CompletionTime int64       `json:"completion_time,string"`
	InitialBalance sdkmath.Int `json:"initial_balance"`
	Balance        sdkmath.Int `json:"balance"`
	UnbondingID    uint64      `json:"unbonding_id"`
}

type redelegationJSON struct {
	CreationHeight int64             `json:"creation_height"`
	CompletionTime int64             `json:"completion_time,string"`
	InitialBalance sdkmath.Int       `json:"initial_balance"`
	SharesDst      sdkmath.LegacyDec `json:"shares_dst"`
	UnbondingID    uint64            `json:"unbonding_id"`
}

// ToJSON converts one record of the Go store. The key is nil for the four kinds
// of record that the contract does not keep. A record that the contract could
// not read back as the same values is an error.
func ToJSON(key, value []byte) (outKey, outValue []byte, err error) {
	outKey, out, err := toJSON(key, value)
	if err != nil {
		return nil, nil, fmt.Errorf("staking record %x: %w", key, err)
	}
	if outKey == nil {
		return nil, nil, nil
	}
	outValue, err = encode(out)
	return outKey, outValue, err
}

func toJSON(key, value []byte) ([]byte, any, error) {
	if len(key) == 0 {
		return nil, nil, fmt.Errorf("empty key")
	}
	prefix, rest := key[:1], key[1:]
	if name, ok := indexes[prefix[0]]; ok {
		parts, err := addresses(rest)
		if err != nil {
			return nil, nil, err
		}
		return mapKey(name, parts...), struct{}{}, nil
	}
	switch prefix[0] {
	case types.UnbondingIndexKey[0], types.UnbondingTypeKey[0],
		types.HistoricalInfoKey[0], types.ValidatorUpdatesKey[0]:
		return nil, nil, nil

	case types.ParamsKey[0]:
		var p types.Params
		if err := p.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		if p.UnbondingTime < 0 {
			return nil, nil, fmt.Errorf("negative unbonding time")
		}
		return []byte(params), paramsJSON{
			int64(p.UnbondingTime), p.MaxValidators, p.MaxEntries, p.HistoricalEntries, p.BondDenom, p.MinCommissionRate,
		}, nil

	case types.LastTotalPowerKey[0]:
		var power sdk.IntProto
		if err := power.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		return []byte(lastTotalPower), power.Int, amounts(power.Int)

	case types.UnbondingIDKey[0]:
		if len(value) != 8 {
			return nil, nil, fmt.Errorf("invalid unbonding ID")
		}
		return []byte(lastUnbondingID), binary.BigEndian.Uint64(value), nil

	case types.LastValidatorPowerKey[0]:
		parts, err := addresses(rest)
		if err != nil {
			return nil, nil, err
		}
		var power gogotypes.Int64Value
		if err := power.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		return mapKey(lastPowers, parts...), power.Value, nil

	case types.ValidatorsKey[0]:
		parts, err := addresses(rest)
		if err != nil {
			return nil, nil, err
		}
		out, err := validatorToJSON(value)
		if err != nil {
			return nil, nil, err
		}
		if len(parts) != 1 || out.Operator != sdk.ValAddress(parts[0]).String() {
			return nil, nil, fmt.Errorf("the key is not for %s", out.Operator)
		}
		return mapKey(validators, parts...), out, nil

	case types.ValidatorsByConsAddrKey[0]:
		parts, err := addresses(rest)
		if err != nil {
			return nil, nil, err
		}
		return mapKey(operators, parts...), sdk.ValAddress(value).String(), nil

	case types.ValidatorsByPowerIndexKey[0]:
		if len(rest) < 9 || len(rest) != 9+int(rest[8]) {
			return nil, nil, fmt.Errorf("invalid power index key")
		}
		if !bytes.Equal(types.ParseValidatorPowerRankKey(key), value) {
			return nil, nil, fmt.Errorf("the key is not for %x", value)
		}
		return mapKey(byPower, rest[:8], rest[8:9], rest[9:]), struct{}{}, nil

	case types.DelegationKey[0]:
		parts, err := addresses(rest)
		if err != nil {
			return nil, nil, err
		}
		var d types.Delegation
		if err := d.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		return mapKey(delegations, parts...), d.Shares,
			sameAddresses(parts, d.DelegatorAddress, d.ValidatorAddress)

	case types.UnbondingDelegationKey[0]:
		parts, err := addresses(rest)
		if err != nil {
			return nil, nil, err
		}
		var u types.UnbondingDelegation
		if err := u.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		entries := make([]unbondingJSON, len(u.Entries))
		for i, e := range u.Entries {
			done, err := nanos(e.CompletionTime)
			if err != nil {
				return nil, nil, err
			}
			if e.UnbondingOnHoldRefCount != 0 {
				return nil, nil, fmt.Errorf("unbonding is on hold")
			}
			if err := amounts(e.InitialBalance, e.Balance); err != nil {
				return nil, nil, err
			}
			entries[i] = unbondingJSON{e.CreationHeight, done, e.InitialBalance, e.Balance, e.UnbondingId}
		}
		return mapKey(unbondings, parts...), entries,
			sameAddresses(parts, u.DelegatorAddress, u.ValidatorAddress)

	case types.RedelegationKey[0]:
		parts, err := addresses(rest)
		if err != nil {
			return nil, nil, err
		}
		var r types.Redelegation
		if err := r.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		entries := make([]redelegationJSON, len(r.Entries))
		for i, e := range r.Entries {
			done, err := nanos(e.CompletionTime)
			if err != nil {
				return nil, nil, err
			}
			if e.UnbondingOnHoldRefCount != 0 {
				return nil, nil, fmt.Errorf("redelegation is on hold")
			}
			if err := amounts(e.InitialBalance); err != nil {
				return nil, nil, err
			}
			entries[i] = redelegationJSON{e.CreationHeight, done, e.InitialBalance, e.SharesDst, e.UnbondingId}
		}
		return mapKey(redelegations, parts...), entries,
			sameAddresses(parts, r.DelegatorAddress, r.ValidatorSrcAddress, r.ValidatorDstAddress)

	case types.UnbondingQueueKey[0]:
		var list types.DVPairs
		if err := list.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		out := make([][2]string, len(list.Pairs))
		for i, p := range list.Pairs {
			out[i] = [2]string{p.DelegatorAddress, p.ValidatorAddress}
		}
		outKey, err := timeKey(unbondingQueue, rest)
		return outKey, out, err

	case types.RedelegationQueueKey[0]:
		var list types.DVVTriplets
		if err := list.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		out := make([][3]string, len(list.Triplets))
		for i, t := range list.Triplets {
			out[i] = [3]string{t.DelegatorAddress, t.ValidatorSrcAddress, t.ValidatorDstAddress}
		}
		outKey, err := timeKey(redelegationQueue, rest)
		return outKey, out, err

	case types.ValidatorQueueKey[0]:
		t, height, err := types.ParseValidatorQueueKey(key)
		if err != nil {
			return nil, nil, err
		}
		done, err := nanos(t)
		if err != nil {
			return nil, nil, err
		}
		var list types.ValAddresses
		if err := list.Unmarshal(value); err != nil {
			return nil, nil, err
		}
		return mapKey(validatorQueue, be64(uint64(done)), be64(flipSign(height))), list.Addresses, nil
	}
	return nil, nil, fmt.Errorf("unknown kind of record")
}

func validatorToJSON(value []byte) (out validatorJSON, err error) {
	var v types.Validator
	if err := v.Unmarshal(value); err != nil {
		return out, err
	}
	if v.UnbondingOnHoldRefCount != 0 {
		return out, fmt.Errorf("unbonding is on hold")
	}
	if v.ConsensusPubkey == nil || v.ConsensusPubkey.TypeUrl != ed25519URL {
		return out, fmt.Errorf("the consensus key is not ed25519")
	}
	var pubkey ed25519.PubKey
	if err := pubkey.Unmarshal(v.ConsensusPubkey.Value); err != nil {
		return out, err
	}
	if len(pubkey.Key) != 32 {
		return out, fmt.Errorf("the consensus key has %d bytes", len(pubkey.Key))
	}
	bondStatus, ok := status[v.Status]
	if !ok {
		return out, fmt.Errorf("bond status %d", v.Status)
	}
	if err := amounts(v.Tokens, v.MinSelfDelegation); err != nil {
		return out, err
	}
	d := v.Description
	for _, text := range []string{d.Moniker, d.Identity, d.Website, d.SecurityContact, d.Details} {
		// The encoder would replace the invalid bytes without an error.
		if !utf8.ValidString(text) {
			return out, fmt.Errorf("the description is not UTF-8")
		}
	}
	unbondingTime, err := nanos(v.UnbondingTime)
	if err != nil {
		return out, err
	}
	updateTime, err := nanos(v.Commission.UpdateTime)
	if err != nil {
		return out, err
	}
	rates := v.Commission.CommissionRates
	out = validatorJSON{
		Operator:          v.OperatorAddress,
		ConsensusPubkey:   [32]byte(pubkey.Key),
		Jailed:            v.Jailed,
		Status:            bondStatus,
		Tokens:            v.Tokens,
		DelegatorShares:   v.DelegatorShares,
		Description:       descriptionJSON{d.Moniker, d.Identity, d.Website, d.SecurityContact, d.Details},
		UnbondingHeight:   v.UnbondingHeight,
		UnbondingTime:     unbondingTime,
		Commission:        commissionJSON{ratesJSON{rates.Rate, rates.MaxRate, rates.MaxChangeRate}, updateTime},
		MinSelfDelegation: v.MinSelfDelegation,
		UnbondingIDs:      append([]uint64{}, v.UnbondingIds...),
	}
	return out, nil
}

const ed25519URL = "/cosmos.crypto.ed25519.PubKey"

// FromJSON converts one record of the contract's store to the Go module's key
// and value.
func FromJSON(key, value []byte) (outKey, outValue []byte, err error) {
	outKey, outValue, err = fromJSON(key, value)
	if err != nil {
		return nil, nil, fmt.Errorf("staking record %q: %w", key, err)
	}
	return outKey, outValue, nil
}

func fromJSON(key, value []byte) ([]byte, []byte, error) {
	switch string(key) {
	case params:
		var p paramsJSON
		if err := json.Unmarshal(value, &p); err != nil {
			return nil, nil, err
		}
		out := types.NewParams(time.Duration(p.UnbondingTime), p.MaxValidators, p.MaxEntries,
			p.HistoricalEntries, p.BondDenom, p.MinCommissionRate)
		return record(types.ParamsKey, &out)
	case lastTotalPower:
		var power sdkmath.Int
		if err := json.Unmarshal(value, &power); err != nil {
			return nil, nil, err
		}
		return record(types.LastTotalPowerKey, &sdk.IntProto{Int: power})
	case lastUnbondingID:
		var id uint64
		err := json.Unmarshal(value, &id)
		return types.UnbondingIDKey, be64(id), err
	}

	name, parts, err := splitMapKey(key)
	if err != nil {
		return nil, nil, err
	}
	for prefix, index := range indexes {
		if name == index {
			return addressKey(prefix, parts), []byte{}, nil
		}
	}
	switch name {
	case lastPowers:
		var power int64
		if err := json.Unmarshal(value, &power); err != nil {
			return nil, nil, err
		}
		return record(addressKey(types.LastValidatorPowerKey[0], parts), &gogotypes.Int64Value{Value: power})

	case validators:
		out, err := validatorFromJSON(value)
		if err != nil {
			return nil, nil, err
		}
		return record(addressKey(types.ValidatorsKey[0], parts), out)

	case operators:
		var operator string
		if err := json.Unmarshal(value, &operator); err != nil {
			return nil, nil, err
		}
		address, err := sdk.ValAddressFromBech32(operator)
		return addressKey(types.ValidatorsByConsAddrKey[0], parts), address, err

	case byPower:
		outKey := bytes.Join([][]byte{types.ValidatorsByPowerIndexKey, parts[0], parts[1], parts[2]}, nil)
		return outKey, types.ParseValidatorPowerRankKey(outKey), nil

	case delegations:
		var shares sdkmath.LegacyDec
		if err := json.Unmarshal(value, &shares); err != nil {
			return nil, nil, err
		}
		return record(addressKey(types.DelegationKey[0], parts), &types.Delegation{
			DelegatorAddress: sdk.AccAddress(parts[0]).String(),
			ValidatorAddress: sdk.ValAddress(parts[1]).String(),
			Shares:           shares,
		})

	case unbondings:
		var entries []unbondingJSON
		if err := json.Unmarshal(value, &entries); err != nil {
			return nil, nil, err
		}
		out := types.UnbondingDelegation{
			DelegatorAddress: sdk.AccAddress(parts[0]).String(),
			ValidatorAddress: sdk.ValAddress(parts[1]).String(),
		}
		for _, e := range entries {
			out.Entries = append(out.Entries, types.UnbondingDelegationEntry{
				CreationHeight: e.CreationHeight, CompletionTime: fromNanos(e.CompletionTime),
				InitialBalance: e.InitialBalance, Balance: e.Balance, UnbondingId: e.UnbondingID,
			})
		}
		return record(addressKey(types.UnbondingDelegationKey[0], parts), &out)

	case redelegations:
		var entries []redelegationJSON
		if err := json.Unmarshal(value, &entries); err != nil {
			return nil, nil, err
		}
		out := types.Redelegation{
			DelegatorAddress:    sdk.AccAddress(parts[0]).String(),
			ValidatorSrcAddress: sdk.ValAddress(parts[1]).String(),
			ValidatorDstAddress: sdk.ValAddress(parts[2]).String(),
		}
		for _, e := range entries {
			out.Entries = append(out.Entries, types.RedelegationEntry{
				CreationHeight: e.CreationHeight, CompletionTime: fromNanos(e.CompletionTime),
				InitialBalance: e.InitialBalance, SharesDst: e.SharesDst, UnbondingId: e.UnbondingID,
			})
		}
		return record(addressKey(types.RedelegationKey[0], parts), &out)

	case unbondingQueue:
		var pairs [][2]string
		if err := json.Unmarshal(value, &pairs); err != nil {
			return nil, nil, err
		}
		var out types.DVPairs
		for _, p := range pairs {
			out.Pairs = append(out.Pairs, types.DVPair{DelegatorAddress: p[0], ValidatorAddress: p[1]})
		}
		return record(types.GetUnbondingDelegationTimeKey(keyTime(parts[0])), &out)

	case redelegationQueue:
		var triplets [][3]string
		if err := json.Unmarshal(value, &triplets); err != nil {
			return nil, nil, err
		}
		var out types.DVVTriplets
		for _, t := range triplets {
			out.Triplets = append(out.Triplets, types.DVVTriplet{
				DelegatorAddress: t[0], ValidatorSrcAddress: t[1], ValidatorDstAddress: t[2],
			})
		}
		return record(types.GetRedelegationTimeKey(keyTime(parts[0])), &out)

	case validatorQueue:
		var out types.ValAddresses
		if err := json.Unmarshal(value, &out.Addresses); err != nil {
			return nil, nil, err
		}
		height := int64(binary.BigEndian.Uint64(parts[1]) ^ (1 << 63))
		return record(types.GetValidatorQueueKey(keyTime(parts[0]), height), &out)
	}
	return nil, nil, fmt.Errorf("unknown kind of record")
}

func validatorFromJSON(value []byte) (*types.Validator, error) {
	var v validatorJSON
	if err := json.Unmarshal(value, &v); err != nil {
		return nil, err
	}
	pubkey, err := codectypes.NewAnyWithValue(&ed25519.PubKey{Key: v.ConsensusPubkey[:]})
	if err != nil {
		return nil, err
	}
	out := types.Validator{
		OperatorAddress: v.Operator,
		ConsensusPubkey: pubkey,
		Jailed:          v.Jailed,
		Tokens:          v.Tokens,
		DelegatorShares: v.DelegatorShares,
		Description:     types.Description(v.Description),
		UnbondingHeight: v.UnbondingHeight,
		UnbondingTime:   fromNanos(v.UnbondingTime),
		Commission: types.Commission{
			CommissionRates: types.CommissionRates(v.Commission.Rates),
			UpdateTime:      fromNanos(v.Commission.UpdateTime),
		},
		MinSelfDelegation: v.MinSelfDelegation,
		UnbondingIds:      v.UnbondingIDs,
	}
	for bondStatus, name := range status {
		if name == v.Status {
			out.Status = bondStatus
			return &out, nil
		}
	}
	return nil, fmt.Errorf("bond status %q", v.Status)
}

func record(key []byte, value interface{ Marshal() ([]byte, error) }) ([]byte, []byte, error) {
	bz, err := value.Marshal()
	return key, bz, err
}

// encode writes JSON as the contract does, without escaping HTML.
func encode(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), err
}

// mapKey is the key of a storage map. Every part but the last carries its
// length in two bytes.
func mapKey(name string, parts ...[]byte) []byte {
	out := binary.BigEndian.AppendUint16(nil, uint16(len(name)))
	out = append(out, name...)
	for _, part := range parts[:len(parts)-1] {
		out = binary.BigEndian.AppendUint16(out, uint16(len(part)))
		out = append(out, part...)
	}
	return append(out, parts[len(parts)-1]...)
}

// partsOf is the number of key parts in each map that has more than one.
var partsOf = map[string]int{
	byPower: 3, delegations: 2, unbondings: 2, unbondingsByVal: 2,
	redelegations: 3, redelegationsBySrc: 3, redelegationsByDst: 3, validatorQueue: 2,
}

func splitMapKey(key []byte) (string, [][]byte, error) {
	next := func() ([]byte, error) {
		if len(key) < 2 || len(key)-2 < int(binary.BigEndian.Uint16(key)) {
			return nil, fmt.Errorf("invalid key")
		}
		end := 2 + int(binary.BigEndian.Uint16(key))
		part := key[2:end]
		key = key[end:]
		return part, nil
	}
	name, err := next()
	if err != nil {
		return "", nil, err
	}
	var parts [][]byte
	for len(parts)+1 < partsOf[string(name)] {
		part, err := next()
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, part)
	}
	if strings.HasSuffix(string(name), "_queue") && len(key) != 8 {
		return "", nil, fmt.Errorf("invalid time")
	}
	return string(name), append(parts, key), nil
}

// addresses splits a Go key into its addresses. Each has its length in front.
func addresses(rest []byte) ([][]byte, error) {
	var out [][]byte
	for len(rest) > 0 {
		end := 1 + int(rest[0])
		if end == 1 || len(rest) < end {
			return nil, fmt.Errorf("invalid address in key")
		}
		out = append(out, rest[1:end])
		rest = rest[end:]
	}
	if out == nil {
		return nil, fmt.Errorf("no address in key")
	}
	return out, nil
}

func addressKey(prefix byte, parts [][]byte) []byte {
	out := []byte{prefix}
	for _, part := range parts {
		out = append(append(out, byte(len(part))), part...)
	}
	return out
}

// sameAddresses checks the addresses that only the key keeps from here on. The
// first is an account and the rest are validators.
func sameAddresses(parts [][]byte, want ...string) error {
	if len(parts) != len(want) {
		return fmt.Errorf("%d addresses in the key, want %d", len(parts), len(want))
	}
	for i, part := range parts {
		got := sdk.ValAddress(part).String()
		if i == 0 {
			got = sdk.AccAddress(part).String()
		}
		if got != want[i] {
			return fmt.Errorf("the key has %s and the value has %s", got, want[i])
		}
	}
	return nil
}

// amounts checks that the contract's 128-bit integers can hold the values.
func amounts(values ...sdkmath.Int) error {
	for _, value := range values {
		if value.IsNil() || value.IsNegative() || value.BigInt().BitLen() > 128 {
			return fmt.Errorf("amount %s is out of range", value)
		}
	}
	return nil
}

// nanos accepts 1970 to 2262, which int64 can hold.
func nanos(t time.Time) (int64, error) {
	if t.Before(time.Unix(0, 0)) || t.After(time.Unix(0, math.MaxInt64)) {
		return 0, fmt.Errorf("time %s is out of range", t)
	}
	return t.UnixNano(), nil
}

func fromNanos(n int64) time.Time { return time.Unix(0, n).UTC() }

func keyTime(part []byte) time.Time { return fromNanos(int64(binary.BigEndian.Uint64(part))) }

func timeKey(name string, text []byte) ([]byte, error) {
	t, err := sdk.ParseTimeBytes(text)
	if err != nil {
		return nil, err
	}
	done, err := nanos(t)
	return mapKey(name, be64(uint64(done))), err
}

func be64(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

// flipSign orders signed integers as unsigned ones, as the storage maps do.
func flipSign(n int64) uint64 { return uint64(n) ^ (1 << 63) }
