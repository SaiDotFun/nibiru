package snapshots

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"

	protoio "github.com/cosmos/gogoproto/io"
	"github.com/cosmos/gogoproto/proto"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
)

// Manager manages snapshot and restore operations for an app, making sure only a single
// long-running operation is in progress at any given time, and provides convenience methods
// mirroring the ABCI interface.
//
// Although the ABCI interface (and this manager) passes chunks as byte slices, the internal
// snapshot/restore APIs use IO streams (i.e. chan io.ReadCloser), for two reasons:
//
//  1. In the future, ABCI should support streaming. Consider e.g. InitChain during chain
//     upgrades, which currently passes the entire chain state as an in-memory byte slice.
//     https://github.com/tendermint/tendermint/issues/5184
//
//  2. io.ReadCloser streams automatically propagate IO errors, and can pass arbitrary
//     errors via io.Pipe.CloseWithError().
type Manager struct {
	extensions map[string]types.ExtensionSnapshotter
	// store is the snapshot store where all completed snapshots are persisted.
	store *Store
	opts  types.SnapshotOptions
	// multistore is the store from which snapshots are taken.
	multistore types.Snapshotter
	logger     log.Logger

	mtx               sync.Mutex
	operation         operation
	chRestore         chan<- uint32
	chRestoreDone     <-chan restoreDone
	restoreSnapshot   *types.Snapshot
	restoreChunkIndex uint32

	closed     bool           // set by Close, guarded by mtx
	stop       chan struct{}  // closed by Close
	background sync.WaitGroup // running SnapshotIfApplicable calls
}

// operation represents a Manager operation. Only one operation can be in progress at a time.
type operation string

// restoreDone represents the result of a restore operation.
type restoreDone struct {
	complete bool  // if true, restore completed successfully (not prematurely)
	err      error // if non-nil, restore errored
}

const (
	opNone     operation = ""
	opSnapshot operation = "snapshot"
	opPrune    operation = "prune"
	opRestore  operation = "restore"

	chunkBufferSize   = 4
	chunkIDBufferSize = 1024

	snapshotMaxItemSize = int(64e6) // SDK has no key/value size limit, so we set an arbitrary limit
)

var errClosed = errors.New("snapshot manager is closed")

// stoppableWriter fails every write after stop is closed.
type stoppableWriter struct {
	protoio.Writer
	stop <-chan struct{}
}

func (w stoppableWriter) WriteMsg(msg proto.Message) error {
	select {
	case <-w.stop:
		return errClosed
	default:
		return w.Writer.WriteMsg(msg)
	}
}

var ErrOptsZeroSnapshotInterval = errors.New("snaphot-interval must not be 0")

// NewManager creates a new manager.
func NewManager(store *Store, opts types.SnapshotOptions, multistore types.Snapshotter, extensions map[string]types.ExtensionSnapshotter, logger log.Logger) *Manager {
	if extensions == nil {
		extensions = map[string]types.ExtensionSnapshotter{}
	}
	return &Manager{
		store:      store,
		opts:       opts,
		multistore: multistore,
		extensions: extensions,
		logger:     logger,
		stop:       make(chan struct{}),
	}
}

// Close cancels a snapshot started by SnapshotIfApplicable and waits for it, so
// that the caller can close the database. It lets no later one start. It does
// not wait for a restore.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mtx.Lock()
	if !m.closed {
		m.closed = true
		close(m.stop)
	}
	m.mtx.Unlock()
	m.background.Wait()
}

// RegisterExtensions register extension snapshotters to manager
func (m *Manager) RegisterExtensions(extensions ...types.ExtensionSnapshotter) error {
	if m.extensions == nil {
		m.extensions = make(map[string]types.ExtensionSnapshotter, len(extensions))
	}
	for _, extension := range extensions {
		name := extension.SnapshotName()
		if _, ok := m.extensions[name]; ok {
			return fmt.Errorf("duplicated snapshotter name: %s", name)
		}
		if !IsFormatSupported(extension, extension.SnapshotFormat()) {
			return fmt.Errorf("snapshotter don't support it's own snapshot format: %s %d", name, extension.SnapshotFormat())
		}
		m.extensions[name] = extension
	}
	return nil
}

