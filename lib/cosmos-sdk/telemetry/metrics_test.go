package telemetry

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/armon/go-metrics"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/require"
)

func TestMetrics_Disabled(t *testing.T) {
	m, err := New(Config{Enabled: false})
	require.Nil(t, m)
	require.Nil(t, err)
}

func TestMetrics_InMem(t *testing.T) {
	shortenMemSinkInterval(t)
	m, err := New(Config{
		Enabled:        true,
		EnableHostname: false,
		ServiceName:    "test",
	})
	require.NoError(t, err)
	require.NotNil(t, m)

	emitMetrics()

	gr, err := m.Gather(FormatText)
	require.NoError(t, err)
	require.Equal(t, gr.ContentType, "application/json")

	jsonMetrics := make(map[string]interface{})
	require.NoError(t, json.Unmarshal(gr.Metrics, &jsonMetrics))

	counters := jsonMetrics["Counters"].([]interface{})
	require.Equal(t, counters[0].(map[string]interface{})["Count"].(float64), 10.0)
	require.Equal(t, counters[0].(map[string]interface{})["Name"].(string), "test.dummy_counter")
}

func TestMetrics_Prom(t *testing.T) {
	shortenMemSinkInterval(t)
	m, err := New(Config{
		Enabled:                 true,
		EnableHostname:          false,
		ServiceName:             "test",
		PrometheusRetentionTime: 60,
		EnableHostnameLabel:     false,
	})
	require.NoError(t, err)
	require.NotNil(t, m)
	require.True(t, m.prometheusEnabled)

	emitMetrics()

	gr, err := m.Gather(FormatPrometheus)
	require.NoError(t, err)
	require.Equal(t, gr.ContentType, string(expfmt.FmtText))

	require.True(t, strings.Contains(string(gr.Metrics), "test_dummy_counter 30"))
}

// shortenMemSinkInterval must run before New, which passes the interval to the
// sink.
func shortenMemSinkInterval(t *testing.T) {
	previous := memSinkInterval
	memSinkInterval = 500 * time.Millisecond
	t.Cleanup(func() { memSinkInterval = previous })
}

// emitMetrics increments a counter 10 times in each of three consecutive
// intervals of the in-memory sink. That sink reports the last finished interval,
// so it shows 10, and Prometheus shows the total of 30.
func emitMetrics() {
	for range 3 {
		time.Sleep(time.Until(time.Now().Truncate(memSinkInterval).Add(memSinkInterval)))
		for range 10 {
			metrics.IncrCounter([]string{"dummy_counter"}, 1.0)
		}
	}
}
