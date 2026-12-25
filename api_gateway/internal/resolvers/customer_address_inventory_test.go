package resolvers

import (
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/customeraddress"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/signalman"
	_ "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/skipper"
	"github.com/vektah/gqlparser/v2"
	gqlast "github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// addressUse is what the platform does with one URL-like field: connect to it
// as a kind of customer address, whose admission rule then applies, or
// something else, which notDialled names.
type addressUse struct {
	kind       customeraddress.Kind
	notDialled string
}

func dialled(kind customeraddress.Kind) addressUse { return addressUse{kind: kind} }
func notDialled(why string) addressUse             { return addressUse{notDialled: why} }

var (
	browserReturn  = notDialled("the customer's browser is sent there after a payment page")
	browserReport  = notDialled("text that says which page a chat was opened on")
	policyInput    = notDialled("compared with a playback policy, never requested")
	walletAddress  = notDialled("a blockchain address")
	operatorInput  = notDialled("set by an operator or an enrolled node, not through the public API")
	ownDomain      = notDialled("a domain the customer points at the platform; only its DNS records are looked up")
	fileName       = notDialled("the name a file is stored under")
	postalAddress  = notDialled("a postal address")
	tenantBranding = notDialled("stored as branding and never requested by a service")
)

// graphqlAddressFields registers every URL-like text input of the public
// schema. A field that a service connects to needs a kind, and the service
// that stores it must admit it by the rule of that kind.
var graphqlAddressFields = map[string]addressUse{
	"ImportVodAssetInput.url":                        dialled(customeraddress.VideoImport),
	"PullSourceInput.sourceUri":                      dialled(customeraddress.PullSource),
	"CreatePushTargetInput.targetUri":                dialled(customeraddress.PushTarget),
	"UpdatePushTargetInput.targetUri":                dialled(customeraddress.PushTarget),
	"PlaybackWebhookPolicyInput.url":                 dialled(customeraddress.PlaybackWebhook),
	"CreateWebhookEndpointInput.url":                 dialled(customeraddress.EventWebhook),
	"UpdateWebhookEndpointInput.url":                 dialled(customeraddress.EventWebhook),
	"ImportVodAssetInput.filename":                   fileName,
	"UpdateTenantInput.customDomain":                 ownDomain,
	"WalletLoginInput.address":                       walletAddress,
	"SkipperChatInput.pageUrl":                       browserReport,
	"CreateConversationInput.pageUrl":                browserReport,
	"TestPlaybackAccessInput.origin":                 policyInput,
	"PlaybackPolicyInput.allowedOrigins":             policyInput,
	"TestPlaybackAccessInput.requestUrl":             policyInput,
	"CreatePaymentInput.returnUrl":                   browserReturn,
	"CreateCardTopupInput.successUrl":                browserReturn,
	"CreateCardTopupInput.cancelUrl":                 browserReturn,
	"Mutation.createStripeCheckout(successUrl)":      browserReturn,
	"Mutation.createStripeCheckout(cancelUrl)":       browserReturn,
	"Mutation.createStripeBillingPortal(returnUrl)":  browserReturn,
	"Mutation.createMollieFirstPayment(redirectUrl)": browserReturn,
	"Mutation.startCardVerification(successUrl)":     browserReturn,
	"Mutation.startCardVerification(cancelUrl)":      browserReturn,
	"Query.orchestratorsConnection(orchAddr)":        walletAddress,
	"Query.orchestrator(orchAddr)":                   walletAddress,
	"Query.orchestratorInstances(orchAddr)":          walletAddress,
	"Query.orchestratorVantages(orchAddr)":           walletAddress,
	"Query.orchestratorPerformanceSeries(orchAddr)":  walletAddress,
}

// protoAddressFields registers the same for the requests of the services the
// gateway calls for a customer.
var protoAddressFields = map[string]addressUse{
	"shared.ImportVodAssetRequest.source_url":      dialled(customeraddress.VideoImport),
	"commodore.PullSourceInput.source_uri":         dialled(customeraddress.PullSource),
	"commodore.CreatePushTargetRequest.target_uri": dialled(customeraddress.PushTarget),
	"commodore.UpdatePushTargetRequest.target_uri": dialled(customeraddress.PushTarget),
	"commodore.PlaybackWebhookPolicy.url":          dialled(customeraddress.PlaybackWebhook),
	"bosun.CreateWebhookEndpointRequest.url":       dialled(customeraddress.EventWebhook),
	"bosun.UpdateWebhookEndpointRequest.url":       dialled(customeraddress.EventWebhook),

	"commodore.CompleteAuthorizationRequest.redirect_uri":     notDialled("a loopback address the customer's browser is sent to after a CLI sign-in"),
	"commodore.ExchangeAuthorizationCodeRequest.redirect_uri": notDialled("compared with the redirect of the sign-in it completes"),
	"commodore.SetPlaybackPolicyRequest.allowed_origins":      policyInput,
	"foghorn_control.TestPlaybackAccessRequest.request_url":   policyInput,
	"foghorn_control.TestPlaybackAccessRequest.origin":        policyInput,
	"shared.ViewerEndpointRequest.viewer_origin":              policyInput,
	"commodore.WalletLoginRequest.wallet_address":             walletAddress,
	"commodore.GetOrCreateWalletUserRequest.wallet_address":   walletAddress,
	"commodore.IssueWalletChallengeRequest.wallet_address":    walletAddress,
	"commodore.LinkWalletRequest.wallet_address":              walletAddress,

	"commodore.AdminBlockTenantIdentifiersRequest.publisher_addresses": operatorInput,

	"purser.PaymentRequest.return_url":                    browserReturn,
	"purser.CreateClusterSubscriptionRequest.success_url": browserReturn,
	"purser.CreateClusterSubscriptionRequest.cancel_url":  browserReturn,
	"purser.CreateCardTopupRequest.success_url":           browserReturn,
	"purser.CreateCardTopupRequest.cancel_url":            browserReturn,
	"purser.StartCardVerificationRequest.success_url":     browserReturn,
	"purser.StartCardVerificationRequest.cancel_url":      browserReturn,
	"purser.CreateStripeCheckoutRequest.success_url":      browserReturn,
	"purser.CreateStripeCheckoutRequest.cancel_url":       browserReturn,
	"purser.CreateBillingPortalRequest.return_url":        browserReturn,
	"purser.CreateMollieFirstPaymentRequest.redirect_url": browserReturn,
	"purser.CreateMollieFirstPaymentRequest.webhook_url":  notDialled("a platform receiver the payment provider calls; the public schema has no such input"),

	"quartermaster.CreateTenantRequest.custom_domain": ownDomain,
	"quartermaster.UpdateTenantRequest.custom_domain": ownDomain,
	"quartermaster.ResolveTenantRequest.domain":       ownDomain,
	"quartermaster.CreateTenantRequest.logo_url":      tenantBranding,
	"quartermaster.UpdateTenantRequest.logo_url":      tenantBranding,
	"navigator.EnsureCustomDomainRequest.domain":      ownDomain,
	"navigator.RemoveCustomDomainRequest.domain":      ownDomain,
	"navigator.GetCustomDomainStatusRequest.domain":   ownDomain,

	"navigator.SyncDNSRequest.root_domain":                           operatorInput,
	"navigator.IssueCertificateRequest.domain":                       operatorInput,
	"quartermaster.CreateClusterRequest.base_url":                    operatorInput,
	"quartermaster.CreateClusterRequest.database_url":                operatorInput,
	"quartermaster.CreateClusterRequest.periscope_url":               operatorInput,
	"quartermaster.UpdateClusterRequest.base_url":                    operatorInput,
	"quartermaster.UpdateClusterRequest.database_url":                operatorInput,
	"quartermaster.UpdateClusterRequest.periscope_url":               operatorInput,
	"quartermaster.SetNodeEnrollmentOriginRequest.enrollment_origin": operatorInput,
	"quartermaster.BootstrapEdgeNodeRequest.hostname":                operatorInput,
	"quartermaster.BootstrapInfrastructureNodeRequest.hostname":      operatorInput,
	"quartermaster.BootstrapServiceRequest.base_url":                 operatorInput,
	"quartermaster.BootstrapServiceRequest.health_endpoint":          operatorInput,
	"quartermaster.BootstrapServiceRequest.advertise_host":           operatorInput,
	"quartermaster.BootstrapServiceRequest.host":                     operatorInput,
	"quartermaster.TLSBundle.domains":                                operatorInput,
	"quartermaster.IngressSite.domains":                              operatorInput,

	"periscope.ListOrchestratorsRequest.orch_addr":                walletAddress,
	"periscope.GetOrchestratorRequest.orch_addr":                  walletAddress,
	"periscope.ListOrchestratorInstancesRequest.orch_addr":        walletAddress,
	"periscope.ListOrchestratorVantagesRequest.orch_addr":         walletAddress,
	"periscope.GetOrchestratorPerformanceSeriesRequest.orch_addr": walletAddress,

	"skipper.SkipperChatRequest.page_url": browserReport,
}

// goAddressFields registers the same for the inputs of the MCP tools ("mcp.")
// and for the bodies of REST requests (the handler's package).
var goAddressFields = map[string]addressUse{
	"mcp.ImportVodAssetInput.url":            dialled(customeraddress.VideoImport),
	"mcp.PullSourceToolInput.source_uri":     dialled(customeraddress.PullSource),
	"mcp.CreatePushTargetInput.target_uri":   dialled(customeraddress.PushTarget),
	"mcp.UpdatePushTargetInput.target_uri":   dialled(customeraddress.PushTarget),
	"mcp.SetPlaybackPolicyInput.webhook_url": dialled(customeraddress.PlaybackWebhook),
	"mcp.CreateWebhookEndpointToolInput.url": dialled(customeraddress.EventWebhook),
	"mcp.UpdateWebhookEndpointToolInput.url": dialled(customeraddress.EventWebhook),

	"mcp.ImportVodAssetInput.filename":            fileName,
	"mcp.SetPlaybackPolicyInput.webhook_secret":   notDialled("the key that signs webhook calls"),
	"mcp.SetPlaybackPolicyInput.webhook_context":  notDialled("sent to the webhook as it is"),
	"mcp.SetPlaybackPolicyInput.allowed_origins":  policyInput,
	"mcp.TestPlaybackAccessInput.origin":          policyInput,
	"mcp.TestPlaybackAccessInput.request_url":     policyInput,
	"mcp.PayInvoiceInput.return_url":              browserReturn,
	"mcp.StartPostpaidSetupInput.return_url":      browserReturn,
	"mcp.StartPostpaidSetupInput.success_url":     browserReturn,
	"mcp.StartPostpaidSetupInput.cancel_url":      browserReturn,
	"mcp.LinkWalletInput.address":                 walletAddress,
	"mcp.RequestWalletChallengeInput.address":     walletAddress,
	"mcp.UpdateBillingDetailsInput.address_line1": postalAddress,
	"mcp.UpdateBillingDetailsInput.address_line2": postalAddress,

	"chat.ChatRequest.pageUrl":                   browserReport,
	"handlers.bootResourceBody.url":              notDialled("a player's report of what it loaded, stored as telemetry"),
	"handlers.WalletChallenge.address":           walletAddress,
	"handlers.WalletLogin.address":               walletAddress,
	"handlers.OAuthToken.redirect_uri":           notDialled("compared with the redirect of the sign-in it completes"),
	"handlers.authorizationInput.redirect_uri":   notDialled("a loopback address the customer's browser is sent to after a CLI sign-in"),
	"handlers.livepeerAuthRequest.url":           notDialled("a transcoding gateway reports the URL it was asked for; only its path is read"),
	"handlers.infraBootstrapRequest.hostname":    operatorInput,
	"handlers.AddPrometheusNode.base_url":        operatorInput,
	"handlers.AddPrometheusNode.edge_public_url": operatorInput,
	"knowledge.crawlRequest.sitemap_url":         notDialled("an operator's request to Skipper, whose crawler has its own address check"),
	"knowledge.pageRequest.url":                  notDialled("names an operator's uploaded page; the text comes with the request"),
}

// customerServicePackages are the proto packages of the services the gateway
// calls for a customer. Other services get an address from one of these.
var customerServicePackages = []string{"bosun", "commodore", "deckhand", "navigator", "periscope", "purser", "quartermaster", "signalman", "skipper"}

var (
	addressWord   = regexp.MustCompile(`(^|_)(urls?|uris?|hosts?|hostnames?|addr|addrs|address|addresses|domains?|endpoints?|origins?|webhooks?|callbacks?|links?|href|servers?|proxy|destinations?|websites?)(_|$)`)
	idOrRegion    = regexp.MustCompile(`_(id|ids|region)$`)
	camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)

	addressText = regexp.MustCompile(`(?i)\b(https?|rtmps?|srt|rtsp|rist|dtsc|wss?)://|\b(url|uri|host ?name)s?\b`)
)