// begin starts an operation, or errors if one is in progress. It manages the mutex itself.
func (m *Manager) begin(op operation) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	return m.beginLocked(op)
}

// beginLocked begins an operation while already holding the mutex.
func (m *Manager) beginLocked(op operation) error {
	if op == opNone {
		return sdkerrors.Wrap(sdkerrors.ErrLogic, "can't begin a none operation")
	}
	if m.operation != opNone {
		return sdkerrors.Wrapf(sdkerrors.ErrConflict, "a %v operation is in progress", m.operation)
	}
	m.operation = op
	return nil
}

// end ends the current operation.
func (m *Manager) end() {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	m.endLocked()
}

// endLocked ends the current operation while already holding the mutex.
func (m *Manager) endLocked() {
	m.operation = opNone
	if m.chRestore != nil {
		close(m.chRestore)
		m.chRestore = nil
	}
	m.chRestoreDone = nil
	m.restoreSnapshot = nil
	m.restoreChunkIndex = 0
}

// GetInterval returns snapshot interval represented in heights.
func (m *Manager) GetInterval() uint64 {
	return m.opts.Interval
}

// GetKeepRecent returns snapshot keep-recent represented in heights.
func (m *Manager) GetKeepRecent() uint32 {
	return m.opts.KeepRecent
}

// GetSnapshotBlockRetentionHeights returns the number of heights needed
// for block retention. Blocks since the oldest available snapshot must be
// available for state sync nodes to catch up (oldest because a node may be
// restoring an old snapshot while a new snapshot was taken).
func (m *Manager) GetSnapshotBlockRetentionHeights() int64 {
	return int64(m.opts.Interval * uint64(m.opts.KeepRecent))
}

// Create creates a snapshot and returns its metadata.
func (m *Manager) Create(height uint64) (*types.Snapshot, error) {
	if m == nil {
		return nil, sdkerrors.Wrap(sdkerrors.ErrLogic, "no snapshot store configured")
	}

	defer m.multistore.PruneSnapshotHeight(int64(height))

	err := m.begin(opSnapshot)
	if err != nil {
		return nil, err
	}
	defer m.end()

	latest, err := m.store.GetLatest()
	if err != nil {
		return nil, sdkerrors.Wrap(err, "failed to examine latest snapshot")
	}
	if latest != nil && latest.Height >= height {
		return nil, sdkerrors.Wrapf(sdkerrors.ErrConflict,
			"a more recent snapshot already exists at height %v", latest.Height)
	}

	// Spawn goroutine to generate snapshot chunks and pass their io.ReadClosers through a channel
	ch := make(chan io.ReadCloser)
	go m.createSnapshot(height, ch)

	return m.store.Save(height, m.format(), ch)
}

// createSnapshot do the heavy work of snapshotting after the validations of request are done
// the produced chunks are written to the channel.
func (m *Manager) createSnapshot(height uint64, ch chan<- io.ReadCloser) {
	streamWriter := NewStreamWriter(ch)
	if streamWriter == nil {
		return
	}
	defer func() {
		if err := streamWriter.Close(); err != nil {
			streamWriter.CloseWithError(err)
		}
	}()

	writer := stoppableWriter{Writer: streamWriter, stop: m.stop}
	if err := m.multistore.Snapshot(height, writer); err != nil {
		streamWriter.CloseWithError(err)
		return
	}
	for _, name := range m.sortedExtensionNames() {
		extension := m.extensions[name]
		// write extension metadata
		err := writer.WriteMsg(&types.SnapshotItem{
			Item: &types.SnapshotItem_Extension{
				Extension: &types.SnapshotExtensionMeta{
					Name:   name,
					Format: extension.SnapshotFormat(),
				},
			},
		})
		if err != nil {
			streamWriter.CloseWithError(err)
			return
		}
		payloadWriter := func(payload []byte) error {
			return types.WriteExtensionPayload(writer, payload)
		}
		if err := extension.SnapshotExtension(height, payloadWriter); err != nil {
			streamWriter.CloseWithError(err)
			return
		}
	}
}

