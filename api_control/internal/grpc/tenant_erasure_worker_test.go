package grpc

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
)

// A renamed outside store would otherwise be erased after the account's
// identity, which finds its entries there, is gone.
func TestStoresErasedByIdentityAreRegistered(t *testing.T) {
	stores, err := erasure.LoadStores()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range erasuresByIdentity {
		if store := stores.Outside[name]; store == nil || store.Rule != erasure.RuleDelete {
			t.Errorf("%q is no outside store that is erased", name)
		}
	}
}

// An operator can only confirm a store without an eraser when the registry says
// where to look.
func TestEveryStoreWithoutAnEraserSaysWhereToLook(t *testing.T) {
	stores, err := erasure.LoadStores()
	if err != nil {
		t.Fatal(err)
	}
	steps, err := tenantErasureSteps()
	if err != nil {
		t.Fatal(err)
	}
	copies := 0
	for _, step := range steps {
		if step.stage != erasureStageCopies {
			continue
		}
		copies++
		if store := stores.Outside[step.name]; store == nil || store.Check == "" {
			t.Errorf("%s has no check in stores.yaml", step.name)
		}
	}
	if copies != 6 {
		t.Errorf("%d stores without an eraser, want 6", copies)
	}
}