// takesAddress reports whether a text field's name or description says that it
// holds an address.
func takesAddress(name, description string) bool {
	return namesAddress(name) || (addressText.MatchString(description) && !idOrRegion.MatchString(name))
}

// namesAddress reports whether a text field's name says it holds an address.
func namesAddress(name string) bool {
	name = strings.ToLower(camelBoundary.ReplaceAllString(name, "${1}_${2}"))
	return addressWord.MatchString(name) && !idOrRegion.MatchString(name)
}

func graphqlAddressInputs(t *testing.T, source string) []string {
	t.Helper()
	schema, err := gqlparser.LoadSchema(&gqlast.Source{Name: "schema.graphql", Input: source})
	if err != nil {
		t.Fatal(err)
	}
	isText := func(kind *gqlast.Type) bool {
		definition := schema.Types[kind.Name()]
		return definition != nil && definition.Kind == gqlast.Scalar && !slices.Contains([]string{"ID", "Boolean", "Int", "Float"}, definition.Name)
	}
	var found []string
	for _, definition := range schema.Types {
		if definition.BuiltIn {
			continue
		}
		for _, field := range definition.Fields {
			if definition.Kind == gqlast.InputObject && isText(field.Type) && takesAddress(field.Name, field.Description) {
				found = append(found, definition.Name+"."+field.Name)
			}
			for _, argument := range field.Arguments {
				if isText(argument.Type) && takesAddress(argument.Name, argument.Description) {
					found = append(found, definition.Name+"."+field.Name+"("+argument.Name+")")
				}
			}
		}
	}
	return found
}