// format returns the snapshot format of the multistore.
func (m *Manager) format() uint32 {
	if store, ok := m.multistore.(types.VerifiedSnapshotter); ok {
		return store.SnapshotFormat()
	}
	return types.CurrentFormat
}

// List lists snapshots, mirroring ABCI ListSnapshots. It can be concurrent with other operations.
func (m *Manager) List() ([]*types.Snapshot, error) {
	return m.store.List()
}

// LoadChunk loads a chunk into a byte slice, mirroring ABCI LoadChunk. It can be called
// concurrently with other operations. If the chunk does not exist, nil is returned.
func (m *Manager) LoadChunk(height uint64, format uint32, chunk uint32) ([]byte, error) {
	reader, err := m.store.LoadChunk(height, format, chunk)
	if err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, nil
	}
	defer reader.Close()

	return io.ReadAll(reader)
}

// Prune prunes snapshots, if no other operations are in progress.
func (m *Manager) Prune(retain uint32) (uint64, error) {
	err := m.begin(opPrune)
	if err != nil {
		return 0, err
	}
	defer m.end()
	return m.store.Prune(retain)
}

// Restore begins an async snapshot restoration, mirroring ABCI OfferSnapshot. Chunks must be fed
// via RestoreChunk() until the restore is complete or a chunk fails. It fails for a
// VerifiedSnapshotter, which needs RestoreWithAppHash.
func (m *Manager) Restore(snapshot types.Snapshot) error {
	return m.RestoreWithAppHash(snapshot, nil)
}

// RestoreWithAppHash is Restore with the trusted app hash for the snapshot's height, which
// ABCI OfferSnapshot receives from the light client. Only a VerifiedSnapshotter checks it.
func (m *Manager) RestoreWithAppHash(snapshot types.Snapshot, appHash []byte) error {
	if snapshot.Chunks == 0 {
		return sdkerrors.Wrap(types.ErrInvalidMetadata, "no chunks")
	}
	if uint32(len(snapshot.Metadata.ChunkHashes)) != snapshot.Chunks {
		return sdkerrors.Wrapf(types.ErrInvalidMetadata, "snapshot has %v chunk hashes, but %v chunks",
			uint32(len(snapshot.Metadata.ChunkHashes)),
			snapshot.Chunks)
	}
	m.mtx.Lock()
	defer m.mtx.Unlock()

	// check multistore supported format preemptive
	if snapshot.Format != m.format() {
		return sdkerrors.Wrapf(types.ErrUnknownFormat, "snapshot format %v", snapshot.Format)
	}
	if snapshot.Height == 0 {
		return sdkerrors.Wrap(sdkerrors.ErrLogic, "cannot restore snapshot at height 0")
	}
	if snapshot.Height > uint64(math.MaxInt64) {
		return sdkerrors.Wrapf(types.ErrInvalidMetadata,
			"snapshot height %v cannot exceed %v", snapshot.Height, int64(math.MaxInt64))
	}

	if err := m.checkAppHash(appHash); err != nil {
		return err
	}

	m.abandonRestoreLocked()
	err := m.beginLocked(opRestore)
	if err != nil {
		return err
	}

	if err := m.store.deleteUnlisted(); err != nil {
		m.logger.Error("failed to delete the chunks of an earlier restore", "err", err)
	}

	// Start an asynchronous snapshot restoration, passing chunks and completion status via channels.
	chChunkIDs := make(chan uint32, chunkIDBufferSize)
	chDone := make(chan restoreDone, 1)

	dir := m.store.pathSnapshot(snapshot.Height, snapshot.Format)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		m.endLocked()
		return sdkerrors.Wrapf(err, "failed to create snapshot directory %q", dir)
	}

	chChunks := m.loadChunkStream(snapshot.Height, snapshot.Format, chChunkIDs)

	go func() {
		err := m.doRestoreSnapshot(snapshot, appHash, chChunks)
		chDone <- restoreDone{
			complete: err == nil,
			err:      err,
		}
		close(chDone)
	}()

	m.chRestore = chChunkIDs
	m.chRestoreDone = chDone
	m.restoreSnapshot = &snapshot
	m.restoreChunkIndex = 0
	return nil
}

