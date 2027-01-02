package baseapp

import (
	"context"
	"errors"
	"fmt"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// abciServer adapts the SDK's in-process methods to the consensus transport.
type abciServer struct{ *BaseApp }

var _ abci.Application = abciServer{}

// ABCIServer returns the ABCI v2 transport interface.
func (app *BaseApp) ABCIServer() abci.Application { return abciServer{app} }

func (s abciServer) Info(_ context.Context, req *abci.RequestInfo) (*abci.ResponseInfo, error) {
	s.commitInfoMu.RLock()
	defer s.commitInfoMu.RUnlock()
	response := s.info()
	if !s.restoring {
		response.NextBlockCommitWait = s.committedNextBlockWait
	}
	return &response, nil
}

func (s abciServer) Query(ctx context.Context, req *abci.RequestQuery) (*abci.ResponseQuery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	response := s.query(ctx, *req)
	return &response, nil
}

func (s abciServer) CheckTx(_ context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	response := s.BaseApp.CheckTx(*req)
	return &response, nil
}

func (s abciServer) InitChain(_ context.Context, req *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	response := s.BaseApp.InitChain(*req)
	s.RefreshCommittedCommitWait()
	return &response, nil
}

func (s abciServer) PrepareProposal(_ context.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
	response := s.BaseApp.PrepareProposal(*req)
	return &response, nil
}

func (s abciServer) ProcessProposal(_ context.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
	response := s.BaseApp.ProcessProposal(*req)
	return &response, nil
}

func (abciServer) ExtendVote(context.Context, *abci.RequestExtendVote) (*abci.ResponseExtendVote, error) {
	return &abci.ResponseExtendVote{}, nil
}

func (abciServer) VerifyVoteExtension(context.Context, *abci.RequestVerifyVoteExtension) (*abci.ResponseVerifyVoteExtension, error) {
	return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_ACCEPT}, nil
}

func (s abciServer) Commit(context.Context, *abci.RequestCommit) (*abci.ResponseCommit, error) {
	response := s.BaseApp.Commit()
	return &abci.ResponseCommit{RetainHeight: response.RetainHeight}, nil
}

func (s abciServer) ListSnapshots(_ context.Context, req *abci.RequestListSnapshots) (*abci.ResponseListSnapshots, error) {
	response := s.BaseApp.ListSnapshots(*req)
	return &response, nil
}

func (s abciServer) OfferSnapshot(_ context.Context, req *abci.RequestOfferSnapshot) (*abci.ResponseOfferSnapshot, error) {
	response := s.BaseApp.OfferSnapshot(*req)
	return &response, nil
}

func (s abciServer) LoadSnapshotChunk(_ context.Context, req *abci.RequestLoadSnapshotChunk) (*abci.ResponseLoadSnapshotChunk, error) {
	response := s.BaseApp.LoadSnapshotChunk(*req)
	return &response, nil
}

func (s abciServer) ApplySnapshotChunk(_ context.Context, req *abci.RequestApplySnapshotChunk) (*abci.ResponseApplySnapshotChunk, error) {
	response := s.BaseApp.ApplySnapshotChunk(*req)
	return &response, nil
}

