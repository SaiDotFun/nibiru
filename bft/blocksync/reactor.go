package blocksync

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/crypto"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	bcproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/blocksync"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	// BlocksyncChannel is a channel for blocks and status updates (`BlockStore` height)
	BlocksyncChannel = byte(0x40)

	trySyncIntervalMS = 10

	// stop syncing when last block's time is
	// within this much of the system time.
	// stopSyncingDurationMinutes = 10

	// ask for best height every 10s
	statusUpdateIntervalSeconds = 10
	// check if we should switch to consensus reactor
	switchToConsensusIntervalSeconds = 1

	// defaultNoBlockTimeout is how long blocksync waits without syncing a
	// block before it switches to consensus.
	defaultNoBlockTimeout = 30 * time.Second
)

type consensusReactor interface {
	// for when we switch from blocksync reactor and block sync to
	// the consensus machine
	SwitchToConsensus(state sm.State, skipWAL bool)
}

type peerError struct {
	err        error
	peerID     p2p.ID
	connection *sentBlockRequests
}

func (e peerError) Error() string {
	return fmt.Sprintf("error with peer %v: %s", e.peerID, e.err.Error())
}

// Reactor implements MsgBytesFilter
var _ p2p.MsgBytesFilter = (*Reactor)(nil)

// Reactor handles long-term catchup syncing.
type Reactor struct {
	p2p.BaseReactor

	// immutable
	initialState sm.State

	blockExec     *sm.BlockExecutor
	store         sm.BlockStore
	pool          *BlockPool
	blockSync     atomic.Bool // enabled at start or via SwitchToBlockSync
	localAddr     crypto.Address
	poolRoutineWg sync.WaitGroup

	requestsCh <-chan BlockRequest
	errorsCh   <-chan peerError

	switchToConsensusMs int

	metrics *Metrics
}

// NewReactor returns new reactor instance.
func NewReactor(state sm.State, blockExec *sm.BlockExecutor, store *store.BlockStore,
	blockSync bool, metrics *Metrics, offlineStateSyncHeight int64,
) *Reactor {
	return NewReactorWithAddr(state, blockExec, store, blockSync, nil, metrics, offlineStateSyncHeight)
}

// Function added to keep existing API.
func NewReactorWithAddr(state sm.State, blockExec *sm.BlockExecutor, store *store.BlockStore,
	blockSync bool, localAddr crypto.Address, metrics *Metrics, offlineStateSyncHeight int64,
) *Reactor {

	storeHeight := store.Height()
	if storeHeight == 0 {
		// If state sync was performed offline and the stores were bootstrapped to height H
		// the state store's lastHeight will be H while blockstore's Height and Base are still 0
		// 1. This scenario should not lead to a panic in this case, which is indicated by
		// having a OfflineStateSyncHeight > 0
		// 2. We need to instruct the blocksync reactor to start fetching blocks from H+1
		// instead of 0.
		storeHeight = offlineStateSyncHeight
	}
	if state.LastBlockHeight != storeHeight {
		panic(fmt.Sprintf("state (%v) and store (%v) height mismatch, stores were left in an inconsistent state", state.LastBlockHeight,
			storeHeight))
	}

	// It's okay to block since sendRequest is called from a separate goroutine
	// (bpRequester#requestRoutine; 1 per each peer).
	requestsCh := make(chan BlockRequest)

	const capacity = 1000                      // must be bigger than peers count
	errorsCh := make(chan peerError, capacity) // so we don't block in #Receive#pool.AddBlock

	startHeight := storeHeight + 1
	if startHeight == 1 {
		startHeight = state.InitialHeight
	}
	pool := NewBlockPool(startHeight, requestsCh, errorsCh, defaultNoBlockTimeout)

	bcR := &Reactor{
		initialState: state,
		blockExec:    blockExec,
		store:        store,
		pool:         pool,
		localAddr:    localAddr,
		requestsCh:   requestsCh,
		errorsCh:     errorsCh,
		metrics:      metrics,
	}
	bcR.blockSync.Store(blockSync)
	bcR.BaseReactor = *p2p.NewBaseReactor("Reactor", bcR)
	return bcR
}

// SetLogger implements service.Service by setting the logger on reactor and pool.
func (bcR *Reactor) SetLogger(l log.Logger) {
	bcR.Logger = l
	bcR.pool.Logger = l
}

