// Command gopex is a Go node with only the p2p switch and the peer exchange.
// The Rust tests in ../../src talk to it. When its standard input closes, it
// saves its address book and exits.
package main

import (
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/p2p/pex"
	"github.com/NibiruChain/nibiru/v2/bft/version"
)

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func main() {
	file := flag.String("book", "", "address book file")
	resave := flag.Bool("resave", false, "load the book, describe it, save it, and exit")
	dial := flag.String("dial", "", "id@ip:port to dial")
	flag.Parse()

	book := pex.NewAddrBook(*file, false)
	if *resave {
		check(book.Start())
		good := 0
		addrs := book.GetSelectionWithBias(0)
		seen := map[p2p.ID]bool{}
		// A selection is a random part of the book, so take many.
		for i := 0; i < 2000 && len(seen) < book.Size(); i++ {
			for _, a := range append(addrs, book.GetSelection()...) {
				if !seen[a.ID] {
					seen[a.ID] = true
					if book.IsGood(a) {
						good++
					}
				}
			}
		}
		fmt.Printf("%d addresses, %d good\n", len(seen), good)
		check(book.Stop())
		return
	}

	key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	addr := p2p.NewNetAddress(key.ID(), free.Addr())
	check(free.Close())
	book.AddOurAddress(addr)

	cfg := config.DefaultP2PConfig()
	cfg.AllowDuplicateIP = true
	info := p2p.DefaultNodeInfo{
		ProtocolVersion: p2p.NewProtocolVersion(version.P2PProtocol, version.BlockProtocol, 0),
		DefaultNodeID:   key.ID(),
		ListenAddr:      addr.DialString(),
		Network:         "net",
		Version:         "1.2.3",
		Channels:        []byte{pex.PexChannel},
		Moniker:         "gopex",
	}
	transport := p2p.NewMultiplexTransport(info, *key, p2p.MConnConfig(cfg))
	sw := p2p.NewSwitch(cfg, transport)
	sw.SetNodeInfo(info)
	sw.SetNodeKey(key)
	sw.SetAddrBook(book)
	reactor := pex.NewReactor(book, &pex.ReactorConfig{})
	reactor.SetEnsurePeersPeriod(500 * time.Millisecond)
	sw.AddReactor("PEX", reactor)
	check(transport.Listen(*addr))
	check(sw.Start())
	if *dial != "" {
		// As for configured peers, which go into the book.
		check(sw.DialPeersAsync([]string{*dial}))
	}
	fmt.Println(addr)
	_, _ = io.Copy(io.Discard, os.Stdin)
	check(sw.Stop()) // also stops the book, which saves it
}
