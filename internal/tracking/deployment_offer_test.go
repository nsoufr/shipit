package tracking

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
)

func TestOnboardingOfferAtomicReplayAndCollision(t *testing.T) {
	local, db := backendFixture(t)
	owner := project.ID(strings.Repeat("a", 64))
	createProject(t, local, owner)
	clocked := make(chan struct{}, 2)
	release := make(chan struct{})
	contended := NewLocal(db, func() time.Time {
		clocked <- struct{}{}
		<-release
		return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	})
	var results [2]InboxEntry
	var errs [2]error
	var writes sync.WaitGroup
	for i := range results {
		writes.Go(func() {
			results[i], errs[i] = contended.EnsureDeploymentProbeOffer(owner)
		})
	}
	<-clocked
	<-clocked
	close(release)
	writes.Wait()
	if errs[0] != nil || errs[1] != nil || !reflect.DeepEqual(results[0], results[1]) ||
		results[0].ID != DeploymentProbeOfferID(owner) {
		t.Fatalf("contended offer: %+v, %v", results, errs)
	}
	page, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("contended offer created more than one visible entry: %+v, %v", page, err)
	}

	other := project.ID(strings.Repeat("b", 64))
	createProject(t, local, other)
	draft := InboxDraft{Kind: InboxNotification, Message: "Personal note"}
	foreign, err := local.createInboxEntry(other, DeploymentProbeOfferID(other), draft)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.EnsureDeploymentProbeOffer(other); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign offer ID collision: %v", err)
	}
	preserved, err := local.GetInboxEntry(other, foreign.ID)
	if err != nil || !reflect.DeepEqual(preserved, foreign) {
		t.Fatalf("collision changed foreign note: %+v, %v", preserved, err)
	}
	missing := project.ID(strings.Repeat("c", 64))
	if _, err := local.EnsureDeploymentProbeOffer(missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("offer with no project: %v", err)
	}
}
