// Package rpcmetrics records bounded RPC metrics for Prometheus and the node log.
package rpcmetrics

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

const (
	Schema   = "nibiru.log.v1"
	interval = time.Minute
)

const (
	OK Outcome = iota
	InvalidRequest
	MethodNotFound
	ExecutionReverted
	Deadline
	Canceled
	ResourceExhausted
	Internal
	OtherError
)

type Outcome int

var outcomeNames = [...]string{
	"ok", "invalid_request", "method_not_found", "execution_reverted",
	"deadline", "canceled", "resource_exhausted", "internal", "other_error",
}

var buckets = [...]float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

type Observer func(method string, outcome Outcome, elapsed time.Duration)

type Recorder struct {
	BootID string

	mu      sync.Mutex
	methods map[string][]*method
	calls   *prometheus.CounterVec
	latency *prometheus.HistogramVec
	details chan detail

	wsOpens *prometheus.CounterVec
	wsOpen  *prometheus.GaugeVec
	wsSubs  *prometheus.GaugeVec
	wsOps   *prometheus.CounterVec
	wsClose *prometheus.CounterVec
	wsTime  *prometheus.HistogramVec
}

func New(reg prometheus.Registerer) *Recorder {
	var boot [16]byte
	_, _ = rand.Read(boot[:])
	r := &Recorder{
		BootID:  hex.EncodeToString(boot[:]),
		methods: make(map[string][]*method),
		calls:   prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nibiru_rpc_calls_total", Help: "Logical RPC calls and rejected envelopes by serving boundary."}, []string{"server", "method", "outcome"}),
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "nibiru_rpc_handler_duration_seconds", Help: "Logical RPC handling duration.", Buckets: buckets[:]}, []string{"server", "method"}),
		details: make(chan detail, 64),
		wsOpens: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nibiru_websocket_connections_total", Help: "WebSocket upgrade attempts by outcome."}, []string{"server", "outcome"}),
		wsOpen:  prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "nibiru_websocket_active_connections", Help: "Open WebSocket connections."}, []string{"server"}),
		wsSubs:  prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "nibiru_websocket_active_subscriptions", Help: "Active subscriptions owned by WebSocket connections."}, []string{"server"}),
		wsOps:   prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nibiru_websocket_subscription_operations_total", Help: "WebSocket subscription operations by outcome."}, []string{"server", "operation", "outcome"}),
		wsClose: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nibiru_websocket_closes_total", Help: "Closed WebSocket connections by reason."}, []string{"server", "reason"}),
		wsTime:  prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "nibiru_websocket_session_duration_seconds", Help: "Time from successful upgrade to closure.", Buckets: []float64{.1, 1, 10, 30, 60, 300, 900, 3600}}, []string{"server"}),
	}
	reg.MustRegister(r.calls, r.latency, r.wsOpens, r.wsOpen, r.wsSubs, r.wsOps, r.wsClose, r.wsTime)
	for _, server := range []string{"evm_ws", "bft_ws"} {
		r.wsOpen.WithLabelValues(server)
		r.wsSubs.WithLabelValues(server)
	}
	return r
}

type method struct {
	server, name string
	calls        [len(outcomeNames)]prometheus.Counter
	duration     prometheus.Histogram
	lastDetail   [len(outcomeNames)]atomic.Int64
	suppressed   atomic.Uint64
}

type detail struct {
	Server     string  `json:"server"`
	Method     string  `json:"method"`
	Outcome    string  `json:"outcome"`
	DurationMS float64 `json:"duration_ms"`
}

// Register binds a server's finite method set before it accepts traffic.
func (r *Recorder) Register(server string, names []string) Observer {
	if r == nil {
		return func(string, Outcome, time.Duration) {}
	}
	byName := make(map[string]*method, len(names)+2)
	r.mu.Lock()
	for _, name := range append(append([]string(nil), names...), "unknown", "invalid_envelope") {
		if _, exists := byName[name]; exists {
			continue
		}
		m := &method{server: server, name: name}
		for outcome, label := range outcomeNames {
			m.calls[outcome] = r.calls.WithLabelValues(server, name, label)
		}
		if name != "invalid_envelope" {
			m.duration = r.latency.WithLabelValues(server, name).(prometheus.Histogram)
		}
		byName[name] = m
		r.methods[server] = append(r.methods[server], m)
	}
	r.mu.Unlock()
	unknown, envelope := byName["unknown"], byName["invalid_envelope"]
	return func(name string, outcome Outcome, elapsed time.Duration) {
		m := byName[name]
		if name == "" {
			envelope.calls[InvalidRequest].Inc()
			return
		}
		if m == nil || m == envelope {
			m = unknown
		}
		if outcome < OK || int(outcome) >= len(outcomeNames) {
			outcome = OtherError
		}
		m.calls[outcome].Inc()
		m.duration.Observe(elapsed.Seconds())
		if elapsed >= 250*time.Millisecond || outcome == Internal {
			r.recordDetail(m, outcome, elapsed)
		}
	}
}

