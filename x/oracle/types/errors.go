package types

import (
	sdkioerrors "cosmossdk.io/errors"
)

// ErrOracleRetired keeps code 15, the code that disabled oracle messages
// returned since v2.12.
var ErrOracleRetired = sdkioerrors.Register(ModuleName, 15,
	"module x/oracle is retired; its messages are disabled")

// ErrInvalidTokenPair keeps code 16 from before the module was retired.
var ErrInvalidTokenPair = sdkioerrors.Register(ModuleName, 16, "invalid token pair")
