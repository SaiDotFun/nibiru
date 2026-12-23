package metrics

import (
	"runtime/metrics"
	"sync/atomic"
)

// runtimeHistogram wraps a runtime/metrics histogram.
type runtimeHistogram struct {
	v           atomic.Value // v is a pointer to a metrics.Float64Histogram
	scaleFactor float64
}

type runtimeHistogramSnapshot struct {
	internal   *metrics.Float64Histogram
	calculated bool
	// The following fields are (lazily) calculated based on 'internal'
	mean     float64
	count    int64
	min      int64 // min is the lowest sample value.
	max      int64 // max is the highest sample value.
	variance float64
}

// Note: runtime/metrics.Float64Histogram is a collection of float64s, but the methods
// below need to return int64 to satisfy the interface. The histogram provided by runtime
// also doesn't keep track of individual samples, so results are approximated.

type floatsAscendingKeepingIndex struct {
	values  []float64
	indexes []int
}

type floatsByIndex struct {
	values  []float64
	indexes []int
}
