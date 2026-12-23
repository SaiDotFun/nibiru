package server

import (
	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/log"
	"github.com/rs/zerolog"

	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

var _ cmtlog.Logger = (*CometLoggerWrapper)(nil)

// CometLoggerWrapper provides a wrapper around a zerolog.Logger instance.
// It implements CometBFT's Logger interface.
type CometLoggerWrapper struct {
	log.Logger
}

// With returns a new wrapped logger with additional context provided by a set
// of key/value tuples. The number of tuples must be even and the key of the
// tuple must be a string.
func (cmt CometLoggerWrapper) With(keyVals ...interface{}) cmtlog.Logger {
	logger := cmt.Logger.With(keyVals...)
	return CometLoggerWrapper{logger}
}

// Trace logs with the same module context and filter as the other levels.
func (cmt CometLoggerWrapper) Trace(msg string, args ...any) {
	if logger, ok := cmt.Impl().(*zerolog.Logger); ok {
		event := logger.Trace()
		if event.Enabled() {
			event.Fields(args).Msg(msg)
		}
		return
	}
	cmt.Debug(msg, args...)
}
