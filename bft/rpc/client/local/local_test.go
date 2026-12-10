package local

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalSubscriptionQueryLength(t *testing.T) {
	client := &Local{}
	for _, test := range []struct{ query, message string }{
		{strings.Repeat("!", 513), "maximum query length exceeded"},
		{"a='" + strings.Repeat("x", 508) + "'", "maximum canonical query length exceeded"},
	} {
		_, err := client.Subscribe(t.Context(), "subscriber", test.query)
		require.ErrorContains(t, err, test.message)
		err = client.Unsubscribe(t.Context(), "subscriber", test.query)
		require.ErrorContains(t, err, test.message)
	}
}