// FinalizeBlock executes the decided transactions in order. Using the SDK's
// block phases also preserves the order of file-stream notifications.
func (app *BaseApp) FinalizeBlock(_ context.Context, req *abci.RequestFinalizeBlock) (res *abci.ResponseFinalizeBlock, err error) {
	header := tmproto.Header{
		ChainID: app.chainID, Height: req.Height, Time: req.Time,
		AppHash: app.LastCommitID().Hash, NextValidatorsHash: req.NextValidatorsHash,
		ProposerAddress: req.ProposerAddress,
	}
	if decided := req.GetHeader(); decided != nil {
		if decided.Height != req.Height || !decided.Time.Equal(req.Time) {
			return nil, fmt.Errorf("finalize block request disagrees with its header at height %d", req.Height)
		}
		header = *decided
	}
	if err := app.validateHeight(sdk.RequestBeginBlock{Header: header}); err != nil {
		return nil, err
	}

	// Direct CheckTx and simulation can bypass the consensus mempool. Close
	// access to their shared state without waiting across ABCI calls.
	app.checkStateMu.Lock()
	if app.pendingABCICommit || app.restoring {
		app.checkStateMu.Unlock()
		return nil, fmt.Errorf("cannot finalize block at height %d while a commit is pending", req.Height)
	}
	app.pendingABCICommit = true
	app.checkStateMu.Unlock()

	_ = app.takeMachineFailure() // of a transaction check before this block
	defer func() {
		// Covers a panic and a failed read while hashing. Without a recorded
		// failure, a panic continues.
		if failure := app.takeMachineFailure(); failure != nil {
			_ = recover()
			res, err = nil, app.refuseBlock(req.Height, failure)
		}
	}()

	beginReq := sdk.RequestBeginBlock{
		Hash: req.Hash, Header: header, LastCommitInfo: req.DecidedLastCommit, ByzantineValidators: req.Misbehavior,
	}
	begin := app.beginBlock(beginReq)
	if err := app.listenBeginBlock(beginReq, begin); err != nil {
		var restart RestartError
		if !errors.As(err, &restart) {
			panic(err)
		}
		// Drop the block, so that it cannot be committed.
		app.checkStateMu.Lock()
		app.deliverState = nil
		app.pendingABCICommit = false
		app.checkStateMu.Unlock()
		return nil, err
	}
	results := make([]*abci.ExecTxResult, len(req.Txs))
	for i, tx := range req.Txs {
		result := app.DeliverTx(sdk.RequestDeliverTx{Tx: tx})
		results[i] = &result
	}
	end := app.EndBlock(sdk.RequestEndBlock{Height: req.Height})
	events := make([]abci.Event, 0, len(begin.Events)+len(end.Events))
	events = appendPhaseEvents(events, begin.Events, "BeginBlock")
	events = appendPhaseEvents(events, end.Events, "EndBlock")

	if failure := app.takeMachineFailure(); failure != nil {
		return nil, app.refuseBlock(req.Height, failure)
	}
	// Move the cached changes into the working tree before hashing. Commit
	// persists that tree and resets CheckTx state.
	app.deliverState.ms.Write()
	return &abci.ResponseFinalizeBlock{
		Events: events, TxResults: results, ValidatorUpdates: end.ValidatorUpdates,
		ConsensusParamUpdates: end.ConsensusParamUpdates, AppHash: app.cms.WorkingHash(),
		NextBlockCommitWait: app.nextBlockCommitWait(),
	}, nil
}

func appendPhaseEvents(events, phaseEvents []abci.Event, mode string) []abci.Event {
	for _, event := range phaseEvents {
		attributes := make([]abci.EventAttribute, len(event.Attributes)+1)
		copy(attributes, event.Attributes)
		attributes[len(event.Attributes)] = abci.EventAttribute{Key: "mode", Value: mode}
		event.Attributes = attributes
		events = append(events, event)
	}
	return events
}

// SetCommitWaitSource supplies the next block pacing value emitted by ABCI.
func (app *BaseApp) SetCommitWaitSource(source func() (time.Duration, bool), restore func()) {
	app.commitWaitSource = source
	app.restoreCommitWait = restore
}

func (app *BaseApp) nextBlockCommitWait() *abci.CommitWait {
	if app.commitWaitSource == nil {
		return nil
	}
	wait, ok := app.commitWaitSource()
	if !ok || wait < 0 {
		return nil
	}
	return &abci.CommitWait{Milliseconds: uint64(wait.Milliseconds())}
}

// RefreshCommittedCommitWait is called after loading committed App state.
func (app *BaseApp) RefreshCommittedCommitWait() {
	app.commitInfoMu.Lock()
	defer app.commitInfoMu.Unlock()
	app.committedNextBlockWait = app.nextBlockCommitWait()
}
