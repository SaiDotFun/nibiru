package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateContractJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		json string
		want error
	}{
		{name: "nested objects", json: `{"a":[{"label":"\ud83d\ude00"},{"label":"café"}]}`},
		{name: "empty input", want: ErrInvalid},
		{name: "invalid syntax", json: `{"a":`, want: ErrInvalid},
		{name: "invalid UTF-8", json: "\"\xff\"", want: ErrInvalid},
		{name: "unpaired UTF-16 surrogate", json: `"\ud800"`, want: ErrInvalid},
		{name: "duplicate keys", json: `{"a":1,"a":2}`, want: ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, ValidateContractJSON([]byte(tc.json)), tc.want)
		})
	}
}
