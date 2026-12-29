package grpc

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/customeraddress"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// unavailableBilling is a Purser that cannot answer.
type unavailableBilling struct{}

func (unavailableBilling) GetTenantBillingStatus(context.Context, string) (*purserpb.GetTenantBillingStatusResponse, error) {
	return nil, status.Error(codes.Unavailable, "purser down")
}

// importAddressServer is a server whose imports resolve every host to a
// public address, with the hosts it looked up.
func importAddressServer(t *testing.T, billing streamAdmissionBilling) (*CommodoreServer, sqlmock.Sqlmock, *[]string) {
	t.Helper()
	s, mock, done := newMockServer(t)
	t.Cleanup(done)
	s.purserClient = startPurserEntitlementFake(t, ladderPurser(t, ladderTier(true)))
	connectImportLadderOwner(t, s)
	s.streamAdmissionBilling = billing
	lookups := &[]string{}
	s.importDestinationPolicy.LookupIP = func(_ context.Context, host string) ([]net.IP, error) {
		*lookups = append(*lookups, host)
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	return s, mock, lookups
}

func importFrom(s *CommodoreServer, source string) error {
	_, err := s.ImportVodAsset(ctxAs("u1", testTenantID, "owner"), &sharedpb.ImportVodAssetRequest{SourceUrl: source, Filename: "v.mp4", TranscodeLadder: "uhd"})
	return err
}

// A refused import writes no row and looks up no name.
func TestImportVodAssetRefusedAddressLeavesNoTrace(t *testing.T) {
	untouched := func(t *testing.T, mock sqlmock.Sqlmock, lookups *[]string) {
		t.Helper()
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		if len(*lookups) != 0 {
			t.Errorf("refused import looked up %v", *lookups)
		}
	}
	t.Run("unverified account", func(t *testing.T) {
		s, mock, lookups := importAddressServer(t, trustBilling{unverified: true})
		wantVerificationRequired(t, importFrom(s, "https://cdn.example/v.mp4"), "import videos from a URL")
		untouched(t, mock, lookups)
	})
	t.Run("trust level unknown", func(t *testing.T) {
		s, mock, lookups := importAddressServer(t, unavailableBilling{})
		wantCode(t, importFrom(s, "https://cdn.example/v.mp4"), codes.Unavailable)
		untouched(t, mock, lookups)
	})
	for name, source := range map[string]string{
		"blocked host":                  "https://pirate-cdn.example/v.mp4",
		"blocked subdomain, other case": "https://VOD.Pirate-CDN.example:8443/v.mp4?sig=1",
		"blocked host, other spelling":  "https://pirate-cdn\u3002example/v.mp4",
	} {
		t.Run(name, func(t *testing.T) {
			s, mock, lookups := importAddressServer(t, trustBilling{})
			expectBlockedValue(mock, "target_host", "pirate-cdn.example")
			wantCode(t, importFrom(s, source), codes.PermissionDenied)
			untouched(t, mock, lookups)
		})
	}
	t.Run("blocklist unreadable", func(t *testing.T) {
		s, mock, lookups := importAddressServer(t, trustBilling{})
		mock.ExpectQuery("ListActiveBlocklistValues").WillReturnError(errors.New("connection refused"))
		wantCode(t, importFrom(s, "https://cdn.example/v.mp4"), codes.Unavailable)
		untouched(t, mock, lookups)
	})
}

// The host is stored in the spelling that was checked, because the edge
// connects to what is stored.
func TestParseVODImportSourceNormalizesHost(t *testing.T) {
	got, err := parseVODImportSource("https://cdn\u3002example/v%20a.mp4?sig=%2F")
	if err != nil || got.String() != "https://cdn.example/v%20a.mp4?sig=%2F" {
		t.Fatalf("source = %v, %v", got, err)
	}
	if _, err := parseVODImportSource("https://cd\u200dn.example/v.mp4"); err == nil || errors.Is(err, hostname.ErrInvalid) {
		t.Fatalf("a host without a valid form = %v, want a refusal that names the problem", err)
	}
}

// The resolver a failed lookup names is for the log, not for the customer.
func TestUnresolvableAddressHidesResolver(t *testing.T) {
	const resolver = "10.0.0.53"
	failures := map[string]error{
		"no such host": &net.DNSError{Err: "no such host", Name: "gone.example", Server: resolver + ":53", IsNotFound: true},
		"no answer":    &net.DNSError{Err: "read udp 10.0.0.9:41000->10.0.0.53:53: i/o timeout", Name: "gone.example", Server: resolver + ":53", IsTimeout: true},
	}
	for name, failure := range failures {
		lookup := func(context.Context, string) ([]net.IP, error) { return nil, failure }
		check := func(t *testing.T, err error, hook *logrustest.Hook) {
			t.Helper()
			wantCode(t, err, codes.InvalidArgument)
			if message := status.Convert(err).Message(); strings.Contains(message, "10.0.0.") || !strings.Contains(message, "the host name could not be resolved") {
				t.Errorf("message = %q", message)
			}
			for _, entry := range hook.AllEntries() {
				if line, lineErr := entry.String(); lineErr == nil && strings.Contains(line, resolver) {
					return
				}
			}
			t.Error("the resolver's answer was not logged")
		}
		t.Run("import/"+name, func(t *testing.T) {
			s, mock, _ := importAddressServer(t, trustBilling{})
			var hook *logrustest.Hook
			s.logger, hook = logrustest.NewNullLogger()
			s.importDestinationPolicy.LookupIP = lookup
			expectBlockedValue(mock, "target_host", "unrelated.example")
			check(t, importFrom(s, "https://gone.example/v.mp4"), hook)
		})
		t.Run("playback webhook/"+name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			var hook *logrustest.Hook
			s.logger, hook = logrustest.NewNullLogger()
			s.webhookDestinationPolicy = restream.DestinationPolicy{LookupIP: lookup}
			expectBlockedValue(mock, "target_host", "unrelated.example")
			_, err := s.SetPlaybackPolicy(ctxAs("u1", testTenantID, "owner"), &commodorepb.SetPlaybackPolicyRequest{
				StreamId: someStreamID, Type: "webhook", Webhook: &commodorepb.PlaybackWebhookPolicy{Url: "https://gone.example/access", SecretPt: "secret"},
			})
			check(t, err, hook)
		})
	}
}

