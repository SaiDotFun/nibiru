package rootmulti

import (
	"fmt"

	ics23 "github.com/confio/ics23/go"

	"github.com/NibiruChain/nibiru/v2/bft/crypto/merkle"
	tmmerkle "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/crypto"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// verifyOp checks a store proof the way an outside verifier does, so tests
// can prove that prove=true answers verify against the app hash.
type verifyOp struct{ types.CommitmentOp }

func (op verifyOp) GetKey() []byte { return op.Key }

// Run proves absence with no args, or existence of args[0], and returns the
// root the proof commits to.
func (op verifyOp) Run(args [][]byte) ([][]byte, error) {
	root, err := op.Proof.Calculate()
	if err != nil {
		return nil, err
	}
	switch {
	case len(args) == 0 && ics23.VerifyNonMembership(op.Spec, root, op.Proof, op.Key):
	case len(args) == 1 && ics23.VerifyMembership(op.Spec, root, op.Proof, op.Key, args[0]):
	default:
		return nil, fmt.Errorf("proof of %q does not verify", op.Key)
	}
	return [][]byte{root}, nil
}

func decodeVerifyOp(pop tmmerkle.ProofOp) (merkle.ProofOperator, error) {
	specs := map[string]*ics23.ProofSpec{
		types.ProofOpIAVLCommitment:         ics23.IavlSpec,
		types.ProofOpSimpleMerkleCommitment: ics23.TendermintSpec,
	}
	spec, ok := specs[pop.Type]
	if !ok {
		return nil, fmt.Errorf("unexpected proof op type %q", pop.Type)
	}
	proof := &ics23.CommitmentProof{}
	if err := proof.Unmarshal(pop.Data); err != nil {
		return nil, err
	}
	return verifyOp{types.CommitmentOp{Type: pop.Type, Spec: spec, Key: pop.Key, Proof: proof}}, nil
}

func DefaultProofRuntime() *merkle.ProofRuntime {
	prt := merkle.NewProofRuntime()
	prt.RegisterOpDecoder(types.ProofOpIAVLCommitment, decodeVerifyOp)
	prt.RegisterOpDecoder(types.ProofOpSimpleMerkleCommitment, decodeVerifyOp)
	return prt
}
