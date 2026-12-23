package log

import (
	"bytes"
	"math/big"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// TestOutputGolden pins the exact bytes the node writes for JSON logs, with a
// module filter, so trimming this package cannot change operator output.
func TestOutputGolden(t *testing.T) {
	prev := zerolog.TimestampFunc
	zerolog.TimestampFunc = func() time.Time {
		return time.Date(2026, 12, 23, 15, 4, 5, 0, time.UTC)
	}
	t.Cleanup(func() { zerolog.TimestampFunc = prev })

	filter, err := ParseLogLevel("consensus:debug,*:error")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	logger := NewLogger(&buf,
		OutputJSONOption(), FilterOption(filter), LevelOption(zerolog.DebugLevel))

	logger.With(ModuleKey, "consensus").Debug("step", "height", 7)
	logger.With(ModuleKey, "p2p").Info("dropped")
	logger.With(ModuleKey, "p2p").Error("kept", "amount", big.NewInt(42))
	logger.Info("no module")

	// Output of the untouched upstream v1.6.1 code. The unscoped info line is
	// dropped by the "*:error" default.
	want := `{"level":"debug","module":"consensus","height":7,"time":"2026-12-23T15:04:05Z","message":"step"}
{"level":"error","module":"p2p","amount":42,"time":"2026-12-23T15:04:05Z","message":"kept"}
`
	if got := buf.String(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	nop := NewNopLogger()
	nop.With("k", "v").Error("ignored")
	if nop.Impl() != (nopLogger{}) {
		t.Fatal("nop logger Impl changed")
	}
}
