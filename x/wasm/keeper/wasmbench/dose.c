//go:build wasmbench && cgo

#include "_cgo_export.h"

void wasmbenchDoseRoundTrip(void) {
    wasmbenchDoseNoop();
}
