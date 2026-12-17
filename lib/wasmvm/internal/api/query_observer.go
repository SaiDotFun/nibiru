//go:build cgo && wasmbench

package api

import "github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

func observeExternalQuery(q wvm.Querier, size int) func(int) {
	if observer, ok := q.(interface{ ObserveQuery(int) func(int) }); ok {
		return observer.ObserveQuery(size)
	}
	return nil
}
