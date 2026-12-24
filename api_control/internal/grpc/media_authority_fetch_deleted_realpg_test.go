//go:build schema_verify

package grpc

import (
	"slices"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	mediapb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// The published pair of a deleted stream predates the deletion until its
// obligation is worked off. A cell that asks in that moment, because the source
// disappeared, is told of the deletion.
func TestFetchMediaAuthorityOfDeletedStream_RealPG(t *testing.T) {
	const active, tombstone = mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE, mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_TOMBSTONE
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	f.signAuthority()
	byID := &commodorepb.FetchMediaAuthorityRequest_AuthorityId{AuthorityId: f.pullAuthorityID()}
	fetch := func(cell string, request *commodorepb.FetchMediaAuthorityRequest) ([]mediapb.AuthorityLifecycle, error) {
		request.ControlCellId = cell
		response, err := f.server.FetchMediaAuthority(f.service(), request)
		if err != nil {
			return nil, err
		}
		var lifecycles []mediapb.AuthorityLifecycle
		for _, encoded := range response.GetSignedAuthorities() {
			signed, payload := &mediapb.SignedAuthorityEnvelope{}, &mediapb.MediaObjectAuthority{}
			if err = proto.Unmarshal(encoded, signed); err != nil {
				t.Fatal(err)
			}
			if signed.GetEnvelope().GetKind() != mediapb.AuthorityKind_AUTHORITY_KIND_MEDIA_OBJECT {
				continue
			}
			if err = proto.Unmarshal(signed.GetEnvelope().GetPayload(), payload); err != nil {
				t.Fatal(err)
			}
			lifecycles = append(lifecycles, payload.GetLifecycle())
		}
		return lifecycles, nil
	}
	want := func(stage string, request *commodorepb.FetchMediaAuthorityRequest, lifecycle mediapb.AuthorityLifecycle) {
		t.Helper()
		if got, err := fetch("cell-a", request); err != nil || !slices.Equal(got, []mediapb.AuthorityLifecycle{lifecycle}) {
			t.Errorf("%s: fetched %v err=%v, want %s", stage, got, err, lifecycle)
		}
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, f.pullID); err != nil {
			t.Fatal(err)
		}
	}
	publish := func() {
		t.Helper()
		if err := f.compileTenant(); err != nil {
			t.Fatal(err)
		}
		if err := f.compilePull(); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	want("before the deletion", &commodorepb.FetchMediaAuthorityRequest{Lookup: byID}, active)

	exec(`UPDATE commodore.streams SET deleted_at = NOW() WHERE id = $1::uuid`)
	want("marked deleted, by internal name", &commodorepb.FetchMediaAuthorityRequest{
		Lookup: &commodorepb.FetchMediaAuthorityRequest_InternalName{InternalName: f.pullName}}, tombstone)
	want("marked deleted, by authority ID", &commodorepb.FetchMediaAuthorityRequest{Lookup: byID}, tombstone)
}

// A stream without recordings is removed within the delete call, so the row can
// be gone before its tombstone is signed.
func TestFetchMediaAuthorityOfRemovedStream_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	f := newSuspensionFixture(t, db, suspensionWalletKeyA)
	f.signAuthority()
	request := func(cell string) *commodorepb.FetchMediaAuthorityRequest {
		return &commodorepb.FetchMediaAuthorityRequest{ControlCellId: cell,
			Lookup: &commodorepb.FetchMediaAuthorityRequest_AuthorityId{AuthorityId: f.pullAuthorityID()}}
	}
	if err := f.compileTenant(); err != nil {
		t.Fatal(err)
	}
	if err := f.compilePull(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM commodore.streams WHERE id = $1::uuid`, f.pullID); err != nil {
		t.Fatal(err)
	}
	response, err := f.server.FetchMediaAuthority(f.service(), request("cell-a"))
	if err != nil {
		t.Fatalf("fetch of a removed stream = %v", err)
	}
	if got := f.publishedPull().GetLifecycle(); got != mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_TOMBSTONE || len(response.GetSignedAuthorities()) != 2 {
		t.Errorf("published %s, returned %d authorities; want the tenant and a tombstone", got, len(response.GetSignedAuthorities()))
	}
	// A cell that never held it learns nothing about it.
	if other, otherErr := f.server.FetchMediaAuthority(f.service(), request("cell-b")); otherErr != nil || len(other.GetSignedAuthorities()) != 0 {
		t.Errorf("a cell without a grant got %d authorities, err=%v", len(other.GetSignedAuthorities()), otherErr)
	}
	unknown := request("cell-a")
	unknown.Lookup = &commodorepb.FetchMediaAuthorityRequest_AuthorityId{AuthorityId: "live_stream:6f1c7a52-0d0b-4c39-9d1e-0c1f5c3c9b11"}
	if _, err = f.server.FetchMediaAuthority(f.service(), unknown); status.Code(err) != codes.NotFound {
		t.Errorf("fetch of a stream that never existed = %v, want NotFound", err)
	}
}
