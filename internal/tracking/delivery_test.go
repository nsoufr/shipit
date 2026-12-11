package tracking

import (
	json "encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func TestDeploymentOutputValidation(t *testing.T) {
	revision := strings.Repeat("c", 40)
	if validDeliveryEvidence(make([]string, 13)) {
		t.Fatal("oversized evidence list passed")
	}
	for _, bad := range []string{
		"", "null", `{"state":"pending","extra":true}`, `{"state":"unknown","state":"pending"}`,
		`{"state":"deployed"}`, `{"state":"changed"}`, `{"state":"pending","deployed_revision":"short"}`,
		`{"state":"pending","deployment_id":"\u0001"}`, `{"state":"pending","evidence":[""]}`,
		`{"state":"pending","targets":[{"service":"one","environment":"prod","state":"strange","evidence":["unverified"]}]}`,
		`{"state":"pending","targets":[{"service":"one","environment":"prod","state":"unknown","evidence":[]}]}`,
	} {
		t.Run(fmt.Sprintf("%q", bad[:min(30, len(bad))]), func(t *testing.T) {
			var result DeliveryResult
			if json.Unmarshal([]byte(bad), &result, json.RejectUnknownMembers(true)) == nil && result.valid() {
				t.Fatalf("malformed archived result was accepted: %s", bad)
			}
		})
	}
	result := DeliveryResult{State: DeliveryDeployed, Revision: revision, DeploymentID: "fixture", Evidence: []string{"rollout"}}
	result.Targets = []DeliveryTarget{
		{Service: "app", Environment: "prod", State: DeliveryDeployed, Revision: revision, Evidence: []string{"app rollout"}},
		{Service: "db", Environment: "test", State: DeliveryDeployed, Revision: revision, Evidence: []string{"db rollout"}},
		{Service: "app", Environment: "test", State: "not_applicable", Evidence: []string{"no test app"}},
		{Service: "db", Environment: "prod", State: "not_applicable", Evidence: []string{"no prod db"}},
	}
	raw, err := json.Marshal(result)
	require(t, err)
	var parsed DeliveryResult
	require(t, json.Unmarshal(raw, &parsed, json.RejectUnknownMembers(true)))
	assertEqual(t, parsed.valid(), true)
	if !parsed.confirmsScope([]string{"app", "db"}, []string{"test", "prod"}) {
		t.Fatal("resolved target matrix did not establish complete scope")
	}
	parsed.Targets[3].Service = "app"
	if parsed.confirmsScope([]string{"app", "db"}, []string{"test", "prod"}) {
		t.Fatal("duplicate target hid incomplete scope")
	}
	parsed.Targets[3].Service = "db"
	parsed.Targets[1].Revision = strings.Repeat("d", 40)
	if parsed.confirmsScope([]string{"app", "db"}, []string{"test", "prod"}) {
		t.Fatal("different deployed revision was treated as target proof")
	}
}

func damageDeliveryFixture(t *testing.T, db *store.Store, namespace, key string, raw []byte) {
	t.Helper()
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: raw, Delete: raw == nil}}, []store.NewEvent{{Namespace: "fixture.delivery"}}))
}
