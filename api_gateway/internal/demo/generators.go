package demo

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"time"

	"frameworks/api_gateway/graph/model"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	infra "github.com/Livepeer-FrameWorks/monorepo/pkg/models"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	signalmanpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/signalman"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	DemoTenantID          = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	DemoUserID            = "5eedface-5e1f-da7a-face-5e1fda7a0001"
	DemoStreamID          = "5eedfeed-11fe-ca57-feed-11feca570001"
	DemoStreamInternal    = "demo_live_stream_001"
	DemoStreamKey         = "sk_demo_live_stream_primary_key"
	DemoPlaybackID        = "pb_demo_live_001"
	DemoCentralClusterID  = "central-primary"
	DemoMediaClusterID    = "demo-media"
	DemoSelfHostedCluster = "demo-selfhosted"
	DemoVodHash           = "c3d4e5f678901234567890123456abcd"
	DemoVodPlaybackID     = "vod1a2b3c4d5e6fg"
)

const (
	demoProcessesLive        = `[{"process":"AV","codec":"opus","track_inhibit":"audio=opus","track_select":"audio=all&video=none&subtitle=none&meta=none","x-LSP-name":"Audio to Opus"},{"process":"AV","codec":"AAC","track_inhibit":"audio=aac","track_select":"audio=all&video=none&subtitle=none&meta=none","x-LSP-name":"Audio to AAC"},{"process":"Thumbs","track_select":"video=lowres","x-LSP-name":"Thumbnail Sprites"}]`
	demoProcessesDVR         = `[{"process":"Thumbs","track_select":"video=maxbps","track_inhibit":"meta=thumbvtt","inconsequential":true,"exit_unmask":true,"x-LSP-name":"DVR Thumbnail Sprites"}]`
	demoProcessesClip        = `[{"process":"Thumbs","track_select":"video=maxbps","track_inhibit":"meta=thumbvtt","inconsequential":true,"exit_unmask":true,"x-LSP-name":"Clip Thumbnail Sprites"}]`
	demoProcessesDVRFinalize = `[{"process":"Thumbs","track_select":"video=maxbps","track_inhibit":"meta=thumbvtt","inconsequential":true,"exit_unmask":true,"x-LSP-name":"DVR Chapter Thumbnail Sprites"}]`
	demoProcessesVOD         = `[{"process":"AV","codec":"opus","track_inhibit":"audio=opus","track_select":"audio=all&video=none&subtitle=none&meta=none"},{"process":"AV","codec":"AAC","track_inhibit":"audio=aac","track_select":"audio=all&video=none&subtitle=none&meta=none"},{"process":"Thumbs","track_select":"video=maxbps","track_inhibit":"meta=thumbvtt","inconsequential":true,"exit_unmask":true}]`
)

// GenerateStreams creates realistic demo stream data
func GenerateStreams() []*commodorepb.Stream {
	now := time.Now()

	return []*commodorepb.Stream{
		{
			StreamId:       DemoStreamID,
			InternalName:   DemoStreamInternal,
			Title:          "Live: FrameWorks Demo Stream",
			Description:    "Demonstrating live streaming capabilities",
			StreamKey:      DemoStreamKey,
			PlaybackId:     DemoPlaybackID,
			IsLive:         true,
			Status:         "live",
			IsRecording:    true,
			LiveVideoAbr:   "INHERIT",
			CurrentViewers: 47,
			PeakViewers:    89,
			TotalViews:     1247,
			Duration:       7200, // 2 hours in seconds
			StartedAt:      timestamppb.New(now.Add(-2 * time.Hour)),
			CreatedAt:      timestamppb.New(now.Add(-24 * time.Hour)),
			UpdatedAt:      timestamppb.New(now.Add(-5 * time.Minute)),
		},
		{
			StreamId:       "00000000-0000-0000-0000-000000000002",
			InternalName:   "demo_offline_stream_002",
			Title:          "Gaming Stream Setup",
			Description:    "Getting ready for tonight's gaming session",
			StreamKey:      "sk_demo_offline_f6g7h8i9j0k1",
			PlaybackId:     "pb_demo_offline_m3n4o5",
			IsLive:         false,
			Status:         "offline",
			IsRecording:    false,
			LiveVideoAbr:   "INHERIT",
			CurrentViewers: 0,
			PeakViewers:    0,
			TotalViews:     0,
			Duration:       0,
			CreatedAt:      timestamppb.New(now.Add(-24 * time.Hour)),
			UpdatedAt:      timestamppb.New(now.Add(-1 * time.Hour)),
		},
		{
			StreamId:       "00000000-0000-0000-0000-000000000003",
			InternalName:   "demo_recording_stream_003",
			Title:          "Product Demo Recording",
			Description:    "Recording a product demo for the marketing team",
			StreamKey:      "sk_demo_rec_l2m3n4o5p6q7",
			PlaybackId:     "pb_demo_rec_r8s9t0",
			IsLive:         true,
			Status:         "recording",
			IsRecording:    true,
			LiveVideoAbr:   "INHERIT",
			CurrentViewers: 3,
			PeakViewers:    5,
			TotalViews:     12,
			Duration:       3600, // 1 hour in seconds
			StartedAt:      timestamppb.New(now.Add(-1 * time.Hour)),
			CreatedAt:      timestamppb.New(now.Add(-6 * time.Hour)),
			UpdatedAt:      timestamppb.New(now.Add(-10 * time.Minute)),
		},
		{
			StreamId:       "00000000-0000-0000-0000-000000000004",
			InternalName:   "demo_ended_stream_004",
			Title:          "Weekly Team Standup",
			Description:    "Our weekly development team standup meeting",
			StreamKey:      "sk_demo_ended_u1v2w3x4y5z6",
			PlaybackId:     "pb_demo_ended_a7b8c9",
			IsLive:         false,
			Status:         "ended",
			IsRecording:    false,
			LiveVideoAbr:   "INHERIT",
			CurrentViewers: 0,
			PeakViewers:    28,
			TotalViews:     45,
			Duration:       1800, // 30 minutes in seconds
			StartedAt:      timestamppb.New(now.Add(-48 * time.Hour)),
			EndedAt:        timestamppb.New(now.Add(-47*time.Hour - 30*time.Minute)),
			CreatedAt:      timestamppb.New(now.Add(-48 * time.Hour)),
			UpdatedAt:      timestamppb.New(now.Add(-36 * time.Hour)),
		},
	}
}

// GenerateStreamAnalyticsSummary creates MV-backed range aggregates for demo mode.
func GenerateStreamAnalyticsSummary(streamID string) *periscopepb.StreamAnalyticsSummary {
	now := time.Now()
	start := now.Add(-7 * 24 * time.Hour)

	return &periscopepb.StreamAnalyticsSummary{
		TenantId:  DemoTenantID,
		StreamId:  streamID,
		TimeRange: &commonpb.TimeRange{Start: timestamppb.New(start), End: timestamppb.New(now)},

		RangeAvgViewers:            42.3,
		RangePeakConcurrentViewers: 128,
		RangeTotalViews:            6123,
		RangeTotalSessions:         4890,
		RangeAvgBufferHealth:       0.96,
		RangeAvgBitrate:            3200,
		RangeAvgFps:                29.9,
		RangePacketLossRate:        0.0004,
		RangeAvgConnectionTime:     312.5,
		RangeViewerHours:           1842.7,
		RangeEgressGb:              532.1,
		RangeAvgSessionSeconds:     231.4,
		RangeAvgBytesPerSession:    1450000.0,
		RangeUniqueViewers:         2814,
		RangeUniqueCountries:       21,
		RangeRebufferCount:         53,
		RangeIssueCount:            18,
		RangeBufferDryCount:        9,
		RangeQuality: &periscopepb.QualityTierSummary{
			Tier_2160PMinutes: 15,
			Tier_1440PMinutes: 130,
			Tier_1080PMinutes: 780,
			Tier_720PMinutes:  260,
			Tier_480PMinutes:  48,
			TierSdMinutes:     12,
			CodecH264Minutes:  930,
			CodecH265Minutes:  315,
			CodecVp9Minutes:   45,
			CodecAv1Minutes:   12,
		},
	}
}

// GenerateStreamAnalyticsSummariesConnection creates demo stream summaries for bulk queries
func GenerateStreamAnalyticsSummariesConnection() *model.StreamAnalyticsSummaryConnection {
	streamIDs := []string{"demo_stream_001", "demo_stream_002", "demo_stream_003", "demo_stream_004", "demo_stream_005"}
	summaries := make([]*periscopepb.StreamAnalyticsSummary, len(streamIDs))
	edges := make([]*model.StreamAnalyticsSummaryEdge, len(streamIDs))

	for i, id := range streamIDs {
		summary := GenerateStreamAnalyticsSummary(id)
		// Vary metrics to make demo data more realistic
		summary.RangeEgressGb = float32(100+i*80) + float32(i)*12.5
		summary.RangeUniqueViewers = int64(500 + i*200)
		summary.RangeTotalViews = int64(1000 + i*500)

		// Add share percentages
		egressShare := float32(20.0 - float64(i)*3)
		viewerShare := float32(18.0 - float64(i)*2.5)
		summary.RangeEgressSharePercent = &egressShare
		summary.RangeViewerSharePercent = &viewerShare

		summaries[i] = summary
		edges[i] = &model.StreamAnalyticsSummaryEdge{
			Cursor: fmt.Sprintf("cursor_%d", i),
			Node:   summary,
		}
	}

	return &model.StreamAnalyticsSummaryConnection{
		Edges:      edges,
		Nodes:      summaries,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(summaries),
	}
}

// GenerateViewerCountTimeSeries creates demo time-bucketed viewer counts for charts
func GenerateViewerCountTimeSeries() []*periscopepb.ViewerCountBucket {
	now := time.Now()
	buckets := make([]*periscopepb.ViewerCountBucket, 24)

	// Simulate viewer count over last 24 buckets (5 min each = 2 hours)
	viewerCounts := []int32{12, 15, 23, 34, 45, 67, 89, 85, 78, 92, 87, 76, 65, 58, 71, 69, 54, 47, 39, 31, 28, 35, 42, 55}

	for i, count := range viewerCounts {
		buckets[i] = &periscopepb.ViewerCountBucket{
			Timestamp:   timestamppb.New(now.Add(-time.Duration(23-i) * 5 * time.Minute)),
			ViewerCount: count,
			StreamId:    "demo_live_stream_001",
		}
	}

	return buckets
}

// GenerateBillingTiers creates demo billing tier data
func GenerateBillingTiers() []*purserpb.BillingTier {
	tiers := []*purserpb.BillingTier{
		{
			Id:          "tier_demo_payg",
			TierName:    "payg",
			DisplayName: "Pay As You Go",
			Description: "Prepaid account balance. Pay per delivered minute, no subscription.",
			BasePrice:   0.00,
			Currency:    "EUR",
			Features: &purserpb.BillingFeatures{
				SupportLevel: "community",
			},
			PricingRules: demoPricingRulesForTier("payg"),
			Entitlements: map[string]string{},
			TierLevel:    0,
			IsActive:     true,
			IsEnterprise: false,
		},
		{
			Id:          "tier_demo_free",
			TierName:    "free",
			DisplayName: "Free",
			Description: "Hosted plan with 10K delivered mins, 10 GB storage, 3 streams and 200 viewers. Livepeer transcoding.",
			BasePrice:   0.00,
			Currency:    "EUR",
			Features: &purserpb.BillingFeatures{
				SupportLevel: "community",
			},
			PricingRules: []*purserpb.PricingRule{},
			Entitlements: map[string]string{"recording_retention_days": "30"},
			TierLevel:    1,
			IsActive:     true,
			IsEnterprise: false,
		},
		{
			Id:          "tier_demo_supporter",
			TierName:    "supporter",
			DisplayName: "Supporter",
			Description: "120K delivered mins, hosted load balancer, custom subdomain.",
			BasePrice:   79.00,
			Currency:    "EUR",
			Features: &purserpb.BillingFeatures{
				SupportLevel: "business_hours",
			},
			PricingRules: demoPricingRulesForTier("supporter"),
			Entitlements: map[string]string{"recording_retention_days": "0"},
			TierLevel:    2,
			IsActive:     true,
			IsEnterprise: false,
		},
		{
			Id:          "tier_demo_developer",
			TierName:    "developer",
			DisplayName: "Developer",
			Description: "500K delivered mins, lower overage rates, team features as they ship.",
			BasePrice:   249.00,
			Currency:    "EUR",
			Features: &purserpb.BillingFeatures{
				SupportLevel: "business_hours",
			},
			PricingRules: demoPricingRulesForTier("developer"),
			Entitlements: map[string]string{"recording_retention_days": "0"},
			TierLevel:    3,
			IsActive:     true,
			IsEnterprise: false,
		},
		{
			Id:          "tier_demo_production",
			TierName:    "production",
			DisplayName: "Production",
			Description: "2M delivered mins, lowest overage rates, dedicated processing allocation.",
			BasePrice:   999.00,
			Currency:    "EUR",
			Features: &purserpb.BillingFeatures{
				SupportLevel: "business_hours",
			},
			PricingRules: demoPricingRulesForTier("production"),
			Entitlements: map[string]string{"recording_retention_days": "0"},
			TierLevel:    4,
			IsActive:     true,
			IsEnterprise: false,
		},
		{
			Id:          "tier_demo_enterprise",
			TierName:    "enterprise",
			DisplayName: "Enterprise",
			Description: "Custom capacity, private deployments, dedicated support, custom SLAs.",
			BasePrice:   0.00,
			Currency:    "EUR",
			Features: &purserpb.BillingFeatures{
				SupportLevel:           "dedicated",
				Sla:                    true,
				ProcessingCustomizable: true,
			},
			PricingRules: []*purserpb.PricingRule{},
			Entitlements: map[string]string{},
			TierLevel:    5,
			IsActive:     true,
			IsEnterprise: true,
		},
	}
	for _, tier := range tiers {
		setDemoBillingTierProcesses(tier)
	}
	return tiers
}

func setDemoBillingTierProcesses(tier *purserpb.BillingTier) {
	tier.ProcessesLive = demoProcessesLive
	tier.ProcessesDvr = demoProcessesDVR
	tier.ProcessesClip = demoProcessesClip
	tier.ProcessesDvrFinalize = demoProcessesDVRFinalize
	tier.ProcessesVod = demoProcessesVOD
}

// GenerateInvoices creates demo invoice data
func GenerateInvoices() []*purserpb.Invoice {
	now := time.Now()
	periodStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	periodEnd := periodStart.AddDate(0, 1, 0)

	codecSeconds1 := map[string]interface{}{"h264": 3600.0, "hevc": 100.0, "vp9": 800.0, "av1": 366.2, "aac": 150.0, "opus": 50.0}
	processSeconds1 := map[string]interface{}{"Livepeer": 3245.7, "AV": 1820.5}
	usageDetails1, _ := structpb.NewStruct(map[string]interface{}{
		"delivered_minutes":       42500.0,
		"storage_gb_seconds_cold": 39945600.0,
		"stream_runtime_seconds":  153000.0,
		"media_seconds":           5066.2,
		"codec_seconds":           codecSeconds1,
		"process_seconds":         processSeconds1,
		"tier_info": map[string]interface{}{
			"tier_name":        "developer",
			"display_name":     "Developer",
			"base_price":       249.00,
			"metering_enabled": true,
		},
	})

	// Build usage details for second invoice
	codecSeconds2 := map[string]interface{}{"h264": 2700.0, "hevc": 75.0, "vp9": 550.0, "av1": 265.0, "aac": 120.0, "opus": 40.0}
	processSeconds2 := map[string]interface{}{"Livepeer": 2405.0, "AV": 1345.0}
	usageDetails2, _ := structpb.NewStruct(map[string]interface{}{
		"delivered_minutes":       35000.0,
		"storage_gb_seconds_cold": 49932000.0,
		"stream_runtime_seconds":  126000.0,
		"media_seconds":           3750.0,
		"codec_seconds":           codecSeconds2,
		"process_seconds":         processSeconds2,
		"tier_info": map[string]interface{}{
			"tier_name":        "developer",
			"display_name":     "Developer",
			"base_price":       249.00,
			"metering_enabled": true,
		},
	})

	invoices := []*purserpb.Invoice{
		{
			Id:                   "inv_demo_current_001",
			TenantId:             DemoTenantID,
			Amount:               249.46,
			BaseAmount:           249.00,
			MeteredAmount:        0.46,
			GrossMeteredAmount:   0.46,
			PrepaidCreditApplied: 0,
			Currency:             "EUR",
			Status:               "paid",
			DueDate:              timestamppb.New(now.Add(24 * time.Hour)),
			UsageDetails:         usageDetails1,
			CreatedAt:            timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			UpdatedAt:            timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			PeriodStart:          timestamppb.New(periodStart),
			PeriodEnd:            timestamppb.New(periodEnd),
			LineItems: demoLineItems(
				demoLineSpec{LineKey: "base_subscription", Quantity: "1", IncludedQuantity: "0", BillableQuantity: "1", UnitPrice: "249.00", Total: "249.00"},
				demoLineSpec{LineKey: "meter:delivered_minutes:demo-media:current", Meter: "delivered_minutes", Quantity: "42500", IncludedQuantity: "500000", BillableQuantity: "0", UnitPrice: "0.00052", Total: "0.00", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "tier", PricingLabel: "Subscription tier"},
				demoLineSpec{LineKey: "meter:storage_gb_seconds_cold:demo-media:current", Meter: "storage_gb_seconds_cold", Quantity: "15.2", IncludedQuantity: "0", BillableQuantity: "15.2", UnitPrice: "0.030", Total: "0.46", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "tier", PricingLabel: "Subscription tier", Unit: "gibibyte_month"},
				demoLineSpec{LineKey: "meter:transcode_rendition_seconds:demo-media:current:h264", Meter: "transcode_rendition_seconds", Description: "Transcode renditions", Quantity: "3245.7", IncludedQuantity: "0", BillableQuantity: "3245.7", UnitPrice: "0", Total: "0.00", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "free_unmetered", PricingLabel: "Usage charges waived", Unit: "second", Dimensions: map[string]any{"execution_backend": "livepeer_network", "output_codec": "h264", "track_type": "video", "rendition_profile": "720p"}},
				demoLineSpec{LineKey: "meter:delivered_minutes:demo-selfhosted:current", Meter: "delivered_minutes", Quantity: "8300", IncludedQuantity: "0", BillableQuantity: "8300", UnitPrice: "0.00", Total: "0.00", ClusterID: DemoSelfHostedCluster, ClusterName: "Demo Self-hosted Cluster", ClusterKind: "tenant_private", PricingSource: "self_hosted", PricingLabel: "Self-hosted (no charge)"},
			),
		},
		{
			Id:                   "inv_demo_previous_002",
			TenantId:             DemoTenantID,
			Amount:               249.57,
			BaseAmount:           249.00,
			MeteredAmount:        0.57,
			GrossMeteredAmount:   0.57,
			PrepaidCreditApplied: 0,
			Currency:             "EUR",
			Status:               "paid",
			DueDate:              timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			PaidAt:               timestamppb.New(now.Add(-28 * 24 * time.Hour)),
			UsageDetails:         usageDetails2,
			CreatedAt:            timestamppb.New(now.Add(-60 * 24 * time.Hour)),
			UpdatedAt:            timestamppb.New(now.Add(-28 * 24 * time.Hour)),
			PeriodStart:          timestamppb.New(periodStart.AddDate(0, -1, 0)),
			PeriodEnd:            timestamppb.New(periodStart),
			LineItems: demoLineItems(
				demoLineSpec{LineKey: "base_subscription", Quantity: "1", IncludedQuantity: "0", BillableQuantity: "1", UnitPrice: "249.00", Total: "249.00"},
				demoLineSpec{LineKey: "meter:delivered_minutes:demo-media:previous", Meter: "delivered_minutes", Quantity: "35000", IncludedQuantity: "500000", BillableQuantity: "0", UnitPrice: "0.00052", Total: "0.00", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "tier", PricingLabel: "Subscription tier"},
				demoLineSpec{LineKey: "meter:storage_gb_seconds_cold:demo-media:previous", Meter: "storage_gb_seconds_cold", Quantity: "19", IncludedQuantity: "0", BillableQuantity: "19", UnitPrice: "0.030", Total: "0.57", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "tier", PricingLabel: "Subscription tier", Unit: "gibibyte_month"},
				demoLineSpec{LineKey: "meter:transcode_rendition_seconds:demo-media:previous:h264", Meter: "transcode_rendition_seconds", Description: "Transcode renditions", Quantity: "2405", IncludedQuantity: "0", BillableQuantity: "2405", UnitPrice: "0", Total: "0.00", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "free_unmetered", PricingLabel: "Usage charges waived", Unit: "second", Dimensions: map[string]any{"execution_backend": "livepeer_network", "output_codec": "h264", "track_type": "video", "rendition_profile": "720p"}},
				demoLineSpec{LineKey: "meter:delivered_minutes:demo-selfhosted:previous", Meter: "delivered_minutes", Quantity: "6100", IncludedQuantity: "0", BillableQuantity: "6100", UnitPrice: "0.00", Total: "0.00", ClusterID: DemoSelfHostedCluster, ClusterName: "Demo Self-hosted Cluster", ClusterKind: "tenant_private", PricingSource: "self_hosted", PricingLabel: "Self-hosted (no charge)"},
			),
		},
	}
	for _, inv := range invoices {
		setDemoInvoicePresentment(inv, inv.GetCreatedAt().AsTime())
	}
	return invoices
}

// DemoPresentmentCurrency is the demo tenant's presentment currency, derived
// from its German billing address.
const DemoPresentmentCurrency = "EUR"

// setDemoInvoicePresentment fills the presentment fields of a finalized demo
// invoice. The demo tenant is presented in EUR, so the rate is the identity.
func setDemoInvoicePresentment(inv *purserpb.Invoice, finalizedAt time.Time) {
	cents := int64(math.Round(inv.GetAmount() * 100))
	inv.PresentmentAmountCents = &cents
	inv.PresentmentCurrency = DemoPresentmentCurrency
	inv.PresentmentUnitsPerEur = "1"
	inv.PresentmentReferenceDate = finalizedAt.UTC().Format(time.DateOnly)
	inv.FinalizedAt = timestamppb.New(finalizedAt)
}

// DemoConversion is the identity FX record of an EUR amount charged to the
// demo tenant on the given date.
func DemoConversion(eurCents int64, on time.Time) *purserpb.FxConversion {
	return &purserpb.FxConversion{
		OriginalAmountCents: eurCents,
		OriginalCurrency:    DemoPresentmentCurrency,
		EurAmountCents:      eurCents,
		UnitsPerEur:         "1",
		Source:              "identity",
		ReferenceDate:       on.UTC().Format(time.DateOnly),
	}
}

// GenerateInvoicePreview creates a demo draft invoice for the current period
func GenerateInvoicePreview() *purserpb.Invoice {
	now := time.Now()
	periodStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	periodEnd := periodStart.AddDate(0, 1, 0)

	usageDetails, _ := structpb.NewStruct(map[string]interface{}{
		"delivered_minutes":       250000.2,
		"storage_gb_seconds_cold": 61758000.0,
		"stream_runtime_seconds":  459000.0,
		"ingress_gb":              82.0,
		"egress_gb":               456.78,
		"tier_info": map[string]interface{}{
			"tier_name":        "developer",
			"display_name":     "Developer",
			"base_price":       249.00,
			"metering_enabled": true,
		},
	})

	return &purserpb.Invoice{
		Id:                   "inv_demo_draft_0001",
		TenantId:             DemoTenantID,
		Amount:               249.71,
		BaseAmount:           249.00,
		MeteredAmount:        0.71,
		GrossMeteredAmount:   0.71,
		PrepaidCreditApplied: 0,
		Currency:             "EUR",
		Status:               "draft",
		DueDate:              timestamppb.New(periodEnd.AddDate(0, 0, 14)),
		UsageDetails:         usageDetails,
		CreatedAt:            timestamppb.New(now.Add(-3 * 24 * time.Hour)),
		UpdatedAt:            timestamppb.New(now),
		PeriodStart:          timestamppb.New(periodStart),
		PeriodEnd:            timestamppb.New(periodEnd),
		LineItems: demoLineItems(
			demoLineSpec{LineKey: "base_subscription", Quantity: "1", IncludedQuantity: "0", BillableQuantity: "1", UnitPrice: "249.00", Total: "249.00"},
			demoLineSpec{LineKey: "meter:delivered_minutes:demo-media:draft", Meter: "delivered_minutes", Quantity: "250000", IncludedQuantity: "500000", BillableQuantity: "0", UnitPrice: "0.00052", Total: "0.00", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "tier", PricingLabel: "Subscription tier"},
			demoLineSpec{LineKey: "meter:storage_gb_seconds_cold:demo-media:draft", Meter: "storage_gb_seconds_cold", Quantity: "23.5", IncludedQuantity: "0", BillableQuantity: "23.5", UnitPrice: "0.030", Total: "0.71", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "tier", PricingLabel: "Subscription tier", Unit: "gibibyte_month"},
			demoLineSpec{LineKey: "meter:transcode_rendition_seconds:demo-media:draft:h264", Meter: "transcode_rendition_seconds", Description: "Transcode renditions", Quantity: "3245.7", IncludedQuantity: "0", BillableQuantity: "3245.7", UnitPrice: "0", Total: "0.00", ClusterID: DemoMediaClusterID, ClusterName: "Demo Media Cluster", ClusterKind: "platform_official", PricingSource: "free_unmetered", PricingLabel: "Usage charges waived", Unit: "second", Dimensions: map[string]any{"execution_backend": "livepeer_network", "output_codec": "h264", "track_type": "video", "rendition_profile": "720p"}},
			demoLineSpec{LineKey: "meter:delivered_minutes:demo-selfhosted:draft", Meter: "delivered_minutes", Quantity: "4200", IncludedQuantity: "0", BillableQuantity: "4200", UnitPrice: "0.00", Total: "0.00", ClusterID: DemoSelfHostedCluster, ClusterName: "Demo Self-hosted Cluster", ClusterKind: "tenant_private", PricingSource: "self_hosted", PricingLabel: "Self-hosted (no charge)"},
		),
	}
}

// GenerateLiveUsageSummary creates demo live usage summary with per-codec breakdown
func GenerateLiveUsageSummary() *periscopepb.LiveUsageSummary {
	now := time.Now()
	periodStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())

	return &periscopepb.LiveUsageSummary{
		TenantId:    "00000000-0000-0000-0000-000000000001",
		PeriodStart: timestamppb.New(periodStart),
		PeriodEnd:   timestamppb.New(now),

		// Core metrics
		StreamHours:       68.5,
		EgressGb:          140.3,
		PeakBandwidthMbps: 125.4,
		DisplayStorageGb:  18.4,

		// Per-codec breakdown: Livepeer
		LivepeerH264Seconds: 2340.0,
		LivepeerVp9Seconds:  480.0,
		LivepeerAv1Seconds:  180.0,
		LivepeerHevcSeconds: 120.0,

		// Per-codec breakdown: Native AV
		NativeAvH264Seconds: 840.0,
		NativeAvVp9Seconds:  420.0,
		NativeAvAv1Seconds:  180.0,
		NativeAvHevcSeconds: 120.0,
		NativeAvAacSeconds:  60.0,
		NativeAvOpusSeconds: 60.0,

		// Viewer metrics
		TotalStreams: 42,
		TotalViewers: 1250,
		ViewerHours:  412.5,
		MaxViewers:   347,
		UniqueUsers:  980,

		// Segment/stream counts
		LivepeerSegmentCount:  4280,
		LivepeerUniqueStreams: 38,
		NativeAvSegmentCount:  1650,
		NativeAvUniqueStreams: 22,

		// Geo enrichment
		UniqueCountries: 7,
		UniqueCities:    42,
		GeoBreakdown: []*periscopepb.CountryMetric{
			{CountryCode: "US", ViewerCount: 520, ViewerHours: 185.2, EgressGb: 62.4},
			{CountryCode: "GB", ViewerCount: 180, ViewerHours: 68.5, EgressGb: 24.1},
			{CountryCode: "DE", ViewerCount: 145, ViewerHours: 52.3, EgressGb: 18.7},
			{CountryCode: "CA", ViewerCount: 95, ViewerHours: 38.2, EgressGb: 13.2},
			{CountryCode: "AU", ViewerCount: 65, ViewerHours: 28.4, EgressGb: 9.8},
			{CountryCode: "FR", ViewerCount: 55, ViewerHours: 22.1, EgressGb: 7.3},
			{CountryCode: "JP", ViewerCount: 40, ViewerHours: 17.8, EgressGb: 4.8},
		},

		// Storage lifecycle - artifact counts
		ClipsCreated: 24,
		ClipsDeleted: 8,
		DvrCreated:   15,
		DvrDeleted:   3,
		VodCreated:   7,
		VodDeleted:   2,

		// Storage - hot (bytes)
		ClipBytes: 2_147_483_648,  // 2 GB
		DvrBytes:  5_368_709_120,  // 5 GB
		VodBytes:  10_737_418_240, // 10 GB

		// Storage - cold/frozen (bytes)
		FrozenClipBytes: 1_073_741_824, // 1 GB
		FrozenDvrBytes:  3_221_225_472, // 3 GB
		FrozenVodBytes:  8_589_934_592, // 8 GB

		// Point-in-time artifacts currently synced to S3
		SyncedArtifactCount: 12,
		SyncedArtifactBytes: 4_294_967_296, // 4 GB
	}
}

