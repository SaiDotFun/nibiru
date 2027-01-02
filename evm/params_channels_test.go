package evm

import (
	"strings"
	"testing"
)

// TestValidateChannels keeps the ICS-24 channel identifier rule that the
// IBC host package used to provide.
func TestValidateChannels(t *testing.T) {
	for _, ok := range [][]string{nil, {"channel-0"}, {"channel-12345", strings.Repeat("a", 64)}} {
		if err := validateChannels(ok); err != nil {
			t.Fatalf("%v rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "chan-0", "channel/0", "channel 0", strings.Repeat("a", 65)} {
		if err := validateChannels([]string{bad}); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if err := validateChannels("channel-0"); err == nil {
		t.Fatal("non-slice accepted")
	}
}