// OnStart implements service.Service.
func (bcR *Reactor) OnStart() error {
	if bcR.blockSync.Load() {
		err := bcR.pool.Start()
		if err != nil {
			return err
		}
		bcR.poolRoutineWg.Add(1)
		go func() {
			defer bcR.poolRoutineWg.Done()
			bcR.poolRoutine(false)
		}()
	}
	return nil
}

// SwitchToBlockSync is called by the state sync reactor when switching to block sync.
func (bcR *Reactor) SwitchToBlockSync(state sm.State) error {
	bcR.blockSync.Store(true)
	bcR.initialState = state

	bcR.pool.mtx.Lock()
	bcR.pool.height = state.LastBlockHeight + 1
	// The pool starts at the state sync height, not at the height the reactor
	// was built with. Otherwise IsCaughtUp sees pool.height > startHeight
	// before any block is synced and lets the sync tracker end blocksync.
	bcR.pool.startHeight = bcR.pool.height
	bcR.pool.updateMaxPeerHeight()
	bcR.pool.mtx.Unlock()

	err := bcR.pool.Start()
	if err != nil {
		return err
	}
	bcR.poolRoutineWg.Add(1)
	go func() {
		defer bcR.poolRoutineWg.Done()
		bcR.poolRoutine(true)
	}()
	return nil
}

// OnStop implements service.Service.
func (bcR *Reactor) OnStop() {
	if bcR.blockSync.Load() {
		if err := bcR.pool.Stop(); err != nil {
			bcR.Logger.Error("Error stopping pool", "err", err)
		}
		bcR.poolRoutineWg.Wait()
	}
}

// GetChannels implements Reactor
func (bcR *Reactor) GetChannels() []*p2p.ChannelDescriptor {
	return []*p2p.ChannelDescriptor{
		{
			ID:                  BlocksyncChannel,
			Priority:            5,
			SendQueueCapacity:   1000,
			RecvBufferCapacity:  50 * 4096,
			RecvMessageCapacity: MaxMsgSize,
			MessageType:         &bcproto.Message{},
		},
	}
}

// InitPeer initializes the request history for this connection.
func (bcR *Reactor) InitPeer(peer p2p.Peer) p2p.Peer {
	peer.Set(sentBlockRequestsKey, &sentBlockRequests{})
	return peer
}

// AddPeer implements Reactor by sending our state to peer.
func (bcR *Reactor) AddPeer(peer p2p.Peer) {
	peer.Send(p2p.Envelope{
		ChannelID: BlocksyncChannel,
		Message: &bcproto.StatusResponse{
			Base:   bcR.store.Base(),
			Height: bcR.store.Height(),
		},
	})
	// it's OK if send fails. will try later in poolRoutine

	// peer is added to the pool once we receive the first
	// bcStatusResponseMessage from the peer and call pool.SetPeerRange
}

// RemovePeer implements Reactor by removing peer from the pool.
func (bcR *Reactor) RemovePeer(peer p2p.Peer, _ interface{}) {
	requests := sentRequestsFor(peer)
	peer.Set(sentBlockRequestsKey, nil)
	if requests != nil {
		bcR.pool.removePeerConnection(peer.ID(), requests)
	}
}

// respondToPeer loads a block and sends it to the requesting peer,
// if we have it. Otherwise, we'll respond saying we don't have it.
func (bcR *Reactor) respondToPeer(msg *bcproto.BlockRequest, src p2p.Peer) (queued bool) {
	block := bcR.store.LoadBlock(msg.Height)
	if block == nil {
		bcR.Logger.Info("Peer asking for a block we don't have", "src", src, "height", msg.Height)
		return src.TrySend(p2p.Envelope{
			ChannelID: BlocksyncChannel,
			Message:   &bcproto.NoBlockResponse{Height: msg.Height},
		})
	}

	state, err := bcR.blockExec.Store().Load()
	if err != nil {
		bcR.Logger.Error("loading state", "err", err)
		return false
	}
	var extCommit *types.ExtendedCommit
	if state.ConsensusParams.ABCI.VoteExtensionsEnabled(msg.Height) {
		extCommit = bcR.store.LoadBlockExtendedCommit(msg.Height)
		if extCommit == nil {
			bcR.Logger.Error("found block in store with no extended commit", "block", block)
			return false
		}
	}

	bl, err := block.ToProto()
	if err != nil {
		bcR.Logger.Error("could not convert msg to protobuf", "err", err)
		return false
	}

	return src.TrySend(p2p.Envelope{
		ChannelID: BlocksyncChannel,
		Message: &bcproto.BlockResponse{
			Block:     bl,
			ExtCommit: extCommit.ToProto(),
		},
	})
}

