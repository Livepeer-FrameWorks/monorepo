package resources

import (
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"testing"
)

func TestMarketplaceEntryToDetail_FullMapping(t *testing.T) {
	description := "Edge cluster in us-east"
	utilization := 73.5
	owner := "FrameWorks Ops"

	entry := &quartermasterpb.MarketplaceClusterEntry{
		ClusterId:            "cluster-1",
		ClusterName:          "Virginia Edge",
		ShortDescription:     &description,
		Visibility:           quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC,
		PricingModel:         quartermasterpb.ClusterPricingModel_CLUSTER_PRICING_MONTHLY,
		MonthlyPriceCents:    4999,
		RequiresApproval:     true,
		OwnerName:            &owner,
		MaxConcurrentStreams: 42,
		MaxConcurrentViewers: 12000,
		CurrentUtilization:   &utilization,
		IsSubscribed:         true,
		SubscriptionStatus:   quartermasterpb.ClusterSubscriptionStatus_SUBSCRIPTION_STATUS_ACTIVE,
		IsEligible:           true,
	}

	got := marketplaceEntryToDetail(entry)

	if got.ClusterID != "cluster-1" {
		t.Fatalf("ClusterID: got %q, want %q", got.ClusterID, "cluster-1")
	}
	if got.UntrustedUserContent == nil || got.UntrustedUserContent.Notice == "" {
		t.Fatalf("UntrustedUserContent: got %+v, want operator text with a notice", got.UntrustedUserContent)
	}
	wantFields := map[string]string{"cluster_name": "Virginia Edge", "description": description, "owner_name": owner}
	for name, want := range wantFields {
		if value := got.UntrustedUserContent.Fields[name]; value != want {
			t.Fatalf("untrusted %s: got %q, want %q", name, value, want)
		}
	}
	if got.ClusterType != "CLUSTER_VISIBILITY_PUBLIC" {
		t.Fatalf("ClusterType: got %q, want %q", got.ClusterType, "CLUSTER_VISIBILITY_PUBLIC")
	}
	if got.PricingModel != "CLUSTER_PRICING_MONTHLY" {
		t.Fatalf("PricingModel: got %q, want %q", got.PricingModel, "CLUSTER_PRICING_MONTHLY")
	}
	if got.MonthlyPriceCents != 4999 {
		t.Fatalf("MonthlyPriceCents: got %d, want %d", got.MonthlyPriceCents, 4999)
	}
	if !got.RequiresApproval {
		t.Fatal("RequiresApproval: got false, want true")
	}
	if got.MaxStreams != 42 {
		t.Fatalf("MaxStreams: got %d, want %d", got.MaxStreams, 42)
	}
	if got.MaxViewers != 12000 {
		t.Fatalf("MaxViewers: got %d, want %d", got.MaxViewers, 12000)
	}
	if got.Utilization != utilization {
		t.Fatalf("Utilization: got %v, want %v", got.Utilization, utilization)
	}
	if !got.IsSubscribed {
		t.Fatal("IsSubscribed: got false, want true")
	}
	if got.SubscriptionStatus != "SUBSCRIPTION_STATUS_ACTIVE" {
		t.Fatalf("SubscriptionStatus: got %q, want %q", got.SubscriptionStatus, "SUBSCRIPTION_STATUS_ACTIVE")
	}
	if !got.IsEligible {
		t.Fatal("IsEligible: got false, want true")
	}
}

func TestMarketplaceEntryToDetail_OptionalAndEligibilityRules(t *testing.T) {
	denialReason := "billing tier does not allow this cluster"

	entry := &quartermasterpb.MarketplaceClusterEntry{
		ClusterId:          "cluster-2",
		ClusterName:        "Private Compute",
		Visibility:         quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE,
		PricingModel:       quartermasterpb.ClusterPricingModel_CLUSTER_PRICING_METERED,
		IsEligible:         true,
		SubscriptionStatus: quartermasterpb.ClusterSubscriptionStatus_SUBSCRIPTION_STATUS_UNSPECIFIED,
		DenialReason:       &denialReason,
	}

	got := marketplaceEntryToDetail(entry)

	if fields := got.UntrustedUserContent.Fields; len(fields) != 1 || fields["cluster_name"] != "Private Compute" {
		t.Fatalf("untrusted fields: got %v, want only cluster_name", fields)
	}
	if got.SubscriptionStatus != "" {
		t.Fatalf("SubscriptionStatus: got %q, want empty string", got.SubscriptionStatus)
	}
	if got.IsEligible {
		t.Fatal("IsEligible: got true, want false when denial_reason is present")
	}
}
