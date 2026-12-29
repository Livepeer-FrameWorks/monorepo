package grpc

import (
	"crypto/ed25519"
	"slices"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	grpcpkg "google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// An interactive caller of ValidateStreamKey gets CheckStreamKey's answer.
func TestInteractiveValidateStreamKeyMasksCrossTenantIdentity(t *testing.T) {
	testStreamKeyCheckMasksCrossTenantIdentity(t, (*CommodoreServer).ValidateStreamKey)
}

// commodoreRequests are requests of methods that refuse the generated one.
func commodoreRequests() map[string]proto.Message {
	tenantScope := &placementpb.Scope{Kind: placementpb.ScopeKind_SCOPE_KIND_TENANT}
	change := &placementpb.ReviewChangeRequest{Scope: tenantScope, Updates: []*placementpb.VerbUpdate{{Verb: placementpb.Verb_VERB_INGEST, Kind: placementpb.UpdateKind_UPDATE_KIND_CLEAR}}}
	firstName := "A"
	return map[string]proto.Message{
		commodorepb.DeveloperService_CreateAPIToken_FullMethodName:                &commodorepb.CreateAPITokenRequest{TokenName: "t", Permissions: []string{"streams:read"}},
		commodorepb.InternalService_GetMediaPlacementPolicy_FullMethodName:        &placementpb.GetPolicyRequest{Scope: tenantScope},
		commodorepb.InternalService_GetMediaPlacementOptions_FullMethodName:       &placementpb.GetOptionsRequest{Scope: tenantScope},
		commodorepb.InternalService_GetMediaPlacementChange_FullMethodName:        &placementpb.GetChangeRequest{Scope: tenantScope, IdempotencyKey: methodaccess.ObjectID},
		commodorepb.InternalService_PreviewMediaPlacement_FullMethodName:          &placementpb.PreviewRequest{Scope: tenantScope, Verb: placementpb.Verb_VERB_INGEST},
		commodorepb.InternalService_ReviewMediaPlacementChange_FullMethodName:     change,
		commodorepb.InternalService_ApplyMediaPlacementChange_FullMethodName:      &placementpb.ApplyChangeRequest{Change: change, ReviewToken: "t", IdempotencyKey: methodaccess.ObjectID},
		commodorepb.PlaybackAccessControlService_SetPlaybackPolicy_FullMethodName: &commodorepb.SetPlaybackPolicyRequest{StreamId: methodaccess.ObjectID, Type: "public"},
		commodorepb.StreamService_CreateStream_FullMethodName:                     &commodorepb.CreateStreamRequest{Title: "t"},
		commodorepb.StreamService_ListStreamArtifacts_FullMethodName:              &commodorepb.ListStreamArtifactsRequest{StreamId: methodaccess.ObjectID, Kind: "dvr"},
		commodorepb.UserService_UpdateMe_FullMethodName:                           &commodorepb.UpdateMeRequest{FirstName: &firstName},
	}
}

func TestCommodoreMethodsKeepCustomersApart(t *testing.T) {
	recorder := &methodaccess.Recorder{}
	cfg := CommodoreServerConfig{
		DB: recorder.DB(), Logger: logging.NewLogger(), ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(),
		FieldEncryptionKey: []byte("0123456789abcdef0123456789abcdef"), FieldEncryptionKeyID: "test",
	}
	commodore := NewCommodoreServer(cfg)
	// A placement review needs a signing authority before it reads the policy.
	commodore.authorityTenantSource = unusedMediaAuthorityTenantSource{}
	commodore.authorityBillingSource = unusedMediaAuthorityBillingSource{}
	commodore.mediaAuthorityKeyID = "test"
	commodore.mediaAuthorityPrivateKey = ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	interceptors := commodoreAccessInterceptors(cfg, commodore)
	// Session validation reads the database before any handler does.
	authCfg := commodoreAuthConfig(cfg, commodore)
	authCfg.ValidateSession = methodaccess.ValidateSession
	interceptors[0] = middleware.GRPCAuthInterceptor(authCfg)
	server := grpcpkg.NewServer(grpcpkg.ChainUnaryInterceptor(append(interceptors, methodaccess.Recover)...))
	registerCommodoreServices(server, commodore)

	provedServiceOnly := []string{
		erasurepb.TenantErasureAuthorityService_ConfirmErasure_FullMethodName,
		erasurepb.TenantErasureAuthorityService_ListErasedTenants_FullMethodName,
	}
	methodaccess.Run(t, methodaccess.Check{
		Server: server, Audience: "commodore", Recorder: recorder, MaxListed: 114,
		Requests: commodoreRequests(),
		Proofs: map[string]func(*testing.T){
			erasurepb.TenantErasureService_EraseTenantData_FullMethodName:            TestEraseTenantDataRefusesEveryCustomer,
			commodorepb.UserService_AdminEraseTenant_FullMethodName:                  TestAdminEraseTenantRefusesEveryCustomer,
			commodorepb.InternalService_ResolveClipHash_FullMethodName:               TestHashLookupsForAForeignViewer,
			commodorepb.InternalService_ResolveDVRHash_FullMethodName:                TestHashLookupsForAForeignViewer,
			commodorepb.InternalService_ResolveVodHash_FullMethodName:                TestHashLookupsForAForeignViewer,
			commodorepb.InternalService_ResolveMediaRetention_FullMethodName:         TestResolveMediaRetentionKeepsCustomersApart,
			commodorepb.InternalService_RestoreExpiredMedia_FullMethodName:           TestRestoreExpiredMediaKeepsCustomersApart,
			commodorepb.InternalService_ResolveDeletedArtifact_FullMethodName:        TestResolveDeletedArtifactAnswersServicesOnly,
			commodorepb.InternalService_CheckStreamKey_FullMethodName:                TestCheckStreamKeyMasksCrossTenantIdentity,
			commodorepb.InternalService_ValidateStreamKey_FullMethodName:             TestInteractiveValidateStreamKeyMasksCrossTenantIdentity,
			commodorepb.InternalService_ResolvePlaybackPolicy_FullMethodName:         TestResolvePlaybackPolicyHidesCrossTenantPolicy,
			commodorepb.InternalService_MintMistAdminSession_FullMethodName:          TestMintMistAdminSession_DeniesOtherTenantOnPrivateCluster,
			commodorepb.NodeManagementService_GetNodeCapacity_FullMethodName:         TestNodeCapacityActionsCheckActualOwnerAndScope,
			commodorepb.NodeManagementService_SetNodeCapacity_FullMethodName:         TestNodeCapacityActionsCheckActualOwnerAndScope,
			commodorepb.NodeManagementService_GetNodeHealth_FullMethodName:           TestNodeManagementAuthorizesActualOwner,
			commodorepb.NodeManagementService_SetNodeOperationalMode_FullMethodName:  TestNodeManagementAuthorizesActualOwner,
			commodorepb.PushTargetService_CreatePushTarget_FullMethodName:            TestCreatePushTarget,
			commodorepb.UserService_LinkEmail_FullMethodName:                         TestLinkEmailQueuesAConfirmationWithoutLookingUpTheAddress,
			erasurepb.TenantErasureAuthorityService_ConfirmErasure_FullMethodName:    TestErasureAuthorityRefusesEveryUserSession,
			erasurepb.TenantErasureAuthorityService_ListErasedTenants_FullMethodName: TestErasureAuthorityRefusesEveryUserSession,
		},
		Listed: []methodaccess.Listed{
			{Kind: methodaccess.ServiceOnly, Reason: "calls of Commodore while it carries an account erasure out", Methods: []string{
				erasurepb.TenantErasureService_EraseOutsideSystem_FullMethodName,
				erasurepb.TenantErasureService_ListTenantAddresses_FullMethodName,
			}},
			{Kind: methodaccess.ServiceOnly, Reason: "called by other services with the service token; commodoreServiceOnlyMethods refuses every user token", Methods: slices.DeleteFunc(commodoreServiceOnlyMethods(), func(method string) bool { return slices.Contains(provedServiceOnly, method) })},
			{Kind: methodaccess.ServiceOnly, Reason: "called by other services with the service token; the handler refuses every user token", Methods: []string{
				commodorepb.InternalService_AbandonPublisherLease_FullMethodName,
				commodorepb.InternalService_AcquirePublisherLease_FullMethodName,
				commodorepb.InternalService_GetPublicArtifactTotals_FullMethodName,
				commodorepb.InternalService_GetPublisherLease_FullMethodName,
				commodorepb.InternalService_RenewPublisherLeases_FullMethodName,
			}},
			{Kind: methodaccess.OperatorOnly, Reason: "platform operator action on any tenant", Methods: []string{
				erasurepb.TenantErasureService_CountTenantData_FullMethodName,
				commodorepb.DeveloperService_AdminListAPITokens_FullMethodName,
				commodorepb.InternalService_ResolveArtifactInternalName_FullMethodName,
				commodorepb.StreamService_AdminGetTenantInventory_FullMethodName,
				commodorepb.StreamService_AdminListTenantStreams_FullMethodName,
				commodorepb.StreamService_DiagnoseStream_FullMethodName,
				commodorepb.UserService_AdminAddBlocklistEntry_FullMethodName,
				commodorepb.UserService_AdminBlockStream_FullMethodName,
				commodorepb.UserService_AdminBlockTenantIdentifiers_FullMethodName,
				commodorepb.UserService_AdminCreateOperatorReadToken_FullMethodName,
				commodorepb.UserService_AdminDeactivateTenant_FullMethodName,
				commodorepb.UserService_AdminDisableTenantPushTarget_FullMethodName,
				commodorepb.UserService_AdminGetTenantAccountState_FullMethodName,
				commodorepb.UserService_AdminGetTenantContainment_FullMethodName,
				commodorepb.UserService_AdminInspectStream_FullMethodName,
				commodorepb.UserService_AdminListAccountHistory_FullMethodName,
				commodorepb.UserService_AdminListBlocklistEntries_FullMethodName,
				commodorepb.UserService_AdminListOperatorReadTokens_FullMethodName,
				commodorepb.UserService_AdminListSharedAccountFacts_FullMethodName,
				commodorepb.UserService_AdminListSignupNetworkLists_FullMethodName,
				commodorepb.UserService_AdminListSignupPauses_FullMethodName,
				commodorepb.UserService_AdminListTenantEnabledPushTargets_FullMethodName,
				commodorepb.UserService_AdminListTenantMediaCatalog_FullMethodName,
				commodorepb.UserService_AdminListTenantUsers_FullMethodName,
				commodorepb.UserService_AdminListWatchedTenants_FullMethodName,
				commodorepb.UserService_AdminLookupUserByEmail_FullMethodName,
				commodorepb.UserService_AdminPauseSignups_FullMethodName,
				commodorepb.UserService_AdminPreviewAccountBlock_FullMethodName,
				commodorepb.UserService_AdminRecordDiagnosticRead_FullMethodName,
				commodorepb.UserService_AdminRemoveBlocklistEntry_FullMethodName,
				commodorepb.UserService_AdminRemoveSignupNetworkList_FullMethodName,
				commodorepb.UserService_AdminResolveAsset_FullMethodName,
				commodorepb.UserService_AdminResumeSignups_FullMethodName,
				commodorepb.UserService_AdminRetireIngestCell_FullMethodName,
				commodorepb.UserService_AdminRevokeOperatorReadToken_FullMethodName,
				commodorepb.UserService_AdminRevokeTenantAPIToken_FullMethodName,
				commodorepb.UserService_AdminRevokeTenantSessions_FullMethodName,
				commodorepb.UserService_AdminRevokeTenantSigningKey_FullMethodName,
				commodorepb.UserService_AdminSetSignupNetworkList_FullMethodName,
				commodorepb.UserService_AdminSetUserActive_FullMethodName,
				commodorepb.UserService_AdminStopStream_FullMethodName,
				commodorepb.UserService_AdminSuspendTenant_FullMethodName,
				commodorepb.UserService_AdminUnblockStream_FullMethodName,
				commodorepb.UserService_AdminUnretireIngestCell_FullMethodName,
				commodorepb.UserService_AdminUnsuspendTenant_FullMethodName,
				commodorepb.UserService_AdminUnwatchTenant_FullMethodName,
				commodorepb.UserService_AdminWatchTenant_FullMethodName,
			}},
			{Kind: methodaccess.Public, Reason: "sign-in, sign-up and recovery act on the password, code, token or wallet signature in the request", Methods: []string{
				commodorepb.UserService_ExchangeAuthorizationCode_FullMethodName,
				commodorepb.UserService_ForgotPassword_FullMethodName,
				commodorepb.UserService_IssueWalletChallenge_FullMethodName,
				commodorepb.UserService_LinkWallet_FullMethodName,
				commodorepb.UserService_Login_FullMethodName,
				commodorepb.UserService_LookupDeviceAuthorization_FullMethodName,
				commodorepb.UserService_PollDeviceAuthorization_FullMethodName,
				commodorepb.UserService_RefreshToken_FullMethodName,
				commodorepb.UserService_Register_FullMethodName,
				commodorepb.UserService_ResendVerification_FullMethodName,
				commodorepb.UserService_ResetPassword_FullMethodName,
				commodorepb.UserService_StartDeviceAuthorization_FullMethodName,
				commodorepb.UserService_VerifyEmail_FullMethodName,
				commodorepb.UserService_WalletLogin_FullMethodName,
			}},
			{Kind: methodaccess.Public, Reason: "a playback ID is public, and viewers of any tenant play it", Methods: []string{
				commodorepb.InternalService_ResolveArtifactPlaybackID_FullMethodName,
				commodorepb.InternalService_ResolveChapterPlaybackID_FullMethodName,
				commodorepb.InternalService_ResolvePlaybackID_FullMethodName,
				commodorepb.ViewerService_ResolveViewerEndpoint_FullMethodName,
			}},
			{Kind: methodaccess.Public, Reason: "routes a publisher by the stream key it holds", Methods: []string{
				commodorepb.ViewerService_ResolveIngestEndpoint_FullMethodName,
			}},
		},
	})
}
