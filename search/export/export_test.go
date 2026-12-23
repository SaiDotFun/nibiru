package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	cmtstate "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/state"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

var (
	update   = flag.Bool("update", false, "rewrite testdata/blocks.bin")
	storeDir = flag.String("store", "", "write a generated node store to this new directory")
	storeLen = flag.Int64("blocks", 100_000, "blocks in the generated store")
)

type testBlock struct {
	txs      []types.Tx
	response *abci.ResponseFinalizeBlock
	// legacy replaces response with the format of older releases.
	legacy *cmtstate.LegacyABCIResponses
}

func attr(key, value string, index bool) abci.EventAttribute {
	return abci.EventAttribute{Key: key, Value: value, Index: index}
}

// vectorBlocks covers both response formats and every branch of the encoding.
// search/crates/backfill/src/export_test.rs expects these exact values.
func vectorBlocks() []testBlock {
	long := strings.Repeat("x", 200)
	return []testBlock{
		{response: &abci.ResponseFinalizeBlock{AppHash: []byte{1}}},
		{
			txs: []types.Tx{types.Tx("one"), types.Tx("two")},
			response: &abci.ResponseFinalizeBlock{
				AppHash: []byte{2},
				Events: []abci.Event{{Type: "mint", Attributes: []abci.EventAttribute{
					attr("amount", "5unibi", true), attr("note", "é", false),
				}}},
				TxResults: []*abci.ExecTxResult{
					{GasWanted: 200, GasUsed: 100, Data: []byte{0, 255}, Info: "info", Events: []abci.Event{
						{Type: "transfer", Attributes: []abci.EventAttribute{
							attr("sender", "alice", true), attr("recipient", "alice", true),
						}},
						{Type: "transfer"},
					}},
					{Code: 5, Codespace: "sdk", Log: long, GasWanted: -1, GasUsed: 1 << 40, Events: []abci.Event{
						{Type: "long", Attributes: []abci.EventAttribute{attr(long, long, false)}},
					}},
				},
			},
		},
		{
			txs: []types.Tx{types.Tx("three")},
			legacy: &cmtstate.LegacyABCIResponses{
				DeliverTxs: []*abci.ExecTxResult{{Log: "bad \xff\xfe byte", Events: []abci.Event{
					{Type: "wasm", Attributes: []abci.EventAttribute{attr("action", "swap", true)}},
				}}},
				BeginBlock: &cmtstate.ResponseBeginBlock{Events: []abci.Event{
					{Type: "begin", Attributes: []abci.EventAttribute{attr("k", "v", true)}},
				}},
				EndBlock: &cmtstate.ResponseEndBlock{Events: []abci.Event{{Type: "end"}}},
			},
		},
	}
}

// writeStore saves a valid chain through the node's own stores.
func writeStore(tb testing.TB, dir string, backend dbm.BackendType, count int64, make func(int64) testBlock) {
	tb.Helper()
	open := func(name string) dbm.DB {
		db, err := dbm.NewDB(name, backend, dir)
		require.NoError(tb, err)
		return db
	}
	blockDB, stateDB := open("blockstore"), open("state")
	blocks := store.NewBlockStore(blockDB)
	states := sm.NewStore(stateDB, sm.StoreOptions{})

	const validators = 40
	genesis := &types.GenesisDoc{ChainID: "test-1", GenesisTime: time.Unix(1_700_000_000, 7).UTC()}
	sigs := []types.CommitSig{}
	for i := range validators {
		key := ed25519.GenPrivKeyFromSecret([]byte{byte(i)}).PubKey()
		genesis.Validators = append(genesis.Validators, types.GenesisValidator{PubKey: key, Power: 1})
		sigs = append(sigs, types.CommitSig{
			BlockIDFlag: types.BlockIDFlagCommit, ValidatorAddress: key.Address(), Signature: bytes.Repeat([]byte{byte(i)}, 64),
		})
	}
	state, err := sm.MakeGenesisState(genesis)
	require.NoError(tb, err)
	commit := &types.Commit{}
	for height := int64(1); height <= count; height++ {
		b := make(height)
		block := types.MakeBlock(height, b.txs, commit, nil)
		at := genesis.GenesisTime.Add(time.Duration(height) * 1500 * time.Millisecond)
		block.Populate(state.Version.Consensus, state.ChainID, at, state.LastBlockID,
			state.Validators.Hash(), state.NextValidators.Hash(), state.ConsensusParams.Hash(),
			state.AppHash, state.LastResultsHash, state.Validators.Validators[0].Address)
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(tb, err)
		id := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
		for i := range sigs {
			sigs[i].Timestamp = at
		}
		commit = &types.Commit{Height: height, BlockID: id, Signatures: slices.Clone(sigs)}
		blocks.SaveBlock(block, parts, commit)

		var results []*abci.ExecTxResult
		if b.legacy != nil {
			results = b.legacy.DeliverTxs
			raw, err := b.legacy.Marshal()
			require.NoError(tb, err)
			require.NoError(tb, stateDB.Set(fmt.Appendf(nil, "abciResponsesKey:%d", height), raw))
		} else {
			results = b.response.TxResults
			require.NoError(tb, states.SaveFinalizeBlockResponse(height, b.response))
		}
		state.LastBlockHeight, state.LastBlockID = height, id
		state.LastResultsHash = sm.TxResultsHash(results)
		state.LastValidators = state.Validators
	}
	require.NoError(tb, states.Save(state))
	require.NoError(tb, blockDB.Close())
	require.NoError(tb, stateDB.Close())
}

