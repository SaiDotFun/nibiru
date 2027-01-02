package log

import (
	"fmt"
	"io"

	"github.com/bytedance/sonic"
)

// filterWriter drops events whose module and level match the filter.
type filterWriter struct {
	parent io.Writer
	filter FilterFunc
}

func (fw *filterWriter) Write(p []byte) (n int, err error) {
	if fw.filter == nil {
		return fw.parent.Write(p)
	}

	var event struct {
		Level  string `json:"level"`
		Module string `json:"module"`
	}

	if err := sonic.Unmarshal(p, &event); err != nil {
		return 0, fmt.Errorf("failed to unmarshal event: %w", err)
	}

	// only filter module keys
	if fw.filter(event.Module, event.Level) {
		return len(p), nil
	}

	return fw.parent.Write(p)
}
