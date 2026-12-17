//go:build cgo && !wasmbench

package api

import "github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

func observeExternalQuery(wvm.Querier, int) func(int) { return nil }
