package ante

import (
	sdkioerrors "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/errors"
	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"
)

var errorCodeIdx uint32 = 1

func registerError(errMsg string) *sdkioerrors.Error {
	errorCodeIdx += 1
	return sdkioerrors.Register("ante-nibiru", errorCodeIdx, errMsg)
}

// app/ante "sentinel" errors
var (
	ErrOracleAnte             = registerError("oracle ante error")
	ErrMaxValidatorCommission = registerError("validator commission rate is above max")
)

func NewErrMaxValidatorCommission(gotCommission sdkmath.LegacyDec) error {
	return ErrMaxValidatorCommission.Wrapf(
		"got (%s), max rate is (%s)", gotCommission, MAX_COMMISSION())
}