// A new address of a restream target or pull source needs a verified account
// whether or not the request also enables it.
func TestChangedAddressRefusedWhileUnverified(t *testing.T) {
	uri := "rtmp://live.example.com/app/other"
	disabled := false
	for name, enabled := range map[string]*bool{"address alone": nil, "address and disable": &disabled} {
		t.Run("push target/"+name, func(t *testing.T) {
			s, mock, _, done := newPushTargetTestServer(t)
			defer done()
			s.streamAdmissionBilling = trustBilling{unverified: true}
			_, err := s.UpdatePushTarget(ctxAs("u1", testTenantID, "owner"), &commodorepb.UpdatePushTargetRequest{Id: somePushTargetID, TargetUri: &uri, IsEnabled: enabled})
			wantVerificationRequired(t, err, "restream to other platforms")
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
		t.Run("pull source/"+name, func(t *testing.T) {
			s, mock, enc, done := newPushTargetTestServer(t)
			defer done()
			s.pullSourceEncryptor = enc
			s.streamAdmissionBilling = trustBilling{unverified: true}
			stored, err := enc.Encrypt("https://old.example/live/index.m3u8")
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectQuery("ingest_mode, is_recording_enabled").
				WillReturnRows(sqlmock.NewRows([]string{"internal_name", "ingest_mode", "is_recording_enabled"}).AddRow("live+abc", "pull", false))
			mock.ExpectQuery("GetOwnedPullSourceState").
				WillReturnRows(sqlmock.NewRows([]string{"source_uri_enc", "enabled", "allowed_cluster_ids"}).AddRow(stored, false, "{}"))
			_, err = s.UpdateStream(ctxAs("u1", testTenantID, "owner"), &commodorepb.UpdateStreamRequest{
				StreamId: someStreamID, PullSource: &commodorepb.PullSourceInput{SourceUri: "https://new.example/live/index.m3u8", Enabled: enabled},
			})
			wantVerificationRequired(t, err, "use a pull source")
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Playback webhooks are open to unverified accounts.
func TestPlaybackWebhookAdmittedWhileUnverified(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	s.streamAdmissionBilling = trustBilling{unverified: true}
	s.webhookDestinationPolicy = resolvingPolicy("93.184.216.34")
	expectBlockedValue(mock, "target_host", "unrelated.example")
	if _, err := s.admitCustomerAddress(context.Background(), testTenantID, customeraddress.PlaybackWebhook, "https://hooks.example/access"); err != nil {
		t.Fatal(err)
	}
}

// A kind that Commodore stores either needs a verified account or says why it
// does not, and is counted under its own name when the blocklist refuses it.
func TestCustomerAddressRulesAreExplicit(t *testing.T) {
	points := map[string]customeraddress.Kind{}
	for _, kind := range []customeraddress.Kind{customeraddress.VideoImport, customeraddress.PullSource, customeraddress.PushTarget, customeraddress.PlaybackWebhook} {
		rule, ok := customerAddressRules[kind]
		if !ok || rule.parse == nil {
			t.Errorf("%s has no rule", kind)
			continue
		}
		if (rule.verifiedAction == "") == (rule.openToUnverified == "") {
			t.Errorf("%s must name a verified action or a reason to need none, not both", kind)
		}
		if other, taken := points[rule.blocklistPoint]; taken || rule.blocklistPoint == "" {
			t.Errorf("%s has blocklist point %q, also of %q", kind, rule.blocklistPoint, other)
		}
		points[rule.blocklistPoint] = kind
	}
	s, _, done := newMockServer(t)
	defer done()
	if _, err := s.admitCustomerAddress(context.Background(), testTenantID, "unregistered", "https://a.example/"); status.Code(err) != codes.Internal {
		t.Errorf("an address of an unregistered kind = %v, want a refusal", err)
	}
}

// A refused address of any kind leaves one log line that names the tenant, the
// kind and the host, and never the rest of the address, which can carry a
// stream key.
func TestRefusedCustomerAddressIsLogged(t *testing.T) {
	for name, tc := range map[string]struct {
		kind          customeraddress.Kind
		address, host string
		unverified    bool
	}{
		"import from a private address":  {kind: customeraddress.VideoImport, address: "https://10.0.0.8/s3cret.mp4", host: "10.0.0.8"},
		"import by an unverified tenant": {kind: customeraddress.VideoImport, address: "https://cdn.example/s3cret.mp4", host: "cdn.example", unverified: true},
		"push to a private address":      {kind: customeraddress.PushTarget, address: "rtmp://10.0.0.8/live/s3cret", host: "10.0.0.8"},
		"pull by an unverified tenant":   {kind: customeraddress.PullSource, address: "rtsp://cam.example/s3cret", host: "cam.example", unverified: true},
		"webhook on the metadata host":   {kind: customeraddress.PlaybackWebhook, address: "https://169.254.169.254/s3cret", host: "169.254.169.254"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := importAddressServer(t, trustBilling{unverified: tc.unverified})
			logger, logs := logrustest.NewNullLogger()
			s.logger = logger
			if _, err := s.admitCustomerAddress(ctxAs("u1", testTenantID, "owner"), testTenantID, tc.kind, tc.address); err == nil {
				t.Fatal("address admitted, want a refusal")
			}
			found := 0
			for _, entry := range logs.AllEntries() {
				line, err := entry.String()
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(line, "s3cret") {
					t.Errorf("log carries the address: %s", line)
				}
				if entry.Message == "Refused a customer-supplied address" && entry.Data["tenant_id"] == testTenantID &&
					entry.Data["kind"] == tc.kind && entry.Data["host"] == tc.host && entry.Data["code"] != nil {
					found++
				}
			}
			if found != 1 {
				t.Errorf("found %d refusal lines, want 1", found)
			}
		})
	}
}
