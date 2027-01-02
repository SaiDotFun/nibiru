package testutil

import (
	"testing"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	moduletestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module/testutil"
)

// MakeTestCodec returns a proto codec with the standard interfaces
// registered.
func MakeTestCodec(t *testing.T) codec.Codec {
	t.Helper()
	return moduletestutil.MakeTestEncodingConfig().Codec
}
