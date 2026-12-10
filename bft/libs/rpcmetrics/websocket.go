package rpcmetrics

import (
	"errors"
	"net"
	"time"

	"github.com/gorilla/websocket"
	dto "github.com/prometheus/client_model/go"
)

// WebSocket counts an accepted connection until the returned function runs.
func (r *Recorder) WebSocket(server string) func(reason string) {
	if r == nil {
		return func(string) {}
	}
	start := time.Now()
	gauge := r.wsOpen.WithLabelValues(server)
	gauge.Inc()
	r.wsOpens.WithLabelValues(server, "ok").Inc()
	return func(reason string) {
		gauge.Dec()
		r.wsClose.WithLabelValues(server, reason).Inc()
		r.wsTime.WithLabelValues(server).Observe(time.Since(start).Seconds())
	}
}

func (r *Recorder) RejectedUpgrade(server string) {
	if r != nil {
		r.wsOpens.WithLabelValues(server, "rejected").Inc()
	}
}

func (r *Recorder) Subscription(server, operation, outcome string, delta int) {
	if r == nil {
		return
	}
	if operation != "" {
		r.wsOps.WithLabelValues(server, operation, outcome).Inc()
	}
	if delta != 0 {
		r.wsSubs.WithLabelValues(server).Add(float64(delta))
	}
}

func ReadCloseReason(err error) string {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		switch closeErr.Code {
		case websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived:
			return "client_closed"
		case websocket.CloseAbnormalClosure:
			return "disconnected"
		default:
			return "protocol_error"
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "read_error"
}

type websocketSummary struct {
	Connections   float64           `json:"active_connections"`
	Subscriptions float64           `json:"active_subscriptions"`
	Closes        map[string]uint64 `json:"closes"`
}

func (r *Recorder) websockets(previous map[string]map[string]uint64) map[string]websocketSummary {
	values := make(map[string]websocketSummary, 2)
	for _, name := range []string{"evm_ws", "bft_ws"} {
		if previous[name] == nil {
			previous[name] = make(map[string]uint64)
		}
		closes := make(map[string]uint64)
		for _, reason := range []string{"client_closed", "disconnected", "protocol_error", "timeout", "read_error", "write_error", "shutdown", "stopped"} {
			var value dto.Metric
			_ = r.wsClose.WithLabelValues(name, reason).Write(&value)
			current := uint64(value.GetCounter().GetValue())
			if delta := current - previous[name][reason]; delta != 0 {
				closes[reason] = delta
			}
			previous[name][reason] = current
		}
		values[name] = websocketSummary{
			Connections:   gaugeValue(r.wsOpen.WithLabelValues(name)),
			Subscriptions: gaugeValue(r.wsSubs.WithLabelValues(name)),
			Closes:        closes,
		}
	}
	return values
}
