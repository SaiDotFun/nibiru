package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

func TestWasmStartupDeadlineDoesNotWaitForBlockedWork(t *testing.T) {
	t.Run("pin restore stalls", func(t *testing.T) {
		testBlockedWasmWarmup(t, nil)
	})
	t.Run("unpinned warmup stalls", func(t *testing.T) {
		vm, err := wasmvm.NewVM(t.TempDir(), "", wasmVmContractMemoryLimit, false, 0)
		require.NoError(t, err)
		t.Cleanup(vm.Cleanup)
		testBlockedWasmWarmup(t, vm)
	})
}

func testBlockedWasmWarmup(t *testing.T, pins *wasmvm.VM) {
	t.Helper()
	active := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	type result struct {
		vm  *wasmvm.VM
		err error
	}
	done := make(chan result, 1)
	go func() {
		vm, err := waitForWasmWarmup(ctx, func(publish func(*wasmvm.VM) bool) error {
			if pins != nil && !publish(pins) {
				return ctx.Err()
			}
			close(active)
			<-release
			return nil
		})
		done <- result{vm, err}
	}()
	select {
	case <-active:
	case <-time.After(5 * time.Second):
		t.Fatal("warmup worker did not start")
	}
	select {
	case result := <-done:
		require.ErrorIs(t, result.err, context.DeadlineExceeded)
		if pins == nil {
			require.Nil(t, result.vm)
		} else {
			require.Same(t, pins, result.vm)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup waited for the blocked worker")
	}
}
