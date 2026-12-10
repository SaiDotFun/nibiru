package errors

import (
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const queryCapacityReason = "QUERY_CAPACITY_EXHAUSTED"

// QueryCapacityError returns the typed transport error for exhausted query capacity.
func QueryCapacityError() error {
	st, err := status.New(codes.ResourceExhausted, ErrQueryCapacity.Error()).WithDetails(
		&errdetails.ErrorInfo{Reason: queryCapacityReason, Domain: ErrQueryCapacity.Codespace()},
	)
	if err != nil {
		return err
	}
	return st.Err()
}

// IsQueryCapacityError reports whether a query was rejected by admission control.
func IsQueryCapacityError(err error) bool {
	st := status.Convert(err)
	if st.Code() != codes.ResourceExhausted {
		return false
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok &&
			info.Reason == queryCapacityReason && info.Domain == ErrQueryCapacity.Codespace() {
			return true
		}
	}
	return false
}