// FilterMsgBytes implements p2p.MsgBytesFilter and rejects messages from
// unexpected peers before unmarshalling the request.
func (bcR *Reactor) FilterMsgBytes(chID byte, src p2p.Peer, msgBytes []byte) error {
	return bcR.filterMsgBytesAt(chID, src, msgBytes, time.Now())
}

func (bcR *Reactor) filterMsgBytesAt(chID byte, src p2p.Peer, msgBytes []byte, now time.Time) error {
	// do not check invalid messages, will fail unmarshalling
	if chID != BlocksyncChannel || len(msgBytes) == 0 {
		return nil
	}

	// unmarshal into custom stub struct that will do no allocations so we can
	// quickly and cheaply check the validity of BlockResponse message
	var stub bcproto.SigCountMessage
	if err := stub.Unmarshal(msgBytes); err != nil {
		return fmt.Errorf("malformed blocksync message from peer %s: %w", src.ID(), err)
	}
	if stub.BlockResponse == nil {
		// Not a BlockResponse oneof case, no extra validation to do in this
		// case
		return nil
	}

	// Never ran blocksync on this node — any BlockResponse is unsolicited.
	if !bcR.blockSync.Load() {
		return errors.New("unsolicited BlockResponse: blocksync not active")
	}
	// Pool has stopped (switched to consensus). Requests we sent before the
	// transition are still in flight; the peers are honest and must not be
	// disconnected for answering our own requests. Still enforce the sig-count
	// guard below, since any connected peer can reach this path now.
	if !bcR.pool.IsRunning() {
		return validateMaxVotes(stub.BlockResponse)
	}

	height := stub.BlockResponse.GetBlock().GetHeader().GetHeight()
	retired, pending := bcR.pool.responseRequestStatus(src.ID(), height)
	if !retired && !pending {
		return fmt.Errorf("unsolicited BlockResponse from peer %s", src.ID())
	}

	// validate the commit count in the response
	if err := validateMaxVotes(stub.BlockResponse); err != nil {
		return fmt.Errorf("validating max votes in BlockResponse from peer %s: %w", src.ID(), err)
	}

	// A requester can retire before delivery, even if it was live here.
	admitted := sentRequestsFor(src).admit(height, now)
	if retired && !admitted {
		return fmt.Errorf("unsolicited BlockResponse from peer %s", src.ID())
	}

	return nil
}

// validateMaxVotes validates that the number of commit signatures and extended
// commit signatures are both less than the MaxVotesCount, returns an error if
// not.
func validateMaxVotes(br *bcproto.SigCountBlockResponse) error {
	commitSigs, extSigs := 0, 0
	if br != nil {
		if br.Block != nil && br.Block.LastCommit != nil {
			commitSigs = len(br.Block.LastCommit.Signatures)
		}
		if br.ExtCommit != nil {
			extSigs = len(br.ExtCommit.ExtendedSignatures)
		}
	}

	if commitSigs > types.MaxVotesCount {
		return fmt.Errorf("too many commit signatures: %d (max %d)", commitSigs, types.MaxVotesCount)
	}
	if extSigs > types.MaxVotesCount {
		return fmt.Errorf("too many extended commit signatures: %d (max %d)", extSigs, types.MaxVotesCount)
	}

	return nil
}

// Receive implements Reactor by handling 4 types of messages (look below).
func (bcR *Reactor) Receive(e p2p.Envelope) {
	bcR.receiveEnvelopeAt(e, time.Now())
}

