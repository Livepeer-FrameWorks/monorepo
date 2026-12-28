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
