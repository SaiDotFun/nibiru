package epochs

// DONTCOVER

import (
	sdkioerrors "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/errors"
)

// x/epochs module sentinel errors.
var (
	ErrSample = sdkioerrors.Register(ModuleName, 1100, "sample error")
)
