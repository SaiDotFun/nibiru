package ante

import (
	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
)

var errorCodeIdx uint32 = 1

func registerError(errMsg string) *sdkioerrors.Error {
	errorCodeIdx += 1
	return sdkioerrors.Register("ante-nibiru", errorCodeIdx, errMsg)
}

// app/ante "sentinel" errors
var (
	_                         = registerError("oracle ante error") // retired; keeps later codes
	ErrMaxValidatorCommission = registerError("validator commission rate is above max")
)

func NewErrMaxValidatorCommission(gotCommission sdkmath.LegacyDec) error {
	return ErrMaxValidatorCommission.Wrapf(
		"got (%s), max rate is (%s)", gotCommission, MAX_COMMISSION())
}
