package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Measurement is the cost of one search at a fixed page size, from a freshly
// started server.
type Measurement struct {
	Label       string  `json:"label"`
	Query       string  `json:"query"`
	Position    string  `json:"position"`
	Total       int     `json:"total"`
	Returned    int     `json:"returned"`
	Concurrency int     `json:"concurrency"`
	Calls       int     `json:"calls"`
	IdleMiB     float64 `json:"idle_mib"`
	PeakMiB     float64 `json:"peak_mib"`
	P50Ms       float64 `json:"p50_ms"`
	MaxMs       float64 `json:"max_ms"`
	ReadsPerRequest
}

// ReadsPerRequest is absent for a server without the counter endpoint.
type ReadsPerRequest struct {
	Scanned *int64 `json:"scanned_keys,omitempty"`
	Loaded  *int64 `json:"loaded_keys,omitempty"`
	Bytes   *int64 `json:"loaded_bytes,omitempty"`
}

// peakRSS reads the high water mark of resident memory in MiB.
func peakRSS(pid int) (float64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			kib, err := strconv.ParseFloat(strings.Fields(rest)[0], 64)
			return kib / 1024, err
		}
	}
	return 0, errors.New("no VmHWM in process status")
}

// resetPeakRSS makes the high water mark start again from current use.
func resetPeakRSS(pid int) error {
	return os.WriteFile(fmt.Sprintf("/proc/%d/clear_refs", pid), []byte("5"), 0)
}

// readCounts asks the reference server, then the Rust service, which reports
// one total of index keys.
func readCounts(address string) (counts ReadCounts, scannedOnly, ok bool) {
	fetch := func(path string, into any) bool {
		reply, err := http.Get(address + path)
		if err != nil {
			return false
		}
		defer reply.Body.Close()
		return reply.StatusCode == http.StatusOK && json.NewDecoder(reply.Body).Decode(into) == nil
	}
	if fetch("/bench/reads", &counts) {
		return counts, false, true
	}
	var coverage struct {
		Result struct {
			KeysRead string `json:"keys_read"`
		} `json:"result"`
	}
	if !fetch("/coverage", &coverage) {
		return counts, false, false
	}
	keys, err := strconv.ParseInt(coverage.Result.KeysRead, 10, 64)
	return ReadCounts{Scanned: keys}, true, err == nil
}

func waitHealthy(ctx context.Context, address string) error {
	for {
		reply, err := http.Get(address + "/health")
		if err == nil {
			reply.Body.Close()
			if reply.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("server at %s did not become healthy: %w", address, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Measure starts command, sends calls copies of one tx_search to it and stops it.
func Measure(label, address string, command []string, params map[string]any, concurrency, calls int) (m Measurement, err error) {
	if _, taken := http.Get(address + "/health"); taken == nil {
		return m, fmt.Errorf("another server already answers at %s", address)
	}
	server := exec.Command(command[0], command[1:]...)
	server.Stdout, server.Stderr = os.Stderr, os.Stderr
	if err := server.Start(); err != nil {
		return m, err
	}
	pid := server.Process.Pid
	defer func() {
		_ = server.Process.Signal(syscall.SIGTERM)
		_ = server.Wait()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := waitHealthy(ctx, address); err != nil {
		return m, err
	}
	if err := resetPeakRSS(pid); err != nil {
		return m, err
	}
	if m.IdleMiB, err = peakRSS(pid); err != nil {
		return m, err
	}
	before, scannedOnly, counted := readCounts(address)

	client := NewClient(address)
	latencies, failures := make([]time.Duration, calls), make([]error, calls)
	var first Response
	next := make(chan int, calls)
	for i := range calls {
		next <- i
	}
	close(next)
	var workers sync.WaitGroup
	for range concurrency {
		workers.Go(func() {
			for i := range next {
				start := time.Now()
				reply, err := client.Post("tx_search", params)
				latencies[i] = time.Since(start)
				if err == nil && reply.isError() {
					err = fmt.Errorf("search failed: %v", reply.Body)
				}
				if failures[i] = err; i == 0 {
					first = reply
				}
			}
		})
	}
	workers.Wait()
	if err := errors.Join(failures...); err != nil {
		return m, err
	}
	if m.PeakMiB, err = peakRSS(pid); err != nil {
		return m, err
	}
	if after, _, ok := readCounts(address); ok && counted {
		each := func(before, after int64) *int64 { v := (after - before) / int64(calls); return &v }
		m.Scanned = each(before.Scanned, after.Scanned)
		if !scannedOnly {
			m.Loaded, m.Bytes = each(before.Loaded, after.Loaded), each(before.Bytes, after.Bytes)
		}
	}
	total, _ := first.result("total_count").(string)
	m.Total, _ = strconv.Atoi(total)
	m.Label, m.Query, m.Returned = label, fmt.Sprint(params["query"]), first.matches()
	m.Concurrency, m.Calls = concurrency, calls
	slices.Sort(latencies)
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	m.P50Ms, m.MaxMs = ms(latencies[(calls-1)/2]), ms(latencies[calls-1])
	return m, nil
}

// tierQueries match ten times more transactions at each step.
func tierQueries() []string {
	queries := make([]string, len(tiers))
	for i, every := range tiers {
		queries[i] = fmt.Sprintf("bench.every = '%d'", every)
	}
	return queries
}
