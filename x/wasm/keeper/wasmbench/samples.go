//go:build wasmbench

package wasmbench

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"
)

// RunSamples runs all warm-ups, then records n samples per variant. It
// reverses variant order on alternate rounds to balance drift across variants.
func RunSamples[T any](variants []string, warmups, n int, sample func(variant string) T) map[string][]T {
	results := make(map[string][]T, len(variants))
	for round := range warmups + n {
		for i := range variants {
			if round%2 != 0 {
				i = len(variants) - 1 - i
			}
			variant := variants[i]
			value := sample(variant)
			if round >= warmups {
				results[variant] = append(results[variant], value)
			}
		}
	}
	return results
}

// Record holds measurements for one metric in one variant.
type Record struct {
	Schema      string            `json:"schema"`
	Experiment  string            `json:"experiment"`
	Lane        string            `json:"lane"`
	Workload    string            `json:"workload"`
	Variant     string            `json:"variant"`
	Metric      string            `json:"metric"`
	Unit        string            `json:"unit"`
	N           int               `json:"n"`
	Min         float64           `json:"min"`
	Median      float64           `json:"median"`
	Max         float64           `json:"max"`
	Samples     []float64         `json:"samples"`
	Machine     string            `json:"machine"`
	Arch        string            `json:"arch"`
	Governor    string            `json:"governor"`
	Load1       float64           `json:"load1"`
	Provisional bool              `json:"provisional,omitempty"`
	Commits     map[string]string `json:"commits"`
	Artifacts   map[string]string `json:"artifacts"`
	LibSHA256   string            `json:"lib_sha256"`
	Command     string            `json:"command"`
	At          time.Time         `json:"at"`
}

// WriteRecord summarizes samples and writes one JSONL record. Raw samples
// retain their run order.
func WriteRecord(w io.Writer, record Record, samples []float64) error {
	n := len(samples)
	if n == 0 {
		return fmt.Errorf("%s: no samples", record.Metric)
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	record.Schema = "wbb/v1"
	record.N = n
	record.Min = sorted[0]
	record.Median = (sorted[(n-1)/2] + sorted[n/2]) / 2
	record.Max = sorted[n-1]
	record.Samples = samples
	return json.NewEncoder(w).Encode(record)
}
