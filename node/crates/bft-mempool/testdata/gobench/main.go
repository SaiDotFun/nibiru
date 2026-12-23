// Command gobench does in Go what ../../examples/pool.rs does in Rust, and
// prints the same lines.
//
//	gobench TXS TXBYTES INCLUDED ROUNDS
package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const maxBytes = 100 << 20

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// measure prints the cost for each of count transactions.
func measure(name string, count int, work func()) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	started := time.Now()
	work()
	took := time.Since(started)
	runtime.ReadMemStats(&after)
	each := func(total uint64) float64 { return float64(total) / float64(count) }
	fmt.Printf("go   %-8s %7.0f ns/tx %6.2f allocs/tx %7.0f B/tx\n", name, each(uint64(took)),
		each(after.Mallocs-before.Mallocs), each(after.TotalAlloc-before.TotalAlloc))
}

func main() {
	if len(os.Args) != 5 {
		log.Fatal("usage: gobench TXS TXBYTES INCLUDED ROUNDS")
	}
	var args [4]int
	for i := range args {
		n, err := strconv.Atoi(os.Args[i+1])
		check(err)
		args[i] = n
	}
	count, size, included, rounds := args[0], args[1], args[2], args[3]
	for range rounds {
		app := proxy.NewAppConns(proxy.NewLocalClientCreator(abci.NewBaseApplication()), proxy.NopMetrics())
		check(app.Start())
		cfg := config.DefaultMempoolConfig()
		cfg.Size, cfg.CacheSize = count, 2*count
		pre, post := mempool.PreCheckMaxBytes(maxBytes), mempool.PostCheckMaxGas(-1)
		pool := mempool.NewCListMempool(cfg, app.Mempool(), 0,
			mempool.WithPreCheck(pre), mempool.WithPostCheck(post))
		txs := make([]types.Tx, count)
		for i := range txs {
			txs[i] = make([]byte, size)
			binary.BigEndian.PutUint64(txs[i], uint64(i))
		}
		measure("check", count, func() {
			for _, tx := range txs {
				check(pool.CheckTx(tx, nil, mempool.TxInfo{}))
			}
			check(pool.FlushAppConn())
		})
		var all types.Txs
		measure("reap", count, func() { all = pool.ReapMaxBytesMaxGas(maxBytes, -1) })
		if len(all) != count {
			log.Fatalf("reaped %d", len(all))
		}
		results := make([]*abci.ExecTxResult, included)
		for i := range results {
			results[i] = &abci.ExecTxResult{}
		}
		measure("update", count, func() {
			pool.Lock()
			check(pool.FlushAppConn())
			check(pool.Update(1, all[:included], results, pre, post))
			pool.Unlock()
		})
		if pool.Size() != count-included {
			log.Fatalf("%d left", pool.Size())
		}
		check(app.Stop())
	}
}
