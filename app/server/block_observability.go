package server

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
)

// Keep this catalog finite. The source of each named class is a Sai contract
// event, with the wasm- prefix added by the keeper.
var saiEventNames = []string{
	"wasm-sai/perp/market_order_filled",
	"wasm-sai/perp/register_trade",
	"wasm-sai/perp/user_close_order",
	"wasm-sai/perp/close_trade",
	"wasm-sai/perp/trigger_trade_batch",
	"wasm-sai/perp/deposit",
}

type blockMetrics struct {
	bootID          string
	contracts       map[string]struct{}
	events          map[string]prometheus.Counter
	lastHeight      prometheus.Gauge
	dropped, errors prometheus.Counter
	blocks          chan blockLog
}

type blockLog struct {
	height                     int64
	round                      int32
	txCount                    int
	appHash                    []byte
	finalize, commitAndMempool time.Duration
}

func newBlockMetrics(reg prometheus.Registerer, bootID string, addresses []string) *blockMetrics {
	counts := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nibiru_sai_committed_events_total", Help: "Sai events observed by this process in live committed blocks."}, []string{"event"})
	b := &blockMetrics{
		bootID: bootID, contracts: make(map[string]struct{}, len(addresses)), events: make(map[string]prometheus.Counter),
		lastHeight: prometheus.NewGauge(prometheus.GaugeOpts{Name: "nibiru_sai_observed_last_height", Help: "Latest live committed height inspected for Sai events."}),
		dropped:    prometheus.NewCounter(prometheus.CounterOpts{Name: "nibiru_block_log_dropped_total", Help: "Commit log records dropped because the log worker queue was full."}),
		errors:     prometheus.NewCounter(prometheus.CounterOpts{Name: "nibiru_block_observer_errors_total", Help: "Errors recovered from the live block observer."}),
		blocks:     make(chan blockLog, 64),
	}
	reg.MustRegister(b.dropped, b.errors)
	if len(addresses) > 0 {
		reg.MustRegister(counts, b.lastHeight)
		for _, address := range addresses {
			b.contracts[strings.ToLower(address)] = struct{}{}
		}
		for _, event := range append(append([]string(nil), saiEventNames...), "other_sai", "wasm_marker") {
			b.events[event] = counts.WithLabelValues(event)
		}
	}
	return b
}

func (b *blockMetrics) observe(block sm.CommittedBlock) {
	defer func() {
		if recover() != nil {
			b.errors.Inc()
		}
	}()
	result := block.Response
	if len(b.contracts) > 0 {
		b.countEvents(result.Events)
		for _, tx := range result.TxResults {
			if tx != nil && tx.Code == 0 {
				b.countEvents(tx.Events)
			}
		}
		b.lastHeight.Set(float64(block.Height))
	}
	select {
	case b.blocks <- blockLog{block.Height, block.Round, block.TxCount, append([]byte(nil), result.AppHash...), block.FinalizeDuration, block.CommitAndMempoolDuration}:
	default:
		b.dropped.Inc()
	}
}

func (b *blockMetrics) countEvents(events []abci.Event) {
	for _, event := range events {
		kind := event.Type
		if kind == "wasm" {
			kind = "wasm_marker"
		} else if !strings.HasPrefix(kind, "wasm-sai/") {
			continue
		}
		for _, attr := range event.Attributes {
			if attr.Key != "_contract_address" {
				continue
			}
			if _, trusted := b.contracts[attr.Value]; trusted {
				counter := b.events[kind]
				if counter == nil {
					counter = b.events["other_sai"]
				}
				counter.Inc()
			}
			break
		}
	}
}

func (b *blockMetrics) run(ctx context.Context, logger log.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case block := <-b.blocks:
			logger.Info("Committed block", "event", "block_committed", "schema", rpcmetrics.Schema,
				"boot_id", b.bootID, "height", block.height, "round", block.round,
				"tx_count", block.txCount, "app_hash", hex.EncodeToString(block.appHash),
				"finalize_ms", float64(block.finalize)/float64(time.Millisecond),
				"commit_and_mempool_ms", float64(block.commitAndMempool)/float64(time.Millisecond))
		}
	}
}