func (bcR *Reactor) receiveEnvelopeAt(e p2p.Envelope, now time.Time) {
	requests := sentRequestsFor(e.Src)
	admittedHeight := requests.takeAdmission()
	if err := ValidateMsg(e.Message); err != nil {
		bcR.Logger.Error("Peer sent us invalid msg", "peer", e.Src, "msg", e.Message, "err", err)
		bcR.Switch.StopPeerForError(e.Src, err)
		return
	}

	bcR.Logger.Debug("Receive", "e.Src", e.Src, "chID", e.ChannelID, "msg", e.Message)

	switch msg := e.Message.(type) {
	case *bcproto.BlockRequest:
		bcR.respondToPeer(msg, e.Src)
	case *bcproto.BlockResponse:
		if requests == nil {
			return
		}
		block, err := types.BlockFromProto(msg.Block)
		if err != nil {
			bcR.Logger.Error("Peer sent us invalid block", "peer", e.Src, "err", err)
			bcR.Switch.StopPeerForError(e.Src, err)
			return
		}
		var extCommit *types.ExtendedCommit
		if msg.ExtCommit != nil {
			extCommit, err = types.ExtendedCommitFromProto(msg.ExtCommit)
			if err != nil {
				bcR.Logger.Error("Failed to convert extended commit from proto", "peer", e.Src, "err", err)
				bcR.Switch.StopPeerForError(e.Src, err)
				return
			}
		}
		requested := admittedHeight == block.Height || requests.take(block.Height, now)
		if err := bcR.pool.addBlock(e.Src.ID(), block, extCommit, msg.Block.Size(), requests, requested); err != nil {
			bcR.Logger.Error("Failed to add block", "peer", e.Src, "err", err)
		}
	case *bcproto.StatusRequest:
		// Send peer our state.
		e.Src.TrySend(p2p.Envelope{
			ChannelID: BlocksyncChannel,
			Message: &bcproto.StatusResponse{
				Height: bcR.store.Height(),
				Base:   bcR.store.Base(),
			},
		})
	case *bcproto.StatusResponse:
		// Got a peer status. Unverified.
		bcR.pool.setPeerRange(e.Src.ID(), msg.Base, msg.Height, e.Src)
	case *bcproto.NoBlockResponse:
		requests.take(msg.Height, now)
		bcR.Logger.Debug("Peer does not have requested block", "peer", e.Src, "height", msg.Height)
		if requests != nil {
			bcR.pool.redoRequestFrom(msg.Height, e.Src.ID(), requests)
		}
	default:
		bcR.Logger.Error(fmt.Sprintf("Unknown message type %v", reflect.TypeOf(msg)))
	}
}

func (bcR *Reactor) localNodeBlocksTheChain(state sm.State) bool {
	_, val := state.Validators.GetByAddress(bcR.localAddr)
	if val == nil {
		return false
	}
	total := state.Validators.TotalVotingPower()
	return val.VotingPower >= total/3
}