func (r *Recorder) recordDetail(m *method, outcome Outcome, elapsed time.Duration) {
	last := &m.lastDetail[outcome]
	now := time.Now().UnixNano()
	previous := last.Load()
	if now-previous < int64(interval) || !last.CompareAndSwap(previous, now) {
		m.suppressed.Add(1)
		return
	}
	select {
	case r.details <- detail{m.server, m.name, outcomeNames[outcome], float64(elapsed) / float64(time.Millisecond)}:
	default:
		m.suppressed.Add(1)
	}
}

type snapshot struct {
	calls      [len(outcomeNames)]uint64
	buckets    [len(buckets) + 1]uint64
	suppressed uint64
}

type methodSummary struct {
	Method   string   `json:"method"`
	Calls    uint64   `json:"calls"`
	Samples  uint64   `json:"latency_samples"`
	P95MS    *float64 `json:"p95_ms_upper_bound,omitempty"`
	Overflow bool     `json:"p95_above_last_bucket,omitempty"`
}

type serverSummary struct {
	Server            string            `json:"server"`
	Calls             uint64            `json:"calls"`
	Outcomes          map[string]uint64 `json:"outcomes"`
	Busiest           []methodSummary   `json:"busiest"`
	Slowest           []methodSummary   `json:"slowest"`
	OtherCalls        uint64            `json:"other_calls"`
	SuppressedDetails uint64            `json:"suppressed_details"`
}

func (r *Recorder) summarize(previous map[*method]snapshot) []serverSummary {
	r.mu.Lock()
	defer r.mu.Unlock()

	reports := make([]serverSummary, 0, len(r.methods))
	for server, methods := range r.methods {
		report := serverSummary{Server: server, Outcomes: make(map[string]uint64)}
		for _, m := range methods {
			before := previous[m]
			now := snapshot{suppressed: m.suppressed.Load()}
			var metric dto.Metric
			entry := methodSummary{Method: m.name}
			for i, c := range m.calls {
				_ = c.Write(&metric)
				now.calls[i] = uint64(metric.GetCounter().GetValue())
				delta := now.calls[i] - before.calls[i]
				if delta != 0 {
					report.Outcomes[outcomeNames[i]] += delta
					entry.Calls += delta
				}
			}
			report.Calls += entry.Calls
			report.SuppressedDetails += now.suppressed - before.suppressed
			if m.duration != nil {
				_ = m.duration.Write(&metric)
				histogram := metric.GetHistogram()
				for i, bucket := range histogram.GetBucket() {
					now.buckets[i] = bucket.GetCumulativeCount()
				}
				last := len(buckets)
				now.buckets[last] = histogram.GetSampleCount()
				entry.Samples = now.buckets[last] - before.buckets[last]
				if entry.Samples >= 10 {
					rank := entry.Samples - entry.Samples/20
					for i, upper := range buckets {
						if now.buckets[i]-before.buckets[i] >= rank {
							ms := upper * 1000
							entry.P95MS = &ms
							break
						}
					}
					entry.Overflow = entry.P95MS == nil
					report.Slowest = append(report.Slowest, entry)
				}
			}
			if entry.Calls != 0 {
				report.Busiest = append(report.Busiest, entry)
			}
			previous[m] = now
		}
		sort.Slice(report.Busiest, func(i, j int) bool {
			a, b := report.Busiest[i], report.Busiest[j]
			if a.Calls == b.Calls {
				return a.Method < b.Method
			}
			return a.Calls > b.Calls
		})
		sort.Slice(report.Slowest, func(i, j int) bool {
			a, b := report.Slowest[i], report.Slowest[j]
			if a.Overflow != b.Overflow {
				return a.Overflow
			}
			if !a.Overflow && *a.P95MS != *b.P95MS {
				return *a.P95MS > *b.P95MS
			}
			return a.Method < b.Method
		})
		report.Busiest = report.Busiest[:min(10, len(report.Busiest))]
		report.Slowest = report.Slowest[:min(10, len(report.Slowest))]
		report.OtherCalls = report.Calls
		for _, entry := range report.Busiest {
			report.OtherCalls -= entry.Calls
		}
		reports = append(reports, report)
	}
	sort.Slice(reports, func(i, j int) bool { return reports[i].Server < reports[j].Server })
	return reports
}

func gaugeValue(g prometheus.Gauge) float64 {
	var metric dto.Metric
	_ = g.Write(&metric)
	return metric.GetGauge().GetValue()
}

func (r *Recorder) Run(ctx context.Context, logger log.Logger) {
	start := time.Now()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	previous := make(map[*method]snapshot)
	previousCloses := make(map[string]map[string]uint64)
	var seq uint64
	for {
		select {
		case <-ctx.Done():
			return
		case item := <-r.details:
			logger.Info("RPC call detail", "event", "rpc_call", "schema", Schema, "call", item)
		case <-ticker.C:
			end := time.Now()
			seq++
			logger.Info("RPC activity", "event", "rpc_summary", "schema", Schema, "boot_id", r.BootID,
				"sequence", seq, "window_start", start.UTC(), "window_end", end.UTC(),
				"servers", r.summarize(previous), "websockets", r.websockets(previousCloses))
			start = end
		}
	}
}