// abandonRestoreLocked ends a restore that still waits for chunks. State sync offers another
// snapshot without notice when it gives up on one, for example after a chunk timeout. Only a
// VerifiedSnapshotter can start over, because it installs nothing before the last chunk.
func (m *Manager) abandonRestoreLocked() {
	if _, ok := m.multistore.(types.VerifiedSnapshotter); !ok || m.operation != opRestore {
		return
	}
	close(m.chRestore)
	m.chRestore = nil
	done := <-m.chRestoreDone
	m.logger.Info("abandoned snapshot restore", "height", m.restoreSnapshot.Height, "err", done.err)
	m.endLocked()
}

// checkAppHash rejects a restore that a VerifiedSnapshotter could not verify.
func (m *Manager) checkAppHash(appHash []byte) error {
	if _, ok := m.multistore.(types.VerifiedSnapshotter); ok && len(appHash) == 0 {
		return sdkerrors.Wrap(sdkerrors.ErrLogic, "restore needs a trusted app hash")
	}
	return nil
}

func (m *Manager) loadChunkStream(height uint64, format uint32, chunkIDs <-chan uint32) <-chan io.ReadCloser {
	chunks := make(chan io.ReadCloser, chunkBufferSize)
	go func() {
		defer close(chunks)

		for chunkID := range chunkIDs {
			chunk, err := m.store.loadChunkFile(height, format, chunkID)
			if err != nil {
				m.logger.Error("load chunk file failed", "height", height, "format", format, "chunk", chunkID, "err", err)
				break
			}
			chunks <- chunk
		}
	}()

	return chunks
}

