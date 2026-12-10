package server

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
)

func TestObserveCommittedSaiEvents(t *testing.T) {
	recorder := newBlockMetrics(prometheus.NewRegistry(), "test", []string{"trusted"})
	event := func(contract, kind string) abci.Event {
		return abci.Event{Type: kind, Attributes: []abci.EventAttribute{{Key: "_contract_address", Value: contract}}}
	}
	fill := "wasm-sai/perp/market_order_filled"
	trade := "wasm-sai/perp/register_trade"
	response := &abci.ResponseFinalizeBlock{AppHash: []byte{42}}
	for i := 0; i < 3; i++ {
		response.Events = append(response.Events, event("trusted", fill), event("trusted", trade))
	}
	response.TxResults = []*abci.ExecTxResult{
		{Events: []abci.Event{event("trusted", "wasm"), event("trusted", "wasm-sai/perp/example"), event("spoof", trade)}},
		{Code: 1, Events: []abci.Event{event("trusted", trade)}},
	}
	recorder.observe(sm.CommittedBlock{Height: 7, Response: response})
	for name, want := range map[string]float64{fill: 3, trade: 3, "wasm_marker": 1, "other_sai": 1} {
		if got := readCounter(recorder.events[name]); got != want {
			t.Errorf("%s: got %.0f, want %.0f", name, got, want)
		}
	}
	if got := readHeight(recorder.lastHeight); got != 7 {
		t.Errorf("last height = %v", got)
	}
	if record := <-recorder.blocks; record.height != 7 || len(record.appHash) != 1 || record.appHash[0] != 42 {
		t.Fatalf("incorrect block record: %+v", record)
	}
}

func readCounter(counter prometheus.Counter) float64 {
	var m dto.Metric
	_ = counter.Write(&m)
	return m.GetCounter().GetValue()
}

func readHeight(gauge prometheus.Gauge) float64 {
	var m dto.Metric
	_ = gauge.Write(&m)
	return m.GetGauge().GetValue()
}
