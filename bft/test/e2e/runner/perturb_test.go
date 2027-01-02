package main

import (
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"testing"
)

func TestRecovered(t *testing.T) {
	var status rpctypes.ResultStatus
	status.SyncInfo.LatestBlockHeight = 11
	if recovered(&status, 0, 2, 10) || recovered(&status, 1, 2, 11) || !recovered(&status, 1, 2, 10) {
		t.Fatal("recovery requires a peer and a new block")
	}
	if !recovered(&status, 0, 1, 10) || recovered(&status, 0, 1, 11) {
		t.Fatal("single-node recovery requires progress without peers")
	}
	status.SyncInfo.CatchingUp = true
	if recovered(&status, 1, 2, 10) {
		t.Fatal("node is still synchronizing")
	}
}
