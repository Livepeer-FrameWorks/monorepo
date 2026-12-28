package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/cli/pkg/inventory"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeRetentionAuditSource struct {
	manifest *inventory.Manifest
	tenants  []string
	repeat   bool
}

func (f *fakeRetentionAuditSource) Manifest(context.Context) (*inventory.Manifest, error) {
	return f.manifest, nil
}

func (f *fakeRetentionAuditSource) AuditMediaRetention(_ context.Context, entry string, req *foghornpb.AuditMediaRetentionRequest) (*foghornpb.AuditMediaRetentionResponse, error) {
	f.tenants = append(f.tenants, req.GetTenantId())
	until := timestamppb.New(time.Date(2027, 1, 15, 14, 0, 0, 0, time.UTC))
	switch {
	case entry == "foghorn-eu" && !f.repeat:
		return nil, errors.New("cell unreachable")
	case req.GetAfterArtifactHash() == "":
		return &foghornpb.AuditMediaRetentionResponse{Checked: 200, NextArtifactHash: "m", Mismatches: []*foghornpb.MediaRetentionMismatch{
			{TenantId: "t", ArtifactHash: "chap", ArtifactType: "chapter", RecordingHash: "rec", Status: "ready", RetentionUntil: until, ChoiceKnown: true},
			{TenantId: "t", ArtifactHash: "gone", ArtifactType: "dvr", Status: "deleted", RetentionUntil: until, ChoiceKnown: true, ChosenUntil: timestamppb.New(until.AsTime().AddDate(1, 0, 0))},
		}}, nil
	case f.repeat:
		return &foghornpb.AuditMediaRetentionResponse{NextArtifactHash: req.GetAfterArtifactHash()}, nil
	}
	return &foghornpb.AuditMediaRetentionResponse{Checked: 5, Mismatches: []*foghornpb.MediaRetentionMismatch{
		{TenantId: "t", ArtifactHash: "murky", ArtifactType: "clip", Status: "ready", RetentionUntil: until},
	}}, nil
}

func TestMediaRetentionDiagnoseReadsEveryPageOfEveryCell(t *testing.T) {
	src := &fakeRetentionAuditSource{manifest: perCellFoghornManifest()}
	var out bytes.Buffer
	err := runMediaRetentionDiagnose(t.Context(), &out, src, "operator-jwt", "", "tenant-1", false)
	if err == nil || !strings.Contains(err.Error(), "1 of 2") {
		t.Fatalf("error = %v, want one of two cells failed", err)
	}
	for _, want := range []string{
		"cell unreachable",
		"chapter chap tenant=t status=ready retention_until=2027-01-15T14:00:00Z chosen=forever recording=rec",
		"dvr gone tenant=t status=deleted retention_until=2027-01-15T14:00:00Z chosen=2028-01-15T14:00:00Z",
		"clip murky tenant=t status=ready retention_until=2027-01-15T14:00:00Z chosen=unknown",
		"3 of 205 with a date differ or are unknown",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	for _, tenant := range src.tenants {
		if tenant != "tenant-1" {
			t.Errorf("a cell was asked for tenant %q", tenant)
		}
	}
}

func TestMediaRetentionDiagnoseJSONAndRepeatedPage(t *testing.T) {
	src := &fakeRetentionAuditSource{manifest: perCellFoghornManifest()}
	var out bytes.Buffer
	if err := runMediaRetentionDiagnose(t.Context(), &out, src, "operator-jwt", "foghorn-us", "", true); err != nil {
		t.Fatal(err)
	}
	var cells []mediaRetentionCell
	if err := json.Unmarshal(out.Bytes(), &cells); err != nil || len(cells) != 1 || cells[0].Checked != 205 || len(cells[0].Mismatches) != 3 || cells[0].Mismatches[0].Choice != "forever" {
		t.Fatalf("cells = %+v (%v)", cells, err)
	}
	src.repeat = true
	if err := runMediaRetentionDiagnose(t.Context(), &out, src, "operator-jwt", "foghorn-us", "", true); err == nil || !strings.Contains(out.String(), "repeated a page") {
		t.Fatalf("a repeated page passed: %v", err)
	}
	if err := runMediaRetentionDiagnose(t.Context(), &out, src, "", "", "", true); err == nil {
		t.Fatal("ran without an operator session")
	}
}
