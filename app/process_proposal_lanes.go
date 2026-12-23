package app

import (
	"errors"
	"fmt"
	"slices"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradekeeper "github.com/NibiruChain/nibiru/v2/x/upgrade/keeper"

	"github.com/NibiruChain/nibiru/v2/x/sudo"
)

// laneRulesUpgradeName is the software upgrade that activates lane rules in
// PrepareProposal and ProcessProposal. No handler is registered for it until
// that release is assembled, so the rules are inactive on every chain.
const laneRulesUpgradeName = "v2.26.0"

// laneRulesActive reports whether the block at height must follow
// [checkProposalLanes]. The rules start one block after the upgrade block,
// because a proposal for the upgrade block is judged on the state before it.
func laneRulesActive(
	ctx sdk.Context,
	keeper *upgradekeeper.Keeper,
	height int64,
) bool {
	done := keeper.GetDoneHeight(ctx, laneRulesUpgradeName)
	return done > 0 && height > done
}

// priorityLanesMaxBytes is the consensus byte cap shared by the oracle and
// zero-gas lanes. It derives from Block.MaxBytes because ProcessProposal does
// not receive RequestPrepareProposal.MaxTxBytes, which is never larger.
func priorityLanesMaxBytes(ctx sdk.Context) uint64 {
	maxBytes := int64(cmttypes.MaxBlockSizeBytes)
	if params := ctx.ConsensusParams(); params != nil {
		// CometBFT reads a MaxBytes of -1 as the largest allowed block.
		if block := params.Block; block != nil && block.MaxBytes > 0 {
			maxBytes = block.MaxBytes
		}
	}
	return uint64(maxBytes) / priorityLanesMaxBytesDivisor
}

// NewLaneProcessProposalHandler returns a handler that rejects a block that
// breaks [checkProposalLanes] once [laneRulesActive], and otherwise returns
// the decision of next. The check depends only on the block and committed
// state, so every validator reaches the same answer. It runs before next,
// which writes ante results to the proposal state. BaseApp turns a panic in
// the handler into a rejection.
func NewLaneProcessProposalHandler(
	app *NibiruApp,
	next sdk.ProcessProposalHandler,
) sdk.ProcessProposalHandler {
	return func(ctx sdk.Context, req abci.RequestProcessProposal) abci.ResponseProcessProposal {
		if laneRulesActive(ctx, app.UpgradeKeeper, req.Height) {
			oracle, err := resolveOracleLaneRule(ctx, app.EvmKeeper, app.WasmKeeper)
			if err != nil && !errors.Is(err, ErrOracleAdapterNotConfigured) {
				ctx.Logger().Error(
					"oracle lane falls back to price writes by message key", "err", err)
			}
			if err := checkProposalLanes(
				app.txConfig.TxDecoder(), req.Txs,
				app.SudoKeeper.GetZeroGasActors(ctx), oracle,
				priorityLanesMaxBytes(ctx),
			); err != nil {
				ctx.Logger().Error("rejected proposal by lane rules",
					"height", req.Height, "err", err)
				return abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_REJECT}
			}
		}
		return next(ctx, req)
	}
}

// checkProposalLanes returns an error when the block txs breaks a lane rule:
//
//  1. Every transaction decodes and can be classified.
//  2. Only oracle calls, and earlier transactions that share a signer with a
//     later oracle call directly or through a chain of transactions, precede
//     an oracle call. A block without oracle calls satisfies this.
//  3. The oracle and zero-gas lanes together use at most priorityMaxBytes.
//
// Lanes come from the same classification and promotion as PrepareProposal.
// The order of the lanes after the oracle lane is not checked.
func checkProposalLanes(
	decode sdk.TxDecoder,
	txs [][]byte,
	zeroGasActors sudo.ZeroGasActors,
	oracle oracleLaneRule,
	priorityMaxBytes uint64,
) error {
	items := make([]proposalTx, len(txs))
	for i, txBytes := range txs {
		item, ok := decodeProposalTx(decode, txBytes, zeroGasActors, oracle)
		if !ok {
			return fmt.Errorf("tx %d cannot be decoded or classified", i)
		}
		items[i] = item
	}
	promoteProposalTxs(items)

	var priorityBytes uint64
	oracleLaneEnded := false
	for i, item := range items {
		if item.lane != proposalLaneOracle {
			oracleLaneEnded = true
		} else if oracleLaneEnded {
			return fmt.Errorf("oracle lane tx %d follows a tx of a later lane", i)
		}
		if item.lane == proposalLaneOracle || item.lane == proposalLaneZeroGas {
			priorityBytes += proposalTxSize(item.txBytes)
		}
	}
	if priorityBytes > priorityMaxBytes {
		return fmt.Errorf("oracle and zero-gas lanes use %d bytes, more than %d",
			priorityBytes, priorityMaxBytes)
	}
	return nil
}

// orderOracleLane orders the oracle lane so that skipping one oracle call
// affects as few others as possible. Oracle calls that no promoted transaction
// must precede come first. Each other call follows directly after the
// transactions that must precede it. One signer's transactions keep their
// relative order.
func orderOracleLane(lane []proposalTx) []proposalTx {
	ordered := make([]proposalTx, 0, len(lane))
	var rest []proposalTx
	blocked := make(map[string]bool)
	for _, item := range lane {
		if item.oracleCall && !blocked[item.signers[0]] {
			ordered = append(ordered, item)
			continue
		}
		rest = append(rest, item)
		for _, signer := range item.signers {
			blocked[signer] = true
		}
	}

	// Every promoted transaction precedes the oracle call that promoted it, so
	// this loop places all of rest.
	placed := make([]bool, len(rest))
	for i, call := range rest {
		if !call.oracleCall {
			continue
		}
		var waiting []proposalTx
		var index []int
		for j := range i {
			if !placed[j] {
				waiting = append(waiting, rest[j])
				index = append(index, j)
			}
		}
		for _, k := range oracleCallPredecessors(waiting, call) {
			ordered = append(ordered, waiting[k])
			placed[index[k]] = true
		}
		ordered = append(ordered, call)
		placed[i] = true
	}
	return ordered
}

// oracleCallPredecessors returns the ascending indexes of the txs that share a
// signer with call, directly or through a chain of later txs. These are the
// transactions that call justifies ahead of it.
func oracleCallPredecessors(txs []proposalTx, call proposalTx) (indexes []int) {
	if len(txs) == 0 {
		return nil
	}
	signers := make(map[string]bool)
	for _, signer := range call.signers {
		signers[signer] = true
	}
	for i := len(txs) - 1; i >= 0; i-- {
		if !slices.ContainsFunc(txs[i].signers, func(s string) bool { return signers[s] }) {
			continue
		}
		indexes = append(indexes, i)
		for _, signer := range txs[i].signers {
			signers[signer] = true
		}
	}
	slices.Reverse(indexes)
	return indexes
}