func protoAddressInputs(files []protoreflect.FileDescriptor) []string {
	found := map[string]bool{}
	seen := map[protoreflect.FullName]bool{}
	var walk func(protoreflect.MessageDescriptor)
	walk = func(message protoreflect.MessageDescriptor) {
		if seen[message.FullName()] {
			return
		}
		seen[message.FullName()] = true
		for i := range message.Fields().Len() {
			field := message.Fields().Get(i)
			if field.Kind() == protoreflect.StringKind && namesAddress(string(field.Name())) {
				found[string(field.FullName())] = true
			}
			if nested := field.Message(); nested != nil {
				walk(nested)
			}
		}
	}
	for _, file := range files {
		for i := range file.Services().Len() {
			methods := file.Services().Get(i).Methods()
			for j := range methods.Len() {
				walk(methods.Get(j).Input())
			}
		}
	}
	return slices.Collect(maps.Keys(found))
}

// unregistered returns the found fields without an entry, and the entries
// without a field.
func unregistered(found []string, registry map[string]addressUse) (missing, stale []string) {
	for _, field := range found {
		if _, ok := registry[field]; !ok {
			missing = append(missing, field)
		}
	}
	for field := range registry {
		if !slices.Contains(found, field) {
			stale = append(stale, field)
		}
	}
	slices.Sort(missing)
	slices.Sort(stale)
	return missing, stale
}