// doRestoreSnapshot do the heavy work of snapshot restoration after preliminary checks on request have passed.
func (m *Manager) doRestoreSnapshot(
	snapshot types.Snapshot, appHash []byte, chChunks <-chan io.ReadCloser,
) error {
	dir := m.store.pathSnapshot(snapshot.Height, snapshot.Format)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return sdkerrors.Wrapf(err, "failed to create snapshot directory %q", dir)
	}

	var nextItem types.SnapshotItem
	streamReader, err := NewStreamReader(chChunks)
	if err != nil {
		go DrainChunks(chChunks)
		return sdkerrors.Wrap(types.ErrInvalidSnapshot, err.Error())
	}
	// Close waits for the last chunk. Do not make the caller wait for it too, so
	// that an error is reported when the next chunk arrives.
	defer func() { go streamReader.Close() }()

	// payloadReader reads an extension payload for extension snapshotter, it returns `io.EOF` at extension boundaries.
	payloadReader := func() ([]byte, error) {
		nextItem.Reset()
		if err := streamReader.ReadMsg(&nextItem); err == io.EOF {
			return nil, err
		} else if err != nil {
			return nil, fmt.Errorf("%w: %w", types.ErrInvalidSnapshot, err)
		}
		payload := nextItem.GetExtensionPayload()
		if payload == nil {
			return nil, io.EOF
		}
		return payload.Payload, nil
	}

	// IAVL imports one store at a time and loads it before the extensions.
	// A restart must not expose that state until every extension succeeds.
	guard, guarded := m.multistore.(interface {
		BeginRestore() error
		FinishRestore() error
	})
	if guarded {
		if err := guard.BeginRestore(); err != nil {
			return err
		}
	}
	verified, isVerified := m.multistore.(types.VerifiedSnapshotter)
	if isVerified {
		staging := filepath.Join(m.store.dir, "restore")
		nextItem, err = verified.RestoreVerified(snapshot.Height, appHash, staging, streamReader)
	} else {
		nextItem, err = m.multistore.Restore(snapshot.Height, snapshot.Format, streamReader)
	}
	if err != nil {
		return sdkerrors.Wrap(err, "multistore restore")
	}

	// Only a VerifiedSnapshotter can start over with another snapshot.
	errContent := types.ErrInvalidSnapshot
	if !isVerified {
		errContent = sdkerrors.Wrap(sdkerrors.ErrLogic, "restart state sync with a fresh application database")
	}
	restored := make(map[string]bool, len(m.extensions))
	for nextItem.Item != nil {
		metadata := nextItem.GetExtension()
		if metadata == nil {
			return sdkerrors.Wrapf(errContent, "unknown snapshot item %T", nextItem.Item)
		}
		extension, ok := m.extensions[metadata.Name]
		if !ok {
			return sdkerrors.Wrapf(errContent, "unknown extension snapshotter %s", metadata.Name)
		}
		if restored[metadata.Name] {
			return sdkerrors.Wrapf(errContent, "duplicate extension %s", metadata.Name)
		}
		if !IsFormatSupported(extension, metadata.Format) {
			return sdkerrors.Wrapf(errContent, "unknown format %v for extension %s", metadata.Format, metadata.Name)
		}

		if err := extension.RestoreExtension(snapshot.Height, metadata.Format, payloadReader); err != nil {
			if !isVerified && errors.Is(err, types.ErrInvalidSnapshot) {
				return sdkerrors.Wrapf(errContent, "extension %s restore: %v", metadata.Name, err)
			}
			return sdkerrors.Wrapf(err, "extension %s restore", metadata.Name)
		}

		if nextItem.GetExtensionPayload() != nil {
			return sdkerrors.Wrapf(errContent, "extension %s left unread payloads", metadata.Name)
		}
		restored[metadata.Name] = true
	}
	for _, name := range m.sortedExtensionNames() {
		if !restored[name] {
			return sdkerrors.Wrapf(errContent, "missing extension %s", name)
		}
	}
	// The compressed stream can end while the offer still lists more chunks.
	if opened := streamReader.chunkReader.opened; opened != snapshot.Chunks {
		return sdkerrors.Wrapf(errContent, "stream ended after %d of %d chunks", opened, snapshot.Chunks)
	}
	if isVerified {
		return verified.FinishRestore()
	}
	if guarded {
		return guard.FinishRestore()
	}
	return nil
}

// RestoreChunk adds a chunk to an active snapshot restoration, mirroring ABCI ApplySnapshotChunk.
// Chunks must be given until the restore is complete, returning true, or a chunk errors.
func (m *Manager) RestoreChunk(chunk []byte) (bool, error) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if m.operation != opRestore {
		return false, sdkerrors.Wrap(sdkerrors.ErrLogic, "no restore operation in progress")
	}

	if int(m.restoreChunkIndex) >= len(m.restoreSnapshot.Metadata.ChunkHashes) {
		return false, sdkerrors.Wrap(sdkerrors.ErrLogic, "received unexpected chunk")
	}

	// Check if any errors have occurred yet.
	select {
	case done := <-m.chRestoreDone:
		m.endLocked()
		if done.err != nil {
			return false, done.err
		}
		return false, sdkerrors.Wrap(sdkerrors.ErrLogic, "restore ended unexpectedly")
	default:
	}

	// Verify the chunk hash.
	hash := sha256.Sum256(chunk)
	expected := m.restoreSnapshot.Metadata.ChunkHashes[m.restoreChunkIndex]
	if !bytes.Equal(hash[:], expected) {
		return false, sdkerrors.Wrapf(types.ErrChunkHashMismatch,
			"expected %x, got %x", hash, expected)
	}

	if err := m.store.saveChunkContent(chunk, m.restoreChunkIndex, m.restoreSnapshot); err != nil {
		return false, sdkerrors.Wrapf(err, "save chunk content %d", m.restoreChunkIndex)
	}

	// Pass the chunk to the restore, and wait for completion if it was the final one.
	m.chRestore <- m.restoreChunkIndex
	m.restoreChunkIndex++

	if int(m.restoreChunkIndex) >= len(m.restoreSnapshot.Metadata.ChunkHashes) {
		close(m.chRestore)
		m.chRestore = nil

		snapshot := m.restoreSnapshot
		done := <-m.chRestoreDone
		m.endLocked()
		if done.err != nil {
			return false, done.err
		}
		if !done.complete {
			return false, sdkerrors.Wrap(sdkerrors.ErrLogic, "restore ended prematurely")
		}

		// Offer the snapshot to peers only now that it has restored. The state is
		// complete either way, so a failure here does not fail the restore.
		if err := m.store.saveSnapshot(snapshot); err != nil {
			m.logger.Error("failed to save restored snapshot", "height", snapshot.Height, "err", err)
		}
		return true, nil
	}
	return false, nil
}

