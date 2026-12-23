package eth

import (
	sdkioerrors "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/errors"
)

var moduleErrorCodeIdx uint32 = 1

func registerError(msg string) *sdkioerrors.Error {
	moduleErrorCodeIdx += 1
	return sdkioerrors.Register("eth", moduleErrorCodeIdx, msg)
}

// Module "sentinel" errors
var (
	ErrInvalidChainID = registerError("invalid Ethereum chain ID")
)