// A new URL-like input of the public API fails here until it is registered
// with the kind of address it is, or with what else the platform does with it.
func TestCustomerAddressInventory(t *testing.T) {
	schema, err := os.ReadFile("../../../pkg/graphql/schema.graphql")
	if err != nil {
		t.Fatal(err)
	}
	var files []protoreflect.FileDescriptor
	packages := map[string]bool{}
	protoregistry.GlobalFiles.RangeFiles(func(file protoreflect.FileDescriptor) bool {
		if name := string(file.Package()); slices.Contains(customerServicePackages, name) && file.Services().Len() > 0 {
			files = append(files, file)
			packages[name] = true
		}
		return true
	})
	if len(packages) != len(customerServicePackages) {
		t.Fatalf("services found in %v, want all of %v", slices.Sorted(maps.Keys(packages)), customerServicePackages)
	}
	for surface, check := range map[string]struct {
		found    []string
		registry map[string]addressUse
	}{
		"schema.graphql": {graphqlAddressInputs(t, string(schema)), graphqlAddressFields},
		"proto":          {protoAddressInputs(files), protoAddressFields},
		"Go inputs":      {goAddressInputs(t), goAddressFields},
	} {
		missing, stale := unregistered(check.found, check.registry)
		for _, field := range missing {
			t.Errorf("%s: %s takes an address but is not registered; register its customeraddress.Kind and admit it by that kind's rule in the service that stores it, or say why no service connects to it", surface, field)
		}
		for _, field := range stale {
			t.Errorf("%s: %s is registered but does not exist", surface, field)
		}
		kinds := map[customeraddress.Kind]bool{}
		for field, use := range check.registry {
			if (use.kind == "") == (use.notDialled == "") {
				t.Errorf("%s: %s needs a kind or a reason why it is not dialled", surface, field)
			}
			kinds[use.kind] = true
		}
		for _, kind := range []customeraddress.Kind{customeraddress.VideoImport, customeraddress.PullSource, customeraddress.PushTarget, customeraddress.PlaybackWebhook, customeraddress.EventWebhook} {
			if !kinds[kind] {
				t.Errorf("%s: no field is registered as %s", surface, kind)
			}
		}
	}
}