// GenerateBillingStatus creates demo billing status
func GenerateBillingStatus() *purserpb.BillingStatusResponse {
	now := time.Now()
	nextBilling := now.Add(18 * 24 * time.Hour)

	return &purserpb.BillingStatusResponse{
		TenantId: DemoTenantID,
		Subscription: &purserpb.TenantSubscription{
			Id:                    "sub_demo_123",
			AutomaticPrepaidUsage: true,
			TenantId:              DemoTenantID,
			TierId:                "tier_demo_developer",
			Status:                "active",
			BillingEmail:          "demo@frameworks.network",
			StartedAt:             timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			NextBillingDate:       timestamppb.New(nextBilling),
			BillingPeriodStart:    timestamppb.New(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())),
			BillingPeriodEnd:      timestamppb.New(nextBilling),
			PresentmentCurrency:   DemoPresentmentCurrency,
			CreatedAt:             timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			UpdatedAt:             timestamppb.Now(),
			// Demo subscriptions leave per-tenant overrides empty so the tier's
			// own pricing rules and entitlements apply.
			PricingOverrides:     []*purserpb.PricingRule{},
			EntitlementOverrides: map[string]string{},
			CustomFeatures: &purserpb.BillingFeatures{
				SupportLevel: "business_hours",
			},
		},
		Tier: &purserpb.BillingTier{
			Id:            "tier_demo_developer",
			TierName:      "developer",
			DisplayName:   "Developer",
			Description:   "500K delivered mins, lower overage rates, team features as they ship.",
			BasePrice:     249.00,
			Currency:      "EUR",
			BillingPeriod: "monthly",
			PricingRules:  demoPricingRulesForTier("developer"),
			Entitlements:  map[string]string{"recording_retention_days": "0"},
			Features: &purserpb.BillingFeatures{
				SupportLevel: "business_hours",
			},
			SupportLevel:         "business_hours",
			MeteringEnabled:      true,
			IsActive:             true,
			TierLevel:            3,
			IsEnterprise:         false,
			ProcessesLive:        demoProcessesLive,
			ProcessesDvr:         demoProcessesDVR,
			ProcessesClip:        demoProcessesClip,
			ProcessesDvrFinalize: demoProcessesDVRFinalize,
			ProcessesVod:         demoProcessesVOD,
			CreatedAt:            timestamppb.New(now.Add(-90 * 24 * time.Hour)),
			UpdatedAt:            timestamppb.New(now.Add(-7 * 24 * time.Hour)),
		},
		BillingStatus:      "active",
		EffectiveBasePrice: "249.00",
		NextBillingDate:    timestamppb.New(nextBilling),
		OutstandingAmount:  0.00,
		Currency:           "EUR",
		PendingInvoices:    []*purserpb.Invoice{}, // Empty slice
		RecentPayments:     []*purserpb.Payment{}, // Empty slice
		PaymentMethods:     []string{"card", "crypto_usdc", "crypto_eth"},
	}
}

// GenerateUsageRecords creates demo usage records
// Usage types must match what frontend expects and what Purser stores
func GenerateUsageRecords() []*purserpb.UsageRecord {
	now := time.Now()

	// Define usage type data: type name, value, unit for details
	usageData := []struct {
		usageType  string
		value      float64
		unit       string
		dimensions map[string]interface{}
	}{
		// Core streaming metrics
		{"stream_runtime_seconds", 90000, "second", nil},
		{"ingress_gb", 284, "gibibyte", nil},
		{"egress_gb", 1628, "gibibyte", nil},
		{"storage_gb_seconds_cold", 134100, "gibibyte_second", map[string]interface{}{"storage_backend": "object", "storage_scope": "cold"}},
		{"peak_bandwidth_mbps", 850.5, "megabit_per_second", nil},
		{"total_streams", 1, "stream", nil},
		{"total_viewers", 1847, "viewer", nil},
		{"max_viewers", 342, "viewer", nil},
		{"unique_users", 1203, "user", nil},
		{"transcode_input_seconds", 1820.5, "second", map[string]interface{}{"execution_backend": "native_av", "output_codec": "h264", "track_type": "video"}},
		{"transcode_rendition_seconds", 3245.7, "second", map[string]interface{}{"execution_backend": "livepeer_network", "output_codec": "h264", "track_type": "video", "rendition_profile": "720p"}},
	}

	records := make([]*purserpb.UsageRecord, len(usageData))

	for i, data := range usageData {
		// Build usage details as structpb.Struct
		details := map[string]interface{}{
			"cost": map[string]interface{}{
				"quantity":   data.value,
				"unit_price": 0.5,
				"unit":       data.unit,
			},
		}
		usageDetails, err := structpb.NewStruct(details)
		if err != nil {
			usageDetails = &structpb.Struct{}
		}
		dimensions, err := structpb.NewStruct(data.dimensions)
		if err != nil {
			dimensions = &structpb.Struct{}
		}

		periodStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Add(-time.Duration(i) * time.Hour)
		periodEnd := periodStart.Add(time.Hour)
		records[i] = &purserpb.UsageRecord{
			Id:           "usage_demo_" + now.Format("20060102") + "_" + data.usageType,
			TenantId:     "00000000-0000-0000-0000-000000000001",
			ClusterId:    "cluster_demo_us_west",
			ClusterName:  stringPtr("US West Demo Cluster"),
			UsageType:    data.usageType,
			Unit:         data.unit,
			Dimensions:   dimensions,
			UsageValue:   data.value,
			UsageDetails: usageDetails,
			CreatedAt:    timestamppb.New(now.Add(-time.Duration(i) * time.Hour)),
			PeriodStart:  timestamppb.New(periodStart),
			PeriodEnd:    timestamppb.New(periodEnd),
			Granularity:  "hourly",
		}
	}

	return records
}

// GenerateDeveloperTokens creates demo API tokens
func GenerateDeveloperTokens() []*commodorepb.APITokenInfo {
	now := time.Now()

	return []*commodorepb.APITokenInfo{
		{
			Id:          "token_demo_production",
			TokenName:   "Production API Access",
			Permissions: []string{"streams:read", "streams:write", "analytics:read"},
			Status:      "active",
			LastUsedAt:  timestamppb.New(now.Add(-2 * time.Hour)),
			ExpiresAt:   timestamppb.New(now.Add(365 * 24 * time.Hour)),
			CreatedAt:   timestamppb.New(now.Add(-60 * 24 * time.Hour)),
		},
		{
			Id:          "token_demo_readonly",
			TokenName:   "Analytics Dashboard",
			Permissions: []string{"analytics:read", "streams:read"},
			Status:      "active",
			LastUsedAt:  timestamppb.New(now.Add(-30 * time.Minute)),
			ExpiresAt:   nil, // No expiration
			CreatedAt:   timestamppb.New(now.Add(-30 * 24 * time.Hour)),
		},
		{
			Id:          "token_demo_revoked",
			TokenName:   "Old Integration Token",
			Permissions: []string{"streams:read", "streams:write"},
			Status:      "revoked",
			LastUsedAt:  timestamppb.New(now.Add(-10 * 24 * time.Hour)),
			ExpiresAt:   timestamppb.New(now.Add(30 * 24 * time.Hour)),
			CreatedAt:   timestamppb.New(now.Add(-90 * 24 * time.Hour)),
		},
	}
}

// GenerateTenant creates demo tenant data
func GenerateTenant() *quartermasterpb.Tenant {
	now := time.Now()
	return &quartermasterpb.Tenant{
		Id:                    "00000000-0000-0000-0000-000000000001",
		Name:                  "FrameWorks Demo Organization",
		Subdomain:             stringPtr("demo"),
		PrimaryColor:          "#3B82F6", // Blue
		SecondaryColor:        "#1F2937", // Dark gray
		DeploymentTier:        "edge",
		DeploymentModel:       "multi-region",
		PrimaryDeploymentTier: "edge",
		PrimaryClusterId:      stringPtr("cluster_demo_us_west"),
		IsActive:              true,
		MonitoringEnabled:     true,
		CreatedAt:             timestamppb.New(now.Add(-180 * 24 * time.Hour)),
		UpdatedAt:             timestamppb.New(now.Add(-1 * 24 * time.Hour)),
	}
}

// GenerateCapabilities creates the demo enforced-gate readout: a tenant on a
// capped-retention tier without processing overrides, holding a published
// subdomain, on the two demo clusters.
func GenerateCapabilities() *model.Capabilities {
	maxDays := 30
	return &model.Capabilities{
		Tenant: &model.TenantCapabilities{
			PlatformOperator:       false,
			RecordingRetention:     &model.RecordingRetentionCap{Capped: true, MaxDays: &maxDays},
			ProcessingCustomizable: false,
			CustomSubdomain:        true,
			CustomDomain:           false,
		},
		Clusters: []*quartermasterpb.TenantClusterCapability{
			{
				ClusterId:   "cluster_demo_us_west",
				ClusterName: "US West Demo Cluster",
				Role:        "preferred",
				AccessLevel: "shared",
				Media: &quartermasterpb.ClusterMediaCapabilities{
					Ingest:     true,
					Playback:   true,
					Storage:    true,
					Processing: true,
				},
			},
			{
				ClusterId:   "cluster_demo_eu_west",
				ClusterName: "EU West Demo Cluster",
				Role:        "subscribed",
				AccessLevel: "shared",
				Media: &quartermasterpb.ClusterMediaCapabilities{
					Ingest:     false,
					Playback:   true,
					Storage:    true,
					Processing: false,
				},
			},
		},
		ObservedAt: time.Now(),
	}
}

// GeneratePlatformOverview creates demo platform metrics
func GeneratePlatformOverview() *periscopepb.GetPlatformOverviewResponse {
	now := time.Now()

	return &periscopepb.GetPlatformOverviewResponse{
		TenantId:              "00000000-0000-0000-0000-000000000001",
		TotalStreams:          42,
		ActiveStreams:         7,
		TotalViewers:          1247,
		AverageViewers:        54.2,
		PeakBandwidth:         850.5,
		GeneratedAt:           timestamppb.New(now),
		StreamHours:           284.5,         // ~12 days of streaming
		EgressGb:              1247.8,        // ~1.2 TB egress
		PeakViewers:           342,           // Distinct viewers
		TotalUploadBytes:      52428800000,   // ~50 GB uploaded
		TotalDownloadBytes:    1340000000000, // ~1.2 TB downloaded
		ViewerHours:           4892.5,        // Total accumulated watch time
		DeliveredMinutes:      293550,        // viewerHours * 60
		UniqueViewers:         342,           // Distinct viewer sessions
		IngestHours:           284.5,         // Same as StreamHours (alias)
		PeakConcurrentViewers: 89,            // Max concurrent viewers at any instant
		TotalViews:            8734,          // Total view sessions started
		TimeRange:             &commonpb.TimeRange{Start: timestamppb.New(now.Add(-24 * time.Hour)), End: timestamppb.New(now)},
	}
}

// GenerateStreamSubscriptionEvents creates demo stream subscription events
// Returns model.StreamEvent (canonical live stream event shape)
func GenerateStreamSubscriptionEvents() []*model.StreamEvent {
	now := time.Now()
	live := model.StreamEventSourceLive
	lifecycle := model.StreamEventTypeStreamLifecycleUpdate
	status := model.StreamStatusLive
	return []*model.StreamEvent{
		{
			EventId:   "live:demo_live_stream_001:STREAM_LIFECYCLE_UPDATE:1",
			StreamId:  "demo_live_stream_001",
			NodeId:    stringPtr("node_demo_us_west_01"),
			Type:      lifecycle,
			Status:    &status,
			Timestamp: now,
			Source:    live,
			Payload:   stringPtr(`{"status":"live","total_viewers":47,"uploaded_bytes":125000000,"downloaded_bytes":450000000}`),
		},
		{
			EventId:   "live:demo_live_stream_001:STREAM_LIFECYCLE_UPDATE:2",
			StreamId:  "demo_live_stream_001",
			NodeId:    stringPtr("node_demo_us_west_01"),
			Type:      lifecycle,
			Status:    &status,
			Timestamp: now.Add(30 * time.Second),
			Source:    live,
			Payload:   stringPtr(`{"status":"live","total_viewers":52,"uploaded_bytes":187500000,"downloaded_bytes":675000000}`),
		},
	}
}

// GenerateStreamEvents creates demo stream events for historical connections
func GenerateStreamEvents() []*model.StreamEvent {
	historical := model.StreamEventSourceHistorical
	return []*model.StreamEvent{
		{
			EventId:   "evt_stream_start",
			StreamId:  "demo_live_stream_001",
			NodeId:    stringPtr("node_demo_us_west_01"),
			Type:      model.StreamEventTypeStreamStart,
			Status:    ptrStreamStatus(model.StreamStatusLive),
			Timestamp: time.Now(),
			Details:   stringPtr("{\"note\":\"demo\"}"),
			Source:    historical,
		},
		{
			EventId:   "evt_buffer_update",
			StreamId:  "demo_live_stream_001",
			NodeId:    stringPtr("node_demo_us_west_01"),
			Type:      model.StreamEventTypeBufferUpdate,
			Status:    ptrStreamStatus(model.StreamStatusLive),
			Timestamp: time.Now().Add(30 * time.Second),
			Details:   stringPtr("{\"buffer_health\":95}"),
			Source:    historical,
		},
	}
}

// GenerateViewerMetricsEvents creates demo viewer metrics for subscription
func GenerateViewerMetricsEvents() []*ipcpb.ClientLifecycleUpdate {
	return []*ipcpb.ClientLifecycleUpdate{
		{
			NodeId:          "node_demo_us_west_01",
			InternalName:    "demo_live_stream_001",
			StreamId:        stringPtr("demo_live_stream_001"),
			Action:          "connect",
			Protocol:        "hls",
			Host:            "192.168.1.100",
			SessionId:       stringPtr("sess_demo_001"),
			ConnectionTime:  float32Ptr(45.5),
			BandwidthOutBps: uint64Ptr(2500000),
			BytesDownloaded: uint64Ptr(125000000),
			Timestamp:       time.Now().Unix(),
		},
		{
			NodeId:          "node_demo_us_west_01",
			InternalName:    "demo_live_stream_001",
			StreamId:        stringPtr("demo_live_stream_001"),
			Action:          "connect",
			Protocol:        "webrtc",
			Host:            "192.168.1.101",
			SessionId:       stringPtr("sess_demo_002"),
			ConnectionTime:  float32Ptr(120.3),
			BandwidthOutBps: uint64Ptr(3200000),
			BytesDownloaded: uint64Ptr(384000000),
			Timestamp:       time.Now().Add(30 * time.Second).Unix(),
		},
	}
}

// GenerateConnectionEventSubscriptionEvents creates demo viewer connection events for subscription
func GenerateConnectionEventSubscriptionEvents() []*periscopepb.ConnectionEvent {
	now := time.Now()
	return []*periscopepb.ConnectionEvent{
		{
			EventId:        "conn_demo_001",
			Timestamp:      timestamppb.New(now.Add(-5 * time.Second)),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       DemoStreamID,
			SessionId:      "session_demo_001",
			ConnectionAddr: "192.0.2.1",
			Connector:      "HLS",
			NodeId:         "node_demo_us_west_01",
			CountryCode:    "US",
			City:           "San Francisco",
			Latitude:       37.7749,
			Longitude:      -122.4194,
			EventType:      "connect",
		},
		{
			EventId:                "conn_demo_002",
			Timestamp:              timestamppb.New(now),
			TenantId:               "00000000-0000-0000-0000-000000000001",
			StreamId:               DemoStreamID,
			SessionId:              "session_demo_001",
			ConnectionAddr:         "192.0.2.1",
			Connector:              "HLS",
			NodeId:                 "node_demo_us_west_01",
			CountryCode:            "US",
			City:                   "San Francisco",
			Latitude:               37.7749,
			Longitude:              -122.4194,
			EventType:              "disconnect",
			SessionDurationSeconds: 120,
			BytesTransferred:       15000000,
		},
	}
}

