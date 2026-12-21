package cloudresource

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDiffDoesNotClearUnmanagedFields(t *testing.T) {
	last := map[string]any{"managed": "before", "removed": true}
	observed := map[string]any{"managed": "drifted", "removed": true, "external": 42}
	require.Equal(t, map[string]any{"managed": "before", "removed": nil}, Diff(last, observed, map[string]any{"managed": "before"}))
}

func TestFingerprintIsScopedToKeyAndPath(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	original, err := Fingerprint(key, "/properties/first", "secret")
	require.NoError(t, err)
	same, err := Fingerprint(key, "/properties/first", "secret")
	require.NoError(t, err)
	require.Equal(t, original, same)
	otherPath, err := Fingerprint(key, "/properties/second", "secret")
	require.NoError(t, err)
	require.NotEqual(t, original, otherPath)
	_, err = Fingerprint(key[:16], "/properties/first", "secret")
	require.Error(t, err)
}