func writeVectors(t *testing.T, dir string, backend dbm.BackendType) {
	vectors := vectorBlocks()
	writeStore(t, dir, backend, int64(len(vectors)), func(h int64) testBlock { return vectors[h-1] })
}

type frame struct {
	kind    byte
	payload string
}

func readFrames(t *testing.T, out []byte) (frames []frame) {
	for len(out) > 0 {
		end := 5 + binary.BigEndian.Uint32(out[1:5])
		frames = append(frames, frame{out[0], string(out[5:end])})
		out = out[end:]
	}
	return frames
}

func kinds(frames []frame) (kinds string) {
	for _, f := range frames {
		kinds += string(f.kind)
	}
	return kinds
}

func eachBackend(t *testing.T, test func(t *testing.T, dir string, backend string)) {
	for _, backend := range slices.Sorted(maps.Keys(openers)) {
		t.Run(backend, func(t *testing.T) { test(t, t.TempDir(), backend) })
	}
}

func snapshot(t *testing.T, dir string) map[string]string {
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		files[path] = string(raw)
		return err
	}))
	return files
}

func TestExportMatchesTheVectorsAndLeavesTheStoreAlone(t *testing.T) {
	eachBackend(t, func(t *testing.T, dir, backend string) {
		writeVectors(t, dir, dbm.BackendType(backend))
		before := snapshot(t, dir)

		var out bytes.Buffer
		require.NoError(t, run(dir, backend, strings.NewReader("1 3\n2 2\n"), &out))
		require.Equal(t, "LBBB.B.", kinds(readFrames(t, out.Bytes())))
		if *update {
			require.NoError(t, os.WriteFile("testdata/blocks.bin", out.Bytes(), 0o644))
		}
		want, err := os.ReadFile("testdata/blocks.bin")
		require.NoError(t, err)
		require.Equal(t, want, out.Bytes())
		require.Equal(t, before, snapshot(t, dir))
	})
}

func TestExportNamesTheLowestHeightOfAPrunedStore(t *testing.T) {
	dir := t.TempDir()
	writeVectors(t, dir, dbm.GoLevelDBBackend)
	db, err := dbm.NewDB("blockstore", dbm.GoLevelDBBackend, dir)
	require.NoError(t, err)
	// Pruning also asks for the state, to keep the evidence it still needs.
	stateDB, err := dbm.NewDB("state", dbm.GoLevelDBBackend, dir)
	require.NoError(t, err)
	state, err := sm.NewStore(stateDB, sm.StoreOptions{}).Load()
	require.NoError(t, err)
	_, _, err = store.NewBlockStore(db).PruneBlocks(3, state)
	require.NoError(t, err)
	require.NoError(t, stateDB.Close())
	require.NoError(t, db.Close())

	var out bytes.Buffer
	require.NoError(t, run(dir, "goleveldb", strings.NewReader("3 3\n"), &out))
	frames := readFrames(t, out.Bytes())
	require.Equal(t, "LB.", kinds(frames))
	require.Equal(t, uint64(3), binary.BigEndian.Uint64([]byte(frames[0].payload[:8])))
}

func TestExportRefusesAStoreInUse(t *testing.T) {
	eachBackend(t, func(t *testing.T, dir, backend string) {
		writeVectors(t, dir, dbm.BackendType(backend))
		db, err := dbm.NewDB("state", dbm.BackendType(backend), dir)
		require.NoError(t, err)
		defer db.Close()
		require.Error(t, run(dir, backend, strings.NewReader(""), io.Discard))
	})
}

