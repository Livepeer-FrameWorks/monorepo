package grpc

import (
	"testing"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/federation"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
)

func methodAccessServerConfig(t *testing.T) control.GRPCServerConfig {
	t.Helper()
	settings := &appconfig.Foghorn{}
	settings.AllowInsecure = true
	t.Cleanup(appconfig.Install(func() *appconfig.Foghorn { return settings }))
	return control.GRPCServerConfig{
		Logger: logging.NewLogger(), ServiceToken: methodaccess.ServiceToken(), JWTSecret: string(methodaccess.JWTSecret()),
		ValidateSession: methodaccess.ValidateSession,
	}
}

// Every method of the internal listener keeps customers apart. Customers reach
// Foghorn through Commodore, so nearly all of them refuse a user token.
func TestInternalMethodsKeepCustomersApart(t *testing.T) {
	recorder := &methodaccess.Recorder{}
	cfg := methodAccessServerConfig(t)
	foghorn := NewFoghornGRPCServer(recorder.DB(), cfg.Logger, nil, nil, nil, nil, nil, nil)
	cfg.InternalRegistrars = []control.ServiceRegistrar{
		foghorn.RegisterServices,
		federation.NewFederationServer(federation.FederationServerConfig{Logger: cfg.Logger, DB: recorder.DB()}).RegisterServices,
		NewRelayServer(cfg.Logger).RegisterServices,
	}
	server, err := control.BuildInternalGRPCServer(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	methodaccess.Run(t, methodaccess.Check{
		Server: server, Recorder: recorder, MaxListed: 72,
		Proofs: map[string]func(*testing.T){
			erasurepb.TenantErasureService_EraseTenantData_FullMethodName:            TestEraseTenantDataRefusesEveryCustomer,
			foghornpb.NodeControlService_SetNodeOperationalMode_FullMethodName:       TestSetNodeOperationalMode_ForeignTenantDenied,
			foghornpb.NodeControlService_GetNodeHealth_FullMethodName:                TestGetNodeHealth_ForeignTenantDenied,
			foghornpb.NodeControlService_ListNodeUpdateStatus_FullMethodName:         TestListNodeUpdateStatusHidesOtherTenantsNodes,
			foghornpb.DVRControlService_IssueOperatorViewerGrant_FullMethodName:      TestIssueOperatorViewerGrantKeepsCustomersApart,
			foghornpb.DVRControlService_UndeleteAsset_FullMethodName:                 TestUndeleteAssetKeepsCustomersApart,
			foghornpb.DVRControlService_AuditMediaRetention_FullMethodName:           TestAuditMediaRetentionKeepsCustomersApart,
			foghornpb.TenantControlService_EraseTenantMedia_FullMethodName:           TestEraseTenantMediaKeepsCustomersApart,
			foghornpb.DVRControlService_PlanDVRSegmentRepair_FullMethodName:          TestDVRSegmentRepairKeepsCustomersApart,
			foghornpb.DVRControlService_CommitDVRSegmentRepair_FullMethodName:        TestDVRSegmentRepairKeepsCustomersApart,
			foghornpb.DVRControlService_SettleDVRSegmentRepairChapter_FullMethodName: TestDVRSegmentRepairKeepsCustomersApart,
		},
		Listed: []methodaccess.Listed{
			{Kind: methodaccess.ServiceOnly, Reason: "calls of Commodore while it carries an account erasure out", Methods: []string{
				erasurepb.TenantErasureService_EraseOutsideSystem_FullMethodName,
				erasurepb.TenantErasureService_ListTenantAddresses_FullMethodName,
			}},
			{Kind: methodaccess.ServiceOnly, Reason: "called by Commodore, Purser, Quartermaster, Bridge and other Foghorns with the service token; the listener refuses every user token", Methods: []string{
				foghornfederationpb.FoghornFederation_CreateRemoteClip_FullMethodName,
				foghornfederationpb.FoghornFederation_CreateRemoteDVR_FullMethodName,
				foghornfederationpb.FoghornFederation_DeleteStorageObjects_FullMethodName,
				foghornfederationpb.FoghornFederation_ForwardArtifactCommand_FullMethodName,
				foghornfederationpb.FoghornFederation_ListTenantArtifacts_FullMethodName,
				foghornfederationpb.FoghornFederation_MigrateArtifactMetadata_FullMethodName,
				foghornfederationpb.FoghornFederation_MintStorageURLs_FullMethodName,
				foghornfederationpb.FoghornFederation_NotifyOriginPull_FullMethodName,
				foghornfederationpb.FoghornFederation_PeerChannel_FullMethodName,
				foghornfederationpb.FoghornFederation_PrepareArtifact_FullMethodName,
				foghornfederationpb.FoghornFederation_PreparePlacement_FullMethodName,
				foghornfederationpb.FoghornFederation_QueryPlacementCandidates_FullMethodName,
				foghornfederationpb.FoghornFederation_QueryStream_FullMethodName,
				foghornpb.ClipControlService_CreateClip_FullMethodName,
				foghornpb.ClipControlService_DeleteClip_FullMethodName,
				foghornpb.ClipControlService_DeleteStreamThumbnails_FullMethodName,
				foghornpb.DVRControlService_DeleteDVR_FullMethodName,
				foghornpb.DVRControlService_FindClipChapterCoverage_FullMethodName,
				foghornpb.DVRControlService_ListDVRChapters_FullMethodName,
				foghornpb.DVRControlService_OverrideArtifactRetention_FullMethodName,
				foghornpb.DVRControlService_RetrieveDVRChapter_FullMethodName,
				foghornpb.DVRControlService_StartDVR_FullMethodName,
				foghornpb.DVRControlService_StopDVR_FullMethodName,
				foghornpb.DVRControlService_TestPlaybackAccess_FullMethodName,
				foghornpb.MediaAuthorityControlService_ApplyMediaAuthority_FullMethodName,
				foghornpb.MediaAuthorityControlService_GetMediaCellPlacementCapability_FullMethodName,
				foghornpb.MediaPlacementControlService_ObserveMediaPlacementCapacity_FullMethodName,
				foghornpb.MediaPlacementControlService_ObserveMediaPlacementPushSource_FullMethodName,
				foghornpb.NodeControlService_GetClusterUpdateCompletion_FullMethodName,
				foghornpb.NodeControlService_PushNodeCapacity_FullMethodName,
				foghornpb.NodeControlService_RetryNodeUpdate_FullMethodName,
				foghornpb.TenantControlService_GetStreamIngestStates_FullMethodName,
				foghornpb.TenantControlService_GetTenantMediaFootprint_FullMethodName,
				foghornpb.TenantControlService_InvalidatePlaybackAuth_FullMethodName,
				foghornpb.TenantControlService_InvalidateTenantCache_FullMethodName,
				foghornpb.TenantControlService_TerminateClaimedStreamSessions_FullMethodName,
				foghornpb.TenantControlService_TerminateStreamSessions_FullMethodName,
				foghornpb.TenantControlService_TerminateTenantStreams_FullMethodName,
				foghornpb.ViewerControlService_ResolveIngestEndpoint_FullMethodName,
				foghornpb.ViewerControlService_ResolveViewerEndpoint_FullMethodName,
				foghornpb.VodControlService_AbortVodUpload_FullMethodName,
				foghornpb.VodControlService_CompleteVodUpload_FullMethodName,
				foghornpb.VodControlService_CreateMediaDownload_FullMethodName,
				foghornpb.VodControlService_CreateVodOriginalDownload_FullMethodName,
				foghornpb.VodControlService_CreateVodUpload_FullMethodName,
				foghornpb.VodControlService_DeleteVodAsset_FullMethodName,
				foghornpb.VodControlService_DeleteVodOriginal_FullMethodName,
				foghornpb.VodControlService_GetVodUploadStatus_FullMethodName,
				foghornpb.VodControlService_ImportVodAsset_FullMethodName,
				foghornrelaypb.FoghornRelay_ForwardCommand_FullMethodName,
				sharedpb.ArtifactCreationStatusService_AckArtifactCreationCommand_FullMethodName,
				sharedpb.ArtifactCreationStatusService_GetArtifactCreationStatus_FullMethodName,
			}},
			{Kind: methodaccess.OperatorOnly, Reason: "platform operator diagnosis or repair of any tenant's media", Methods: []string{
				erasurepb.TenantErasureService_CountTenantData_FullMethodName,
				foghornpb.DVRControlService_AuditStorageAttempts_FullMethodName,
				foghornpb.DVRControlService_BeginAssetRestore_FullMethodName,
				foghornpb.DVRControlService_CompleteAssetRestore_FullMethodName,
				foghornpb.DVRControlService_DiagnoseDVR_FullMethodName,
				foghornpb.DVRControlService_DiagnoseMediaIndexes_FullMethodName,
				foghornpb.DVRControlService_InspectAsset_FullMethodName,
				foghornpb.DVRControlService_ListTenantMediaExport_FullMethodName,
				foghornpb.DVRControlService_ListUnrecordedRestoreChapters_FullMethodName,
				foghornpb.DVRControlService_RefinalizeDVR_FullMethodName,
				foghornpb.DVRControlService_ReindexAsset_FullMethodName,
				foghornpb.DVRControlService_ResetFailedDVRChapters_FullMethodName,
				foghornpb.DVRControlService_RetainAsset_FullMethodName,
				foghornpb.DVRControlService_ShareAsset_FullMethodName,
				foghornpb.MediaPlacementControlService_DiagnosePlayback_FullMethodName,
				foghornpb.MediaPlacementControlService_DiagnoseStream_FullMethodName,
				foghornpb.NodeControlService_DiagnoseInventory_FullMethodName,
				foghornpb.NodeControlService_DiagnoseOperations_FullMethodName,
			}},
		},
	})
}

// The external listener serves edges, which authenticate with the enrollment
// token or node capability in the request.
func TestExternalMethodsKeepCustomersApart(t *testing.T) {
	server, err := control.BuildExternalGRPCServer(t.Context(), methodAccessServerConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	methodaccess.Run(t, methodaccess.Check{
		Server: server, Recorder: &methodaccess.Recorder{}, MaxListed: 4,
		Listed: []methodaccess.Listed{
			{Kind: methodaccess.Public, Reason: "acts for the edge named by the enrollment token or node capability in the request", Methods: []string{
				foghornpb.EdgeProvisioningService_PreRegisterEdge_FullMethodName,
				ipcpb.HelmsmanControl_AdmitPublisher_FullMethodName,
				ipcpb.HelmsmanControl_Connect_FullMethodName,
			}},
			{Kind: methodaccess.ServiceOnly, Reason: "the listener refuses every user token", Methods: []string{
				ipcpb.HelmsmanControl_ResolveClipHash_FullMethodName,
			}},
		},
	})
}
