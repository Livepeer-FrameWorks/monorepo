package withheld

import (
	"context"
	"errors"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

type fakeSource struct {
	keys []string
	err  error
}

func (f *fakeSource) ListWithheldAssetKeys(context.Context) (*commodorepb.ListWithheldAssetKeysResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &commodorepb.ListWithheldAssetKeysResponse{AssetKeys: f.keys}, nil
}

func TestSetRefreshKeepsLastListOnFailure(t *testing.T) {
	source := &fakeSource{keys: []string{"stream-1", "clip-hash"}}
	set := New(source, logging.NewLogger())
	if set.Withheld("stream-1") {
		t.Fatal("unloaded set withheld a key")
	}
	if err := set.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !set.Withheld("stream-1") || !set.Withheld("clip-hash") || set.Withheld("stream-2") {
		t.Fatal("loaded set mismatched")
	}
	source.err = errors.New("unavailable")
	if err := set.Refresh(context.Background()); err == nil {
		t.Fatal("failed refresh reported success")
	}
	if !set.Withheld("stream-1") {
		t.Fatal("failed refresh dropped the loaded list")
	}
	var nilSet *Set
	if nilSet.Withheld("stream-1") {
		t.Fatal("nil set withheld a key")
	}
}