func TestExportReportsWhatItCannotRead(t *testing.T) {
	dir := t.TempDir()
	writeVectors(t, dir, dbm.GoLevelDBBackend)
	ask := func(requests string) []frame {
		var out bytes.Buffer
		require.NoError(t, run(dir, "goleveldb", strings.NewReader(requests), &out))
		return readFrames(t, out.Bytes())
	}
	change := func(edit func(db dbm.DB) error) {
		db, err := dbm.NewDB("state", dbm.GoLevelDBBackend, dir)
		require.NoError(t, err)
		require.NoError(t, edit(db))
		require.NoError(t, db.Close())
	}

	// A failed request does not end the session.
	got := ask("3 4\n0 0\n1 1\n")
	require.Equal(t, "LBEEB.", kinds(got))
	require.Contains(t, got[2].payload, "above the last committed height 3")

	change(func(db dbm.DB) error { return db.Delete([]byte("abciResponsesKey:1")) })
	require.Equal(t, "LE", kinds(ask("1 3\n")))

	// Results of the right number but with other contents.
	change(func(db dbm.DB) error {
		other := &abci.ResponseFinalizeBlock{AppHash: []byte{9}, TxResults: []*abci.ExecTxResult{{Code: 7}}}
		raw, err := other.Marshal()
		require.NoError(t, err)
		return db.Set([]byte("abciResponsesKey:3"), raw)
	})
	got = ask("2 3\n")
	require.Equal(t, "LBE", kinds(got))
	require.Contains(t, got[2].payload, "the chain committed")

	require.Error(t, run(dir, "goleveldb", strings.NewReader("nonsense\n"), io.Discard))
}

// A request that fails early must leave no load running once it returns,
// because the caller closes the databases next.
func TestFailedRequestStopsItsLoadsBeforeReturning(t *testing.T) {
	eachBackend(t, func(t *testing.T, dir, backend string) {
		writeVectors(t, dir, dbm.BackendType(backend))
		db, err := dbm.NewDB("state", dbm.BackendType(backend), dir)
		require.NoError(t, err)
		require.NoError(t, db.Delete([]byte("abciResponsesKey:1")))
		require.NoError(t, db.Close())
		for range 20 {
			h, err := openHistory(dir, backend)
			require.NoError(t, err)
			var out bytes.Buffer
			require.NoError(t, h.stream(&out, 1, 3))
			h.Close()
			require.Equal(t, "E", kinds(readFrames(t, out.Bytes())))
		}
	})
}

// TestWriteStore generates a store for measurements:
//
//	go test ./search/export -run TestWriteStore -store DIR -blocks 100000
func TestWriteStore(t *testing.T) {
	if *storeDir == "" {
		t.Skip("needs -store")
	}
	require.NoError(t, os.Mkdir(*storeDir, 0o755))
	backend := dbm.PebbleDBBackend
	if _, ok := openers[string(backend)]; !ok {
		backend = dbm.GoLevelDBBackend
	}
	writeStore(t, *storeDir, backend, *storeLen, mainnetLike)
}

// mainnetLike has the size of blocks sampled from mainnet: 0 to 3 transactions
// with 8 events each, and 49 block events.
func mainnetLike(height int64) testBlock {
	events := func(n int, salt int64) (events []abci.Event) {
		for i := range n {
			events = append(events, abci.Event{Type: fmt.Sprintf("nibiru.module.v1.Event%d", i%12), Attributes: []abci.EventAttribute{
				attr("sender", fmt.Sprintf("nibi1%038d", salt%997), true),
				attr("amount", fmt.Sprintf("%dunibi", salt*31+int64(i)), true),
				attr("msg_index", "0", true),
			}})
		}
		return events
	}
	b := testBlock{response: &abci.ResponseFinalizeBlock{AppHash: []byte{1}, Events: events(49, height)}}
	for i := range height % 4 {
		tx := bytes.Repeat(fmt.Appendf(nil, "%d/%d,", height, i), 60)
		b.txs = append(b.txs, tx)
		b.response.TxResults = append(b.response.TxResults, &abci.ExecTxResult{
			GasWanted: 300_000, GasUsed: 200_000 + height, Data: tx[:100], Events: events(8, height*4+i),
		})
	}
	return b
}
