package tracking

import (
	"encoding/json"
	"testing"
)

func tadRaw(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	require(t, err)
	return raw
}
