package platformissues

import (
	"slices"
	"strings"
	"unicode/utf8"

	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func validateSave(req *pb.SavePlatformIssueRequest) error {
	content := req.GetContent()
	if content == nil || !contains([]string{"incident", "known_issue"}, content.GetKind()) ||
		!contains([]string{"investigating", "identified", "monitoring", "resolved"}, content.GetStatus()) {
		return status.Error(codes.InvalidArgument, "choose an issue kind and status")
	}
	fields := []struct {
		name, value string
		max         int
		required    bool
	}{
		{"title", content.GetTitle(), 160, true},
		{"impact summary", content.GetImpactSummary(), 1600, req.GetPublish()},
		{"update message", content.GetMessage(), 1300, req.GetPublish()},
		{"workaround", content.GetWorkaround(), 500, false},
		{"internal reference", req.GetInternalReference(), 500, false},
	}
	for _, field := range fields {
		if (field.required && strings.TrimSpace(field.value) == "") ||
			!utf8.ValidString(field.value) || strings.ContainsRune(field.value, 0) || utf8.RuneCountInString(field.value) > field.max {
			return status.Errorf(codes.InvalidArgument, "%s must be valid text up to %d characters", field.name, field.max)
		}
	}
	if req.GetOwnerId() != "" {
		if _, err := parseID(req.GetOwnerId(), "ownerId"); err != nil {
			return err
		}
	}
	if len(req.GetLinkedIncidentIds()) > 10 || len(content.GetScope()) > 12 {
		return status.Error(codes.InvalidArgument, "too many incident links or impact entries")
	}
	if req.GetAlreadyAnnounced() && !req.GetPublish() {
		return status.Error(codes.InvalidArgument, "manual announcement requires publication")
	}
	if req.GetPublish() && len(content.GetScope()) == 0 {
		return status.Error(codes.InvalidArgument, "add at least one affected component")
	}
	type scopeKey struct{ component, region string }
	seen := make(map[scopeKey]bool, len(content.GetScope()))
	for _, scope := range content.GetScope() {
		key := scopeKey{scope.GetComponent(), scope.GetRegion()}
		if seen[key] || !contains([]string{"ingest", "playback", "dvr", "vod", "api", "analytics"}, key.component) ||
			!contains([]string{"global", "unknown", "us", "europe", "asia_pacific"}, key.region) ||
			!contains([]string{"advisory", "degraded", "outage"}, scope.GetImpact()) {
			return status.Error(codes.InvalidArgument, "impact entries must have unique, approved components and regions")
		}
		seen[key] = true
	}
	for _, stamp := range []*timestamppb.Timestamp{content.GetAffectedFrom(), content.GetAffectedTo(), content.GetNextUpdateAt()} {
		if stamp != nil && stamp.CheckValid() != nil {
			return status.Error(codes.InvalidArgument, "enter valid UTC timestamps")
		}
	}
	if from, to := content.GetAffectedFrom(), content.GetAffectedTo(); from != nil && to != nil && to.AsTime().Before(from.AsTime()) {
		return status.Error(codes.InvalidArgument, "affected window ends before it starts")
	}
	return nil
}

func contains(values []string, value string) bool { return slices.Contains(values, value) }
