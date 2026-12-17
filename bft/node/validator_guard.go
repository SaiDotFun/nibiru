package node

import (
	"context"
	"fmt"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// ValidatorPlatformError reports why a platform cannot validate on mainnet.
func ValidatorPlatformError(logger log.Logger, goos, goarch string) error {
	if goos == "linux" && (goarch == "amd64" || goarch == "arm64") {
		return nil
	}
	logger.Error("WARNING: platform is unsupported for mainnet validation", "os", goos, "arch", goarch)
	return fmt.Errorf("platform %s/%s is unsupported for mainnet validation (use linux/amd64 or linux/arm64)", goos, goarch)
}

func withStandaloneValidatorGuard(goos, goarch string) Option {
	return func(n *Node) {
		platformErr := ValidatorPlatformError(n.Logger, goos, goarch)
		n.validatorGuard = func(chainID string) error {
			if chainID != types.NibiruMainnetChainID {
				return nil
			}
			if platformErr != nil {
				return platformErr
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			res, err := n.proxyApp.Query().Query(ctx, &abci.RequestQuery{Path: abci.ValidatorBuildQuery})
			if err != nil {
				return fmt.Errorf("query standalone ABCI app for validator compatibility: %w", err)
			}
			if res == nil {
				return fmt.Errorf("standalone ABCI app returned no validator compatibility response")
			}
			if res.IsErr() || len(res.Value) == 0 {
				return fmt.Errorf("standalone ABCI app did not confirm mainnet validator compatibility (code %d, log %q)", res.Code, res.Log)
			}
			if string(res.Value) != abci.MainnetWasmCompiler {
				return fmt.Errorf("mainnet validation requires standalone ABCI compiler %q, found %q", abci.MainnetWasmCompiler, res.Value)
			}
			return nil
		}
	}
}

// WithValidatorGuard supplies a chain-specific build check. An incompatible
// node can start as an observer, but consensus cannot use its signer.
func WithValidatorGuard(check func(chainID string) error) Option {
	return func(n *Node) { n.validatorGuard = check }
}

func (n *Node) guardValidator() error {
	if n.validatorGuard == nil {
		return nil
	}
	reason := n.validatorGuard(n.genesisDoc.ChainID)
	if reason == nil {
		return nil
	}
	pubKey, err := n.privValidator.GetPubKey()
	if err != nil {
		return fmt.Errorf("get validator public key for build check: %w", err)
	}
	state := n.consensusState.GetState()
	if state.Validators.HasAddress(pubKey.Address()) {
		return fmt.Errorf("refusing to start as a validator: %w", reason)
	}

	// The local validator set can be stale before sync or change at a later height.
	n.Logger.Error("WARNING: node started with consensus signing disabled", "reason", reason)
	n.consensusState.SetPrivValidator(disabledSigner{n.privValidator, reason})
	return nil
}

type disabledSigner struct {
	types.PrivValidator
	reason error
}

func (s disabledSigner) SignVote(string, *cmtproto.Vote) error         { return s.reason }
func (s disabledSigner) SignProposal(string, *cmtproto.Proposal) error { return s.reason }