// Handle messages from the poolReactor telling the reactor what to do.
// NOTE: Don't sleep in the FOR_LOOP or otherwise slow it down!
func (r *Reactor) poolRoutine(stateSynced bool) {
	r.metrics.Syncing.Set(1)
	defer r.metrics.Syncing.Set(0)

	trySyncTicker := time.NewTicker(trySyncIntervalMS * time.Millisecond)
	defer trySyncTicker.Stop()

	statusUpdateTicker := time.NewTicker(statusUpdateIntervalSeconds * time.Second)
	defer statusUpdateTicker.Stop()

	if r.switchToConsensusMs == 0 {
		r.switchToConsensusMs = switchToConsensusIntervalSeconds * 1000
	}
	switchToConsensusTicker := time.NewTicker(time.Duration(r.switchToConsensusMs) * time.Millisecond)
	defer switchToConsensusTicker.Stop()

	blocksSynced := uint64(0)
	var nextVerifiedBlock *types.Block

	chainID := r.initialState.ChainID
	state := r.initialState

	lastHundred := time.Now()
	lastRate := 0.0

	didProcessCh := make(chan struct{}, 1)

	initialCommitHasExtensions := (r.initialState.LastBlockHeight > 0 && r.store.LoadBlockExtendedCommit(r.initialState.LastBlockHeight) != nil)

	go func() {
		defer func() {
			for _, peer := range r.Switch.Peers().List() {
				sentRequestsFor(peer).clear()
			}
		}()
		for {
			select {
			case <-r.Quit():
				return
			case <-r.pool.Quit():
				return
			case request := <-r.requestsCh:
				peer := r.Switch.Peers().Get(request.PeerID)
				if peer == nil {
					continue
				}
				requests := sentRequestsFor(peer)
				if requests == nil || requests != request.connection {
					continue
				}
				queued := requests.send(peer, request.Height)
				if !queued {
					r.Logger.Debug("Send queue is full, drop block request", "peer", peer.ID(), "height", request.Height)
				}
			case err := <-r.errorsCh:
				peer := r.Switch.Peers().Get(err.peerID)
				if peer != nil && err.connection == sentRequestsFor(peer) {
					r.Switch.StopPeerForError(peer, err)
				}

			case <-statusUpdateTicker.C:
				// ask for status updates
				go r.BroadcastStatusRequest()

			}
		}
	}()

FOR_LOOP:
	for {
		select {
		case <-switchToConsensusTicker.C:
			height, numPending, lenRequesters := r.pool.GetStatus()
			outbound, inbound, _ := r.Switch.NumPeers()
			r.Logger.Debug("Consensus ticker", "numPending", numPending, "total", lenRequesters,
				"outbound", outbound, "inbound", inbound, "lastHeight", state.LastBlockHeight)

			// The "if" statement below is a bit confusing, so here is a breakdown
			// of its logic and purpose:
			//
			// If we are at genesis (no block in the chain), we don't need VoteExtensions
			// because the first block's LastCommit is empty anyway.
			//
			// If VoteExtensions were disabled for the previous height then we don't need
			// VoteExtensions.
			//
			// If we have sync'd at least one block, then we are guaranteed to have extensions
			// if we need them by the logic inside loop FOR_LOOP: it requires that the blocks
			// it fetches have extensions if extensions were enabled during the height.
			//
			// If we already had extensions for the initial height (e.g. we are recovering),
			// then we are guaranteed to have extensions for the last block (if required) even
			// if we did not blocksync any block.
			//
			missingExtension := true
			if state.LastBlockHeight == 0 ||
				!state.ConsensusParams.ABCI.VoteExtensionsEnabled(state.LastBlockHeight) ||
				blocksSynced > 0 ||
				initialCommitHasExtensions {
				missingExtension = false
			}

			// If require extensions, but since we don't have them yet, then we cannot switch to consensus yet.
			if missingExtension {
				r.Logger.Info(
					"no extended commit yet",
					"height", height,
					"last_block_height", state.LastBlockHeight,
					"initial_height", state.InitialHeight,
					"max_peer_height", r.pool.MaxPeerHeight(),
				)
				continue FOR_LOOP
			}
			if r.pool.IsCaughtUp() || r.localNodeBlocksTheChain(state) {
				r.Logger.Info("Time to switch to consensus reactor!", "height", height)
				if err := r.pool.Stop(); err != nil {
					r.Logger.Error("Error stopping pool", "err", err)
				}
				conR, ok := r.Switch.Reactor("CONSENSUS").(consensusReactor)
				if ok {
					conR.SwitchToConsensus(state, blocksSynced > 0 || stateSynced)
				}
				// else {
				// should only happen during testing
				// }

				break FOR_LOOP
			}

		case <-trySyncTicker.C: // chan time
			select {
			case didProcessCh <- struct{}{}:
			default:
			}

		case <-didProcessCh:
			// NOTE: It is a subtle mistake to process more than a single block
			// at a time (e.g. 10) here, because we only TrySend 1 request per
			// loop.  The ratio mismatch can result in starving of blocks, a
			// sudden burst of requests and responses, and repeat.
			// Consequently, it is better to split these routines rather than
			// coupling them as it's written here.  TODO uncouple from request
			// routine.

			// See if there are any blocks to sync.
			first, second, extCommit := r.pool.PeekTwoBlocks()
			if first == nil || second == nil {
				// we need to have fetched two consecutive blocks in order to
				// perform blocksync verification
				continue FOR_LOOP
			}
			// Some sanity checks on heights
			if state.LastBlockHeight > 0 && state.LastBlockHeight+1 != first.Height {
				// Panicking because the block pool's height  MUST keep consistent with the state; the block pool is totally under our control
				panic(fmt.Errorf("peeked first block has unexpected height; expected %d, got %d", state.LastBlockHeight+1, first.Height))
			}
			if first.Height+1 != second.Height {
				// Panicking because this is an obvious bug in the block pool, which is totally under our control
				panic(fmt.Errorf("heights of first and second block are not consecutive; expected %d, got %d", state.LastBlockHeight, first.Height))
			}

			// Before priming didProcessCh for another check on the next
			// iteration, break the loop if the BlockPool or the Reactor itself
			// has quit. This avoids case ambiguity of the outer select when two
			// channels are ready.
			if !r.IsRunning() || !r.pool.IsRunning() {
				break FOR_LOOP
			}
			// Try again quickly next loop.
			didProcessCh <- struct{}{}

			firstParts, err := first.MakePartSet(types.BlockPartSizeBytes)
			if err != nil {
				r.Logger.Error("failed to make ",
					"height", first.Height,
					"err", err.Error())
				break FOR_LOOP
			}
			firstPartSetHeader := firstParts.Header()
			firstID := types.BlockID{Hash: first.Hash(), PartSetHeader: firstPartSetHeader}

			// vote extension validations
			presentExtCommit := extCommit != nil
			extensionsEnabled := state.ConsensusParams.ABCI.VoteExtensionsEnabled(first.Height)
			if presentExtCommit != extensionsEnabled {
				err = fmt.Errorf("non-nil extended commit must be received iff vote extensions are enabled for its height "+
					"(height %d, non-nil extended commit %t, extensions enabled %t)",
					first.Height, presentExtCommit, extensionsEnabled,
				)
				r.handleValidationFailure(first, second, err)
				continue FOR_LOOP
			}

			// Fully verify second.LastCommit to ensure all signatures are valid.
			err = state.Validators.VerifyCommit(chainID, firstID, first.Height, second.LastCommit)
			if err != nil {
				r.handleValidationFailure(first, second, err)
				continue FOR_LOOP
			}

			// Fully verify extended commit if present
			if extensionsEnabled {
				// if vote extensions were required at this height, verify all
				// signatures in the extended commit since it is persisted to the store.
				if err = state.Validators.VerifyCommitExtended(chainID, firstID, first.Height, extCommit); err != nil {
					r.handleValidationFailure(first, second, err)
					continue FOR_LOOP
				}
			}

			// A retry can replace the next block after its LastCommit was verified.
			blockValidator := r.blockExec.ValidateBlock
			if first == nextVerifiedBlock {
				blockValidator = r.blockExec.ValidateBlockSkipLastCommit
			}

			if err = blockValidator(state, first); err != nil {
				r.handleValidationFailure(first, second, err)
				continue FOR_LOOP
			}

			// TODO: batch saves so we dont persist to disk every block
			if extensionsEnabled {
				r.store.SaveBlockWithExtendedCommit(first, firstParts, extCommit)
			} else {
				// We use LastCommit here instead of extCommit. extCommit is not
				// guaranteed to be populated by the peer if extensions are not enabled.
				// Currently, the peer should provide an extCommit even if the vote extension data are absent
				// but this may change so using second.LastCommit is safer.
				r.store.SaveBlock(first, firstParts, second.LastCommit)
			}

			// TODO: same thing for app - but we would need a way to
			// get the hash without persisting the state
			state, err = r.blockExec.ApplyVerifiedBlock(state, firstID, first)
			if sm.NeedsRestart(err, first.Height) {
				r.Logger.Error("Block sync stopped: the node must restart", "height", first.Height, "err", err)
				if err := r.pool.Stop(); err != nil {
					r.Logger.Error("Error stopping pool", "err", err)
				}
				break FOR_LOOP
			}
			if err != nil {
				// TODO This is bad, are we zombie?
				panic(fmt.Sprintf("Failed to process committed block (%d:%X): %v", first.Height, first.Hash(), err))
			}
			r.pool.PopRequest(first.Time)
			nextVerifiedBlock = second
			r.metrics.recordBlockMetrics(first)
			blocksSynced++

			if blocksSynced%100 == 0 {
				lastRate = 0.9*lastRate + 0.1*(100/time.Since(lastHundred).Seconds())
				r.Logger.Info("Block Sync Rate", "height", r.pool.height,
					"max_peer_height", r.pool.MaxPeerHeight(), "blocks/s", lastRate)
				lastHundred = time.Now()
			}

			continue FOR_LOOP

		case <-r.Quit():
			break FOR_LOOP
		case <-r.pool.Quit():
			break FOR_LOOP
		}
	}
}

func (r *Reactor) handleValidationFailure(blockA, blockB *types.Block, err error) {
	r.Logger.Error("Error in validation", "height", blockA.Height, "hash", blockA.Hash(), "err", err)

	err = ErrReactorValidation{Err: err}

	idA := r.pool.RemovePeerAndRedoAllPeerRequests(blockA.Height)
	if peerA := r.Switch.Peers().Get(idA); peerA != nil {
		// NOTE: we've already removed the peer's request, but we
		// still need to clean up the rest.
		r.Switch.StopPeerForError(peerA, err)
	}

	idB := r.pool.RemovePeerAndRedoAllPeerRequests(blockB.Height)
	if idA == idB {
		return
	}

	if peerB := r.Switch.Peers().Get(idB); peerB != nil {
		// NOTE: we've already removed the peer's request, but we
		// still need to clean up the rest.
		r.Switch.StopPeerForError(peerB, err)
	}
}

// BroadcastStatusRequest broadcasts `BlockStore` base and height.
func (bcR *Reactor) BroadcastStatusRequest() {
	bcR.Switch.Broadcast(p2p.Envelope{
		ChannelID: BlocksyncChannel,
		Message:   &bcproto.StatusRequest{},
	})
}
