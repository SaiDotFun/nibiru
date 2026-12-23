// Command gosnap is a Go node with only the p2p switch and the state sync
// reactor. The Rust tests in ../../src talk to it.
//
// It prints its address first and serves the snapshot described by app. With
// -dial it starts empty, restores that snapshot from the other node, and prints
// the height. It exits when its standard input closes.
package main

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/statesync"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/bft/version"
)

const (
	height = 5
	format = 1
	chunks = 9
)

// chunk must match the function of that name in ../../src/sync_test.rs.
func chunk(index uint32) []byte {
	bz := make([]byte, 1+index*100_000)
	for i := range bz {
		bz[i] = byte(index)
	}
	return bz
}

func appHash() []byte {
	h := sha256.New()
	for i := uint32(0); i < chunks; i++ {
		h.Write(chunk(i))
	}
	return h.Sum(nil)
}

type app struct {
	abci.BaseApplication
	empty    bool
	restored []byte
	next     uint32
}

func (a *app) Info(context.Context, *abci.RequestInfo) (*abci.ResponseInfo, error) {
	if a.next < chunks {
		return &abci.ResponseInfo{}, nil
	}
	hash := sha256.Sum256(a.restored)
	return &abci.ResponseInfo{LastBlockHeight: height, LastBlockAppHash: hash[:]}, nil
}

// ListSnapshots also offers a newer format that the test refuses.
func (a *app) ListSnapshots(context.Context, *abci.RequestListSnapshots) (*abci.ResponseListSnapshots, error) {
	if a.empty {
		return &abci.ResponseListSnapshots{}, nil
	}
	return &abci.ResponseListSnapshots{Snapshots: []*abci.Snapshot{
		{Height: height, Format: format, Chunks: chunks, Hash: []byte("hash"), Metadata: []byte("metadata")},
		{Height: height, Format: format + 1, Chunks: 1, Hash: []byte("hash")},
	}}, nil
}

func (a *app) LoadSnapshotChunk(_ context.Context, r *abci.RequestLoadSnapshotChunk) (*abci.ResponseLoadSnapshotChunk, error) {
	if r.Height != height || r.Format != format || r.Chunk >= chunks {
		return &abci.ResponseLoadSnapshotChunk{}, nil
	}
	return &abci.ResponseLoadSnapshotChunk{Chunk: chunk(r.Chunk)}, nil
}

func (a *app) OfferSnapshot(_ context.Context, r *abci.RequestOfferSnapshot) (*abci.ResponseOfferSnapshot, error) {
	if r.Snapshot.Format != format {
		return &abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_REJECT_FORMAT}, nil
	}
	if string(r.Snapshot.Metadata) != "metadata" {
		return &abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_REJECT}, nil
	}
	return &abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_ACCEPT}, nil
}

func (a *app) ApplySnapshotChunk(_ context.Context, r *abci.RequestApplySnapshotChunk) (*abci.ResponseApplySnapshotChunk, error) {
	if r.Index != a.next {
		return nil, fmt.Errorf("got chunk %d, expected %d", r.Index, a.next)
	}
	a.next++
	a.restored = append(a.restored, r.Chunk...)
	return &abci.ResponseApplySnapshotChunk{Result: abci.ResponseApplySnapshotChunk_ACCEPT}, nil
}

// provider stands in for the light client.
type provider struct{}

func (provider) AppHash(context.Context, uint64) ([]byte, error) { return appHash(), nil }

func (provider) Commit(_ context.Context, h uint64) (*types.Commit, error) {
	return &types.Commit{Height: int64(h)}, nil
}

func (provider) State(_ context.Context, h uint64) (sm.State, error) {
	return sm.State{LastBlockHeight: int64(h), AppHash: appHash()}, nil
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	dial := flag.String("dial", "", "id@ip:port to restore from")
	flag.Parse()

	conns := proxy.NewAppConns(proxy.NewLocalClientCreator(&app{empty: *dial != ""}), proxy.NopMetrics())
	check(conns.Start())
	reactor := statesync.NewReactor(*config.DefaultStateSyncConfig(),
		conns.Snapshot(), conns.Query(), statesync.NopMetrics())

	key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	addr := p2p.NewNetAddress(key.ID(), free.Addr())
	check(free.Close())
	cfg := config.DefaultP2PConfig()
	cfg.AllowDuplicateIP = true
	info := p2p.DefaultNodeInfo{
		ProtocolVersion: p2p.NewProtocolVersion(version.P2PProtocol, version.BlockProtocol, 0),
		DefaultNodeID:   key.ID(),
		ListenAddr:      addr.DialString(),
		Network:         "chain",
		Version:         "1.2.3",
		Channels:        []byte{statesync.SnapshotChannel, statesync.ChunkChannel},
		Moniker:         "gosnap",
	}
	transport := p2p.NewMultiplexTransport(info, *key, p2p.MConnConfig(cfg))
	sw := p2p.NewSwitch(cfg, transport)
	sw.SetLogger(cmtlog.NewFilter(cmtlog.NewTMLogger(os.Stderr), cmtlog.AllowError()))
	sw.SetNodeInfo(info)
	sw.SetNodeKey(key)
	sw.AddReactor("STATESYNC", reactor)
	check(transport.Listen(*addr))
	check(sw.Start())
	fmt.Println(addr)
	if *dial != "" {
		to, err := p2p.NewNetAddressString(*dial)
		check(err)
		check(sw.DialPeerWithAddress(to))
		// The shortest discovery time that Go does not raise.
		state, _, err := reactor.Sync(provider{}, config.DefaultStateSyncConfig().DiscoveryTime/3)
		check(err)
		fmt.Println(state.LastBlockHeight)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	check(sw.Stop())
}
