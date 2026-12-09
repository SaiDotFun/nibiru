package evmstate

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestDeriveWasmAlias(t *testing.T) {
	var namespace, address [32]byte
	big.NewInt(6900).FillBytes(namespace[:])
	for index := range address {
		address[index] = byte(index)
	}
	want := []string{
		"0xb5f40e5ee2cab16ba334c9e2d1da0dc5a06d1fb4",
		"0x8435de77b699220f45fccb55ff51cd9c5729cdbb",
	}
	for counter, alias := range want {
		if got := deriveWasmAlias(namespace, address, uint64(counter)); got != common.HexToAddress(alias) {
			t.Fatalf("counter %d: derived %s, want %s", counter, got, alias)
		}
	}
}
