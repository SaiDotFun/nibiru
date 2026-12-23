package mapping

import (
	"bytes"
	"fmt"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
)

// Equivocation is one x-slashing (m10) "evidence" record.
type Equivocation struct {
	ConsensusAddress []byte `json:"consensus_address"` // raw, base64 in JSON
	Height           string `json:"height"`
	TimeNs           string `json:"time_ns"`
	Power            string `json:"power"`
}

// EvidenceTotals is what MapEvidence saw.
type EvidenceTotals struct {
	Records uint64
}

const equivocationURL = "/cosmos.evidence.v1beta1.Equivocation"

// MapEvidence streams the x/evidence store into x-slashing's "evidence" map,
// keyed by the same hash: SHA-256 of the protobuf Equivocation, which the
// contract recomputes from the record, so the bech32 address must round-trip.
func MapEvidence(store storetypes.KVStore, out Sink) (EvidenceTotals, error) {
	var totals EvidenceTotals
	handle := func(hash, value []byte) error {
		var packed codectypes.Any
		if err := packed.Unmarshal(value); err != nil {
			return err
		}
		if packed.TypeUrl != equivocationURL {
			return fmt.Errorf("evidence type %s", packed.TypeUrl)
		}
		var e evidencetypes.Equivocation
		if err := e.Unmarshal(packed.Value); err != nil {
			return err
		}
		if !bytes.Equal(e.Hash(), hash) {
			return fmt.Errorf("stored under %x, hashes to %x", hash, e.Hash())
		}
		cons, err := sdk.ConsAddressFromBech32(e.ConsensusAddress)
		if err != nil {
			return err
		}
		if cons.String() != e.ConsensusAddress {
			return fmt.Errorf("consensus address %s is not canonical", e.ConsensusAddress)
		}
		if e.Height <= 0 || e.Power <= 0 {
			return fmt.Errorf("height %d, power %d", e.Height, e.Power)
		}
		totals.Records++
		return emit(out, MapKey("evidence", hash), Equivocation{
			ConsensusAddress: cons, Height: fmt.Sprint(e.Height),
			TimeNs: unixNanos(e.Time), Power: fmt.Sprint(e.Power),
		})
	}
	if err := walk("evidence", store, evidencePrefixes(handle)); err != nil {
		return EvidenceTotals{}, err
	}
	return totals, nil
}

func evidencePrefixes(handle func(rest, value []byte) error) []Prefix {
	return []Prefix{
		{Key: evidencetypes.KeyPrefixEvidence, Name: "hash", Action: Move, Target: "evidence",
			Meaning: "handled evidence by hash (Any: Equivocation)", handle: handle},
	}
}
