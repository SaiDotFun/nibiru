package main

import (
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"testing"
)

func TestRecovered(t *testing.T) {
	var status rpctypes.ResultStatus
	status.SyncInfo.LatestBlockHeight = 11
	if recovered(&status, 0, 10) || recovered(&status, 1, 11) || !recovered(&status, 1, 10) {
		t.Fatal("recovery requires a peer and a new block")
	}
	status.SyncInfo.CatchingUp = true
	if recovered(&status, 1, 10) {
		t.Fatal("node is still synchronizing")
	}
}
