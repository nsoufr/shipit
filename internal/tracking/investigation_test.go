package tracking

import (
	"encoding/json"
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func investigationWriteFault(t *testing.T, db *store.Store, ns, key string, data any) {
	t.Helper()
	row := store.Change{Namespace: ns, Key: key, Delete: data == nil}
	if data != nil {
		var err error
		row.Value, err = json.Marshal(data)
		require(t, err)
	}
	require(t, db.Write([]store.Change{row}, []store.NewEvent{{Namespace: "fixture", Data: []byte("local receipt fault")}}))
}