// The inventory finds an address in an input object, an argument and a nested
// request message, and leaves other fields alone.
func TestCustomerAddressInventoryFindsNewFields(t *testing.T) {
	found := graphqlAddressInputs(t, `
		type Query { probe(targetHost: String!, endpointId: ID, limit: Int): String }
		input ThumbnailInput { sourceUrls: [String!]!, title: String, webhook: Boolean, "An rtmp:// location." feed: String }
	`)
	missing, _ := unregistered(found, graphqlAddressFields)
	if want := []string{"Query.probe(targetHost)", "ThumbnailInput.feed", "ThumbnailInput.sourceUrls"}; !slices.Equal(missing, want) {
		t.Errorf("graphql fields = %v, want %v", missing, want)
	}

	text := func(value string) *string { return &value }
	number := int32(1)
	stringType, messageType := descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
	optional := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
	field := func(name, message string) []*descriptorpb.FieldDescriptorProto {
		out := &descriptorpb.FieldDescriptorProto{Name: text(name), Number: &number, Type: &stringType, Label: &optional}
		if message != "" {
			out.Type, out.TypeName = &messageType, text(message)
		}
		return []*descriptorpb.FieldDescriptorProto{out}
	}
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: text("probe.proto"), Package: text("probe"), Syntax: text("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: text("Request"), Field: field("source", ".probe.Source")},
			{Name: text("Source"), Field: field("callback_url", "")},
			{Name: text("Response"), Field: field("playback_url", "")},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: text("Probe"), Method: []*descriptorpb.MethodDescriptorProto{
			{Name: text("Run"), InputType: text(".probe.Request"), OutputType: text(".probe.Response")},
		}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	missing, _ = unregistered(protoAddressInputs([]protoreflect.FileDescriptor{file}), protoAddressFields)
	if want := []string{"probe.Source.callback_url"}; !slices.Equal(missing, want) {
		t.Errorf("proto fields = %v, want %v", missing, want)
	}
}
