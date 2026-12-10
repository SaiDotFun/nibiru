package rpcmetrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestSummaryAndPrometheusReadTheSameCumulativeObservations(t *testing.T) {
	registry := prometheus.NewRegistry()
	recorder := New(registry)
	observe := recorder.Register("evm_dispatch", []string{"eth_chainId"})
	previous := make(map[*method]snapshot)

	for i := 0; i < 11; i++ {
		observe("eth_chainId", OK, 900*time.Microsecond)
	}
	observe("caller_defined_method", MethodNotFound, time.Millisecond)
	observe("", InvalidRequest, 0)

	// A scrape before the summary must leave all of its samples available.
	if _, err := registry.Gather(); err != nil {
		t.Fatal(err)
	}
	got := recorder.summarize(previous)[0]
	if got.Calls != 13 || got.Outcomes["ok"] != 11 || got.Outcomes["invalid_request"] != 1 || got.Outcomes["method_not_found"] != 1 {
		t.Fatalf("unexpected totals: %+v", got)
	}
	if len(got.Slowest) != 1 || got.Slowest[0].Samples != 11 || got.Slowest[0].P95MS == nil || *got.Slowest[0].P95MS != 1 {
		t.Fatalf("unexpected latency: %+v", got.Slowest)
	}
	if got := recorder.summarize(previous)[0].Calls; got != 0 {
		t.Fatalf("idle window has %d calls", got)
	}
	if got := readCounter(recorder.calls.WithLabelValues("evm_dispatch", "eth_chainId", "ok")); got != 11 {
		t.Fatalf("summary reset Prometheus count to %.0f", got)
	}
}

func TestOrdinaryObservationAllocations(t *testing.T) {
	recorder := New(prometheus.NewRegistry())
	observe := recorder.Register("evm_dispatch", []string{"eth_chainId"})
	if count := testing.AllocsPerRun(100, func() { observe("eth_chainId", OK, time.Millisecond) }); count != 0 {
		t.Fatalf("ordinary observation allocates %v times", count)
	}
}

func BenchmarkObserveRPC(b *testing.B) {
	observe := New(prometheus.NewRegistry()).Register("evm_dispatch", []string{"eth_chainId"})
	b.ReportAllocs()
	for b.Loop() {
		observe("eth_chainId", OK, time.Millisecond)
	}
}

func readCounter(counter prometheus.Counter) float64 {
	var m dto.Metric
	_ = counter.Write(&m)
	return m.GetCounter().GetValue()
}