// RestoreLocalSnapshot restores app state from a local snapshot. It fails for a
// VerifiedSnapshotter, because a local snapshot comes without a trusted app hash.
func (m *Manager) RestoreLocalSnapshot(height uint64, format uint32) error {
	if err := m.checkAppHash(nil); err != nil {
		return err
	}
	snapshot, ch, err := m.store.Load(height, format)
	if err != nil {
		return err
	}

	if snapshot == nil {
		return fmt.Errorf("snapshot doesn't exist, height: %d, format: %d", height, format)
	}

	m.mtx.Lock()
	defer m.mtx.Unlock()

	err = m.beginLocked(opRestore)
	if err != nil {
		return err
	}
	defer m.endLocked()

	return m.doRestoreSnapshot(*snapshot, nil, ch)
}

// sortedExtensionNames sort extension names for deterministic iteration.
func (m *Manager) sortedExtensionNames() []string {
	names := make([]string, 0, len(m.extensions))
	for name := range m.extensions {
		names = append(names, name)
	}

	sort.Strings(names)
	return names
}

// IsFormatSupported returns if the snapshotter supports restoration from given format.
func IsFormatSupported(snapshotter types.ExtensionSnapshotter, format uint32) bool {
	for _, i := range snapshotter.SupportedFormats() {
		if i == format {
			return true
		}
	}
	return false
}

// SnapshotIfApplicable takes a snapshot of the current state if we are on a snapshot height.
// It also prunes any old snapshots.
func (m *Manager) SnapshotIfApplicable(height int64) {
	if m == nil {
		return
	}
	if !m.shouldTakeSnapshot(height) {
		m.logger.Debug("snapshot is skipped", "height", height)
		return
	}
	m.mtx.Lock()
	if m.closed {
		m.mtx.Unlock()
		return
	}
	m.background.Add(1)
	m.mtx.Unlock()
	defer m.background.Done()
	m.snapshot(height)
}

// shouldTakeSnapshot returns true is snapshot should be taken at height.
func (m *Manager) shouldTakeSnapshot(height int64) bool {
	return m.opts.Interval > 0 && uint64(height)%m.opts.Interval == 0
}

func (m *Manager) snapshot(height int64) {
	m.logger.Info("creating state snapshot", "height", height)

	if height <= 0 {
		m.logger.Error("snapshot height must be positive", "height", height)
		return
	}

	snapshot, err := m.Create(uint64(height))
	if errors.Is(err, errClosed) {
		m.logger.Info("canceled state snapshot", "height", height)
		return
	}
	if err != nil {
		m.logger.Error("failed to create state snapshot", "height", height, "err", err)
		return
	}

	m.logger.Info("completed state snapshot", "height", height, "format", snapshot.Format)

	if m.opts.KeepRecent > 0 {
		m.logger.Debug("pruning state snapshots")

		pruned, err := m.Prune(m.opts.KeepRecent)
		if err != nil {
			m.logger.Error("Failed to prune state snapshots", "err", err)
			return
		}

		m.logger.Debug("pruned state snapshots", "pruned", pruned)
	}
}
