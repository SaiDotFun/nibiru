package rpcmetrics

import (
	"errors"
	"net"
	"time"

	"github.com/gorilla/websocket"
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

func (r *Recorder) websockets() map[string]map[string]float64 {
	values := make(map[string]map[string]float64, 2)
	for _, name := range []string{"evm_ws", "bft_ws"} {
		values[name] = map[string]float64{
			"active_connections":   gaugeValue(r.wsOpen.WithLabelValues(name)),
			"active_subscriptions": gaugeValue(r.wsSubs.WithLabelValues(name)),
		}
	}
	return values
}
