package local

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalSubscriptionQueryLength(t *testing.T) {
	client := &Local{}
	overlong := "a='" + strings.Repeat("x", 509) + "'"
	_, err := client.Subscribe(t.Context(), "subscriber", overlong)
	require.ErrorContains(t, err, "maximum query length exceeded")
	err = client.Unsubscribe(t.Context(), "subscriber", overlong)
	require.ErrorContains(t, err, "maximum query length exceeded")
}
