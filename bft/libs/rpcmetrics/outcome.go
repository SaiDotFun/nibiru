package rpcmetrics

import (
	"context"
	"errors"
)

func ErrorOutcome(err error) Outcome {
	switch {
	case err == nil:
		return OK
	case errors.Is(err, context.Canceled):
		return Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return Deadline
	default:
		return Internal
	}
}

func JSONRPCOutcome(code int) Outcome {
	switch code {
	case 0:
		return OK
	case -32700, -32600, -32602:
		return InvalidRequest
	case -32601:
		return MethodNotFound
	case 3:
		return ExecutionReverted
	case -32002:
		return Deadline
	case -32003:
		return ResourceExhausted
	case -32603:
		return Internal
	default:
		return OtherError
	}
}