// GenerateStorageEventSubscriptionEvents creates demo storage lifecycle events for subscription
func GenerateStorageEventSubscriptionEvents() []*periscopepb.StorageEvent {
	now := time.Now()
	return []*periscopepb.StorageEvent{
		{
			Id:        "storage_demo_001",
			Timestamp: timestamppb.New(now.Add(-30 * time.Second)),
			TenantId:  "00000000-0000-0000-0000-000000000001",
			StreamId:  "demo_live_stream_001",
			AssetHash: "a1b2c3d4e5f6789012345678901234ab",
			Action:    "sync_started",
			AssetType: "clip",
			SizeBytes: 25000000,
			S3Url:     stringPtr("s3://frameworks-demo/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			LocalPath: stringPtr("/var/lib/mistserver/recordings/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			NodeId:    "node_demo_us_west_01",
		},
		{
			Id:             "storage_demo_002",
			Timestamp:      timestamppb.New(now),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       DemoStreamID,
			AssetHash:      "a1b2c3d4e5f6789012345678901234ab",
			Action:         "synced",
			AssetType:      "clip",
			SizeBytes:      25000000,
			S3Url:          stringPtr("s3://frameworks-demo/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			LocalPath:      stringPtr("/var/lib/mistserver/recordings/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			NodeId:         "node_demo_us_west_01",
			DurationMs:     int64Ptr(1800),
			WarmDurationMs: int64Ptr(120000),
		},
	}
}

// GenerateProcessingEventSubscriptionEvents creates demo processing events for subscription
func GenerateProcessingEventSubscriptionEvents() []*periscopepb.ProcessingUsageRecord {
	now := time.Now()
	return []*periscopepb.ProcessingUsageRecord{
		{
			Id:            "process_demo_001",
			Timestamp:     timestamppb.New(now.Add(-10 * time.Second)),
			TenantId:      "00000000-0000-0000-0000-000000000001",
			NodeId:        "node_demo_us_west_01",
			StreamId:      "demo_live_stream_001",
			ProcessType:   "Livepeer",
			DurationMs:    2000,
			TrackType:     stringPtr("video"),
			Width:         int32Ptr(1920),
			Height:        int32Ptr(1080),
			SegmentNumber: int32Ptr(42),
		},
		{
			Id:                "process_demo_002",
			Timestamp:         timestamppb.New(now),
			TenantId:          "00000000-0000-0000-0000-000000000001",
			NodeId:            "node_demo_us_west_01",
			StreamId:          "demo_live_stream_001",
			ProcessType:       "AV",
			DurationMs:        1000,
			TrackType:         stringPtr("audio"),
			InputCodec:        stringPtr("AAC"),
			OutputCodec:       stringPtr("AAC"),
			OutputFpsMeasured: float64Ptr(30.0),
		},
	}
}

// GenerateTrackListEvents creates demo track list events for subscription
func GenerateTrackListEvents() []*ipcpb.StreamTrackListTrigger {
	return []*ipcpb.StreamTrackListTrigger{
		{
			StreamName: "demo_live_stream_001",
			Tracks: []*ipcpb.StreamTrack{
				{
					TrackName:   "video_main",
					TrackType:   "video",
					Codec:       "H264",
					BitrateKbps: int32Ptr(2500),
					Width:       int32Ptr(1920),
					Height:      int32Ptr(1080),
					Fps:         float64Ptr(30.0),
				},
				{
					TrackName:   "audio_main",
					TrackType:   "audio",
					Codec:       "AAC",
					BitrateKbps: int32Ptr(128),
					Channels:    int32Ptr(2),
					SampleRate:  int32Ptr(48000),
				},
			},
			TotalTracks:     int32Ptr(2),
			VideoTrackCount: int32Ptr(1),
			AudioTrackCount: int32Ptr(1),
			PrimaryWidth:    int32Ptr(1920),
			PrimaryHeight:   int32Ptr(1080),
			PrimaryFps:      float64Ptr(30.0),
		},
		{
			StreamName: "demo_live_stream_001",
			Tracks: []*ipcpb.StreamTrack{
				{
					TrackName:   "video_main",
					TrackType:   "video",
					Codec:       "H264",
					BitrateKbps: int32Ptr(2400),
					Width:       int32Ptr(1920),
					Height:      int32Ptr(1080),
					Fps:         float64Ptr(29.8),
				},
				{
					TrackName:   "audio_main",
					TrackType:   "audio",
					Codec:       "AAC",
					BitrateKbps: int32Ptr(128),
					Channels:    int32Ptr(2),
					SampleRate:  int32Ptr(48000),
				},
				{
					TrackName:   "audio_spanish",
					TrackType:   "audio",
					Codec:       "AAC",
					BitrateKbps: int32Ptr(96),
					Channels:    int32Ptr(2),
					SampleRate:  int32Ptr(44100),
				},
			},
			TotalTracks:     int32Ptr(3),
			VideoTrackCount: int32Ptr(1),
			AudioTrackCount: int32Ptr(2),
			PrimaryWidth:    int32Ptr(1920),
			PrimaryHeight:   int32Ptr(1080),
			PrimaryFps:      float64Ptr(29.8),
		},
	}
}

// GenerateSystemHealthEvents creates demo system health events for subscription
func GenerateSystemHealthEvents() []*ipcpb.NodeLifecycleUpdate {
	ramMax := uint64(16 * 1024 * 1024 * 1024)
	shmTotal := uint64(4 * 1024 * 1024 * 1024)
	diskTotal := uint64(1000 * 1024 * 1024 * 1024)

	return []*ipcpb.NodeLifecycleUpdate{
		{
			NodeId:         "node_demo_us_west_01",
			CpuTenths:      652, // 65.2%
			RamMax:         ramMax,
			RamCurrent:     uint64(float64(ramMax) * 0.785),
			ShmTotalBytes:  shmTotal,
			ShmUsedBytes:   uint64(float64(shmTotal) * 0.20),
			DiskTotalBytes: diskTotal,
			DiskUsedBytes:  uint64(float64(diskTotal) * 0.453),
			UpSpeed:        125000000,
			DownSpeed:      250000000,
			Latitude:       37.7749,
			Longitude:      -122.4194,
			Location:       "San Francisco, CA",
			ActiveStreams:  3,
			IsHealthy:      true,
			EventType:      "node_lifecycle_update",
			Timestamp:      time.Now().Unix(),
		},
		{
			NodeId:         "node_demo_us_west_02",
			CpuTenths:      721, // 72.1%
			RamMax:         ramMax,
			RamCurrent:     uint64(float64(ramMax) * 0.823),
			ShmTotalBytes:  shmTotal,
			ShmUsedBytes:   uint64(float64(shmTotal) * 0.25),
			DiskTotalBytes: diskTotal,
			DiskUsedBytes:  uint64(float64(diskTotal) * 0.387),
			UpSpeed:        100000000,
			DownSpeed:      200000000,
			Latitude:       34.0522,
			Longitude:      -118.2437,
			Location:       "Los Angeles, CA",
			ActiveStreams:  5,
			IsHealthy:      true,
			EventType:      "node_lifecycle_update",
			Timestamp:      time.Now().Add(15 * time.Second).Unix(),
		},
	}
}

// GenerateStreamHealthMetrics creates demo stream health metrics
func GenerateStreamHealthMetrics() []*periscopepb.StreamHealthMetric {
	now := time.Now()
	metrics := make([]*periscopepb.StreamHealthMetric, 0, 50)

	// Base values
	videoWidth := int32(1920)
	videoHeight := int32(1080)
	videoResolution := "1920x1080"
	audioChannels := int32(2)
	audioSampleRate := int32(48000)
	audioBitrate := int32(128)
	qualityTierFull := "1080p30"

	// Generate 50 points over last 4 hours (approx every 5 mins)
	for i := 49; i >= 0; i-- {
		ts := now.Add(-time.Duration(i*5) * time.Minute)

		// Simulate some variation
		// Sine wave for bitrate: 2.5Mbps +/- 0.5Mbps
		variation := math.Sin(float64(i) * 0.2)
		bitrateVal := 2500 + int32(variation*500)

		// Occasional drops (simulated network issues)
		bufferHealth := 0.98
		bufferState := "FULL"
		packetLoss := 0.001
		fps := 30.0

		if i%15 == 0 { // Every 15th point is a "bad" moment
			bitrateVal = 1200
			bufferHealth = 0.45
			bufferState = "RECOVER"
			packetLoss = 0.05
			fps = 24.5
		} else if i%7 == 0 { // Every 7th point is "warning"
			bufferHealth = 0.75
			bufferState = "DRY"
			fps = 28.0
		}

		videoBitrate := bitrateVal
		hasIssues := bufferState != "FULL"

		tracks := []*ipcpb.StreamTrack{
			{
				TrackName:   "video_main",
				TrackType:   "video",
				Codec:       "H264",
				BitrateKbps: &videoBitrate,
				Width:       &videoWidth,
				Height:      &videoHeight,
				Fps:         float64Ptr(fps),
				Resolution:  stringPtr(videoResolution),
			},
			{
				TrackName:   "audio_main",
				TrackType:   "audio",
				Codec:       "AAC",
				BitrateKbps: &audioBitrate,
				Channels:    &audioChannels,
				SampleRate:  &audioSampleRate,
			},
		}

		metric := &periscopepb.StreamHealthMetric{
			Timestamp:              timestamppb.New(ts),
			StreamId:               DemoStreamID,
			TenantId:               "00000000-0000-0000-0000-000000000001",
			NodeId:                 "node_demo_us_west_01",
			Bitrate:                bitrateVal, // kbps (consistent with ClickHouse schema)
			Fps:                    float32(fps),
			GopSize:                60,
			Width:                  1920,
			Height:                 1080,
			BufferHealth:           float32(bufferHealth),
			BufferState:            bufferState,
			PacketsSent:            15000,
			PacketsLost:            int64(15000 * packetLoss),
			Codec:                  "H264",
			Tracks:                 tracks,
			PrimaryAudioChannels:   &audioChannels,
			PrimaryAudioSampleRate: &audioSampleRate,
			PrimaryAudioCodec:      stringPtr("AAC"),
			PrimaryAudioBitrate:    &audioBitrate,
			PacketLossPercentage:   float64Ptr(packetLoss),
			QualityTier:            &qualityTierFull,
			HasIssues:              &hasIssues,
		}

		if bufferState != "FULL" {
			metric.IssuesDescription = stringPtr("temporary network congestion")
		}

		metrics = append(metrics, metric)
	}

	return metrics
}

// GenerateViewerTimeSeries creates demo viewer count time series data for charts
func GenerateViewerTimeSeries() []*periscopepb.ViewerCountBucket {
	now := time.Now()
	// Generate 288 data points (24 hours * 12 per hour) at 5-minute intervals
	totalPoints := 288
	buckets := make([]*periscopepb.ViewerCountBucket, 0, totalPoints)

	baseViewers := 150.0

	for i := totalPoints - 1; i >= 0; i-- {
		ts := now.Add(-time.Duration(i*5) * time.Minute)

		// Create a daily curve using sine wave (peaking around evening)
		// i goes from 287 down to 0 (representing -24h to now)
		// Map i to 0-2PI for sine wave

		hourOffset := float64(i) / 12.0 // Hours ago

		// Daily cycle: peak at -4h (evening), low at -16h (early morning)
		dailyCycle := math.Sin((hourOffset - 4.0) * math.Pi / 12.0)

		// Add some noise
		noise := (float64(i%7) / 10.0) - 0.3

		viewers := baseViewers + (dailyCycle * 80.0) + (noise * 20.0)

		// Ensure non-negative
		if viewers < 5 {
			viewers = 5
		}

		buckets = append(buckets, &periscopepb.ViewerCountBucket{
			Timestamp:   timestamppb.New(ts),
			ViewerCount: int32(viewers),
			StreamId:    "demo_live_stream_001",
		})
	}

	return buckets
}

// GenerateViewerGeographics creates realistic demo viewer geographic data
func GenerateViewerGeographics() []*periscopepb.ConnectionEvent {
	now := time.Now()

	return []*periscopepb.ConnectionEvent{
		// Connect event - no duration/bytes yet
		{
			EventId:        "evt_demo_1",
			Timestamp:      timestamppb.New(now.Add(-30 * time.Minute)),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       DemoStreamID,
			SessionId:      "sess_demo_1",
			ConnectionAddr: "192.168.1.100",
			Connector:      "HLS",
			NodeId:         "node_demo_us_west_01",
			CountryCode:    "US",
			City:           "San Francisco",
			Latitude:       37.7749,
			Longitude:      -122.4194,
			EventType:      "connect",
		},
		// Disconnect event - has session duration and bytes
		{
			EventId:                "evt_demo_1_disconnect",
			Timestamp:              timestamppb.New(now.Add(-5 * time.Minute)),
			TenantId:               "00000000-0000-0000-0000-000000000001",
			StreamId:               DemoStreamID,
			SessionId:              "sess_demo_1",
			ConnectionAddr:         "192.168.1.100",
			Connector:              "HLS",
			NodeId:                 "node_demo_us_west_01",
			CountryCode:            "US",
			City:                   "San Francisco",
			Latitude:               37.7749,
			Longitude:              -122.4194,
			EventType:              "disconnect",
			SessionDurationSeconds: 1500,      // 25 minutes
			BytesTransferred:       256000000, // ~256 MB
		},
		// Connect event
		{
			EventId:        "evt_demo_2",
			Timestamp:      timestamppb.New(now.Add(-25 * time.Minute)),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       DemoStreamID,
			SessionId:      "sess_demo_2",
			ConnectionAddr: "203.0.113.45",
			Connector:      "DASH",
			NodeId:         "node_demo_eu_west_01",
			CountryCode:    "GB",
			City:           "London",
			Latitude:       51.5074,
			Longitude:      -0.1278,
			EventType:      "connect",
		},
		// Disconnect event
		{
			EventId:                "evt_demo_2_disconnect",
			Timestamp:              timestamppb.New(now.Add(-2 * time.Minute)),
			TenantId:               "00000000-0000-0000-0000-000000000001",
			StreamId:               DemoStreamID,
			SessionId:              "sess_demo_2",
			ConnectionAddr:         "203.0.113.45",
			Connector:              "DASH",
			NodeId:                 "node_demo_eu_west_01",
			CountryCode:            "GB",
			City:                   "London",
			Latitude:               51.5074,
			Longitude:              -0.1278,
			EventType:              "disconnect",
			SessionDurationSeconds: 1380,      // 23 minutes
			BytesTransferred:       189000000, // ~189 MB
		},
		// Connect event - still connected
		{
			EventId:        "evt_demo_3",
			Timestamp:      timestamppb.New(now.Add(-20 * time.Minute)),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       DemoStreamID,
			SessionId:      "sess_demo_3",
			ConnectionAddr: "198.51.100.78",
			Connector:      "WebRTC",
			NodeId:         "node_demo_ap_east_01",
			CountryCode:    "JP",
			City:           "Tokyo",
			Latitude:       35.6762,
			Longitude:      139.6503,
			EventType:      "connect",
		},
		// Short session disconnect
		{
			EventId:                "evt_demo_4_disconnect",
			Timestamp:              timestamppb.New(now.Add(-10 * time.Minute)),
			TenantId:               "00000000-0000-0000-0000-000000000001",
			StreamId:               DemoStreamID,
			SessionId:              "sess_demo_4",
			ConnectionAddr:         "45.33.32.156",
			Connector:              "HLS",
			NodeId:                 "node_demo_us_west_01",
			CountryCode:            "DE",
			City:                   "Berlin",
			Latitude:               52.5200,
			Longitude:              13.4050,
			EventType:              "disconnect",
			SessionDurationSeconds: 45,      // 45 seconds (short session)
			BytesTransferred:       5200000, // ~5 MB
		},
	}
}

// GenerateGeographicDistribution creates realistic demo geographic distribution data
func GenerateGeographicDistribution() *model.GeographicDistribution {
	now := time.Now()

	return &model.GeographicDistribution{
		TimeRange: &commonpb.TimeRange{
			Start: timestamppb.New(now.Add(-24 * time.Hour)),
			End:   timestamppb.New(now),
		},
		Stream:          func() *string { s := "demo_live_stream_001"; return &s }(),
		UniqueCountries: 5,
		UniqueCities:    8,
		TotalViewers:    1247,
		TopCountries: []*periscopepb.CountryMetric{
			{
				CountryCode: "US",
				ViewerCount: 623,
				Percentage:  49.9,
			},
			{
				CountryCode: "GB",
				ViewerCount: 298,
				Percentage:  23.9,
			},
			{
				CountryCode: "JP",
				ViewerCount: 187,
				Percentage:  15.0,
			},
		},
		TopCities: []*periscopepb.CityMetric{
			{
				City:        "San Francisco",
				CountryCode: "US",
				ViewerCount: 234,
				Percentage:  18.8,
				Latitude:    37.7749,
				Longitude:   -122.4194,
			},
			{
				City:        "London",
				CountryCode: "GB",
				ViewerCount: 201,
				Percentage:  16.1,
				Latitude:    51.5074,
				Longitude:   -0.1278,
			},
			{
				City:        "New York",
				CountryCode: "US",
				ViewerCount: 189,
				Percentage:  15.2,
				Latitude:    40.7128,
				Longitude:   -74.0060,
			},
		},
		ViewersByCountry: []*model.CountryTimeSeries{
			{
				Timestamp:   now.Add(-23 * time.Hour),
				CountryCode: "US",
				ViewerCount: 45,
			},
			{
				Timestamp:   now.Add(-22 * time.Hour),
				CountryCode: "US",
				ViewerCount: 67,
			},
			{
				Timestamp:   now.Add(-21 * time.Hour),
				CountryCode: "GB",
				ViewerCount: 23,
			},
			{
				Timestamp:   now.Add(-20 * time.Hour),
				CountryCode: "JP",
				ViewerCount: 15,
			},
		},
	}
}

// GenerateRoutingEvents creates realistic demo routing event data
func GenerateRoutingEvents() []*periscopepb.RoutingEvent {
	now := time.Now()

	str := func(s string) *string { return &s }
	f64 := func(f float64) *float64 { return &f }
	i32 := func(i int32) *int32 { return &i }

	// H3 index examples at resolution 5 (~25km hexagons)
	// These are valid H3 indexes for the given lat/lng coordinates
	sfClientBucket := &ipcpb.GeoBucket{H3Index: 0x85283473fffffff, Resolution: 5}     // San Francisco area
	sfNodeBucket := &ipcpb.GeoBucket{H3Index: 0x85283477fffffff, Resolution: 5}       // Palo Alto area
	londonClientBucket := &ipcpb.GeoBucket{H3Index: 0x85194ad7fffffff, Resolution: 5} // London area
	londonNodeBucket := &ipcpb.GeoBucket{H3Index: 0x85194ad3fffffff, Resolution: 5}   // London node
	tokyoClientBucket := &ipcpb.GeoBucket{H3Index: 0x8529a927fffffff, Resolution: 5}  // Tokyo area
	tokyoNodeBucket := &ipcpb.GeoBucket{H3Index: 0x8529a923fffffff, Resolution: 5}    // Tokyo node
	nyClientBucket := &ipcpb.GeoBucket{H3Index: 0x85282607fffffff, Resolution: 5}     // New York area

	// Demo cluster and tenant IDs for dual-tenant attribution
	demoClusterID := str("central-primary")
	demoStreamTenantID := str("00000000-0000-0000-0000-000000000001")

	return []*periscopepb.RoutingEvent{
		// US West routing events - multiple to same node for realistic counts
		{
			Id:              "demo_routing_001",
			Timestamp:       timestamppb.New(now.Add(-30 * time.Minute)),
			StreamId:        "demo_live_stream_001",
			SelectedNode:    "edge-node-1",
			NodeId:          str("edge-node-1"),
			ClientCountry:   str("US"),
			ClientLatitude:  f64(37.7749),
			ClientLongitude: f64(-122.4194),
			NodeLatitude:    f64(37.4419),
			NodeLongitude:   f64(-122.1430),
			Score:           i32(2850),
			Status:          "success",
			Details:         str("optimal_routing"),
			RoutingDistance: f64(42.3),
			EventType:       str("load_balancing"),
			Source:          str("foghorn"),
			CandidatesCount: 3,
			LatencyMs:       12.5,
			ClientBucket:    sfClientBucket,
			NodeBucket:      sfNodeBucket,
			StreamTenantId:  demoStreamTenantID,
			ClusterId:       demoClusterID,
		},
		{
			Id:              "demo_routing_002",
			Timestamp:       timestamppb.New(now.Add(-28 * time.Minute)),
			StreamId:        "demo_live_stream_001",
			SelectedNode:    "edge-node-1",
			NodeId:          str("edge-node-1"),
			ClientCountry:   str("US"),
			ClientLatitude:  f64(37.8044),
			ClientLongitude: f64(-122.2712),
			NodeLatitude:    f64(37.4419),
			NodeLongitude:   f64(-122.1430),
			Score:           i32(2780),
			Status:          "success",
			Details:         str("optimal_routing"),
			RoutingDistance: f64(48.1),
			EventType:       str("load_balancing"),
			Source:          str("foghorn"),
			StreamTenantId:  demoStreamTenantID,
			ClusterId:       demoClusterID,
			CandidatesCount: 3,
			LatencyMs:       11.2,
			ClientBucket:    sfClientBucket,
			NodeBucket:      sfNodeBucket,
		},
		{
			Id:              "demo_routing_003",
			Timestamp:       timestamppb.New(now.Add(-25 * time.Minute)),
			StreamId:        "demo_live_stream_001",
			SelectedNode:    "edge-node-1",
			NodeId:          str("edge-node-1"),
			ClientCountry:   str("US"),
			ClientLatitude:  f64(40.7128),
			ClientLongitude: f64(-74.0060),
			NodeLatitude:    f64(37.4419),
			NodeLongitude:   f64(-122.1430),
			Score:           i32(2100),
			Status:          "success",
			Details:         str("cross_region_fallback"),
			RoutingDistance: f64(4130.5),
			EventType:       str("load_balancing"),
			Source:          str("foghorn"),
			CandidatesCount: 2,
			LatencyMs:       45.3,
			ClientBucket:    nyClientBucket,
			NodeBucket:      sfNodeBucket,
		},
		// EU routing events
		{
			Id:              "demo_routing_004",
			Timestamp:       timestamppb.New(now.Add(-22 * time.Minute)),
			StreamId:        "demo_live_stream_001",
			SelectedNode:    "edge-node-2",
			NodeId:          str("edge-node-2"),
			ClientCountry:   str("GB"),
			ClientLatitude:  f64(51.5074),
			ClientLongitude: f64(-0.1278),
			NodeLatitude:    f64(51.4994),
			NodeLongitude:   f64(-0.1270),
			Score:           i32(3100),
			Status:          "success",
			Details:         str("regional_optimal"),
			RoutingDistance: f64(1.2),
			EventType:       str("load_balancing"),
			Source:          str("foghorn"),
			CandidatesCount: 4,
			LatencyMs:       8.7,
			ClientBucket:    londonClientBucket,
			NodeBucket:      londonNodeBucket,
		},
		{
			Id:              "demo_routing_005",
			Timestamp:       timestamppb.New(now.Add(-20 * time.Minute)),
			StreamId:        "demo_live_stream_001",
			SelectedNode:    "edge-node-2",
			NodeId:          str("edge-node-2"),
			ClientCountry:   str("GB"),
			ClientLatitude:  f64(51.4545),
			ClientLongitude: f64(-2.5879),
			NodeLatitude:    f64(51.4994),
			NodeLongitude:   f64(-0.1270),
			Score:           i32(2900),
			Status:          "success",
			Details:         str("regional_optimal"),
			RoutingDistance: f64(172.8),
			EventType:       str("load_balancing"),
			Source:          str("foghorn"),
			CandidatesCount: 4,
			LatencyMs:       15.2,
			ClientBucket:    londonClientBucket,
			NodeBucket:      londonNodeBucket,
		},
		// AP routing events
		{
			Id:              "demo_routing_006",
			Timestamp:       timestamppb.New(now.Add(-18 * time.Minute)),
			StreamId:        "demo_live_stream_001",
			SelectedNode:    "edge-node-3",
			NodeId:          str("edge-node-3"),
			ClientCountry:   str("JP"),
			ClientLatitude:  f64(35.6762),
			ClientLongitude: f64(139.6503),
			NodeLatitude:    f64(35.6804),
			NodeLongitude:   f64(139.7690),
			Score:           i32(2950),
			Status:          "success",
			Details:         str("ap_regional"),
			RoutingDistance: f64(13.8),
			EventType:       str("load_balancing"),
			Source:          str("foghorn"),
			CandidatesCount: 2,
			LatencyMs:       22.1,
			ClientBucket:    tokyoClientBucket,
			NodeBucket:      tokyoNodeBucket,
		},
	}
}

// GenerateViewerEndpointResponse returns a demo viewer endpoint resolution payload
func GenerateViewerEndpointResponse(contentID string) *sharedpb.ViewerEndpointResponse {
	if contentID == "" {
		contentID = "demo_live_stream_001"
	}
	contentType := inferViewerContentType(contentID)

	primaryOutputs := map[string]*sharedpb.OutputEndpoint{
		"WHEP": {
			Protocol: "WHEP",
			Url:      "https://edge-egress.demo.frameworks.video/whep/demo_live_stream_001",
			Capabilities: &sharedpb.OutputCapability{
				SupportsSeek:          false,
				SupportsQualitySwitch: true,
				HasAudio:              true,
				HasVideo:              true,
				Codecs:                []string{"H264", "AAC"},
			},
		},
		"HLS": {
			Protocol: "HLS",
			Url:      "https://edge-egress.demo.frameworks.video/hls/demo_live_stream_001.m3u8",
			Capabilities: &sharedpb.OutputCapability{
				SupportsSeek:          true,
				SupportsQualitySwitch: true,
				HasAudio:              true,
				HasVideo:              true,
				Codecs:                []string{"H264", "AAC"},
			},
		},
	}

	fallbackOutputs := map[string]*sharedpb.OutputEndpoint{
		"HLS": {
			Protocol: "HLS",
			Url:      "https://edge-egress.eu.demo.frameworks.video/hls/demo_live_stream_001.m3u8",
			Capabilities: &sharedpb.OutputCapability{
				SupportsSeek:          true,
				SupportsQualitySwitch: true,
				HasAudio:              true,
				HasVideo:              true,
				Codecs:                []string{"H264", "AAC"},
			},
		},
		"HTTP": {
			Protocol: "HTTP",
			Url:      "https://edge-egress.eu.demo.frameworks.video/http/demo_live_stream_001",
			Capabilities: &sharedpb.OutputCapability{
				SupportsSeek:          true,
				SupportsQualitySwitch: false,
				HasAudio:              true,
				HasVideo:              true,
				Codecs:                []string{"MP4"},
			},
		},
	}

	primary := &sharedpb.ViewerEndpoint{
		NodeId:      "node_demo_us_west_01",
		BaseUrl:     "https://edge-egress.demo.frameworks.video",
		Protocol:    "webrtc",
		Url:         "https://edge-egress.demo.frameworks.video/webrtc/demo_live_stream_001",
		GeoDistance: 18.4,
		LoadScore:   0.72,
		Outputs:     primaryOutputs,
	}

	fallback := &sharedpb.ViewerEndpoint{
		NodeId:      "node_demo_eu_west_01",
		BaseUrl:     "https://edge-egress.eu.demo.frameworks.video",
		Protocol:    "hls",
		Url:         "https://edge-egress.eu.demo.frameworks.video/hls/demo_live_stream_001.m3u8",
		GeoDistance: 4567.0,
		LoadScore:   0.81,
		Outputs:     fallbackOutputs,
	}

	now := time.Now()
	durationSeconds := int32(0)
	status := "ready"
	isLive := contentType == "live"
	if isLive {
		status = "live"
	}

	metadata := &sharedpb.PlaybackMetadata{
		Status:        status,
		IsLive:        isLive,
		Viewers:       132,
		BufferState:   "FULL",
		TenantId:      "00000000-0000-0000-0000-000000000001",
		ContentId:     contentID,
		ContentType:   contentType,
		ProtocolHints: []string{"WHEP", "HLS", "HTTP"},
		Tracks: []*sharedpb.PlaybackTrack{
			{Type: "video", Codec: "H264", BitrateKbps: 2500, Width: 1920, Height: 1080},
			{Type: "audio", Codec: "AAC", BitrateKbps: 128, Channels: 2, SampleRate: 48000},
		},
		Instances: []*sharedpb.PlaybackInstance{
			{
				NodeId:           "node_demo_us_west_01",
				Viewers:          78,
				BufferState:      "FULL",
				BytesUp:          3_456_789,
				BytesDown:        5_678_901,
				TotalConnections: 120,
				Inputs:           1,
				LastUpdate:       timestamppb.New(now.Add(-25 * time.Second)),
			},
			{
				NodeId:           "node_demo_eu_west_01",
				Viewers:          54,
				BufferState:      "RECOVER",
				BytesUp:          2_345_678,
				BytesDown:        4_321_987,
				TotalConnections: 96,
				Inputs:           1,
				LastUpdate:       timestamppb.New(now.Add(-40 * time.Second)),
			},
		},
		CreatedAt:       timestamppb.New(now),
		DurationSeconds: &durationSeconds,
	}

	return &sharedpb.ViewerEndpointResponse{
		Primary:   primary,
		Fallbacks: []*sharedpb.ViewerEndpoint{fallback},
		Metadata:  metadata,
	}
}

func inferViewerContentType(contentID string) string {
	if contentID == "" {
		return "live"
	}
	id := strings.ToLower(contentID)
	switch {
	case strings.HasPrefix(id, "vod"):
		return "vod"
	case strings.HasPrefix(id, "clp"):
		return "clip"
	case strings.HasPrefix(id, "dvr"):
		return "dvr"
	case strings.HasPrefix(id, "pb"):
		return "live"
	default:
		return "live"
	}
}

// GenerateIngestEndpointResponse creates demo ingest endpoint data for StreamCrafter
func GenerateIngestEndpointResponse(streamKey string) *sharedpb.IngestEndpointResponse {
	if streamKey == "" {
		streamKey = "demo_stream_key_001"
	}

	streamID := "00000000-0000-0000-0000-000000000002"
	title := "Demo Stream"
	description := "Demo stream for development and testing"

	// Primary WHIP ingest URL
	whipURL := "https://edge-ingest.demo.frameworks.video/webrtc/" + streamKey
	rtmpURL := "rtmp://edge-ingest.demo.frameworks.video:1935/live/" + streamKey
	srtURL := "srt://edge-ingest.demo.frameworks.video:8889?streamid=" + streamKey
	mkvURL := "https://edge-ingest.demo.frameworks.video/" + streamKey + ".mkv"
	region := "US West"
	loadScore := 0.25

	primary := &sharedpb.IngestEndpoint{
		NodeId:    "node_demo_us_west_01",
		BaseUrl:   "https://edge-ingest.demo.frameworks.video",
		WhipUrl:   &whipURL,
		RtmpUrl:   &rtmpURL,
		SrtUrl:    &srtURL,
		MkvUrl:    &mkvURL,
		Region:    &region,
		LoadScore: &loadScore,
		Kind:      sharedpb.IngestEndpointKind_INGEST_ENDPOINT_KIND_NODE_SPECIFIC,
		ClusterId: "demo-us-west",
	}

	// Fallback endpoint
	fallbackWhipURL := "https://edge-ingest.eu.demo.frameworks.video/webrtc/" + streamKey
	fallbackRtmpURL := "rtmp://edge-ingest.eu.demo.frameworks.video:1935/live/" + streamKey
	fallbackSrtURL := "srt://edge-ingest.eu.demo.frameworks.video:8889?streamid=" + streamKey
	fallbackMkvURL := "https://edge-ingest.eu.demo.frameworks.video/" + streamKey + ".mkv"
	fallbackRegion := "EU West"
	fallbackLoadScore := 0.42

	fallback := &sharedpb.IngestEndpoint{
		NodeId:    "node_demo_eu_west_01",
		BaseUrl:   "https://edge-ingest.eu.demo.frameworks.video",
		WhipUrl:   &fallbackWhipURL,
		RtmpUrl:   &fallbackRtmpURL,
		SrtUrl:    &fallbackSrtURL,
		MkvUrl:    &fallbackMkvURL,
		Region:    &fallbackRegion,
		LoadScore: &fallbackLoadScore,
		Kind:      sharedpb.IngestEndpointKind_INGEST_ENDPOINT_KIND_NODE_SPECIFIC,
		ClusterId: "demo-eu-west",
	}

	metadata := &sharedpb.IngestMetadata{
		StreamId:         streamID,
		StreamKey:        streamKey,
		TenantId:         "00000000-0000-0000-0000-000000000001",
		RecordingEnabled: true,
		Title:            &title,
		Description:      &description,
	}

	return &sharedpb.IngestEndpointResponse{
		Primary:   primary,
		Fallbacks: []*sharedpb.IngestEndpoint{fallback},
		Metadata:  metadata,
	}
}

// ============================================================================
// Connection-style Demo Generators (for Relay pagination)
// ============================================================================

// GenerateRoutingEventsConnection creates demo routing events with pagination
func GenerateRoutingEventsConnection() *model.RoutingEventsConnection {
	events := GenerateRoutingEvents()
	edges := make([]*model.RoutingEventEdge, len(events))
	for i, event := range events {
		cursor := event.Id
		if cursor == "" {
			cursor = fmt.Sprintf("cursor_%d", i)
		}
		edges[i] = &model.RoutingEventEdge{
			Cursor: cursor,
			Node:   event,
		}
	}

	edgeNodes := make([]*periscopepb.RoutingEvent, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.RoutingEventsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(events),
	}
}

// GenerateConnectionEventsConnection creates demo connection events with pagination
func GenerateConnectionEventsConnection() *model.ConnectionEventsConnection {
	events := GenerateViewerGeographics()
	edges := make([]*model.ConnectionEventEdge, len(events))
	for i, event := range events {
		cursor := event.EventId
		if cursor == "" {
			cursor = fmt.Sprintf("cursor_%d", i)
		}
		edges[i] = &model.ConnectionEventEdge{
			Cursor: cursor,
			Node:   event,
		}
	}

	edgeNodes := make([]*periscopepb.ConnectionEvent, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ConnectionEventsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(events),
	}
}

// GenerateArtifactEventsConnection creates demo artifact events with pagination
func GenerateArtifactEventsConnection() *model.ArtifactEventsConnection {
	now := time.Now()

	events := []*periscopepb.ClipEvent{
		{
			RequestId:    "clip_req_demo_001",
			Timestamp:    timestamppb.New(now.Add(-30 * time.Minute)),
			StreamId:     "demo_live_stream_001",
			Stage:        "completed",
			ContentType:  stringPtr("clip"),
			StartUnix:    int64Ptr(now.Add(-90 * time.Minute).Unix()),
			StopUnix:     int64Ptr(now.Add(-30 * time.Minute).Unix()),
			IngestNodeId: stringPtr("node_demo_us_west_01"),
			Percent:      uint32Ptr(100),
			FilePath:     stringPtr("/var/lib/mistserver/recordings/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			S3Url:        stringPtr("s3://frameworks-demo/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			SizeBytes:    uint64Ptr(15000000),
		},
		{
			RequestId:    "clip_req_demo_002",
			Timestamp:    timestamppb.New(now.Add(-15 * time.Minute)),
			StreamId:     "demo_live_stream_001",
			Stage:        "processing",
			ContentType:  stringPtr("clip"),
			StartUnix:    int64Ptr(now.Add(-45 * time.Minute).Unix()),
			StopUnix:     int64Ptr(now.Add(-15 * time.Minute).Unix()),
			IngestNodeId: stringPtr("node_demo_us_west_01"),
			Percent:      uint32Ptr(65),
			Message:      stringPtr("Encoding video..."),
		},
	}

	edges := make([]*model.ArtifactEventEdge, len(events))
	for i, event := range events {
		edges[i] = &model.ArtifactEventEdge{
			Cursor: event.RequestId,
			Node:   event,
		}
	}

	edgeNodes := make([]*periscopepb.ClipEvent, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ArtifactEventsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(events),
	}
}

// GenerateNodeMetricsConnection creates demo node metrics with pagination
func GenerateNodeMetricsConnection() *model.NodeMetricsConnection {
	now := time.Now()

	metrics := []*periscopepb.NodeMetric{
		{
			Id:                 "nm_demo_001",
			Timestamp:          timestamppb.New(now.Add(-5 * time.Minute)),
			NodeId:             "node_demo_us_west_01",
			CpuUsage:           65.2,
			RamMax:             16000000000,
			RamCurrent:         12500000000,
			BandwidthIn:        125000000, // cumulative bytes
			BandwidthOut:       250000000, // cumulative bytes
			UpSpeed:            15000000,  // 15 MB/s (bytes/sec)
			DownSpeed:          30000000,  // 30 MB/s (bytes/sec)
			ConnectionsCurrent: 42,        // current viewer connections
			IsHealthy:          true,
			Latitude:           37.7749,
			Longitude:          -122.4194,
		},
		{
			Id:                 "nm_demo_002",
			Timestamp:          timestamppb.New(now.Add(-10 * time.Minute)),
			NodeId:             "node_demo_us_west_01",
			CpuUsage:           58.7,
			RamMax:             16000000000,
			RamCurrent:         11800000000,
			BandwidthIn:        118000000, // cumulative bytes
			BandwidthOut:       235000000, // cumulative bytes
			UpSpeed:            12000000,  // 12 MB/s (bytes/sec)
			DownSpeed:          25000000,  // 25 MB/s (bytes/sec)
			ConnectionsCurrent: 38,        // current viewer connections
			IsHealthy:          true,
			Latitude:           37.7749,
			Longitude:          -122.4194,
		},
		{
			Id:                 "nm_demo_003",
			Timestamp:          timestamppb.New(now.Add(-5 * time.Minute)),
			NodeId:             "node_demo_eu_west_01",
			CpuUsage:           72.1,
			RamMax:             16000000000,
			RamCurrent:         13200000000,
			BandwidthIn:        100000000, // cumulative bytes
			BandwidthOut:       200000000, // cumulative bytes
			UpSpeed:            10000000,  // 10 MB/s (bytes/sec)
			DownSpeed:          20000000,  // 20 MB/s (bytes/sec)
			ConnectionsCurrent: 55,        // current viewer connections
			IsHealthy:          true,
			Latitude:           51.5074,
			Longitude:          -0.1278,
		},
	}

	edges := make([]*model.NodeMetricEdge, len(metrics))
	for i, metric := range metrics {
		edges[i] = &model.NodeMetricEdge{
			Cursor: metric.Id,
			Node:   metric,
		}
	}

	edgeNodes := make([]*periscopepb.NodeMetric, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.NodeMetricsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(metrics),
	}
}

// GenerateNodeMetrics1hConnection creates demo hourly node metrics with pagination
func GenerateNodeMetrics1hConnection() *model.NodeMetrics1hConnection {
	now := time.Now()

	metrics := []*periscopepb.NodeMetricHourly{
		{
			Id:                "nmh_demo_001",
			Timestamp:         timestamppb.New(now.Truncate(time.Hour)),
			NodeId:            "node_demo_us_west_01",
			AvgCpu:            62.5,
			PeakCpu:           78.3,
			AvgMemory:         78.1,
			PeakMemory:        82.4,
			TotalBandwidthIn:  120000000,
			TotalBandwidthOut: 240000000,
			WasHealthy:        true,
			AvgDisk:           45.2,
			PeakDisk:          52.1,
		},
		{
			Id:                "nmh_demo_002",
			Timestamp:         timestamppb.New(now.Add(-1 * time.Hour).Truncate(time.Hour)),
			NodeId:            "node_demo_us_west_01",
			AvgCpu:            55.8,
			PeakCpu:           71.2,
			AvgMemory:         72.3,
			PeakMemory:        78.1,
			TotalBandwidthIn:  110000000,
			TotalBandwidthOut: 220000000,
			WasHealthy:        true,
			AvgDisk:           44.1,
			PeakDisk:          50.3,
		},
	}

	edges := make([]*model.NodeMetricHourlyEdge, len(metrics))
	for i, metric := range metrics {
		edges[i] = &model.NodeMetricHourlyEdge{
			Cursor: metric.Id,
			Node:   metric,
		}
	}

	edgeNodes := make([]*periscopepb.NodeMetricHourly, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.NodeMetrics1hConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(metrics),
	}
}

// GenerateNodeMetricsAggregated creates demo aggregated node metrics
func GenerateNodeMetricsAggregated() []*periscopepb.NodeMetricsAggregated {
	return []*periscopepb.NodeMetricsAggregated{
		{
			NodeId:            "node_demo_us_west_01",
			ClusterId:         "cluster_demo_us_west",
			AvgCpu:            59.1,
			AvgMemory:         75.2,
			AvgDisk:           44.6,
			AvgShm:            12.3,
			TotalBandwidthIn:  230000000,
			TotalBandwidthOut: 460000000,
			SampleCount:       24,
		},
		{
			NodeId:            "node_demo_us_west_02",
			ClusterId:         "cluster_demo_us_west",
			AvgCpu:            41.8,
			AvgMemory:         61.4,
			AvgDisk:           38.2,
			AvgShm:            9.7,
			TotalBandwidthIn:  175000000,
			TotalBandwidthOut: 310000000,
			SampleCount:       24,
		},
	}
}

// GenerateStreamHealthMetricsConnection creates demo stream health metrics with pagination
func GenerateStreamHealthMetricsConnection() *model.StreamHealthMetricsConnection {
	metrics := GenerateStreamHealthMetrics()
	edges := make([]*model.StreamHealthMetricEdge, len(metrics))
	for i, metric := range metrics {
		cursor := fmt.Sprintf("shm_cursor_%d", i)
		edges[i] = &model.StreamHealthMetricEdge{
			Cursor: cursor,
			Node:   metric,
		}
	}

	edgeNodes := make([]*periscopepb.StreamHealthMetric, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.StreamHealthMetricsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(metrics),
	}
}

// GenerateTrackListEventsConnection creates demo track list events with pagination
func GenerateTrackListEventsConnection() *model.TrackListEventsConnection {
	now := time.Now()

	events := []*periscopepb.TrackListEvent{
		{
			Id:        "tle_demo_001",
			Timestamp: timestamppb.New(now.Add(-10 * time.Minute)),
			NodeId:    "node_demo_us_west_01",
			StreamId:  "demo_live_stream_001",
			TrackList: `[{"trackName":"video_main","trackType":"video","codec":"H264","width":1920,"height":1080,"fps":30},{"trackName":"audio_main","trackType":"audio","codec":"AAC"}]`,
			Tracks: []*ipcpb.StreamTrack{
				{
					TrackName: "video_main",
					TrackType: "video",
					Codec:     "H264",
					Width:     int32Ptr(1920),
					Height:    int32Ptr(1080),
					Fps:       float64Ptr(30.0),
				},
				{
					TrackName: "audio_main",
					TrackType: "audio",
					Codec:     "AAC",
				},
			},
			TrackCount: 2,
		},
		{
			Id:        "tle_demo_002",
			Timestamp: timestamppb.New(now.Add(-5 * time.Minute)),
			NodeId:    "node_demo_us_west_01",
			StreamId:  "demo_live_stream_001",
			TrackList: `[{"trackName":"video_main","trackType":"video","codec":"H264","width":1920,"height":1080,"fps":30},{"trackName":"audio_main","trackType":"audio","codec":"AAC"},{"trackName":"audio_spanish","trackType":"audio","codec":"AAC"}]`,
			Tracks: []*ipcpb.StreamTrack{
				{
					TrackName: "video_main",
					TrackType: "video",
					Codec:     "H264",
					Width:     int32Ptr(1920),
					Height:    int32Ptr(1080),
					Fps:       float64Ptr(30.0),
				},
				{
					TrackName: "audio_main",
					TrackType: "audio",
					Codec:     "AAC",
				},
				{
					TrackName: "audio_spanish",
					TrackType: "audio",
					Codec:     "AAC",
				},
			},
			TrackCount: 3,
		},
	}

	edges := make([]*model.TrackListEventEdge, len(events))
	for i, event := range events {
		edges[i] = &model.TrackListEventEdge{
			Cursor: event.Id,
			Node:   event,
		}
	}

	edgeNodes := make([]*periscopepb.TrackListEvent, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.TrackListEventsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(events),
	}
}

// GenerateStreamEventsConnection creates demo stream events with pagination
func GenerateStreamEventsConnection() *model.StreamEventsConnection {
	events := GenerateStreamEvents()
	edges := make([]*model.StreamEventEdge, len(events))
	for i, event := range events {
		cursor := event.EventId
		if cursor == "" {
			cursor = fmt.Sprintf("se_cursor_%d", i)
		}
		edges[i] = &model.StreamEventEdge{
			Cursor: cursor,
			Node:   event,
		}
	}

	edgeNodes := make([]*model.StreamEvent, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.StreamEventsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(events),
	}
}

// GenerateBufferEvents creates demo stream buffer events with health payloads.
func GenerateBufferEvents(streamID string) []*periscopepb.BufferEvent {
	now := time.Now()
	statuses := []string{"FULL", "DRY", "RECOVER", "EMPTY"}

	events := make([]*periscopepb.BufferEvent, 0, 12)
	for i := 0; i < 12; i++ {
		status := statuses[i%len(statuses)]
		payload := map[string]interface{}{
			"stream_name":    streamID,
			"buffer_state":   status,
			"buffer_ms":      12000 + i*500,
			"maxkeepaway_ms": 45000,
			"issues":         "",
		}
		if status == "DRY" {
			payload["issues"] = "Buffer underrun detected"
		}

		eventPayload, _ := structpb.NewStruct(payload)
		eventDataBytes, _ := json.Marshal(payload)
		events = append(events, &periscopepb.BufferEvent{
			EventId:      fmt.Sprintf("buffer_%d", i+1),
			Timestamp:    timestamppb.New(now.Add(-time.Duration(i) * time.Minute)),
			Status:       status,
			NodeId:       fmt.Sprintf("node_demo_%02d", (i%3)+1),
			EventData:    string(eventDataBytes),
			EventPayload: eventPayload,
		})
	}
	return events
}

// GenerateBufferEventsConnection creates demo buffer events with pagination.
func GenerateBufferEventsConnection(streamID string) *model.BufferEventsConnection {
	events := GenerateBufferEvents(streamID)
	edges := make([]*model.BufferEventEdge, len(events))
	for i, event := range events {
		cursor := event.EventId
		if cursor == "" {
			cursor = fmt.Sprintf("be_cursor_%d", i)
		}
		edges[i] = &model.BufferEventEdge{
			Cursor: cursor,
			Node:   event,
		}
	}

	edgeNodes := make([]*periscopepb.BufferEvent, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.BufferEventsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(events),
	}
}

// GenerateArtifactState creates a demo artifact state for a single request ID
func GenerateArtifactState(requestID string) *periscopepb.ArtifactState {
	now := time.Now()

	// Return a realistic artifact based on the request ID
	return &periscopepb.ArtifactState{
		RequestId:       requestID,
		TenantId:        "00000000-0000-0000-0000-000000000001",
		StreamId:        "demo_live_stream_001",
		ContentType:     "clip",
		Stage:           "completed",
		ProgressPercent: 100,
		RequestedAt:     timestamppb.New(now.Add(-2 * time.Hour)),
		StartedAt:       timestamppb.New(now.Add(-2*time.Hour + 10*time.Second)),
		CompletedAt:     timestamppb.New(now.Add(-1 * time.Hour)),
		FilePath:        stringPtr("/var/lib/mistserver/recordings/clips/demo_live_stream_001/" + requestID + ".mp4"),
		S3Url:           stringPtr("s3://frameworks-demo/clips/demo_live_stream_001/" + requestID + ".mp4"),
		SizeBytes:       uint64Ptr(15000000),
		UpdatedAt:       timestamppb.New(now.Add(-1 * time.Hour)),
	}
}

// GenerateArtifactStatesConnection creates demo artifact states with pagination
func GenerateArtifactStatesConnection() *model.ArtifactStatesConnection {
	now := time.Now()

	artifacts := []*periscopepb.ArtifactState{
		{
			RequestId:       "artifact_demo_001",
			TenantId:        "00000000-0000-0000-0000-000000000001",
			StreamId:        "demo_live_stream_001",
			ContentType:     "clip",
			Stage:           "completed",
			ProgressPercent: 100,
			RequestedAt:     timestamppb.New(now.Add(-2 * time.Hour)),
			StartedAt:       timestamppb.New(now.Add(-2*time.Hour + 10*time.Second)),
			CompletedAt:     timestamppb.New(now.Add(-1 * time.Hour)),
			FilePath:        stringPtr("/var/lib/mistserver/recordings/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			S3Url:           stringPtr("s3://frameworks-demo/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			SizeBytes:       uint64Ptr(15000000),
			UpdatedAt:       timestamppb.New(now.Add(-1 * time.Hour)),
		},
		{
			RequestId:       "artifact_demo_002",
			TenantId:        "00000000-0000-0000-0000-000000000001",
			StreamId:        "demo_live_stream_001",
			ContentType:     "dvr",
			Stage:           "processing",
			ProgressPercent: 45,
			RequestedAt:     timestamppb.New(now.Add(-30 * time.Minute)),
			StartedAt:       timestamppb.New(now.Add(-25 * time.Minute)),
			UpdatedAt:       timestamppb.New(now.Add(-1 * time.Minute)),
		},
		{
			RequestId:       "artifact_demo_003",
			TenantId:        "00000000-0000-0000-0000-000000000001",
			StreamId:        "demo_live_stream_001",
			ContentType:     "clip",
			Stage:           "processing",
			ProgressPercent: 65,
			RequestedAt:     timestamppb.New(now.Add(-10 * time.Minute)),
			StartedAt:       timestamppb.New(now.Add(-9 * time.Minute)),
			UpdatedAt:       timestamppb.New(now.Add(-5 * time.Minute)),
		},
	}

	edges := make([]*model.ArtifactStateEdge, len(artifacts))
	for i, artifact := range artifacts {
		edges[i] = &model.ArtifactStateEdge{
			Cursor: artifact.RequestId,
			Node:   artifact,
		}
	}

	edgeNodes := make([]*periscopepb.ArtifactState, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ArtifactStatesConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(artifacts),
	}
}

// GenerateStreamConnectionHourlyConnection creates demo hourly connection aggregates
func GenerateStreamConnectionHourlyConnection() *model.StreamConnectionHourlyConnection {
	now := time.Now()

	records := []*periscopepb.StreamConnectionHourly{
		{
			Id:            "sch_demo_001",
			Hour:          timestamppb.New(now.Truncate(time.Hour)),
			TenantId:      "00000000-0000-0000-0000-000000000001",
			StreamId:      "demo_live_stream_001",
			TotalBytes:    45000000000,
			UniqueViewers: 189,
			TotalSessions: 245,
		},
		{
			Id:            "sch_demo_002",
			Hour:          timestamppb.New(now.Add(-1 * time.Hour).Truncate(time.Hour)),
			TenantId:      "00000000-0000-0000-0000-000000000001",
			StreamId:      "demo_live_stream_001",
			TotalBytes:    58000000000,
			UniqueViewers: 234,
			TotalSessions: 312,
		},
		{
			Id:            "sch_demo_003",
			Hour:          timestamppb.New(now.Add(-2 * time.Hour).Truncate(time.Hour)),
			TenantId:      "00000000-0000-0000-0000-000000000001",
			StreamId:      "demo_live_stream_001",
			TotalBytes:    32000000000,
			UniqueViewers: 156,
			TotalSessions: 198,
		},
	}

	edges := make([]*model.StreamConnectionHourlyEdge, len(records))
	for i, record := range records {
		edges[i] = &model.StreamConnectionHourlyEdge{
			Cursor: record.Id,
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.StreamConnectionHourly, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.StreamConnectionHourlyConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(records),
	}
}

// GenerateClientMetrics5mConnection creates demo 5-minute client metrics
func GenerateClientMetrics5mConnection() *model.ClientMetrics5mConnection {
	now := time.Now()

	records := []*periscopepb.ClientMetrics5M{
		{
			Id:                "cm5_demo_001",
			Timestamp:         timestamppb.New(now.Truncate(5 * time.Minute)),
			TenantId:          "00000000-0000-0000-0000-000000000001",
			StreamId:          "demo_live_stream_001",
			NodeId:            "node_demo_us_west_01",
			ActiveSessions:    45,
			AvgBandwidthIn:    2450000,
			AvgBandwidthOut:   5400000000,
			AvgConnectionTime: 1847.5,
			PacketLossRate:    float32Ptr(0.02),
		},
		{
			Id:                "cm5_demo_002",
			Timestamp:         timestamppb.New(now.Add(-5 * time.Minute).Truncate(5 * time.Minute)),
			TenantId:          "00000000-0000-0000-0000-000000000001",
			StreamId:          "demo_live_stream_001",
			NodeId:            "node_demo_us_west_01",
			ActiveSessions:    52,
			AvgBandwidthIn:    2380000,
			AvgBandwidthOut:   6200000000,
			AvgConnectionTime: 2156.3,
			PacketLossRate:    float32Ptr(0.03),
		},
		{
			Id:                "cm5_demo_003",
			Timestamp:         timestamppb.New(now.Add(-10 * time.Minute).Truncate(5 * time.Minute)),
			TenantId:          "00000000-0000-0000-0000-000000000001",
			StreamId:          "demo_live_stream_001",
			NodeId:            "node_demo_us_west_01",
			ActiveSessions:    41,
			AvgBandwidthIn:    2520000,
			AvgBandwidthOut:   4900000000,
			AvgConnectionTime: 1523.8,
			PacketLossRate:    float32Ptr(0.01),
		},
	}

	edges := make([]*model.ClientMetrics5mEdge, len(records))
	for i, record := range records {
		edges[i] = &model.ClientMetrics5mEdge{
			Cursor: record.Id,
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.ClientMetrics5M, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ClientMetrics5mConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(records),
	}
}

// GenerateQualityTierDailyConnection creates demo daily quality tier data
func GenerateQualityTierDailyConnection() *model.QualityTierDailyConnection {
	now := time.Now()

	records := []*periscopepb.QualityTierDaily{
		{
			Id:                "qtd_demo_001",
			Day:               timestamppb.New(now.Truncate(24 * time.Hour)),
			TenantId:          "00000000-0000-0000-0000-000000000001",
			StreamId:          "demo_live_stream_001",
			Tier_2160PMinutes: 12,
			Tier_1440PMinutes: 64,
			Tier_1080PMinutes: 245,
			Tier_720PMinutes:  120,
			Tier_480PMinutes:  45,
			TierSdMinutes:     12,
			PrimaryTier:       "1080p",
			CodecH264Minutes:  400,
			CodecH265Minutes:  22,
			CodecVp9Minutes:   18,
			CodecAv1Minutes:   5,
			AvgBitrate:        2450000,
			AvgFps:            29.8,
		},
		{
			Id:                "qtd_demo_002",
			Day:               timestamppb.New(now.Add(-24 * time.Hour).Truncate(24 * time.Hour)),
			TenantId:          "00000000-0000-0000-0000-000000000001",
			StreamId:          "demo_live_stream_001",
			Tier_2160PMinutes: 8,
			Tier_1440PMinutes: 52,
			Tier_1080PMinutes: 312,
			Tier_720PMinutes:  98,
			Tier_480PMinutes:  32,
			TierSdMinutes:     8,
			PrimaryTier:       "1080p",
			CodecH264Minutes:  430,
			CodecH265Minutes:  20,
			CodecVp9Minutes:   12,
			CodecAv1Minutes:   3,
			AvgBitrate:        2580000,
			AvgFps:            30.0,
		},
		{
			Id:                "qtd_demo_003",
			Day:               timestamppb.New(now.Add(-48 * time.Hour).Truncate(24 * time.Hour)),
			TenantId:          "00000000-0000-0000-0000-000000000001",
			StreamId:          "demo_live_stream_001",
			Tier_2160PMinutes: 5,
			Tier_1440PMinutes: 34,
			Tier_1080PMinutes: 189,
			Tier_720PMinutes:  156,
			Tier_480PMinutes:  67,
			TierSdMinutes:     21,
			PrimaryTier:       "1080p",
			CodecH264Minutes:  410,
			CodecH265Minutes:  23,
			CodecVp9Minutes:   15,
			CodecAv1Minutes:   8,
			AvgBitrate:        2320000,
			AvgFps:            29.5,
		},
	}

	edges := make([]*model.QualityTierDailyEdge, len(records))
	for i, record := range records {
		edges[i] = &model.QualityTierDailyEdge{
			Cursor: record.Id,
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.QualityTierDaily, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.QualityTierDailyConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(records),
	}
}

// GenerateStorageUsageConnection creates demo storage usage records
func GenerateStorageUsageConnection() *model.StorageUsageConnection {
	now := time.Now()

	records := []*periscopepb.StorageUsageRecord{
		{
			Id:              "su_demo_001",
			Timestamp:       timestamppb.New(now.Add(-1 * time.Hour)),
			TenantId:        "00000000-0000-0000-0000-000000000001",
			NodeId:          "node_demo_us_west_01",
			StorageScope:    "hot",
			TotalBytes:      45500000000, // 45.5 GB
			FileCount:       156,
			DvrBytes:        25000000000, // 25 GB
			ClipBytes:       8500000000,  // 8.5 GB
			VodBytes:        12000000000, // 12 GB
			FrozenDvrBytes:  5000000000,  // 5 GB in S3
			FrozenClipBytes: 2000000000,  // 2 GB in S3
			FrozenVodBytes:  3000000000,  // 3 GB in S3
		},
		{
			Id:              "su_demo_002",
			Timestamp:       timestamppb.New(now.Add(-2 * time.Hour)),
			TenantId:        "00000000-0000-0000-0000-000000000001",
			NodeId:          "node_demo_us_west_01",
			StorageScope:    "hot",
			TotalBytes:      43700000000,
			FileCount:       152,
			DvrBytes:        24000000000,
			ClipBytes:       8200000000,
			VodBytes:        11500000000,
			FrozenDvrBytes:  4800000000,
			FrozenClipBytes: 1900000000,
			FrozenVodBytes:  2800000000,
		},
		{
			Id:              "su_demo_003",
			Timestamp:       timestamppb.New(now.Add(-3 * time.Hour)),
			TenantId:        "00000000-0000-0000-0000-000000000001",
			NodeId:          "node_demo_us_west_01",
			StorageScope:    "hot",
			TotalBytes:      41800000000,
			FileCount:       148,
			DvrBytes:        23000000000,
			ClipBytes:       7800000000,
			VodBytes:        11000000000,
			FrozenDvrBytes:  4600000000,
			FrozenClipBytes: 1800000000,
			FrozenVodBytes:  2600000000,
		},
	}

	edges := make([]*model.StorageUsageEdge, len(records))
	for i, record := range records {
		edges[i] = &model.StorageUsageEdge{
			Cursor: record.Id,
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.StorageUsageRecord, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.StorageUsageConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(records),
	}
}

// GenerateStorageEventsConnection creates demo storage lifecycle events
func GenerateStorageEventsConnection(internalName *string) *model.StorageEventsConnection {
	now := time.Now()

	// Filter by stream name if provided
	streamFilter := "demo_live_stream_001"
	if internalName != nil && *internalName != "" {
		streamFilter = *internalName
	}

	events := []*periscopepb.StorageEvent{
		{
			Id:         "se_demo_001",
			Timestamp:  timestamppb.New(now.Add(-30 * time.Minute)),
			TenantId:   "00000000-0000-0000-0000-000000000001",
			StreamId:   streamFilter,
			AssetHash:  "a1b2c3d4e5f6789012345678901234ab",
			Action:     "synced",
			AssetType:  "clip",
			SizeBytes:  15000000, // 15 MB
			S3Url:      stringPtr("s3://frameworks-demo/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			LocalPath:  stringPtr("/var/lib/mistserver/recordings/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			NodeId:     "node_demo_us_west_01",
			DurationMs: int64Ptr(2450), // 2.45 seconds
		},
		{
			Id:        "se_demo_002",
			Timestamp: timestamppb.New(now.Add(-32 * time.Minute)),
			TenantId:  "00000000-0000-0000-0000-000000000001",
			StreamId:  streamFilter,
			AssetHash: "a1b2c3d4e5f6789012345678901234ab",
			Action:    "sync_started",
			AssetType: "clip",
			SizeBytes: 15000000,
			LocalPath: stringPtr("/var/lib/mistserver/recordings/clips/demo_live_stream_001/a1b2c3d4e5f6789012345678901234ab.mp4"),
			NodeId:    "node_demo_us_west_01",
		},
		{
			Id:             "se_demo_003",
			Timestamp:      timestamppb.New(now.Add(-1 * time.Hour)),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       streamFilter,
			AssetHash:      "fedcba98765432109876543210fedcba",
			Action:         "cached",
			AssetType:      "dvr",
			SizeBytes:      250000000, // 250 MB
			S3Url:          stringPtr("s3://frameworks-demo/dvr/demo_live_stream_001/fedcba98765432109876543210fedcba/fedcba98765432109876543210fedcba.m3u8"),
			LocalPath:      stringPtr("/var/lib/mistserver/recordings/dvr/demo_live_stream_001/fedcba98765432109876543210fedcba/fedcba98765432109876543210fedcba.m3u8"),
			NodeId:         "node_demo_us_west_01",
			DurationMs:     int64Ptr(8750), // 8.75 seconds
			WarmDurationMs: int64Ptr(350),  // 0.35 seconds
		},
		{
			Id:        "se_demo_004",
			Timestamp: timestamppb.New(now.Add(-1*time.Hour - 5*time.Minute)),
			TenantId:  "00000000-0000-0000-0000-000000000001",
			StreamId:  streamFilter,
			AssetHash: "fedcba98765432109876543210fedcba",
			Action:    "cache_started",
			AssetType: "dvr",
			SizeBytes: 250000000,
			S3Url:     stringPtr("s3://frameworks-demo/dvr/demo_live_stream_001/fedcba98765432109876543210fedcba/fedcba98765432109876543210fedcba.m3u8"),
			NodeId:    "node_demo_us_west_01",
		},
		{
			Id:         "se_demo_005",
			Timestamp:  timestamppb.New(now.Add(-24 * time.Hour)),
			TenantId:   "00000000-0000-0000-0000-000000000001",
			StreamId:   streamFilter,
			AssetHash:  "fedcba98765432109876543210fedcba",
			Action:     "synced",
			AssetType:  "dvr",
			SizeBytes:  250000000,
			S3Url:      stringPtr("s3://frameworks-demo/dvr/demo_live_stream_001/fedcba98765432109876543210fedcba/fedcba98765432109876543210fedcba.m3u8"),
			LocalPath:  stringPtr("/var/lib/mistserver/recordings/dvr/demo_live_stream_001/fedcba98765432109876543210fedcba/fedcba98765432109876543210fedcba.m3u8"),
			NodeId:     "node_demo_us_west_01",
			DurationMs: int64Ptr(12500), // 12.5 seconds
		},
	}

	edges := make([]*model.StorageEventEdge, len(events))
	for i, event := range events {
		edges[i] = &model.StorageEventEdge{
			Cursor: event.Id,
			Node:   event,
		}
	}

	edgeNodes := make([]*periscopepb.StorageEvent, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.StorageEventsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(events),
	}
}

// GenerateViewerSessionsConnection creates demo viewer sessions with pagination.
// These represent individual viewer session data from ClickHouse viewer_sessions table.
func GenerateViewerSessionsConnection(streamFilter *string) *model.ViewerSessionsConnection {
	now := time.Now()

	stream := "demo_live_stream_001"
	if streamFilter != nil && *streamFilter != "" {
		stream = *streamFilter
	}

	sessions := []*periscopepb.ViewerSession{
		{
			SessionId:         "sess_demo_viewer_001",
			Timestamp:         timestamppb.New(now.Add(-30 * time.Minute)),
			StreamId:          stream,
			TenantId:          "00000000-0000-0000-0000-000000000001",
			NodeId:            "node_demo_us_west_01",
			ConnectionAddr:    "", // Redacted for privacy
			Connector:         "HLS",
			CountryCode:       "US",
			City:              "San Francisco",
			Latitude:          37.7749,
			Longitude:         -122.4194,
			DurationSeconds:   1800, // 30 minutes
			BytesUp:           512000,
			BytesDown:         256000000, // 256 MB downloaded
			ViewerCount:       1,
			ConnectionType:    "HLS",
			ConnectionQuality: 0.95,
			BufferHealth:      0.98,
		},
		{
			SessionId:         "sess_demo_viewer_002",
			Timestamp:         timestamppb.New(now.Add(-45 * time.Minute)),
			StreamId:          stream,
			TenantId:          "00000000-0000-0000-0000-000000000001",
			NodeId:            "node_demo_eu_west_01",
			ConnectionAddr:    "", // Redacted for privacy
			Connector:         "DASH",
			CountryCode:       "GB",
			City:              "London",
			Latitude:          51.5074,
			Longitude:         -0.1278,
			DurationSeconds:   2700, // 45 minutes
			BytesUp:           768000,
			BytesDown:         384000000, // 384 MB downloaded
			ViewerCount:       1,
			ConnectionType:    "DASH",
			ConnectionQuality: 0.92,
			BufferHealth:      0.96,
		},
		{
			SessionId:         "sess_demo_viewer_003",
			Timestamp:         timestamppb.New(now.Add(-15 * time.Minute)),
			StreamId:          stream,
			TenantId:          "00000000-0000-0000-0000-000000000001",
			NodeId:            "node_demo_us_west_01",
			ConnectionAddr:    "", // Redacted for privacy
			Connector:         "WebRTC",
			CountryCode:       "CA",
			City:              "Toronto",
			Latitude:          43.6532,
			Longitude:         -79.3832,
			DurationSeconds:   900, // 15 minutes (still watching)
			BytesUp:           256000,
			BytesDown:         128000000, // 128 MB downloaded
			ViewerCount:       1,
			ConnectionType:    "WebRTC",
			ConnectionQuality: 0.97,
			BufferHealth:      0.99,
		},
		{
			SessionId:         "sess_demo_viewer_004",
			Timestamp:         timestamppb.New(now.Add(-60 * time.Minute)),
			StreamId:          stream,
			TenantId:          "00000000-0000-0000-0000-000000000001",
			NodeId:            "node_demo_apac_01",
			ConnectionAddr:    "", // Redacted for privacy
			Connector:         "HLS",
			CountryCode:       "JP",
			City:              "Tokyo",
			Latitude:          35.6762,
			Longitude:         139.6503,
			DurationSeconds:   3600, // 60 minutes
			BytesUp:           1024000,
			BytesDown:         512000000, // 512 MB downloaded
			ViewerCount:       1,
			ConnectionType:    "HLS",
			ConnectionQuality: 0.88,
			BufferHealth:      0.94,
		},
		{
			SessionId:         "sess_demo_viewer_005",
			Timestamp:         timestamppb.New(now.Add(-10 * time.Minute)),
			StreamId:          stream,
			TenantId:          "00000000-0000-0000-0000-000000000001",
			NodeId:            "node_demo_us_west_01",
			ConnectionAddr:    "", // Redacted for privacy
			Connector:         "RTMP",
			CountryCode:       "US",
			City:              "Los Angeles",
			Latitude:          34.0522,
			Longitude:         -118.2437,
			DurationSeconds:   600, // 10 minutes
			BytesUp:           128000,
			BytesDown:         64000000, // 64 MB downloaded
			ViewerCount:       1,
			ConnectionType:    "RTMP",
			ConnectionQuality: 0.91,
			BufferHealth:      0.93,
		},
	}

	edges := make([]*model.ViewerSessionEdge, len(sessions))
	for i, session := range sessions {
		edges[i] = &model.ViewerSessionEdge{
			Cursor: session.SessionId,
			Node:   session,
		}
	}

	edgeNodes := make([]*periscopepb.ViewerSession, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ViewerSessionsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(sessions),
	}
}

// GenerateServiceInstancesConnection creates demo service instances for infrastructure
func GenerateServiceInstancesConnection() *model.ServiceInstancesConnection {
	now := time.Now()

	instances := []*quartermasterpb.ServiceInstance{
		{
			Id:              "svc_demo_001",
			InstanceId:      "mist-instance-001",
			ServiceId:       "service_mist",
			ClusterId:       "cluster_demo_us_west",
			NodeId:          stringPtr("node_demo_us_west_01"),
			Status:          "running",
			HealthStatus:    "healthy",
			Version:         stringPtr("3.4.0"),
			StartedAt:       timestamppb.New(now.Add(-24 * time.Hour)),
			LastHealthCheck: timestamppb.New(now.Add(-30 * time.Second)),
			CreatedAt:       timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			UpdatedAt:       timestamppb.New(now.Add(-30 * time.Second)),
		},
		{
			Id:              "svc_demo_002",
			InstanceId:      "caddy-instance-001",
			ServiceId:       "service_caddy",
			ClusterId:       "cluster_demo_us_west",
			NodeId:          stringPtr("node_demo_us_west_01"),
			Status:          "running",
			HealthStatus:    "healthy",
			Version:         stringPtr("2.7.6"),
			StartedAt:       timestamppb.New(now.Add(-24 * time.Hour)),
			LastHealthCheck: timestamppb.New(now.Add(-25 * time.Second)),
			CreatedAt:       timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			UpdatedAt:       timestamppb.New(now.Add(-25 * time.Second)),
		},
		{
			Id:              "svc_demo_003",
			InstanceId:      "helmsman-instance-001",
			ServiceId:       "service_helmsman",
			ClusterId:       "cluster_demo_us_west",
			NodeId:          stringPtr("node_demo_us_west_01"),
			Status:          "running",
			HealthStatus:    "healthy",
			Version:         stringPtr("1.0.0"),
			StartedAt:       timestamppb.New(now.Add(-24 * time.Hour)),
			LastHealthCheck: timestamppb.New(now.Add(-20 * time.Second)),
			CreatedAt:       timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			UpdatedAt:       timestamppb.New(now.Add(-20 * time.Second)),
		},
	}

	edges := make([]*model.ServiceInstanceEdge, len(instances))
	for i, instance := range instances {
		edges[i] = &model.ServiceInstanceEdge{
			Cursor: instance.Id,
			Node:   instance,
		}
	}

	edgeNodes := make([]*quartermasterpb.ServiceInstance, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ServiceInstancesConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(instances),
	}
}

// GenerateServiceInstances returns a slice of demo service instances (non-paginated)
func GenerateServiceInstances() []*quartermasterpb.ServiceInstance {
	conn := GenerateServiceInstancesConnection()
	result := make([]*quartermasterpb.ServiceInstance, len(conn.Edges))
	for i, edge := range conn.Edges {
		result[i] = edge.Node
	}
	return result
}

// GenerateNodesConnection creates demo nodes for infrastructure
func GenerateNodesConnection() *model.NodesConnection {
	now := time.Now()

	nodes := []*quartermasterpb.InfrastructureNode{
		{
			Id:            "node_demo_us_west_01",
			NodeId:        "node_demo_us_west_01",
			NodeName:      "US West Primary",
			NodeType:      infra.NodeTypeEdge,
			ClusterId:     "cluster_demo_us_west",
			InternalIp:    stringPtr("10.0.1.10"),
			ExternalIp:    stringPtr("203.0.113.10"),
			Region:        stringPtr("us-west-2"),
			CpuCores:      int32Ptr(8),
			MemoryGb:      int32Ptr(16),
			DiskGb:        int32Ptr(500),
			LastHeartbeat: timestamppb.New(now.Add(-2 * time.Minute)),
			CreatedAt:     timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			UpdatedAt:     timestamppb.New(now.Add(-1 * time.Hour)),
		},
		{
			Id:            "node_demo_eu_west_01",
			NodeId:        "node_demo_eu_west_01",
			NodeName:      "EU West Primary",
			NodeType:      infra.NodeTypeEdge,
			ClusterId:     "cluster_demo_eu_west",
			InternalIp:    stringPtr("10.0.2.10"),
			ExternalIp:    stringPtr("203.0.113.20"),
			Region:        stringPtr("eu-west-1"),
			CpuCores:      int32Ptr(8),
			MemoryGb:      int32Ptr(16),
			DiskGb:        int32Ptr(500),
			LastHeartbeat: timestamppb.New(now.Add(-1 * time.Minute)),
			CreatedAt:     timestamppb.New(now.Add(-25 * 24 * time.Hour)),
			UpdatedAt:     timestamppb.New(now.Add(-2 * time.Hour)),
		},
		{
			Id:            "node_demo_ap_east_01",
			NodeId:        "node_demo_ap_east_01",
			NodeName:      "AP East Primary",
			NodeType:      infra.NodeTypeEdge,
			ClusterId:     "cluster_demo_ap_east",
			InternalIp:    stringPtr("10.0.3.10"),
			ExternalIp:    stringPtr("203.0.113.30"),
			Region:        stringPtr("ap-northeast-1"),
			CpuCores:      int32Ptr(4),
			MemoryGb:      int32Ptr(8),
			DiskGb:        int32Ptr(250),
			LastHeartbeat: timestamppb.New(now.Add(-30 * time.Second)),
			CreatedAt:     timestamppb.New(now.Add(-20 * 24 * time.Hour)),
			UpdatedAt:     timestamppb.New(now.Add(-30 * time.Minute)),
		},
	}

	edges := make([]*model.NodeEdge, len(nodes))
	for i, node := range nodes {
		edges[i] = &model.NodeEdge{
			Cursor: node.Id,
			Node:   node,
		}
	}

	edgeNodes := make([]*quartermasterpb.InfrastructureNode, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.NodesConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(nodes),
	}
}

// GenerateClustersConnection creates demo clusters for infrastructure
func GenerateClustersConnection() *model.ClustersConnection {
	now := time.Now()

	clusters := []*quartermasterpb.InfrastructureCluster{
		{
			Id:                   "cluster_demo_us_west",
			ClusterId:            "cluster_demo_us_west",
			ClusterName:          "US West Demo Cluster",
			ClusterType:          infra.ClusterTypeEdge,
			DeploymentModel:      "hybrid",
			BaseUrl:              "https://us-west.demo.frameworks.video",
			MaxConcurrentStreams: 100,
			MaxConcurrentViewers: 10000,
			HealthStatus:         "healthy",
			IsActive:             true,
			CreatedAt:            timestamppb.New(now.Add(-60 * 24 * time.Hour)),
			UpdatedAt:            timestamppb.New(now.Add(-1 * time.Hour)),
		},
		{
			Id:                   "cluster_demo_eu_west",
			ClusterId:            "cluster_demo_eu_west",
			ClusterName:          "EU West Demo Cluster",
			ClusterType:          infra.ClusterTypeEdge,
			DeploymentModel:      "hybrid",
			BaseUrl:              "https://eu-west.demo.frameworks.video",
			MaxConcurrentStreams: 50,
			MaxConcurrentViewers: 5000,
			HealthStatus:         "healthy",
			IsActive:             true,
			CreatedAt:            timestamppb.New(now.Add(-45 * 24 * time.Hour)),
			UpdatedAt:            timestamppb.New(now.Add(-2 * time.Hour)),
		},
	}

	edges := make([]*model.ClusterEdge, len(clusters))
	for i, cluster := range clusters {
		edges[i] = &model.ClusterEdge{
			Cursor: cluster.Id,
			Node:   cluster,
		}
	}

	edgeNodes := make([]*quartermasterpb.InfrastructureCluster, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ClustersConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(clusters),
	}
}

// GenerateBootstrapTokens creates demo bootstrap tokens
func GenerateBootstrapTokens() []*quartermasterpb.BootstrapToken {
	now := time.Now()
	return []*quartermasterpb.BootstrapToken{
		{
			Id:         "token_boot_001",
			Name:       "Edge Node Token",
			Token:      "boot_edge_xyz123",
			Kind:       "edge_node",
			TenantId:   stringPtr("00000000-0000-0000-0000-000000000001"),
			UsageLimit: int32Ptr(10),
			UsageCount: 2,
			ExpiresAt:  timestamppb.New(now.Add(24 * time.Hour)),
			CreatedAt:  timestamppb.New(now.Add(-1 * time.Hour)),
		},
	}
}

// GenerateInfrastructureNodes returns a slice of demo nodes (wrapper around connection gen)
func GenerateInfrastructureNodes() []*quartermasterpb.InfrastructureNode {
	conn := GenerateNodesConnection()
	result := make([]*quartermasterpb.InfrastructureNode, len(conn.Edges))
	for i, edge := range conn.Edges {
		result[i] = edge.Node
	}
	return result
}

// GenerateInfrastructureClusters returns a slice of demo clusters (wrapper around connection gen)
func GenerateInfrastructureClusters() []*quartermasterpb.InfrastructureCluster {
	conn := GenerateClustersConnection()
	result := make([]*quartermasterpb.InfrastructureCluster, len(conn.Edges))
	for i, edge := range conn.Edges {
		result[i] = edge.Node
	}
	return result
}

// ============================================================================
// CLUSTER MARKETPLACE DEMO DATA
// ============================================================================

// GenerateMarketplaceClusters returns demo marketplace cluster entries
func GenerateMarketplaceClusters() []*quartermasterpb.MarketplaceClusterEntry {
	return []*quartermasterpb.MarketplaceClusterEntry{
		{
			ClusterId:        DemoMediaClusterID,
			ClusterName:      "Demo Media Cluster",
			ShortDescription: stringPtr("Platform media cluster seeded for local development"),
			Visibility:       quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC,
			PricingModel:     quartermasterpb.ClusterPricingModel_CLUSTER_PRICING_FREE_UNMETERED,
			OwnerName:        stringPtr("FrameWorks"),
			IsEligible:       true,
			IsSubscribed:     true,
		},
		{
			ClusterId:         DemoCentralClusterID,
			ClusterName:       "Central Primary",
			ShortDescription:  stringPtr("Core platform cluster used by provisioned central services"),
			Visibility:        quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC,
			PricingModel:      quartermasterpb.ClusterPricingModel_CLUSTER_PRICING_METERED,
			MonthlyPriceCents: 0,
			OwnerName:         stringPtr("FrameWorks"),
			IsEligible:        true,
			IsSubscribed:      false,
		},
		{
			ClusterId:         DemoSelfHostedCluster,
			ClusterName:       "Demo Self-hosted Cluster",
			ShortDescription:  stringPtr("Tenant-owned edge cluster with self-hosted pricing"),
			Visibility:        quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE,
			PricingModel:      quartermasterpb.ClusterPricingModel_CLUSTER_PRICING_FREE_UNMETERED,
			MonthlyPriceCents: 0,
			OwnerName:         stringPtr("Demo Tenant"),
			IsEligible:        true,
			IsSubscribed:      true,
		},
		{
			ClusterId:         "cluster_demo_enterprise",
			ClusterName:       "Enterprise Private Cloud",
			ShortDescription:  stringPtr("Dedicated infrastructure for enterprise clients"),
			Visibility:        quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_UNLISTED,
			PricingModel:      quartermasterpb.ClusterPricingModel_CLUSTER_PRICING_MONTHLY,
			MonthlyPriceCents: 99900, // $999/month
			OwnerName:         stringPtr("ACME Corp"),
			IsEligible:        false,
			DenialReason:      stringPtr("Requires a higher billing tier. Contact us to upgrade."),
			IsSubscribed:      false,
		},
	}
}

// GenerateMySubscriptions returns clusters the demo tenant is subscribed to
// This represents the "My Subscriptions" list showing clusters the user has access to
func GenerateMySubscriptions() []*quartermasterpb.InfrastructureCluster {
	now := time.Now()
	return []*quartermasterpb.InfrastructureCluster{
		{
			Id:                   DemoMediaClusterID,
			ClusterId:            DemoMediaClusterID,
			ClusterName:          "Demo Media Cluster",
			ClusterType:          infra.ClusterTypeEdge,
			DeploymentModel:      "managed",
			BaseUrl:              "https://api.demo.frameworks.dev",
			MaxConcurrentStreams: 100,
			MaxConcurrentViewers: 10000,
			HealthStatus:         "healthy",
			IsActive:             true,
			IsDefaultCluster:     true,
			CreatedAt:            timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			UpdatedAt:            timestamppb.New(now.Add(-1 * time.Hour)),
		},
		{
			Id:                   DemoSelfHostedCluster,
			ClusterId:            DemoSelfHostedCluster,
			ClusterName:          "Demo Self-hosted Cluster",
			ClusterType:          infra.ClusterTypeEdge,
			DeploymentModel:      "self_hosted",
			BaseUrl:              "https://selfhosted.demo.frameworks.dev",
			MaxConcurrentStreams: 25,
			MaxConcurrentViewers: 2500,
			HealthStatus:         "healthy",
			IsActive:             true,
			IsDefaultCluster:     false,
			CreatedAt:            timestamppb.New(now.Add(-7 * 24 * time.Hour)),
			UpdatedAt:            timestamppb.New(now.Add(-30 * time.Minute)),
		},
	}
}

// GenerateClusterInvites returns demo cluster invites (for cluster owners)
func GenerateClusterInvites() []*quartermasterpb.ClusterInvite {
	now := time.Now()
	return []*quartermasterpb.ClusterInvite{
		{
			Id:                "invite_demo_001",
			ClusterId:         "cluster_demo_enterprise",
			InvitedTenantId:   "tenant_demo_partner",
			InviteToken:       "inv_tok_demo_abc123",
			AccessLevel:       "subscriber",
			Status:            "pending",
			InvitedTenantName: stringPtr("Partner Inc"),
			CreatedAt:         timestamppb.New(now.Add(-24 * time.Hour)),
			ExpiresAt:         timestamppb.New(now.Add(6 * 24 * time.Hour)),
		},
	}
}

// GenerateMyClusterInvites returns demo pending invites for the current tenant
func GenerateMyClusterInvites() []*quartermasterpb.ClusterInvite {
	now := time.Now()
	return []*quartermasterpb.ClusterInvite{
		{
			Id:                "invite_demo_002",
			ClusterId:         "cluster_demo_premium",
			InvitedTenantId:   "tenant_demo_frameworks",
			InviteToken:       "inv_tok_demo_xyz789",
			AccessLevel:       "subscriber",
			Status:            "pending",
			InvitedTenantName: stringPtr("Demo User"),
			CreatedAt:         timestamppb.New(now.Add(-2 * time.Hour)),
			ExpiresAt:         timestamppb.New(now.Add(28 * 24 * time.Hour)),
		},
	}
}

// GeneratePendingSubscriptions returns demo pending subscription requests
func GeneratePendingSubscriptions() []*quartermasterpb.ClusterSubscription {
	now := time.Now()
	return []*quartermasterpb.ClusterSubscription{
		{
			Id:                 "sub_demo_001",
			TenantId:           "tenant_demo_requester",
			ClusterId:          "cluster_demo_enterprise",
			AccessLevel:        "subscriber",
			SubscriptionStatus: quartermasterpb.ClusterSubscriptionStatus_SUBSCRIPTION_STATUS_PENDING_APPROVAL,
			TenantName:         stringPtr("Requester Corp"),
			ClusterName:        stringPtr("Enterprise Private Cloud"),
			RequestedAt:        timestamppb.New(now.Add(-4 * time.Hour)),
			CreatedAt:          timestamppb.New(now.Add(-4 * time.Hour)),
			UpdatedAt:          timestamppb.New(now.Add(-4 * time.Hour)),
		},
	}
}

// GenerateNodePerformance5mConnection creates demo 5-minute node performance data
func GenerateNodePerformance5mConnection(nodeID *string) *model.NodePerformance5mConnection {
	now := time.Now()

	nodeFilter := "node_demo_us_west_01"
	if nodeID != nil && *nodeID != "" {
		nodeFilter = *nodeID
	}

	records := []*periscopepb.NodePerformance5M{
		{
			Id:             "np5m_demo_001",
			Timestamp:      timestamppb.New(now.Truncate(5 * time.Minute)),
			NodeId:         nodeFilter,
			AvgCpu:         45.5,
			MaxCpu:         68.2,
			AvgMemory:      62.3,
			MaxMemory:      75.8,
			TotalBandwidth: 5400000000, // 5.4 GB
			AvgStreams:     12,
			MaxStreams:     18,
		},
		{
			Id:             "np5m_demo_002",
			Timestamp:      timestamppb.New(now.Add(-5 * time.Minute).Truncate(5 * time.Minute)),
			NodeId:         nodeFilter,
			AvgCpu:         52.1,
			MaxCpu:         72.5,
			AvgMemory:      65.8,
			MaxMemory:      78.2,
			TotalBandwidth: 6200000000, // 6.2 GB
			AvgStreams:     15,
			MaxStreams:     22,
		},
		{
			Id:             "np5m_demo_003",
			Timestamp:      timestamppb.New(now.Add(-10 * time.Minute).Truncate(5 * time.Minute)),
			NodeId:         nodeFilter,
			AvgCpu:         38.7,
			MaxCpu:         55.3,
			AvgMemory:      58.1,
			MaxMemory:      68.5,
			TotalBandwidth: 4100000000, // 4.1 GB
			AvgStreams:     10,
			MaxStreams:     14,
		},
	}

	edges := make([]*model.NodePerformance5mEdge, len(records))
	for i, record := range records {
		edges[i] = &model.NodePerformance5mEdge{
			Cursor: record.Id,
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.NodePerformance5M, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.NodePerformance5mConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(records),
	}
}

// GenerateViewerHoursHourlyConnection creates demo hourly viewer-hours data
func GenerateViewerHoursHourlyConnection(stream *string) *model.ViewerHoursHourlyConnection {
	now := time.Now()

	streamID := "demo_live_stream_001"
	if stream != nil && *stream != "" {
		streamID = *stream
	}

	records := []*periscopepb.ViewerHoursHourly{
		{
			Id:                  "vhh_demo_001",
			Hour:                timestamppb.New(now.Truncate(time.Hour)),
			TenantId:            "00000000-0000-0000-0000-000000000001",
			StreamId:            streamID,
			CountryCode:         "US",
			UniqueViewers:       185,
			TotalSessionSeconds: 56700,
			TotalBytes:          2_400_000_000, // 2.4 GB
		},
		{
			Id:                  "vhh_demo_002",
			Hour:                timestamppb.New(now.Add(-1 * time.Hour).Truncate(time.Hour)),
			TenantId:            "00000000-0000-0000-0000-000000000001",
			StreamId:            streamID,
			CountryCode:         "DE",
			UniqueViewers:       92,
			TotalSessionSeconds: 28350,
			TotalBytes:          1_150_000_000, // 1.15 GB
		},
		{
			Id:                  "vhh_demo_003",
			Hour:                timestamppb.New(now.Add(-2 * time.Hour).Truncate(time.Hour)),
			TenantId:            "00000000-0000-0000-0000-000000000001",
			StreamId:            streamID,
			CountryCode:         "GB",
			UniqueViewers:       78,
			TotalSessionSeconds: 24120,
			TotalBytes:          980_000_000, // 0.98 GB
		},
	}

	edges := make([]*model.ViewerHoursHourlyEdge, len(records))
	for i, record := range records {
		edges[i] = &model.ViewerHoursHourlyEdge{
			Cursor: record.Id,
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.ViewerHoursHourly, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ViewerHoursHourlyConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(records),
	}
}

// GenerateViewerGeoHourlyConnection creates demo hourly geographic viewer data
func GenerateViewerGeoHourlyConnection() *model.ViewerGeoHourlyConnection {
	now := time.Now()

	records := []*periscopepb.ViewerGeoHourly{
		{
			Id:          "vgh_demo_001",
			Hour:        timestamppb.New(now.Truncate(time.Hour)),
			TenantId:    "00000000-0000-0000-0000-000000000001",
			CountryCode: "US",
			ViewerCount: 185,
			ViewerHours: 15.75,
			EgressGb:    2.4,
		},
		{
			Id:          "vgh_demo_002",
			Hour:        timestamppb.New(now.Truncate(time.Hour)),
			TenantId:    "00000000-0000-0000-0000-000000000001",
			CountryCode: "DE",
			ViewerCount: 92,
			ViewerHours: 7.875,
			EgressGb:    1.15,
		},
		{
			Id:          "vgh_demo_003",
			Hour:        timestamppb.New(now.Truncate(time.Hour)),
			TenantId:    "00000000-0000-0000-0000-000000000001",
			CountryCode: "GB",
			ViewerCount: 78,
			ViewerHours: 6.7,
			EgressGb:    0.98,
		},
		{
			Id:          "vgh_demo_004",
			Hour:        timestamppb.New(now.Truncate(time.Hour)),
			TenantId:    "00000000-0000-0000-0000-000000000001",
			CountryCode: "JP",
			ViewerCount: 45,
			ViewerHours: 3.85,
			EgressGb:    0.62,
		},
	}

	edges := make([]*model.ViewerGeoHourlyEdge, len(records))
	for i, record := range records {
		edges[i] = &model.ViewerGeoHourlyEdge{
			Cursor: record.Id,
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.ViewerGeoHourly, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ViewerGeoHourlyConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(records),
	}
}

// GenerateStreamHealth5mConnection creates demo 5-minute stream health data
func GenerateStreamHealth5mConnection(stream *string) *model.StreamHealth5mConnection {
	now := time.Now()

	streamID := "demo_live_stream_001"
	if stream != nil && *stream != "" {
		streamID = *stream
	}

	records := []*periscopepb.StreamHealth5M{
		{
			Id:             "sh5m_demo_001",
			Timestamp:      timestamppb.New(now.Truncate(5 * time.Minute)),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       streamID,
			NodeId:         "node_demo_us_west_01",
			RebufferCount:  0,
			IssueCount:     0,
			SampleIssues:   "",
			AvgBitrate:     2500,
			AvgFps:         29.97,
			BufferDryCount: 0,
			QualityTier:    "1080p",
		},
		{
			Id:             "sh5m_demo_002",
			Timestamp:      timestamppb.New(now.Add(-5 * time.Minute).Truncate(5 * time.Minute)),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       streamID,
			NodeId:         "node_demo_us_west_01",
			RebufferCount:  2,
			IssueCount:     1,
			SampleIssues:   "buffer_dry",
			AvgBitrate:     2350,
			AvgFps:         28.5,
			BufferDryCount: 1,
			QualityTier:    "1080p",
		},
		{
			Id:             "sh5m_demo_003",
			Timestamp:      timestamppb.New(now.Add(-10 * time.Minute).Truncate(5 * time.Minute)),
			TenantId:       "00000000-0000-0000-0000-000000000001",
			StreamId:       streamID,
			NodeId:         "node_demo_us_west_01",
			RebufferCount:  0,
			IssueCount:     0,
			SampleIssues:   "",
			AvgBitrate:     2480,
			AvgFps:         29.95,
			BufferDryCount: 0,
			QualityTier:    "1080p",
		},
	}

	edges := make([]*model.StreamHealth5mEdge, len(records))
	for i, record := range records {
		edges[i] = &model.StreamHealth5mEdge{
			Cursor: record.Id,
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.StreamHealth5M, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.StreamHealth5mConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(records),
	}
}

// GenerateTenantDailyStats creates demo daily tenant statistics
func GenerateTenantDailyStats(days *int) []*periscopepb.TenantDailyStat {
	now := time.Now()
	daysCount := 7
	if days != nil && *days > 0 {
		daysCount = *days
	}
	if daysCount > 365 {
		daysCount = 365
	}

	stats := make([]*periscopepb.TenantDailyStat, daysCount)
	for i := 0; i < daysCount; i++ {
		dayTime := now.Add(time.Duration(-i) * 24 * time.Hour).Truncate(24 * time.Hour)
		stats[i] = &periscopepb.TenantDailyStat{
			Id:            fmt.Sprintf("tds_demo_%03d", i+1),
			Date:          timestamppb.New(dayTime),
			TenantId:      "00000000-0000-0000-0000-000000000001",
			EgressGb:      float64(25 + i*3 + (i%3)*5),
			ViewerHours:   float64(150 + i*20 + (i%2)*35),
			UniqueViewers: int32(450 + i*50 + (i%3)*75),
			TotalSessions: int32(1250 + i*100 + (i%2)*180),
			TotalViews:    int64(2500 + int64(i)*200 + int64(i%3)*350),
		}
	}

	return stats
}

// =============================================================================
// VOD DEMO GENERATORS
// =============================================================================

// GenerateVodUploadSession creates a demo VOD upload session
func GenerateVodUploadSession(filename string, sizeBytes float64) *model.VodUploadSession {
	now := time.Now()

	// Calculate parts (20MB chunks)
	partSize := int64(20 * 1024 * 1024) // 20MB
	partCount := int(math.Ceil(sizeBytes / float64(partSize)))
	if partCount < 1 {
		partCount = 1
	}
	if partCount > 100 {
		partCount = 100 // Cap for demo
	}

	parts := make([]*sharedpb.VodUploadPart, partCount)
	for i := 0; i < partCount; i++ {
		parts[i] = &sharedpb.VodUploadPart{
			PartNumber:   int32(i + 1),
			PresignedUrl: fmt.Sprintf("https://demo-s3.example.com/vod/upload/%s?partNumber=%d&uploadId=demo_upload_123", filename, i+1),
		}
	}

	return &model.VodUploadSession{
		ID:           "demo_upload_" + now.Format("20060102150405"),
		ArtifactID:   "artifact_demo_vod_" + now.Format("20060102150405"),
		ArtifactHash: DemoVodHash,
		PlaybackID:   DemoVodPlaybackID,
		PartSize:     float64(partSize),
		Parts:        parts,
		ExpiresAt:    now.Add(2 * time.Hour),
	}
}

// GenerateVodUploadStatus creates resumable multipart upload state for demo mode.
func GenerateVodUploadStatus(uploadID string) *sharedpb.GetVodUploadStatusResponse {
	now := time.Now()
	if strings.TrimSpace(uploadID) == "" {
		uploadID = "demo_upload_active"
	}

	return &sharedpb.GetVodUploadStatusResponse{
		UploadId:       uploadID,
		State:          sharedpb.VodStatus_VOD_STATUS_UPLOADING,
		ExpiresAt:      timestamppb.New(now.Add(90 * time.Minute)),
		RetentionUntil: timestamppb.New(now.AddDate(0, 0, 180)),
		UploadedParts: []*sharedpb.VodUploadedPart{
			{PartNumber: 1, Etag: "\"demo-part-1-etag\"", SizeBytes: 20 * 1024 * 1024},
			{PartNumber: 3, Etag: "\"demo-part-3-etag\"", SizeBytes: 20 * 1024 * 1024},
		},
		MissingParts: []int32{2, 4, 5},
		ArtifactHash: DemoVodHash,
		PlaybackId:   DemoVodPlaybackID,
	}
}

// GenerateVodAsset creates a single demo VOD asset
func GenerateVodAsset() *model.VodAsset {
	now := time.Now()
	title := "Product Demo 2024"
	description := "Annual product demonstration showcasing new streaming features"
	filename := "product_demo_2024.webm"
	sizeBytes := float64(149099)
	durationMs := 4000
	resolution := "640x360"
	videoCodec := "vp9"
	audioCodec := "opus"
	bitrateKbps := 300

	return &model.VodAsset{
		ID:              globalid.Encode(globalid.TypeVodAsset, DemoVodHash),
		ArtifactHash:    DemoVodHash,
		PlaybackID:      DemoVodPlaybackID,
		Title:           &title,
		Description:     &description,
		Filename:        &filename,
		Status:          model.VodAssetStatusReady,
		StorageLocation: "s3",
		SizeBytes:       &sizeBytes,
		DurationMs:      &durationMs,
		Resolution:      &resolution,
		VideoCodec:      &videoCodec,
		AudioCodec:      &audioCodec,
		BitrateKbps:     &bitrateKbps,
		CreatedAt:       now.Add(-24 * time.Hour),
		UpdatedAt:       now.Add(-23 * time.Hour),
	}
}

// GenerateVodAssets creates a list of demo VOD assets
func GenerateVodAssets() []*model.VodAsset {
	now := time.Now()

	sp := func(s string) *string { return &s }
	fp := func(f float64) *float64 { return &f }
	ip := func(i int) *int { return &i }

	return []*model.VodAsset{
		{
			ID:              globalid.Encode(globalid.TypeVodAsset, DemoVodHash),
			ArtifactHash:    DemoVodHash,
			PlaybackID:      DemoVodPlaybackID,
			Title:           sp("Product Demo 2024"),
			Description:     sp("Annual product demonstration showcasing new streaming features"),
			Filename:        sp("product_demo_2024.webm"),
			Status:          model.VodAssetStatusReady,
			StorageLocation: "s3",
			SizeBytes:       fp(149099),
			DurationMs:      ip(4000),
			Resolution:      sp("640x360"),
			VideoCodec:      sp("vp9"),
			AudioCodec:      sp("opus"),
			BitrateKbps:     ip(300),
			CreatedAt:       now.Add(-48 * time.Hour),
			UpdatedAt:       now.Add(-47 * time.Hour),
		},
		{
			ID:              "vod_demo_002",
			ArtifactHash:    "b2c3d4e5f678901234567890123456bc",
			PlaybackID:      "pl_demo_vod_002",
			Title:           sp("Tutorial: Getting Started"),
			Description:     sp("Step-by-step guide for new users"),
			Filename:        sp("getting_started_tutorial.mp4"),
			Status:          model.VodAssetStatusReady,
			StorageLocation: "local",
			SizeBytes:       fp(180 * 1024 * 1024),
			DurationMs:      ip(420000), // 7 minutes
			Resolution:      sp("1280x720"),
			VideoCodec:      sp("h264"),
			AudioCodec:      sp("aac"),
			BitrateKbps:     ip(4000),
			CreatedAt:       now.Add(-24 * time.Hour),
			UpdatedAt:       now.Add(-23 * time.Hour),
		},
		{
			ID:              "vod_demo_003",
			ArtifactHash:    "c3d4e5f67890123456789012345678cd",
			PlaybackID:      "pl_demo_vod_003",
			Title:           sp("Feature Highlight Reel"),
			Filename:        sp("feature_highlights.mp4"),
			Status:          model.VodAssetStatusProcessing,
			StorageLocation: "s3",
			SizeBytes:       fp(320 * 1024 * 1024),
			CreatedAt:       now.Add(-2 * time.Hour),
			UpdatedAt:       now.Add(-1 * time.Hour),
		},
		{
			ID:              "vod_demo_004",
			ArtifactHash:    "d4e5f6789012345678901234567890de",
			PlaybackID:      "pl_demo_vod_004",
			Title:           sp("Conference Recording"),
			Description:     sp("Annual developer conference keynote"),
			Filename:        sp("conference_2024.mp4"),
			Status:          model.VodAssetStatusUploading,
			StorageLocation: "pending",
			SizeBytes:       fp(1500 * 1024 * 1024),
			CreatedAt:       now.Add(-30 * time.Minute),
			UpdatedAt:       now.Add(-10 * time.Minute),
		},
	}
}

// GenerateProcessingUsageConnection creates demo transcoding/processing usage records
func GenerateProcessingUsageConnection(streamName *string, processType *string) *model.ProcessingUsageConnection {
	now := time.Now()

	records := []*periscopepb.ProcessingUsageRecord{
		{
			Id:                  "pu_demo_001",
			Timestamp:           timestamppb.New(now.Add(-1 * time.Hour)),
			TenantId:            "00000000-0000-0000-0000-000000000001",
			NodeId:              "node_demo_us_west_01",
			StreamId:            "demo_live_stream_001",
			ProcessType:         "AV",
			TrackType:           stringPtr("video"),
			DurationMs:          5000,
			InputCodec:          stringPtr("H264"),
			OutputCodec:         stringPtr("H264"),
			InputWidth:          int32Ptr(1920),
			InputHeight:         int32Ptr(1080),
			OutputWidth:         int32Ptr(1280),
			OutputHeight:        int32Ptr(720),
			InputFrames:         int64Ptr(150),
			OutputFrames:        int64Ptr(148),
			InputFramesDelta:    int64Ptr(30),
			OutputFramesDelta:   int64Ptr(30),
			DecodeUsPerFrame:    int64Ptr(850),
			TransformUsPerFrame: int64Ptr(420),
			EncodeUsPerFrame:    int64Ptr(1200),
			RtfIn:               float64Ptr(0.95),
			RtfOut:              float64Ptr(0.97),
			PipelineLagMs:       int64Ptr(45),
			OutputBitrateBps:    int64Ptr(4500000),
		},
		{
			Id:               "pu_demo_002",
			Timestamp:        timestamppb.New(now.Add(-1*time.Hour - 5*time.Second)),
			TenantId:         "00000000-0000-0000-0000-000000000001",
			NodeId:           "node_demo_us_west_01",
			StreamId:         "demo_live_stream_001",
			ProcessType:      "AV",
			TrackType:        stringPtr("audio"),
			DurationMs:       5000,
			InputCodec:       stringPtr("AAC"),
			OutputCodec:      stringPtr("AAC"),
			SampleRate:       int32Ptr(48000),
			Channels:         int32Ptr(2),
			InputFrames:      int64Ptr(240),
			OutputFrames:     int64Ptr(240),
			RtfIn:            float64Ptr(1.0),
			RtfOut:           float64Ptr(1.0),
			PipelineLagMs:    int64Ptr(12),
			OutputBitrateBps: int64Ptr(128000),
		},
		{
			Id:                "pu_demo_003",
			Timestamp:         timestamppb.New(now.Add(-2 * time.Hour)),
			TenantId:          "00000000-0000-0000-0000-000000000001",
			NodeId:            "node_demo_us_west_01",
			StreamId:          "demo_live_stream_002",
			ProcessType:       "Livepeer",
			TrackType:         stringPtr("video"),
			DurationMs:        2000,
			InputCodec:        stringPtr("H264"),
			Width:             int32Ptr(1920),
			Height:            int32Ptr(1080),
			RenditionCount:    int32Ptr(3),
			LivepeerSessionId: stringPtr("lp_session_abc123"),
			SegmentNumber:     int32Ptr(42),
			SegmentStartMs:    int64Ptr(84000),
			InputBytes:        int64Ptr(512000),
			OutputBytesTotal:  int64Ptr(890000),
			TurnaroundMs:      int64Ptr(320),
			SpeedFactor:       float64Ptr(6.25),
			BroadcasterUrl:    stringPtr("https://livepeer-broadcaster.example.com"),
			RenditionsJson:    stringPtr(`[{"name":"720p","bytes":380000},{"name":"480p","bytes":280000},{"name":"360p","bytes":230000}]`),
		},
	}

	// Filter by streamName if provided
	if streamName != nil && *streamName != "" {
		var filtered []*periscopepb.ProcessingUsageRecord
		for _, r := range records {
			if r.StreamId == *streamName {
				filtered = append(filtered, r)
			}
		}
		records = filtered
	}

	// Filter by processType if provided
	if processType != nil && *processType != "" {
		var filtered []*periscopepb.ProcessingUsageRecord
		for _, r := range records {
			if r.ProcessType == *processType {
				filtered = append(filtered, r)
			}
		}
		records = filtered
	}

	edges := make([]*model.ProcessingUsageEdge, len(records))
	for i, r := range records {
		edges[i] = &model.ProcessingUsageEdge{
			Cursor: r.Id,
			Node:   r,
		}
	}

	// Generate demo summaries (last 7 days) with per-codec breakdown
	summaries := make([]*periscopepb.ProcessingUsageSummary, 7)
	for i := 0; i < 7; i++ {
		day := now.AddDate(0, 0, -i).Truncate(24 * time.Hour)
		// Calculate totals from per-codec values
		lpH264 := float64(800 + i*100)
		lpVp9 := float64(200 + i*30)
		lpAv1 := float64(100 + i*15)
		lpHevc := float64(100 + i*5)
		avH264 := float64(5000 + i*300)
		avVp9 := float64(1500 + i*100)
		avAv1 := float64(800 + i*60)
		avHevc := float64(200 + i*20)
		avAac := float64(800 + i*15) // Audio is FREE
		avOpus := float64(200 + i*5) // Audio is FREE

		summaries[i] = &periscopepb.ProcessingUsageSummary{
			Date:     timestamppb.New(day),
			TenantId: "00000000-0000-0000-0000-000000000001",
			// Livepeer totals
			LivepeerSeconds:       lpH264 + lpVp9 + lpAv1 + lpHevc,
			LivepeerSegmentCount:  uint64(600 + i*75),
			LivepeerUniqueStreams: uint32(3 + i%2),
			// Livepeer per-codec
			LivepeerH264Seconds: lpH264,
			LivepeerVp9Seconds:  lpVp9,
			LivepeerAv1Seconds:  lpAv1,
			LivepeerHevcSeconds: lpHevc,
			// Native AV totals
			NativeAvSeconds:       avH264 + avVp9 + avAv1 + avHevc + avAac + avOpus,
			NativeAvSegmentCount:  uint64(1700 + i*100),
			NativeAvUniqueStreams: uint32(5 + i%3),
			// Native AV per-codec
			NativeAvH264Seconds: avH264,
			NativeAvVp9Seconds:  avVp9,
			NativeAvAv1Seconds:  avAv1,
			NativeAvHevcSeconds: avHevc,
			NativeAvAacSeconds:  avAac,
			NativeAvOpusSeconds: avOpus,
			// Track type aggregates
			AudioSeconds: avAac + avOpus,
			VideoSeconds: lpH264 + lpVp9 + lpAv1 + lpHevc + avH264 + avVp9 + avAv1 + avHevc,
		}
	}

	edgeNodes := make([]*periscopepb.ProcessingUsageRecord, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.ProcessingUsageConnection{
		Edges: edges,
		Nodes: edgeNodes,
		PageInfo: &model.PageInfo{
			HasPreviousPage: false,
			HasNextPage:     false,
			StartCursor:     stringPtr("pu_demo_001"),
			EndCursor:       stringPtr("pu_demo_003"),
		},
		TotalCount: len(records),
		Summaries:  summaries,
	}
}

// GenerateRebufferingEventsConnection creates demo rebuffering events data
func GenerateRebufferingEventsConnection(internalName *string) *model.RebufferingEventsConnection {
	now := time.Now()
	streamName := "demo_live_stream_001"
	if internalName != nil && *internalName != "" {
		streamName = *internalName
	}

	// One node's buffer edges: a rebuffer that recovers, then one the stream
	// ends in. The first edge has no previous state.
	bufferStates := []string{"FULL", "DRY", "RECOVER", "DRY", "EMPTY"}
	events := make([]*periscopepb.RebufferingEvent, len(bufferStates))

	for i, state := range bufferStates {
		timestamp := now.Add(-time.Duration(30-i*5) * time.Minute)
		prev := ""
		if i > 0 {
			prev = bufferStates[i-1]
		}
		event := &periscopepb.RebufferingEvent{
			Id:          fmt.Sprintf("rebuf_%d", i+1),
			Timestamp:   timestamppb.New(timestamp),
			StreamId:    streamName,
			NodeId:      "demo_node_001",
			BufferState: state,
			PrevState:   prev,
		}
		if state == "DRY" && (prev == "FULL" || prev == "RECOVER") {
			event.RebufferStart = timestamppb.New(timestamp)
		}
		if prev == "DRY" && (state == "RECOVER" || state == "EMPTY") {
			event.RebufferEnd = timestamppb.New(timestamp)
		}
		events[i] = event
	}

	edges := make([]*model.RebufferingEventEdge, len(events))
	for i, event := range events {
		edges[i] = &model.RebufferingEventEdge{
			Cursor: fmt.Sprintf("rebuf_cursor_%d", i+1),
			Node:   event,
		}
	}

	edgeNodes := make([]*periscopepb.RebufferingEvent, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.RebufferingEventsConnection{
		Edges: edges,
		Nodes: edgeNodes,
		PageInfo: &model.PageInfo{
			HasPreviousPage: false,
			HasNextPage:     false,
			StartCursor:     stringPtr("rebuf_cursor_1"),
			EndCursor:       stringPtr(fmt.Sprintf("rebuf_cursor_%d", len(events))),
		},
		TotalCount: len(events),
	}
}

// GenerateTenantAnalyticsDailyConnection creates demo tenant daily analytics data
func GenerateTenantAnalyticsDailyConnection() *model.TenantAnalyticsDailyConnection {
	now := time.Now()

	// Generate 7 days of tenant analytics
	records := make([]*periscopepb.TenantAnalyticsDaily, 7)
	for i := 0; i < 7; i++ {
		day := now.AddDate(0, 0, -i).Truncate(24 * time.Hour)

		// Simulate varying activity levels
		baseStreams := 5 + rand.Intn(10)
		baseViews := 1000 + rand.Intn(5000)
		baseViewers := 100 + rand.Intn(500)
		baseEgress := int64(10_000_000_000 + rand.Intn(50_000_000_000)) // 10-60 GB

		records[i] = &periscopepb.TenantAnalyticsDaily{
			Id:            fmt.Sprintf("tad_%s", day.Format("2006-01-02")),
			Day:           timestamppb.New(day),
			TotalStreams:  int32(baseStreams),
			TotalViews:    int64(baseViews),
			UniqueViewers: int32(baseViewers),
			EgressBytes:   baseEgress,
		}
	}

	edges := make([]*model.TenantAnalyticsDailyEdge, len(records))
	for i, record := range records {
		edges[i] = &model.TenantAnalyticsDailyEdge{
			Cursor: fmt.Sprintf("tad_cursor_%d", i+1),
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.TenantAnalyticsDaily, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.TenantAnalyticsDailyConnection{
		Edges: edges,
		Nodes: edgeNodes,
		PageInfo: &model.PageInfo{
			HasPreviousPage: false,
			HasNextPage:     false,
			StartCursor:     stringPtr("tad_cursor_1"),
			EndCursor:       stringPtr("tad_cursor_7"),
		},
		TotalCount: len(records),
	}
}

// GenerateStreamAnalyticsDailyConnection creates demo stream daily analytics data
func GenerateStreamAnalyticsDailyConnection(internalName *string) *model.StreamAnalyticsDailyConnection {
	now := time.Now()

	streamNames := []string{"demo_live_stream_001", "demo_live_stream_002", "demo_live_stream_003"}
	if internalName != nil && *internalName != "" {
		streamNames = []string{*internalName}
	}

	// Generate 7 days × N streams
	var records []*periscopepb.StreamAnalyticsDaily
	for _, stream := range streamNames {
		for i := 0; i < 7; i++ {
			day := now.AddDate(0, 0, -i).Truncate(24 * time.Hour)

			// Simulate varying activity levels per stream
			baseViews := 100 + rand.Intn(1000)
			baseViewers := 20 + rand.Intn(200)
			baseCountries := 3 + rand.Intn(10)
			baseCities := 10 + rand.Intn(30)
			baseEgress := int64(1_000_000_000 + rand.Intn(10_000_000_000)) // 1-11 GB

			records = append(records, &periscopepb.StreamAnalyticsDaily{
				Id:              fmt.Sprintf("sad_%s_%s", stream, day.Format("2006-01-02")),
				Day:             timestamppb.New(day),
				StreamId:        stream,
				TotalViews:      int64(baseViews),
				UniqueViewers:   int32(baseViewers),
				UniqueCountries: int32(baseCountries),
				UniqueCities:    int32(baseCities),
				EgressBytes:     baseEgress,
			})
		}
	}

	edges := make([]*model.StreamAnalyticsDailyEdge, len(records))
	for i, record := range records {
		edges[i] = &model.StreamAnalyticsDailyEdge{
			Cursor: fmt.Sprintf("sad_cursor_%d", i+1),
			Node:   record,
		}
	}

	edgeNodes := make([]*periscopepb.StreamAnalyticsDaily, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.StreamAnalyticsDailyConnection{
		Edges: edges,
		Nodes: edgeNodes,
		PageInfo: &model.PageInfo{
			HasPreviousPage: false,
			HasNextPage:     false,
			StartCursor:     stringPtr("sad_cursor_1"),
			EndCursor:       stringPtr(fmt.Sprintf("sad_cursor_%d", len(records))),
		},
		TotalCount: len(records),
	}
}

// GenerateMessageSubscriptionEvents creates demo message events for subscription
func GenerateMessageSubscriptionEvents(conversationID string) []*model.Message {
	now := time.Now()
	rawConversationID := conversationID
	if typ, rawID, ok := globalid.Decode(conversationID); ok && typ == globalid.TypeConversation {
		rawConversationID = rawID
	}
	if rawConversationID == "" {
		rawConversationID = "conv_demo_001"
	}
	conversationGID := globalid.Encode(globalid.TypeConversation, rawConversationID)

	return []*model.Message{
		{
			ID:             globalid.EncodeComposite(globalid.TypeMessage, rawConversationID, fmt.Sprintf("%s_msg_001", rawConversationID)),
			ConversationID: conversationGID,
			Content:        "Thanks for reaching out! How can I help you today?",
			Sender:         deckhandpb.MessageSender_MESSAGE_SENDER_AGENT,
			CreatedAt:      now.Add(-2 * time.Second),
		},
		{
			ID:             globalid.EncodeComposite(globalid.TypeMessage, rawConversationID, fmt.Sprintf("%s_msg_002", rawConversationID)),
			ConversationID: conversationGID,
			Content:        "Let me check that for you. One moment please.",
			Sender:         deckhandpb.MessageSender_MESSAGE_SENDER_AGENT,
			CreatedAt:      now.Add(-1 * time.Second),
		},
		{
			ID:             globalid.EncodeComposite(globalid.TypeMessage, rawConversationID, fmt.Sprintf("%s_msg_003", rawConversationID)),
			ConversationID: conversationGID,
			Content:        "I found the issue - your stream configuration has been updated successfully!",
			Sender:         deckhandpb.MessageSender_MESSAGE_SENDER_AGENT,
			CreatedAt:      now,
		},
	}
}

// GenerateConversationSubscriptionEvents creates demo conversation lifecycle updates
func GenerateConversationSubscriptionEvents(conversationID string) []*model.Conversation {
	now := time.Now()
	rawConversationID := conversationID
	if typ, rawID, ok := globalid.Decode(conversationID); ok && typ == globalid.TypeConversation {
		rawConversationID = rawID
	}
	if rawConversationID == "" {
		rawConversationID = "conv_demo_001"
	}
	conversationGID := globalid.Encode(globalid.TypeConversation, rawConversationID)
	subject := "Demo support request"

	return []*model.Conversation{
		{
			ID:          conversationGID,
			Subject:     &subject,
			Status:      deckhandpb.ConversationStatus_CONVERSATION_STATUS_OPEN,
			UnreadCount: 1,
			LastMessage: &model.Message{
				ID:             globalid.EncodeComposite(globalid.TypeMessage, rawConversationID, fmt.Sprintf("%s_msg_001", rawConversationID)),
				ConversationID: conversationGID,
				Content:        "Thanks for reaching out! We’re looking into this now.",
				Sender:         deckhandpb.MessageSender_MESSAGE_SENDER_AGENT,
				CreatedAt:      now.Add(-2 * time.Minute),
			},
			CreatedAt: now.Add(-5 * time.Minute),
			UpdatedAt: now.Add(-2 * time.Minute),
		},
		{
			ID:          conversationGID,
			Subject:     &subject,
			Status:      deckhandpb.ConversationStatus_CONVERSATION_STATUS_PENDING,
			UnreadCount: 0,
			LastMessage: &model.Message{
				ID:             globalid.EncodeComposite(globalid.TypeMessage, rawConversationID, fmt.Sprintf("%s_msg_002", rawConversationID)),
				ConversationID: conversationGID,
				Content:        "Any updates on your end? We can close this if resolved.",
				Sender:         deckhandpb.MessageSender_MESSAGE_SENDER_AGENT,
				CreatedAt:      now.Add(-30 * time.Second),
			},
			CreatedAt: now.Add(-5 * time.Minute),
			UpdatedAt: now.Add(-30 * time.Second),
		},
	}
}

// DemoClipHash is the artifact ID of the clip in the demo tenant events.
const DemoClipHash = "5eedc11b0000000000000000000c1001"

// GenerateTenantEvents returns demo public events for the tenantEvents
// subscription: the demo stream going live, a clip of it being requested and
// becoming ready, and the demo upload becoming ready.
func GenerateTenantEvents() []*signalmanpb.TenantEvent {
	now := time.Now()
	clip := &publicv1.Artifact{
		ArtifactId: DemoClipHash,
		Kind:       publicv1.ArtifactKind_ARTIFACT_KIND_CLIP,
		StreamId:   DemoStreamID,
		PlaybackId: "clip_demo_001",
	}
	upload := &publicv1.Artifact{
		ArtifactId: DemoVodHash,
		Kind:       publicv1.ArtifactKind_ARTIFACT_KIND_UPLOAD,
		PlaybackId: DemoVodPlaybackID,
	}
	entries := []struct {
		eventType string
		subject   string
		data      proto.Message
	}{
		{"stream.connected", "streams/" + DemoStreamID, &publicv1.StreamConnected{StreamId: DemoStreamID, PlaybackId: DemoPlaybackID, Protocol: publicv1.IngestProtocol_INGEST_PROTOCOL_RTMP, SessionId: "demo-session-" + DemoStreamID}},
		{"stream.live", "streams/" + DemoStreamID, &publicv1.StreamLive{StreamId: DemoStreamID, PlaybackId: DemoPlaybackID, SessionId: "demo-session-" + DemoStreamID}},
		{"stream.ended", "streams/" + DemoStreamID, &publicv1.StreamEnded{StreamId: DemoStreamID, PlaybackId: DemoPlaybackID, SessionId: "demo-ended-session-" + DemoStreamID, EndReason: publicv1.StreamEndReason_STREAM_END_REASON_PUBLISHER_DISCONNECTED}},
		{"clip.requested", "artifacts/" + DemoClipHash, &publicv1.ClipRequested{Artifact: clip, DurationMs: 30000}},
		{"clip.ready", "artifacts/" + DemoClipHash, &publicv1.ClipReady{Artifact: clip, DurationMs: 30000, SizeBytes: 4_812_345}},
		{"upload.ready", "artifacts/" + DemoVodHash, &publicv1.UploadReady{Artifact: upload, DurationMs: 4000, SizeBytes: 149099}},
	}
	out := make([]*signalmanpb.TenantEvent, 0, len(entries))
	for i, entry := range entries {
		data, err := anypb.New(entry.data)
		if err != nil {
			continue
		}
		out = append(out, &signalmanpb.TenantEvent{
			Id:      fmt.Sprintf("0192f000-0000-7000-8000-%012d", i+1),
			Type:    entry.eventType,
			Time:    timestamppb.New(now.Add(time.Duration(i-len(entries)) * time.Second)),
			Subject: entry.subject,
			Data:    data,
		})
	}
	return out
}

// Demo webhook endpoint and delivery IDs.
const (
	DemoWebhookEndpointID         = "demo_webhook_endpoint_001"
	DemoWebhookEndpointDisabledID = "demo_webhook_endpoint_002"
)

// GenerateWebhookEndpoints returns an enabled endpoint subscribed to stream
// and clip events, and an endpoint disabled after failing.
func GenerateWebhookEndpoints() []*bosunpb.WebhookEndpoint {
	now := time.Now()
	return []*bosunpb.WebhookEndpoint{
		{
			Id:                  DemoWebhookEndpointID,
			Url:                 "https://hooks.example.com/frameworks",
			Description:         "Production receiver",
			EventTypes:          []string{"stream.live", "stream.idle", "clip.ready", "recording.ready", "upload.ready"},
			ApiVersion:          "v1",
			Status:              bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_ENABLED,
			ConsecutiveFailures: 1,
			FailingSince:        timestamppb.New(now.Add(-4 * time.Minute)),
			LastSuccessAt:       timestamppb.New(now.Add(-12 * time.Minute)),
			LastFailureAt:       timestamppb.New(now.Add(-4 * time.Minute)),
			CreatedAt:           timestamppb.New(now.Add(-30 * 24 * time.Hour)),
			UpdatedAt:           timestamppb.New(now.Add(-2 * 24 * time.Hour)),
		},
		{
			Id:                  DemoWebhookEndpointDisabledID,
			Url:                 "https://staging.example.com/webhooks",
			Description:         "Staging receiver",
			EventTypes:          []string{"*"},
			ApiVersion:          "v1",
			Status:              bosunpb.WebhookEndpointStatus_WEBHOOK_ENDPOINT_STATUS_DISABLED,
			DisabledReason:      bosunpb.WebhookEndpointDisabledReason_WEBHOOK_ENDPOINT_DISABLED_REASON_FAILING,
			DisabledAt:          timestamppb.New(now.Add(-26 * time.Hour)),
			ConsecutiveFailures: 23,
			FailingSince:        timestamppb.New(now.Add(-6 * 24 * time.Hour)),
			LastSuccessAt:       timestamppb.New(now.Add(-6 * 24 * time.Hour)),
			LastFailureAt:       timestamppb.New(now.Add(-26 * time.Hour)),
			CreatedAt:           timestamppb.New(now.Add(-20 * 24 * time.Hour)),
			UpdatedAt:           timestamppb.New(now.Add(-26 * time.Hour)),
		},
	}
}

// GenerateWebhookDeliveries returns demo deliveries newest first: a pending
// retry, a success, a delivery that exhausted its retries, and one skipped
// when its endpoint was disabled.
func GenerateWebhookDeliveries() []*bosunpb.WebhookDelivery {
	now := time.Now()
	delivery := func(id, endpointID, eventType, eventID string, st bosunpb.WebhookDeliveryStatus, attempts, code int32, errorClass string, age time.Duration) *bosunpb.WebhookDelivery {
		d := &bosunpb.WebhookDelivery{
			Id:             id,
			EndpointId:     endpointID,
			EventId:        eventID,
			EventType:      eventType,
			Kind:           bosunpb.WebhookDeliveryKind_WEBHOOK_DELIVERY_KIND_EVENT,
			Status:         st,
			Attempts:       attempts,
			LastStatusCode: code,
			LastErrorClass: errorClass,
			CreatedAt:      timestamppb.New(now.Add(-age)),
			UpdatedAt:      timestamppb.New(now.Add(-age).Add(time.Duration(attempts) * time.Minute)),
		}
		switch st {
		case bosunpb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_SUCCEEDED:
			d.DeliveredAt = d.UpdatedAt
		case bosunpb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_PENDING:
			d.NextAttemptAt = timestamppb.New(now.Add(90 * time.Second))
		}
		return d
	}
	return []*bosunpb.WebhookDelivery{
		delivery("demo_webhook_delivery_001", DemoWebhookEndpointID, "stream.idle", "0192f000-0000-7000-8000-000000000011",
			bosunpb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_PENDING, 1, 503, "http_status", 4*time.Minute),
		delivery("demo_webhook_delivery_002", DemoWebhookEndpointID, "clip.ready", "0192f000-0000-7000-8000-000000000004",
			bosunpb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_SUCCEEDED, 1, 200, "", 12*time.Minute),
		delivery("demo_webhook_delivery_003", DemoWebhookEndpointID, "recording.ready", "0192f000-0000-7000-8000-000000000009",
			bosunpb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_FAILED, 12, 0, "timeout", 4*24*time.Hour),
		delivery("demo_webhook_delivery_004", DemoWebhookEndpointDisabledID, "stream.live", "0192f000-0000-7000-8000-000000000002",
			bosunpb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_SKIPPED, 3, 0, "connection", 27*time.Hour),
	}
}

// GenerateWebhookDeliveryAttempts returns the attempt history matching a demo
// delivery's attempt count and last result, oldest first.
func GenerateWebhookDeliveryAttempts(d *bosunpb.WebhookDelivery) []*bosunpb.WebhookDeliveryAttempt {
	n := int(d.GetAttempts())
	out := make([]*bosunpb.WebhookDeliveryAttempt, 0, n)
	for i := 1; i <= n; i++ {
		a := &bosunpb.WebhookDeliveryAttempt{
			Id:            fmt.Sprintf("%s_attempt_%02d", d.GetId(), i),
			AttemptNumber: int32(i),
			StatusCode:    d.GetLastStatusCode(),
			ErrorClass:    d.GetLastErrorClass(),
			LatencyMs:     int32(80 + 15*i),
			AttemptedAt:   timestamppb.New(d.GetCreatedAt().AsTime().Add(time.Duration(i-1) * time.Minute)),
		}
		switch {
		case a.GetStatusCode() == 200:
			a.ResponseExcerpt = `{"received":true}`
		case a.GetStatusCode() >= 500:
			a.ResponseExcerpt = "Service Unavailable"
		case a.GetErrorClass() == "timeout":
			a.LatencyMs = 10000
		}
		out = append(out, a)
	}
	return out
}

// GenerateAPIUsageConnection creates demo API usage records
func GenerateAPIUsageConnection(authType *string, operationType *string, operationName *string) *model.APIUsageConnection {
	now := time.Now()

	records := []*periscopepb.APIUsageRecord{
		{
			Id:              "api_demo_001",
			Timestamp:       timestamppb.New(now.Add(-1 * time.Hour)),
			TenantId:        "00000000-0000-0000-0000-000000000001",
			AuthType:        "jwt",
			OperationType:   "query",
			OperationName:   "GetStreams",
			RequestCount:    125,
			ErrorCount:      2,
			TotalDurationMs: 15000,
			TotalComplexity: 500,
			UniqueUsers:     3,
			UniqueTokens:    0,
		},
		{
			Id:              "api_demo_002",
			Timestamp:       timestamppb.New(now.Add(-1 * time.Hour)),
			TenantId:        "00000000-0000-0000-0000-000000000001",
			AuthType:        "api_token",
			OperationType:   "mutation",
			OperationName:   "CreateClip",
			RequestCount:    42,
			ErrorCount:      1,
			TotalDurationMs: 8400,
			TotalComplexity: 168,
			UniqueUsers:     0,
			UniqueTokens:    2,
		},
		{
			Id:              "api_demo_003",
			Timestamp:       timestamppb.New(now.Add(-2 * time.Hour)),
			TenantId:        "00000000-0000-0000-0000-000000000001",
			AuthType:        "jwt",
			OperationType:   "subscription",
			OperationName:   "StreamEvents",
			RequestCount:    15,
			ErrorCount:      0,
			TotalDurationMs: 900000,
			TotalComplexity: 60,
			UniqueUsers:     2,
			UniqueTokens:    0,
		},
	}

	// Filter by authType if provided
	if authType != nil && *authType != "" {
		filtered := []*periscopepb.APIUsageRecord{}
		for _, r := range records {
			if r.AuthType == *authType {
				filtered = append(filtered, r)
			}
		}
		records = filtered
	}

	// Filter by operationType if provided
	if operationType != nil && *operationType != "" {
		filtered := []*periscopepb.APIUsageRecord{}
		for _, r := range records {
			if r.OperationType == *operationType {
				filtered = append(filtered, r)
			}
		}
		records = filtered
	}
	// Filter by operationName if provided
	if operationName != nil && *operationName != "" {
		filtered := []*periscopepb.APIUsageRecord{}
		for _, r := range records {
			if r.OperationName == *operationName {
				filtered = append(filtered, r)
			}
		}
		records = filtered
	}

	edges := make([]*model.APIUsageEdge, len(records))
	for i, r := range records {
		cursorID := fmt.Sprintf("%s|%s|%s", r.AuthType, r.OperationType, r.OperationName)
		edges[i] = &model.APIUsageEdge{
			Cursor: pagination.EncodeCursor(r.Timestamp.AsTime(), cursorID),
			Node:   r,
		}
	}

	summaries := []*periscopepb.APIUsageSummary{
		{
			Date:            timestamppb.New(now.Truncate(24 * time.Hour)),
			TenantId:        "00000000-0000-0000-0000-000000000001",
			AuthType:        "jwt",
			TotalRequests:   250,
			TotalErrors:     5,
			AvgDurationMs:   120.5,
			TotalComplexity: 1000,
			UniqueUsers:     5,
			UniqueTokens:    0,
		},
		{
			Date:            timestamppb.New(now.Truncate(24 * time.Hour)),
			TenantId:        "00000000-0000-0000-0000-000000000001",
			AuthType:        "api_token",
			TotalRequests:   100,
			TotalErrors:     2,
			AvgDurationMs:   200.0,
			TotalComplexity: 400,
			UniqueUsers:     0,
			UniqueTokens:    3,
		},
	}

	type opAgg struct {
		totalRequests   uint64
		totalErrors     uint64
		totalDurationMs uint64
		totalComplexity uint64
		operations      map[string]struct{}
	}
	opAggs := make(map[string]*opAgg)
	opOrder := make([]string, 0)
	for _, r := range records {
		if r == nil {
			continue
		}
		agg, ok := opAggs[r.OperationType]
		if !ok {
			agg = &opAgg{operations: make(map[string]struct{})}
			opAggs[r.OperationType] = agg
			opOrder = append(opOrder, r.OperationType)
		}
		agg.totalRequests += r.RequestCount
		agg.totalErrors += r.ErrorCount
		agg.totalDurationMs += r.TotalDurationMs
		agg.totalComplexity += r.TotalComplexity
		agg.operations[r.OperationName] = struct{}{}
	}

	operationSummaries := make([]*periscopepb.APIUsageOperationSummary, 0, len(opAggs))
	for _, opType := range opOrder {
		agg := opAggs[opType]
		if agg == nil {
			continue
		}
		avgDuration := float64(0)
		if agg.totalRequests > 0 {
			avgDuration = float64(agg.totalDurationMs) / float64(agg.totalRequests)
		}
		operationSummaries = append(operationSummaries, &periscopepb.APIUsageOperationSummary{
			OperationType:    opType,
			TotalRequests:    agg.totalRequests,
			TotalErrors:      agg.totalErrors,
			UniqueOperations: uint64(len(agg.operations)),
			AvgDurationMs:    avgDuration,
			TotalComplexity:  agg.totalComplexity,
		})
	}

	return &model.APIUsageConnection{
		Edges:              edges,
		Nodes:              records,
		PageInfo:           &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount:         len(records),
		Summaries:          summaries,
		OperationSummaries: operationSummaries,
	}
}

// GenerateRoutingEfficiency returns demo routing efficiency summary data.
func GenerateRoutingEfficiency() *model.RoutingEfficiency {
	return &model.RoutingEfficiency{
		TotalDecisions:     1250,
		SuccessCount:       1187,
		SuccessRate:        0.9496,
		AvgRoutingDistance: 342.5,
		AvgLatencyMs:       12.3,
		TopCountries: []*model.RoutingCountryStat{
			{CountryCode: "US", RequestCount: 520},
			{CountryCode: "DE", RequestCount: 230},
			{CountryCode: "JP", RequestCount: 180},
			{CountryCode: "GB", RequestCount: 145},
			{CountryCode: "BR", RequestCount: 98},
		},
	}
}

// GenerateStreamHealthSummary returns demo stream health summary data.
func GenerateStreamHealthSummary() *model.StreamHealthSummary {
	tier := "hd"
	return &model.StreamHealthSummary{
		AvgBitrate:         4500000,
		AvgFps:             29.97,
		AvgBufferHealth:    0.95,
		TotalRebufferCount: 3,
		TotalIssueCount:    1,
		SampleCount:        288,
		HasActiveIssues:    false,
		CurrentQualityTier: &tier,
	}
}

// GenerateClientQoeSummary returns demo client QoE summary data.
func GenerateClientQoeSummary() *model.ClientQoeSummary {
	avgPktLoss := 0.002
	peakPktLoss := 0.015
	return &model.ClientQoeSummary{
		AvgPacketLossRate:   &avgPktLoss,
		PeakPacketLossRate:  &peakPktLoss,
		AvgBandwidthIn:      5200000,
		AvgBandwidthOut:     850000,
		AvgConnectionTime:   1.2,
		TotalActiveSessions: 42,
	}
}

// GeneratePlayerBootSummary returns demo player startup summary data.
func GeneratePlayerBootSummary() *periscopepb.PlayerBootSummary {
	return &periscopepb.PlayerBootSummary{
		BootCount:           1280,
		ErrorCount:          12,
		P50TtfMs:            820,
		P95TtfMs:            1950,
		P99TtfMs:            3400,
		AvgGatewayResolveMs: 110,
		AvgMistHydrateMs:    140,
		AvgPlayerSelectMs:   35,
		AvgConnectMs:        260,
		AvgPrebufferMs:      300,
		CacheHitRatio:       0.78,
	}
}

// GenerateClusterBootOps returns demo cluster-ops boot aggregate data.
func GenerateClusterBootOps() []*periscopepb.ClusterBootOps {
	return []*periscopepb.ClusterBootOps{
		{
			ServingClusterId: "cluster-us-east",
			NodeId:           "edge-nyc-1",
			Protocol:         "hls",
			BootCount:        640,
			ErrorCount:       6,
			P95TtfMs:         1880,
			CacheHitRatio:    0.81,
		},
		{
			ServingClusterId: "cluster-us-east",
			NodeId:           "edge-nyc-2",
			Protocol:         "webrtc",
			BootCount:        210,
			ErrorCount:       2,
			P95TtfMs:         640,
			CacheHitRatio:    0.0,
		},
	}
}

// GenerateSessionQoeSummary returns demo viewer-experienced QoE summary data.
func GenerateSessionQoeSummary() *periscopepb.SessionQoeSummary {
	return &periscopepb.SessionQoeSummary{
		SessionCount:         3420,
		PlayedHours:          512.4,
		RebufferingRatio:     0.0061,
		RebuffersPerHour:     1.8,
		AvgRebufferMs:        540,
		FrameDropRatio:       0.0009,
		PlaybackFailureRate:  0.004,
		EbvsRate:             0.021,
		AvgBitrateBps:        4_350_000,
		AbrSwitchesPerHour:   6.2,
		AvgLiveEdgeLatencyMs: 3200,
	}
}

// GenerateClusterQoeOps returns demo cluster-ops QoE aggregate data.
func GenerateClusterQoeOps() []*periscopepb.ClusterQoeOps {
	return []*periscopepb.ClusterQoeOps{
		{
			ServingClusterId: "cluster-us-east",
			NodeId:           "edge-nyc-1",
			Protocol:         "hls",
			SessionCount:     1840,
			RebufferingRatio: 0.0058,
			FrameDropRatio:   0.0008,
			AvgBitrateBps:    4_500_000,
		},
		{
			ServingClusterId: "cluster-us-east",
			NodeId:           "edge-nyc-2",
			Protocol:         "webrtc",
			SessionCount:     420,
			RebufferingRatio: 0.0021,
			FrameDropRatio:   0.0012,
			AvgBitrateBps:    2_800_000,
		},
	}
}

// GenerateClusterWorkload returns demo rows that preserve window/current and
// hot/cold distinctions used by the infrastructure topology contract.
func GenerateClusterWorkload() []*periscopepb.ClusterWorkload {
	now := timestamppb.Now()
	return []*periscopepb.ClusterWorkload{
		{ClusterId: "cluster-us-east", NodeId: "edge-nyc-1", WorkKind: "viewer", MeasurementKind: "window", EventCount: 1840, Bytes: 18_400_000_000, MediaSeconds: 512_400},
		{ClusterId: "cluster-us-east", NodeId: "edge-nyc-1", WorkKind: "viewer", MeasurementKind: "current", ActiveCount: 42, ObservedAt: now},
		{ClusterId: "cluster-us-east", NodeId: "edge-nyc-1", WorkKind: "storage", MeasurementKind: "current", StorageScope: stringPtr("hot"), ActiveCount: 18, Bytes: 3_200_000_000, ObservedAt: now},
		{ClusterId: "cluster-us-east", NodeId: "s3-us-east", WorkKind: "storage", MeasurementKind: "current", StorageScope: stringPtr("cold"), ActiveCount: 64, Bytes: 28_000_000_000, ObservedAt: now},
		{ClusterId: "cluster-us-east", NodeId: "edge-nyc-1", WorkKind: "federation", MeasurementKind: "window", EventCount: 180, ErrorCount: 6},
	}
}

// GenerateVodRetention returns a demo VOD retention curve: a typical "high early
// drop-off, replayed climax" shape over a 5-minute (300s / 2s-bucket) asset.
func GenerateVodRetention() *periscopepb.VodRetention {
	const width = 2
	const duration = 300
	total := int64(500)
	points := make([]*periscopepb.VodRetentionPoint, 0, duration/width)
	for b := 0; b*width < duration; b++ {
		frac := float64(b) / float64(duration/width)
		// reached is the audience-retention curve: monotonic non-increasing from
		// total (everyone reaches bucket 0) down to ~40% by the end.
		reached := int64(float64(total) * (1 - 0.6*frac))
		// Watch density tracks reach but adds a replay bump near 80% (a hot moment
		// re-watched) — which is exactly why density ≠ retention.
		densityViewers := float64(reached)
		if frac > 0.75 && frac < 0.85 {
			densityViewers += float64(total) * 0.18
		}
		points = append(points, &periscopepb.VodRetentionPoint{
			BucketIndex:    int64(b),
			SecondsWatched: densityViewers * float64(width) * 0.92,
			Reached:        reached,
		})
	}
	return &periscopepb.VodRetention{
		BucketWidthS:   width,
		AssetDurationS: duration,
		TotalSessions:  total,
		Points:         points,
	}
}

// GeneratePlayerBootTimeSeries returns a demo boot-startup trend over the last 24
// hourly buckets, with TTF percentiles that wobble around the scalar summary.
func GeneratePlayerBootTimeSeries() []*periscopepb.PlayerBootTimeSeriesBucket {
	now := time.Now().Truncate(time.Hour)
	bootCounts := []int64{38, 41, 35, 29, 22, 18, 15, 19, 27, 44, 61, 73, 80, 78, 71, 66, 58, 63, 70, 82, 90, 84, 67, 49}
	p95 := []float64{1820, 1900, 2050, 1980, 1760, 1690, 1720, 1810, 1950, 2100, 2240, 2180, 2020, 1960, 1880, 1840, 1900, 1990, 2060, 2150, 2210, 2080, 1920, 1850}
	buckets := make([]*periscopepb.PlayerBootTimeSeriesBucket, len(bootCounts))
	for i := range bootCounts {
		buckets[i] = &periscopepb.PlayerBootTimeSeriesBucket{
			Timestamp: timestamppb.New(now.Add(-time.Duration(len(bootCounts)-1-i) * time.Hour)),
			BootCount: bootCounts[i],
			P50TtfMs:  p95[i] * 0.42,
			P95TtfMs:  p95[i],
			P99TtfMs:  p95[i] * 1.74,
		}
	}
	return buckets
}

// GenerateSessionQoeTimeSeries returns a demo viewer-QoE trend over the last 24
// hourly buckets, with ratios that track the scalar summary.
func GenerateSessionQoeTimeSeries() []*periscopepb.SessionQoeTimeSeriesBucket {
	now := time.Now().Truncate(time.Hour)
	sessions := []int64{96, 104, 88, 73, 55, 41, 33, 45, 68, 110, 152, 183, 201, 196, 178, 165, 146, 158, 176, 205, 226, 211, 168, 123}
	rebuf := []float64{0.0052, 0.0061, 0.0074, 0.0068, 0.0049, 0.0040, 0.0042, 0.0051, 0.0063, 0.0079, 0.0091, 0.0085, 0.0070, 0.0062, 0.0055, 0.0050, 0.0058, 0.0066, 0.0073, 0.0088, 0.0094, 0.0081, 0.0064, 0.0056}
	bitrate := []float64{4_500_000, 4_420_000, 4_300_000, 4_350_000, 4_600_000, 4_700_000, 4_680_000, 4_550_000, 4_400_000, 4_250_000, 4_100_000, 4_180_000, 4_360_000, 4_460_000, 4_540_000, 4_580_000, 4_500_000, 4_410_000, 4_320_000, 4_200_000, 4_140_000, 4_280_000, 4_470_000, 4_530_000}
	buckets := make([]*periscopepb.SessionQoeTimeSeriesBucket, len(sessions))
	for i := range sessions {
		buckets[i] = &periscopepb.SessionQoeTimeSeriesBucket{
			Timestamp:        timestamppb.New(now.Add(-time.Duration(len(sessions)-1-i) * time.Hour)),
			SessionCount:     sessions[i],
			PlayedHours:      float64(sessions[i]) * 0.15,
			RebufferingRatio: rebuf[i],
			FrameDropRatio:   rebuf[i] * 0.14,
			AvgBitrateBps:    bitrate[i],
		}
	}
	return buckets
}

// GenerateVodRetentionAssetConnection returns a demo page of eligible VOD assets
// for the retention picker (with catalog-composed titles).
func GenerateVodRetentionAssetConnection() *model.VodRetentionAssetConnection {
	now := time.Now()
	type seed struct {
		hash     string
		title    string
		sessions int
		duration int
		ageHours int
	}
	seeds := []seed{
		{"a1b2c3d4e5f6", "Launch Keynote — Q2 Product Update", 2410, 3600, 2},
		{"b2c3d4e5f6a1", "How streaming sovereignty works (explainer)", 1875, 540, 9},
		{"c3d4e5f6a1b2", "Behind the scenes: edge cluster failover", 940, 1280, 27},
		{"d4e5f6a1b2c3", "Customer story — live sports at scale", 612, 2100, 51},
		{"e5f6a1b2c3d4", "Webinar: cost modelling for self-hosters", 388, 4200, 96},
	}
	nodes := make([]*model.VodRetentionAsset, len(seeds))
	edges := make([]*model.VodRetentionAssetEdge, len(seeds))
	for i, s := range seeds {
		title := s.title
		playbackID := "play_" + s.hash
		nodes[i] = &model.VodRetentionAsset{
			ArtifactHash:  s.hash,
			TotalSessions: s.sessions,
			DurationS:     s.duration,
			LastSeen:      now.Add(-time.Duration(s.ageHours) * time.Hour),
			Title:         &title,
			PlaybackID:    &playbackID,
		}
		edges[i] = &model.VodRetentionAssetEdge{Cursor: s.hash, Node: nodes[i]}
	}
	return &model.VodRetentionAssetConnection{
		Edges:      edges,
		Nodes:      nodes,
		PageInfo:   &model.PageInfo{HasNextPage: false, HasPreviousPage: false},
		TotalCount: len(nodes),
	}
}

// GenerateClusterTrafficMatrix returns demo cross-cluster traffic data.
func GenerateClusterTrafficMatrix() []*periscopepb.ClusterPairTraffic {
	centralLat, centralLon := float64Ptr(41.8781), float64Ptr(-87.6298)
	usEastLat, usEastLon := float64Ptr(40.7128), float64Ptr(-74.0060)
	apacLat, apacLon := float64Ptr(35.6762), float64Ptr(139.6503)

	return []*periscopepb.ClusterPairTraffic{
		{ClusterId: "central-primary", RemoteClusterId: "", EventCount: 850, SuccessCount: 842, AvgLatencyMs: 8.2, AvgDistanceKm: 120.5, SuccessRate: 0.991, MaxLatencyMs: 45.0, LocalLatitude: centralLat, LocalLongitude: centralLon},
		{ClusterId: "central-primary", RemoteClusterId: "us-east-edge", EventCount: 180, SuccessCount: 174, AvgLatencyMs: 22.5, AvgDistanceKm: 1250.0, SuccessRate: 0.967, MaxLatencyMs: 85.0, LocalLatitude: centralLat, LocalLongitude: centralLon, RemoteLatitude: usEastLat, RemoteLongitude: usEastLon},
		{ClusterId: "central-primary", RemoteClusterId: "apac-edge", EventCount: 95, SuccessCount: 88, AvgLatencyMs: 145.3, AvgDistanceKm: 9800.0, SuccessRate: 0.926, MaxLatencyMs: 320.0, LocalLatitude: centralLat, LocalLongitude: centralLon, RemoteLatitude: apacLat, RemoteLongitude: apacLon},
		{ClusterId: "us-east-edge", RemoteClusterId: "", EventCount: 420, SuccessCount: 415, AvgLatencyMs: 6.1, AvgDistanceKm: 85.0, SuccessRate: 0.988, MaxLatencyMs: 35.0, LocalLatitude: usEastLat, LocalLongitude: usEastLon},
		{ClusterId: "us-east-edge", RemoteClusterId: "central-primary", EventCount: 65, SuccessCount: 62, AvgLatencyMs: 24.0, AvgDistanceKm: 1250.0, SuccessRate: 0.954, MaxLatencyMs: 92.0, LocalLatitude: usEastLat, LocalLongitude: usEastLon, RemoteLatitude: centralLat, RemoteLongitude: centralLon},
		{ClusterId: "apac-edge", RemoteClusterId: "", EventCount: 310, SuccessCount: 305, AvgLatencyMs: 5.8, AvgDistanceKm: 95.0, SuccessRate: 0.984, MaxLatencyMs: 28.0, LocalLatitude: apacLat, LocalLongitude: apacLon},
		{ClusterId: "apac-edge", RemoteClusterId: "central-primary", EventCount: 42, SuccessCount: 38, AvgLatencyMs: 148.0, AvgDistanceKm: 9800.0, SuccessRate: 0.905, MaxLatencyMs: 340.0, LocalLatitude: apacLat, LocalLongitude: apacLon, RemoteLatitude: centralLat, RemoteLongitude: centralLon},
	}
}

// GenerateFederationEventsConnection returns demo federation events in connection format.
func GenerateFederationEventsConnection() *model.FederationEventsConnection {
	now := time.Now()

	events := []*periscopepb.FederationEvent{
		{Timestamp: timestamppb.New(now.Add(-5 * time.Minute)), EventType: "origin_pull_arranged", LocalCluster: "us-east-edge", RemoteCluster: "central-primary", StreamName: stringPtr("demo_live_stream_001"), SourceNode: stringPtr("edge-node-3"), DestNode: stringPtr("primary-node-1"), DtscUrl: stringPtr("dtsc://primary-node-1:4200/demo_live_stream_001"), LatencyMs: float32Ptr(22.5), Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-4 * time.Minute)), EventType: "origin_pull_completed", LocalCluster: "us-east-edge", RemoteCluster: "central-primary", StreamName: stringPtr("demo_live_stream_001"), LatencyMs: float32Ptr(1850.0), TimeToLiveMs: float32Ptr(3600000), Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-15 * time.Minute)), EventType: "federation_query", LocalCluster: "apac-edge", RemoteCluster: "central-primary", StreamName: stringPtr("demo_vod_stream_003"), QueriedClusters: uint32Ptr(4), RespondingClusters: uint32Ptr(3), TotalCandidates: uint32Ptr(7), BestRemoteScore: uint64Ptr(93), LatencyMs: float32Ptr(145.0), Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-20 * time.Minute)), EventType: "federation_query", LocalCluster: "us-east-edge", RemoteCluster: "", StreamName: stringPtr("demo_live_stream_004"), QueriedClusters: uint32Ptr(2), RespondingClusters: uint32Ptr(0), TotalCandidates: uint32Ptr(2), FailureReason: stringPtr("no peers returned stream"), LatencyMs: float32Ptr(80.0), Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-30 * time.Minute)), EventType: "peer_connected", LocalCluster: "central-primary", RemoteCluster: "us-east-edge", PeerCluster: stringPtr("us-east-edge"), Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-45 * time.Minute)), EventType: "peer_connected", LocalCluster: "central-primary", RemoteCluster: "apac-edge", PeerCluster: stringPtr("apac-edge"), Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-50 * time.Minute)), EventType: "peer_disconnected", LocalCluster: "central-primary", RemoteCluster: "apac-edge", PeerCluster: stringPtr("apac-edge"), FailureReason: stringPtr("heartbeat timeout"), Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-1 * time.Hour)), EventType: "leader_acquired", LocalCluster: "central-primary", RemoteCluster: "", Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-2 * time.Hour)), EventType: "origin_pull_failed", LocalCluster: "apac-edge", RemoteCluster: "central-primary", StreamName: stringPtr("demo_private_stream_002"), FailureReason: stringPtr("no capacity on remote cluster"), Role: "leader"},
		{Timestamp: timestamppb.New(now.Add(-3 * time.Hour)), EventType: "replication_loop_prevented", LocalCluster: "central-primary", RemoteCluster: "us-east-edge", StreamName: stringPtr("demo_live_stream_001"), Reason: stringPtr("stream already replicating from us-east-edge"), Role: "leader"},
	}

	edges := make([]*model.FederationEventEdge, len(events))
	for i, evt := range events {
		cursor := fmt.Sprintf("fed:%d", i)
		edges[i] = &model.FederationEventEdge{Cursor: cursor, Node: evt}
	}

	endCursor := edges[len(edges)-1].Cursor
	startCursor := edges[0].Cursor
	return &model.FederationEventsConnection{
		Edges: edges,
		PageInfo: &model.PageInfo{
			HasNextPage:     false,
			HasPreviousPage: false,
			StartCursor:     &startCursor,
			EndCursor:       &endCursor,
		},
		TotalCount: len(events),
	}
}

// GenerateFederationSummary returns demo federation summary data.
func GenerateFederationSummary() *periscopepb.FederationSummary {
	return &periscopepb.FederationSummary{
		EventCounts: []*periscopepb.FederationEventCount{
			{EventType: "origin_pull_arranged", Count: 24, FailureCount: 0, AvgLatencyMs: 22.5},
			{EventType: "origin_pull_completed", Count: 22, FailureCount: 0, AvgLatencyMs: 1850.0},
			{EventType: "origin_pull_failed", Count: 2, FailureCount: 2, AvgLatencyMs: 0},
			{EventType: "federation_query", Count: 85, FailureCount: 0, AvgLatencyMs: 120.0},
			{EventType: "peer_connected", Count: 6, FailureCount: 0, AvgLatencyMs: 0},
			{EventType: "peer_disconnected", Count: 1, FailureCount: 0, AvgLatencyMs: 0},
			{EventType: "leader_acquired", Count: 3, FailureCount: 0, AvgLatencyMs: 0},
			{EventType: "leader_lost", Count: 0, FailureCount: 0, AvgLatencyMs: 0},
			{EventType: "replication_loop_prevented", Count: 4, FailureCount: 0, AvgLatencyMs: 0},
		},
		TotalEvents:         147,
		OverallAvgLatencyMs: 95.3,
		OverallFailureRate:  0.014,
	}
}

// GenerateNetworkStatus returns demo public network topology (no tenant data).
func GenerateNetworkStatus() *model.NetworkStatus {
	platformDesc := "Platform cluster: all control, data, and foghorn services"
	mediaDesc := "Media cluster: edge nodes, stream routing, viewer delivery"
	usEastDesc := "Low-latency edge for US East Coast"
	apacDesc := "Asia-Pacific edge for APAC viewers"

	return &model.NetworkStatus{
		Clusters: []*model.NetworkClusterStatus{
			{ClusterID: "central-primary", Name: "Central Platform", Region: "US-Central", Latitude: 41.8781, Longitude: -87.6298, NodeCount: 2, HealthyNodeCount: 2, PeerCount: 2, Status: "healthy", ClusterType: infra.ClusterTypeCentral, ShortDescription: &platformDesc, CurrentStreams: 0, CurrentViewers: 0, EgressMbps: 0, EgressCapacityMbps: 0, IngressMbps: 0, Services: []string{"bridge", "commodore", "decklog", "foghorn", "periscope-ingest", "purser", "signalman", "skipper"}},
			{ClusterID: "demo-media", Name: "Demo Media Cluster", Region: "US-Central", Latitude: 41.9000, Longitude: -87.6500, NodeCount: 3, HealthyNodeCount: 1, PeerCount: 0, Status: "healthy", ClusterType: infra.ClusterTypeEdge, ShortDescription: &mediaDesc, CurrentStreams: 12, CurrentViewers: 340, EgressMbps: 1200, EgressCapacityMbps: 3000, EgressUsableMbps: 2550, DefaultBudgetNodes: 3, IngressMbps: 300, Services: []string{"helmsman"}},
			{ClusterID: "us-east-edge", Name: "US East Edge", Region: "US-East", Latitude: 40.7128, Longitude: -74.0060, NodeCount: 3, HealthyNodeCount: 3, PeerCount: 1, Status: "healthy", ClusterType: infra.ClusterTypeEdge, ShortDescription: &usEastDesc, CurrentStreams: 5, CurrentViewers: 180, EgressMbps: 600, EgressCapacityMbps: 3000, EgressUsableMbps: 2550, DefaultBudgetNodes: 3, IngressMbps: 150, Services: []string{"foghorn", "helmsman"}},
			{ClusterID: "apac-edge", Name: "APAC Edge", Region: "AP-Northeast", Latitude: 35.6762, Longitude: 139.6503, NodeCount: 2, HealthyNodeCount: 2, PeerCount: 1, Status: "healthy", ClusterType: infra.ClusterTypeEdge, ShortDescription: &apacDesc, CurrentStreams: 3, CurrentViewers: 95, EgressMbps: 280, EgressCapacityMbps: 2000, EgressUsableMbps: 1700, DefaultBudgetNodes: 2, IngressMbps: 80, Services: []string{"foghorn", "helmsman"}},
		},
		PeerConnections: []*model.NetworkPeerConnection{
			{SourceCluster: "central-primary", TargetCluster: "us-east-edge", Connected: true, ConnectionType: "assignment"},
			{SourceCluster: "central-primary", TargetCluster: "apac-edge", Connected: true, ConnectionType: "assignment"},
		},
		Nodes: []*model.NetworkNode{
			// Platform nodes (all services on central-primary)
			{NodeID: "central-node-1", Name: "Platform Node 1", NodeType: infra.NodeTypeCore, Latitude: 41.8781, Longitude: -87.6298, Status: "active", ClusterID: "central-primary"},
			{NodeID: "central-node-2", Name: "Platform Node 2", NodeType: infra.NodeTypeCore, Latitude: 41.8750, Longitude: -87.6350, Status: "active", ClusterID: "central-primary"},
			// Media cluster edge nodes (demo-media)
			{NodeID: "edge-node-1", Name: "Edge Leiden", NodeType: infra.NodeTypeEdge, Latitude: 52.1601, Longitude: 4.4970, Status: "active", ClusterID: "demo-media"},
			{NodeID: "edge-ashburn", Name: "Edge Ashburn", NodeType: infra.NodeTypeEdge, Latitude: 39.0438, Longitude: -77.4874, Status: "offline", ClusterID: "demo-media"},
			{NodeID: "edge-singapore", Name: "Edge Singapore", NodeType: infra.NodeTypeEdge, Latitude: 1.3521, Longitude: 103.8198, Status: "offline", ClusterID: "demo-media"},
			// US East edge nodes
			{NodeID: "useast-edge-1", Name: "Edge 1", NodeType: infra.NodeTypeEdge, Latitude: 40.7128, Longitude: -74.0060, Status: "active", ClusterID: "us-east-edge"},
			{NodeID: "useast-edge-2", Name: "Edge 2", NodeType: infra.NodeTypeEdge, Latitude: 40.7200, Longitude: -73.9900, Status: "active", ClusterID: "us-east-edge"},
			{NodeID: "useast-core-1", Name: "Core 1", NodeType: infra.NodeTypeCore, Latitude: 40.7050, Longitude: -74.0100, Status: "active", ClusterID: "us-east-edge"},
			// APAC edge nodes
			{NodeID: "apac-edge-1", Name: "Edge 1", NodeType: infra.NodeTypeEdge, Latitude: 35.6762, Longitude: 139.6503, Status: "active", ClusterID: "apac-edge"},
			{NodeID: "apac-edge-2", Name: "Edge 2", NodeType: infra.NodeTypeEdge, Latitude: 35.6900, Longitude: 139.6700, Status: "active", ClusterID: "apac-edge"},
		},
		ServiceInstances: []*model.NetworkServiceInstance{
			// All platform services on central-primary
			{InstanceID: "bridge-central-01", ServiceID: "bridge", ClusterID: "central-primary", NodeID: stringPtr("central-node-1"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "commodore-central-01", ServiceID: "commodore", ClusterID: "central-primary", NodeID: stringPtr("central-node-1"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "purser-central-01", ServiceID: "purser", ClusterID: "central-primary", NodeID: stringPtr("central-node-2"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "skipper-central-01", ServiceID: "skipper", ClusterID: "central-primary", NodeID: stringPtr("central-node-2"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "signalman-central-01", ServiceID: "signalman", ClusterID: "central-primary", NodeID: stringPtr("central-node-1"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "decklog-central-01", ServiceID: "decklog", ClusterID: "central-primary", NodeID: stringPtr("central-node-2"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "periscope-central-01", ServiceID: "periscope-ingest", ClusterID: "central-primary", NodeID: stringPtr("central-node-2"), Status: "running", HealthStatus: "healthy"},
			// Foghorn HA pair on platform cluster (serves demo-media via cluster_assignments)
			{InstanceID: "foghorn-1", ServiceID: "foghorn", ClusterID: "central-primary", NodeID: stringPtr("central-node-1"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "foghorn-2", ServiceID: "foghorn", ClusterID: "central-primary", NodeID: stringPtr("central-node-2"), Status: "running", HealthStatus: "healthy"},
			// Edge services
			{InstanceID: "foghorn-useast-01", ServiceID: "foghorn", ClusterID: "us-east-edge", NodeID: stringPtr("useast-core-1"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "helmsman-useast-01", ServiceID: "helmsman", ClusterID: "us-east-edge", NodeID: stringPtr("useast-edge-1"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "helmsman-useast-02", ServiceID: "helmsman", ClusterID: "us-east-edge", NodeID: stringPtr("useast-edge-2"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "foghorn-apac-01", ServiceID: "foghorn", ClusterID: "apac-edge", NodeID: stringPtr("apac-edge-1"), Status: "running", HealthStatus: "healthy"},
			{InstanceID: "helmsman-apac-01", ServiceID: "helmsman", ClusterID: "apac-edge", NodeID: stringPtr("apac-edge-2"), Status: "running", HealthStatus: "healthy"},
		},
		TotalNodes:   10,
		HealthyNodes: 8,
		UpdatedAt:    time.Now(),
	}
}

// GenerateStreamingConfig returns demo cluster-aware streaming domains.
func GenerateStreamingConfig() *model.StreamingConfig {
	srtPort := 8889
	rtmpPort := 1935
	return &model.StreamingConfig{
		PreferredClusterLabel: stringPtr("Demo Media Cluster"),
		IngestDomain:          stringPtr("edge-ingest.demo-media.demo.frameworks.live"),
		EdgeDomain:            stringPtr("edge-egress.demo-media.demo.frameworks.live"),
		PlayDomain:            stringPtr("foghorn.demo-media.demo.frameworks.live"),
		OfficialClusterLabel:  stringPtr("US East Edge"),
		OfficialIngestDomain:  stringPtr("edge-ingest.us-east.demo.frameworks.live"),
		OfficialEdgeDomain:    stringPtr("edge-egress.us-east.demo.frameworks.live"),
		OfficialPlayDomain:    stringPtr("foghorn.us-east.demo.frameworks.live"),
		SrtPort:               &srtPort,
		RtmpPort:              &rtmpPort,
	}
}

// GeneratePushTargets shows the same masked, asynchronous runtime states as
// the real API without retaining a credential-bearing URI.
func GeneratePushTargets(streamID string) []*commodorepb.PushTarget {
	if streamID != DemoStreamID {
		return nil
	}
	now := time.Now()
	return []*commodorepb.PushTarget{
		{
			Id: "5eed0000-0000-0000-0000-000000000001", StreamId: streamID,
			Platform: "youtube", Name: "YouTube mirror",
			VideoChoice: "AUTO",
			TargetUri:   restream.MaskTargetURI("rtmps://youtube.example.test/live/demo-secret"),
			IsEnabled:   true, Status: "pushing",
			CreatedAt: timestamppb.New(now.Add(-time.Hour)), UpdatedAt: timestamppb.New(now.Add(-2 * time.Minute)),
		},
		{
			Id: "5eed0000-0000-0000-0000-000000000002", StreamId: streamID,
			Platform: "custom", Name: "Backup destination",
			VideoChoice: "AUTO",
			TargetUri:   restream.MaskTargetURI("srt://backup.example.test:9000?streamid=demo-secret"),
			IsEnabled:   true, Status: "retrying", LastError: "restream delivery interrupted",
			CreatedAt: timestamppb.New(now.Add(-30 * time.Minute)), UpdatedAt: timestamppb.New(now.Add(-15 * time.Second)),
		},
	}
}

func int32Ptr(v int32) *int32                                  { return &v }
func int64Ptr(v int64) *int64                                  { return &v }
func uint32Ptr(v uint32) *uint32                               { return &v }
func uint64Ptr(v uint64) *uint64                               { return &v }
func float32Ptr(v float32) *float32                            { return &v }
func float64Ptr(v float64) *float64                            { return &v }
func stringPtr(s string) *string                               { return &s }
func ptrStreamStatus(v model.StreamStatus) *model.StreamStatus { return &v }

type demoLineSpec struct {
	LineKey          string
	Meter            string
	Description      string
	Quantity         string
	IncludedQuantity string
	BillableQuantity string
	UnitPrice        string
	Total            string
	ClusterID        string
	ClusterName      string
	ClusterKind      string
	PricingSource    string
	PricingLabel     string
	Unit             string
	Dimensions       map[string]any
}

// demoLineItems builds proto line items in the same identity/order shape as the
// rating engine: base_subscription first, then meter:<name> rows sorted by key.
func demoLineItems(specs ...demoLineSpec) []*purserpb.LineItem {
	sort.SliceStable(specs, func(i, j int) bool {
		if specs[i].LineKey == specs[j].LineKey {
			return false
		}
		if specs[i].LineKey == "base_subscription" {
			return true
		}
		if specs[j].LineKey == "base_subscription" {
			return false
		}
		return specs[i].LineKey < specs[j].LineKey
	})
	out := make([]*purserpb.LineItem, 0, len(specs))
	for _, spec := range specs {
		if spec.LineKey == "" {
			continue
		}
		desc := spec.Description
		if desc == "" {
			desc = demoLineDescription(spec.LineKey)
		}
		dimensions, err := structpb.NewStruct(spec.Dimensions)
		if err != nil {
			dimensions = &structpb.Struct{}
		}
		out = append(out, &purserpb.LineItem{
			LineKey:          spec.LineKey,
			Meter:            spec.Meter,
			Description:      desc,
			Quantity:         spec.Quantity,
			IncludedQuantity: spec.IncludedQuantity,
			BillableQuantity: spec.BillableQuantity,
			UnitPrice:        spec.UnitPrice,
			Total:            spec.Total,
			Currency:         "EUR",
			ClusterId:        spec.ClusterID,
			ClusterName:      spec.ClusterName,
			ClusterKind:      spec.ClusterKind,
			PricingSource:    spec.PricingSource,
			PricingLabel:     spec.PricingLabel,
			Unit:             spec.Unit,
			Dimensions:       dimensions,
		})
	}
	return out
}

func demoLineDescription(lineKey string) string {
	switch lineKey {
	case "base_subscription":
		return "Base subscription"
	case "meter:delivered_minutes":
		return "Delivered minutes"
	case "meter:storage_gb_seconds_cold":
		return "Cold storage"
	default:
		return lineKey
	}
}

func demoPricingRulesForTier(tierName string) []*purserpb.PricingRule {
	switch tierName {
	case "payg":
		return []*purserpb.PricingRule{
			{Meter: "delivered_minutes", Model: "tiered_graduated", Currency: "EUR", IncludedQuantity: "0", UnitPrice: "0.00055", ConfigJson: "{}"},
			{Meter: "storage_gb_seconds_cold", Model: "all_usage", Currency: "EUR", IncludedQuantity: "0", UnitPrice: "0.035", ConfigJson: "{}"},
		}
	case "developer":
		return []*purserpb.PricingRule{
			{Meter: "delivered_minutes", Model: "tiered_graduated", Currency: "EUR", IncludedQuantity: "500000", UnitPrice: "0.00052", ConfigJson: "{}"},
			{Meter: "storage_gb_seconds_cold", Model: "all_usage", Currency: "EUR", IncludedQuantity: "0", UnitPrice: "0.030", ConfigJson: "{}"},
		}
	case "production":
		return []*purserpb.PricingRule{
			{Meter: "delivered_minutes", Model: "tiered_graduated", Currency: "EUR", IncludedQuantity: "2000000", UnitPrice: "0.00050", ConfigJson: "{}"},
			{Meter: "storage_gb_seconds_cold", Model: "all_usage", Currency: "EUR", IncludedQuantity: "0", UnitPrice: "0.025", ConfigJson: "{}"},
		}
	default:
		return []*purserpb.PricingRule{
			{Meter: "delivered_minutes", Model: "tiered_graduated", Currency: "EUR", IncludedQuantity: "120000", UnitPrice: "0.00055", ConfigJson: "{}"},
			{Meter: "storage_gb_seconds_cold", Model: "all_usage", Currency: "EUR", IncludedQuantity: "0", UnitPrice: "0.035", ConfigJson: "{}"},
		}
	}
}

// GenerateStreamIngest follows the sandbox stream's fixture lifecycle.
func GenerateStreamIngest(stream *commodorepb.Stream) *model.StreamIngest {
	result := &model.StreamIngest{State: model.StreamIngestStateIdle}
	if stream == nil {
		return result
	}
	if stream.GetIsLive() {
		result.State = model.StreamIngestStateLive
		result.IsLive = true
	} else if stream.GetStatus() == "connected" {
		result.State = model.StreamIngestStateConnected
	}
	if result.State != model.StreamIngestStateIdle || stream.GetEndedAt() != nil {
		id := "demo-session-" + stream.GetStreamId()
		result.SessionID = &id
	}
	if stream.GetStartedAt() != nil {
		t := stream.GetStartedAt().AsTime()
		result.ConnectedAt = &t
		if stream.GetIsLive() {
			result.LiveSince = &t
		}
	}
	if stream.GetEndedAt() != nil {
		t := stream.GetEndedAt().AsTime()
		result.EndedAt = &t
	}
	return result
}

const DemoDVRRecordingID = "5eed517e-0000-0000-0000-00000000d701"
const DemoDVRHash = "5eedd700000000000000000000000001"

func GenerateDVRRecording() *sharedpb.DVRInfo {
	now := time.Now().UTC()
	return &sharedpb.DVRInfo{Id: proto.String(DemoDVRRecordingID), DvrHash: DemoDVRHash, InternalName: "dvr+demo", PlaybackId: proto.String("dvr_demo_playback"), StreamId: proto.String(DemoStreamID), Title: proto.String("Demo recording"), Status: "completed", CreatedAt: timestamppb.New(now.Add(-2 * time.Hour)), UpdatedAt: timestamppb.New(now.Add(-time.Hour)), StartedAt: timestamppb.New(now.Add(-2 * time.Hour)), EndedAt: timestamppb.New(now.Add(-time.Hour))}
}

func GenerateStreamArtifactsConnection(kind string) *model.StreamArtifactsConnection {
	now := time.Now().UTC()
	artifactKind, hash, id := model.StorageArtifactKindDvr, DemoDVRHash, DemoDVRRecordingID
	if kind == "clip" {
		artifactKind, hash, id = model.StorageArtifactKindClip, DemoClipHash, "5eed517e-0000-0000-0000-00000000c101"
	}
	node := &model.StorageArtifact{Key: kind + ":" + hash, Kind: artifactKind, ID: id, Hash: hash, StreamID: proto.String(DemoStreamID), StreamTitle: "Demo stream", Title: "Saved demo media", Status: "ready", CreatedAt: now.Add(-time.Hour), UpdatedAt: now, DeleteID: hash, RetentionID: hash, PlaybackID: proto.String("demo_" + kind + "_playback")}
	cursor := pagination.EncodeCursor(node.CreatedAt, id)
	return &model.StreamArtifactsConnection{Nodes: []*model.StorageArtifact{node}, Edges: []*model.StreamArtifactEdge{{Cursor: cursor, Node: node}}, PageInfo: &model.PageInfo{StartCursor: &cursor, EndCursor: &cursor}, TotalCount: 1}
}

func GenerateDVRChapterConnection() *model.DVRChapterConnection {
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Hour).UnixMilli()
	node := &model.DVRChapterRef{ChapterID: "5eedc4a0000000000000000000000001", Mode: model.DVRChapterModeWindowSized, StartMs: float64(start), EndMs: float64(start + 3600000), State: model.DVRChapterStateFinalized, SegmentCount: 600, PlaybackID: proto.String("demo_chapter_playback")}
	cursor := pagination.EncodeCursorWithSortKey(start, node.ChapterID)
	return &model.DVRChapterConnection{Nodes: []*model.DVRChapterRef{node}, Edges: []*model.DVRChapterEdge{{Cursor: cursor, Node: node}}, PageInfo: &model.PageInfo{StartCursor: &cursor, EndCursor: &cursor}, TotalCount: 1}
}

// GeneratePublicNetworkSummary returns a networkSummary result for the demo
// clusters of GenerateNetworkStatus. Values follow a fixed daily curve, so
// repeated calls differ only by the clock.
func GeneratePublicNetworkSummary(window model.NetworkSummaryWindow) *model.PublicNetworkSummary {
	now := time.Now().UTC()
	interval, intervalName, buckets := time.Hour, "1h", 24
	switch window {
	case model.NetworkSummaryWindowLast7d:
		buckets = 7 * 24
	case model.NetworkSummaryWindowLast30d:
		buckets = 30 * 24
	case model.NetworkSummaryWindowLast90d:
		interval, intervalName, buckets = 24*time.Hour, "1d", 90
	default:
		window = model.NetworkSummaryWindowLast24h
	}
	first := now.Truncate(time.Hour).Add(-time.Duration(buckets-1) * time.Hour)
	if interval == 24*time.Hour {
		first = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(buckets - 1))
	}

	// The clusters, their live figures and node health come from the demo
	// networkStatus, so the explorer's map and counters agree in demo mode.
	type demoCluster struct {
		id, region                     string
		streams, viewers               int
		ingressMbps, egressMbps, share float64
		nodes, healthy                 int
	}
	status := GenerateNetworkStatus()
	shares := map[string]float64{"demo-media": 0.55, "us-east-edge": 0.3, "apac-edge": 0.15}
	clusters := make([]demoCluster, 0, len(status.Clusters))
	var capacity, liveViewers float64
	for _, c := range status.Clusters {
		liveViewers += float64(c.CurrentViewers)
		clusters = append(clusters, demoCluster{
			id: c.ClusterID, region: c.Region,
			streams: c.CurrentStreams, viewers: c.CurrentViewers,
			ingressMbps: float64(c.IngressMbps), egressMbps: float64(c.EgressMbps),
			share: shares[c.ClusterID], nodes: c.NodeCount, healthy: c.HealthyNodeCount,
		})
		capacity += float64(c.EgressCapacityMbps)
	}

	summary := &model.PublicNetworkSummary{
		GeneratedAt: now,
		Window:      &model.PublicNetworkSummaryPeriod{Name: window, Start: first, End: now, Interval: intervalName},
		Live:        &model.PublicNetworkLive{},
		Regions:     []*model.PublicNetworkRegion{},
		Clusters:    []*model.PublicNetworkCluster{},
		Series:      []*model.PublicNetworkPoint{},
		Countries:   []*model.PublicNetworkViewerCountry{},
	}
	var totalViewerHours, totalStreamHours, livepeerSeconds, localSeconds, totalEgress float64
	var peak, peakBroadcasters int
	for i := 0; i < buckets; i++ {
		ts := first.Add(time.Duration(i) * interval)
		hours := interval.Hours()
		curve := 0.65 + 0.35*math.Sin(2*math.Pi*float64(ts.Hour()-8)/24)
		viewers := liveViewers * curve
		viewerHours := viewers * hours
		streamHours := 20 * curve * hours
		egress := math.Round(viewerHours * 1.35e9)
		livepeer := streamHours * 3600 * 2
		local := streamHours * 3600 * 0.5
		hot, cold := math.Round(1.8e12+float64(i)*2e9), math.Round(1.2e12+float64(i)*1.5e9)
		point := &model.PublicNetworkPoint{
			Ts:                       ts,
			ViewerHours:              math.Round(viewerHours*100) / 100,
			EgressBytes:              egress,
			StreamHours:              math.Round(streamHours*100) / 100,
			TranscodeSecondsLivepeer: math.Round(livepeer),
			TranscodeSecondsLocal:    math.Round(local),
			StorageHotBytes:          &hot,
			StorageColdBytes:         &cold,
			ActiveBroadcasters:       int(math.Round(14 * curve * math.Sqrt(hours))),
		}
		peakBroadcasters = max(peakBroadcasters, point.ActiveBroadcasters)
		if interval == time.Hour {
			bucketPeak := int(viewers * 1.2)
			point.PeakViewers = &bucketPeak
			peak = max(peak, bucketPeak)
		}
		summary.Series = append(summary.Series, point)
		totalViewerHours += point.ViewerHours
		totalStreamHours += point.StreamHours
		totalEgress += egress
		livepeerSeconds += point.TranscodeSecondsLivepeer
		localSeconds += point.TranscodeSecondsLocal
	}

	regions := map[string]*model.PublicNetworkRegion{}
	var regionOrder []string
	for _, c := range clusters {
		cluster := &model.PublicNetworkCluster{
			ClusterID: c.id,
			Region:    c.region,
			Live:      &model.PublicNetworkAreaLive{Streams: c.streams, Viewers: c.viewers, IngressMbps: c.ingressMbps, EgressMbps: c.egressMbps},
			Totals: &model.PublicNetworkAreaTotals{
				ViewerHours:      math.Round(totalViewerHours*c.share*100) / 100,
				EgressBytes:      math.Round(totalEgress * c.share),
				StreamHours:      math.Round(totalStreamHours*c.share*100) / 100,
				TranscodeSeconds: math.Round((livepeerSeconds + localSeconds) * c.share),
			},
		}
		summary.Clusters = append(summary.Clusters, cluster)
		summary.Live.Streams += c.streams
		summary.Live.Viewers += c.viewers
		summary.Live.IngressMbps += c.ingressMbps
		summary.Live.EgressMbps += c.egressMbps
		summary.Live.NodesTotal += c.nodes
		summary.Live.NodesHealthy += c.healthy
		r, ok := regions[c.region]
		if !ok {
			r = &model.PublicNetworkRegion{Region: c.region, ClusterIds: []string{}, Live: &model.PublicNetworkAreaLive{}, Totals: &model.PublicNetworkAreaTotals{}}
			regions[c.region] = r
			regionOrder = append(regionOrder, c.region)
		}
		r.ClusterIds = append(r.ClusterIds, c.id)
		r.Live.Streams += cluster.Live.Streams
		r.Live.Viewers += cluster.Live.Viewers
		r.Live.IngressMbps += cluster.Live.IngressMbps
		r.Live.EgressMbps += cluster.Live.EgressMbps
		r.Totals.ViewerHours += cluster.Totals.ViewerHours
		r.Totals.EgressBytes += cluster.Totals.EgressBytes
		r.Totals.StreamHours += cluster.Totals.StreamHours
		r.Totals.TranscodeSeconds += cluster.Totals.TranscodeSeconds
	}
	sort.Strings(regionOrder)
	for _, name := range regionOrder {
		summary.Regions = append(summary.Regions, regions[name])
	}
	summary.Live.EgressCapacityMbps = capacity
	summary.Live.Clusters = len(clusters)
	orchestrators := 42
	summary.Live.LivepeerOrchestratorsActive = &orchestrators
	// An account can run several streams, so fewer accounts are live than
	// streams.
	liveBroadcasters := (summary.Live.Streams + 1) / 2
	summary.Live.ActiveBroadcasters = &liveBroadcasters
	windowBroadcasters := peakBroadcasters + buckets/6

	last := summary.Series[len(summary.Series)-1]
	hot, cold := *last.StorageHotBytes, *last.StorageColdBytes
	summary.Totals = &model.PublicNetworkTotals{
		ViewerHours:        math.Round(totalViewerHours*100) / 100,
		UniqueViewers:      int(totalViewerHours * 0.8),
		ActiveBroadcasters: windowBroadcasters,
		ActiveAccounts:     windowBroadcasters*2 + 7,
		EgressBytes:        totalEgress,
		StreamHours:        math.Round(totalStreamHours*100) / 100,
		TranscodeSeconds: &model.PublicNetworkTranscodeSeconds{
			Livepeer: livepeerSeconds,
			Local:    localSeconds,
		},
		TranscodeSecondsByCodec: &model.PublicNetworkCodecSeconds{
			H264: math.Round((livepeerSeconds + localSeconds) * 0.7),
			Hevc: math.Round((livepeerSeconds + localSeconds) * 0.15),
			Av1:  math.Round((livepeerSeconds + localSeconds) * 0.1),
			Vp9:  math.Round((livepeerSeconds + localSeconds) * 0.05),
		},
		Storage: &model.PublicNetworkStoredBytes{HotBytes: &hot, ColdBytes: &cold},
		Artifacts: &model.PublicNetworkArtifacts{
			Vod:  &model.PublicNetworkArtifactTotals{Count: 1840, Bytes: math.Round(hot / 2)},
			Clip: &model.PublicNetworkArtifactTotals{Count: 6120, Bytes: math.Round(hot / 5)},
			Dvr:  &model.PublicNetworkArtifactTotals{Count: 410, Bytes: hot - math.Round(hot/2) - math.Round(hot/5)},
		},
	}
	if interval == time.Hour {
		summary.Totals.PeakViewers = &peak
	}
	for _, c := range []struct {
		code  string
		share float64
	}{{"US", 0.38}, {"NL", 0.17}, {"DE", 0.12}, {"JP", 0.1}, {"GB", 0.08}, {"BR", 0.05}, {"ZZ", 0.1}} {
		summary.Countries = append(summary.Countries, &model.PublicNetworkViewerCountry{
			CountryCode: c.code,
			ViewerHours: math.Round(totalViewerHours*c.share*100) / 100,
			EgressBytes: math.Round(totalEgress * c.share),
		})
	}
	return summary
}
