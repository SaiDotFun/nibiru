package errors

import (
	stderrors "errors"
	"fmt"
	"testing"

	grpccodes "google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// Transaction results carry (codespace, code, log) from ABCIInfo, so these
// values are part of consensus. The cases pin them for registered, wrapped,
// typed and unclassified errors.
func TestConsensusABCIInfo(t *testing.T) {
	errFoo := Register("s4golden", 7, "foo failed")
	type txResult struct {
		codespace string
		code      uint32
		log       string
	}
	var typedNil *Error
	cases := []struct {
		name string
		err  error
		want txResult
	}{
		{"nil", nil, txResult{"", 0, ""}},
		{"typed nil", typedNil, txResult{"", 0, ""}},
		{"registered", errFoo, txResult{"s4golden", 7, "foo failed"}},
		{"wrap", Wrap(errFoo, "ctx"), txResult{"s4golden", 7, "ctx: foo failed"}},
		{
			"wrapf twice",
			Wrapf(Wrap(errFoo, "inner"), "outer %d", 3),
			txResult{"s4golden", 7, "outer 3: inner: foo failed"},
		},
		{"stdlib", stderrors.New("boom"), txResult{"undefined", 1, "boom"}},
		{
			"wrapped stdlib",
			Wrap(stderrors.New("boom"), "ctx"),
			txResult{"undefined", 1, "ctx: boom"},
		},
		{
			"fmt wrap hides code",
			fmt.Errorf("x: %w", error(errFoo)), // error(): vet rejects %w on *Error
			txResult{"undefined", 1, "x: foo failed"},
		},
		{
			"with type",
			WithType(errFoo, uint64(1)),
			txResult{"s4golden", 7, "uint64: foo failed"},
		},
		{"panic", Wrapf(ErrPanic, "%v", "oops"), txResult{"undefined", 111222, "oops: panic"}},
		{"internal", errInternal, txResult{"undefined", 1, "internal"}},
		{"stop iterating", ErrStopIterating, txResult{"undefined", 2, "stop iterating"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs, code, log := ABCIInfo(tc.err, false)
			got := txResult{cs, code, log}
			if got != tc.want {
				t.Fatalf("ABCIInfo = %+v, want %+v", got, tc.want)
			}
		})
	}
	if SuccessABCICode != 0 || UndefinedCodespace != "undefined" {
		t.Fatal("success code or undefined codespace changed")
	}
}

func TestConsensusABCIErrorRoundTrip(t *testing.T) {
	errBar := Register("s4golden", 8, "bar failed")

	got := ABCIError("s4golden", 8, "remote log")
	if !errBar.Is(got) || !IsOf(got, errBar) || !stderrors.Is(got, errBar) {
		t.Fatalf("registered code did not map back: %v", got)
	}
	if got.Error() != "remote log: bar failed" {
		t.Fatalf("Error() = %q", got.Error())
	}

	unknown := ABCIError("s4golden", 9999, "remote log")
	cs, code, log := ABCIInfo(unknown, false)
	if cs != "s4golden" || code != 9999 || log != "remote log: unknown" {
		t.Fatalf("unknown code: %s %d %q", cs, code, log)
	}
	if IsOf(unknown, errBar) || IsOf(nil, errBar) {
		t.Fatal("IsOf matched the wrong error")
	}

	// Error.Is matches by identity along the Cause chain, not by code.
	same := &Error{codespace: "s4golden", code: 8, desc: "bar failed"}
	if errBar.Is(same) || errBar.Is(Wrap(same, "ctx")) {
		t.Fatal("Error.Is must compare identity, not codespace and code")
	}
}

func TestConsensusGRPCStatus(t *testing.T) {
	errBaz := Register("s4golden", 10, "baz failed")
	st, ok := grpcstatus.FromError(Wrap(errBaz, "ctx"))
	if !ok || st.Code() != grpccodes.Unknown ||
		st.Message() != "codespace s4golden code 10: baz failed: ctx" {
		t.Fatalf("status = %v %v", ok, st)
	}
	st, _ = grpcstatus.FromError(Wrap(stderrors.New("boom"), "ctx"))
	if st.Code() != grpccodes.Unknown || st.Message() != "ctx" {
		t.Fatalf("status = %v", st)
	}
}

func TestConsensusRecover(t *testing.T) {
	run := func() (err error) {
		defer Recover(&err)
		panic("kaboom")
	}
	cs, code, log := ABCIInfo(run(), false)
	if cs != "undefined" || code != 111222 || log != "kaboom: panic" {
		t.Fatalf("recovered: %s %d %q", cs, code, log)
	}
}
