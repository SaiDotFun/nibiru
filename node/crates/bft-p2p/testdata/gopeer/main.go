// Command gopeer is a Go node with only the p2p switch and a reactor that
// echoes every message. The Rust tests in ../../src/go_peer_test.rs talk to it.
// It exits when its standard input closes.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	gogotypes "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/types"

	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/version"
)

const channel = 0x42

type echo struct {
	p2p.BaseReactor
	flood, stall bool
}

// AddPeer sends without end when flooding.
func (r *echo) AddPeer(peer p2p.Peer) {
	if !r.flood {
		return
	}
	go func() {
		msg := &gogotypes.BytesValue{Value: make([]byte, 100_000)}
		for peer.IsRunning() {
			peer.Send(p2p.Envelope{ChannelID: channel, Message: msg})
		}
	}()
}

func (*echo) GetChannels() []*p2p.ChannelDescriptor {
	return []*p2p.ChannelDescriptor{{
		ID: channel, Priority: 1, SendQueueCapacity: 100, MessageType: &gogotypes.BytesValue{},
	}}
}

func (r *echo) Receive(e p2p.Envelope) {
	if r.stall {
		select {} // reads nothing more from this peer
	}
	e.Src.Send(p2p.Envelope{ChannelID: channel, Message: e.Message})
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// addressInfo is how Go classifies one address.
type addressInfo struct {
	Text                   string
	Valid, Local, Routable bool
}

func main() {
	keyFile := flag.String("key", "", "node key file, made if missing")
	network := flag.String("network", "net", "chain ID")
	dial := flag.String("dial", "", "id@ip:port to dial")
	flood := flag.Bool("flood", false, "send to every peer without end or rate limit")
	stall := flag.Bool("stall", false, "stop reading from a peer after its first message")
	classify := flag.Bool("classify", false, "print how Go sees each address argument, then exit")
	flag.Parse()

	if *classify {
		out := []addressInfo{}
		for _, arg := range flag.Args() {
			a, err := p2p.NewNetAddressString(arg)
			check(err)
			out = append(out, addressInfo{a.String(), a.Valid() == nil, a.Local(), a.Routable()})
		}
		check(json.NewEncoder(os.Stdout).Encode(out))
		return
	}

	key, err := p2p.LoadOrGenNodeKey(*keyFile)
	check(err)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	addr := p2p.NewNetAddress(key.ID(), free.Addr())
	check(free.Close())

	cfg := config.DefaultP2PConfig()
	cfg.AllowDuplicateIP = true
	conn := p2p.MConnConfig(cfg)
	conn.PingInterval = time.Second
	conn.PongTimeout = 500 * time.Millisecond
	if *flood || *stall {
		// Leave it to the Rust side to notice a dead connection.
		conn.SendRate = 0
		conn.PingInterval, conn.PongTimeout = time.Hour, time.Minute
	}

	info := p2p.DefaultNodeInfo{
		ProtocolVersion: p2p.NewProtocolVersion(version.P2PProtocol, version.BlockProtocol, 7),
		DefaultNodeID:   key.ID(),
		ListenAddr:      addr.DialString(),
		Network:         *network,
		Version:         "1.2.3",
		Channels:        []byte{channel},
		Moniker:         "gopeer",
		Other:           p2p.DefaultNodeInfoOther{TxIndex: "on", RPCAddress: "tcp://127.0.0.1:26657"},
	}
	transport := p2p.NewMultiplexTransport(info, *key, conn)
	sw := p2p.NewSwitch(cfg, transport)
	sw.SetNodeInfo(info)
	sw.SetNodeKey(key)
	reactor := &echo{flood: *flood, stall: *stall}
	reactor.BaseReactor = *p2p.NewBaseReactor("Echo", reactor)
	sw.AddReactor("ECHO", reactor)
	check(transport.Listen(*addr))
	check(sw.Start())
	if *dial != "" {
		to, err := p2p.NewNetAddressString(*dial)
		check(err)
		check(sw.DialPeerWithAddress(to))
	}
	fmt.Println(addr)
	_, _ = io.Copy(io.Discard, os.Stdin)
}
