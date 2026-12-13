package grpc

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"

	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

func verificationSecretServer(t *testing.T) (*CommodoreServer, sqlmock.Sqlmock, fieldcrypt.FieldCipher, fieldcrypt.FieldCipher) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	pushKeys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "push-target-uri")
	if err != nil {
		t.Fatal(err)
	}
	pullKeys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "pull-source-uri")
	if err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{
		db: db, fieldEncryptor: pushKeys, pullSourceEncryptor: pullKeys,
		mediaAuthorityRecipients: sharedauthority.SealRecipientSet{"cell-1": {}},
	}
	return s, mock, pushKeys, pullKeys
}

func expectPushTargetRow(t *testing.T, mock sqlmock.Sqlmock, pushKeys fieldcrypt.FieldCipher) {
	t.Helper()
	encrypted, err := pushKeys.Encrypt("rtmp://a.rtmp.youtube.com/live2/secret-stream-key")
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("FROM commodore.push_targets").WithArgs("stream-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "platform", "name", "target_uri", "video_choice"}).
			AddRow("target-1", "youtube", "YouTube", encrypted, "source"))
}

// The signed live-stream secret of an unverified account carries no push
// target: a cell that does not read the trust level cannot restream it, and
// the restream credentials leave Commodore only once the account is verified.
func TestCompileLiveStreamSecretWithholdsPushTargetsWhileUnverified(t *testing.T) {
	s, mock, _, _ := verificationSecretServer(t)
	secret, err := s.compileLiveStreamSecret(context.Background(), "live:stream-1", "stream-1", "tenant-1", "push", true)
	if err != nil {
		t.Fatal(err)
	}
	if secret == nil || secret.GetAuthorityId() != "live:stream-1" || len(secret.GetPushTargets()) != 0 {
		t.Fatalf("unverified secret = %+v, want an authenticated empty target set", secret)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An unverified account's pull source is withheld the same way: the cell
// reads it as disabled and never learns the source address.
func TestCompileLiveStreamSecretWithholdsPullSourceWhileUnverified(t *testing.T) {
	s, mock, _, pullKeys := verificationSecretServer(t)
	encrypted, err := pullKeys.Encrypt("rtsp://admin:hunter2@camera.example.com:554/live")
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("FROM commodore.stream_pull_sources").WithArgs("stream-1").
		WillReturnRows(sqlmock.NewRows([]string{"source_uri_enc", "enabled", "allowed_cluster_ids"}).AddRow(encrypted, true, "{cluster-a}"))
	secret, err := s.compileLiveStreamSecret(context.Background(), "live:stream-1", "stream-1", "tenant-1", "pull", true)
	if err != nil {
		t.Fatal(err)
	}
	if secret.GetSourceEnabled() || secret.GetSourceUri() != "" || len(secret.GetPushTargets()) != 0 {
		t.Fatalf("unverified pull secret = %+v, want the source withheld", secret)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Verifying the account changes the live-stream secret, so the media-object
// recompile that the tenant authority change fans out publishes a new object
// version, and the cell's apply of it re-arms the live publisher's restreams.
func TestVerificationChangesLiveStreamSecret(t *testing.T) {
	s, mock, pushKeys, _ := verificationSecretServer(t)
	expectPushTargetRow(t, mock, pushKeys)
	unverified, err := s.compileLiveStreamSecret(context.Background(), "live:stream-1", "stream-1", "tenant-1", "push", true)
	if err != nil {
		t.Fatal(err)
	}
	expectPushTargetRow(t, mock, pushKeys)
	verified, err := s.compileLiveStreamSecret(context.Background(), "live:stream-1", "stream-1", "tenant-1", "push", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(verified.GetPushTargets()) != 1 || verified.GetPushTargets()[0].GetTargetUri() != "rtmp://a.rtmp.youtube.com/live2/secret-stream-key" {
		t.Fatalf("verified secret = %+v, want its push target", verified)
	}
	if proto.Equal(unverified, verified) {
		t.Fatal("verification left the live-stream secret unchanged; the object would not be republished and restreams stay held")
	}
}

// downBilling is a Purser that cannot answer.
type downBilling struct{}

func (downBilling) GetTenantBillingStatus(context.Context, string) (*purserpb.GetTenantBillingStatusResponse, error) {
	return nil, errors.New("purser unavailable")
}

// With Purser unreachable, a running stream's restream targets and pull source
// follow the trust level of the tenant's current signed media authority, and
// stay off when the tenant never had one.
func TestTenantAccountUnverifiedWithoutPurserUsesSignedAuthority(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authority *mediaauthoritypb.TenantAuthority
		want      bool
	}{
		{"no signed authority", nil, true},
		{"signed verified", &mediaauthoritypb.TenantAuthority{TenantId: "tenant-1"}, false},
		{"signed unverified", &mediaauthoritypb.TenantAuthority{TenantId: "tenant-1", AccountUnverified: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			query := mock.ExpectQuery("FROM commodore.media_authority_current").WithArgs("tenant", "tenant-1")
			if tc.authority == nil {
				query.WillReturnError(sql.ErrNoRows)
			} else {
				payload, marshalErr := proto.Marshal(tc.authority)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				query.WillReturnRows(sqlmock.NewRows([]string{"payload", "valid_until"}).AddRow(payload, time.Now().Add(time.Hour)))
			}
			s := &CommodoreServer{db: db, streamAdmissionBilling: downBilling{}, logger: logrus.New()}
			if got := s.tenantAccountUnverified(context.Background(), "tenant-1"); got != tc.want {
				t.Fatalf("tenantAccountUnverified = %v, want %v", got, tc.want)
			}
		})
	}
}

// The tenant authority's trust level is part of what its media objects derive
// from, so a verification change fans out to every object of the tenant.
func TestTenantDependentsDigestCoversVerification(t *testing.T) {
	unverified := &mediaauthoritypb.TenantAuthority{TenantId: "tenant-1", AccountUnverified: true}
	verified := &mediaauthoritypb.TenantAuthority{TenantId: "tenant-1"}
	before, err := sharedauthority.TenantDependentsDigest(unverified)
	if err != nil {
		t.Fatal(err)
	}
	after, err := sharedauthority.TenantDependentsDigest(verified)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) == string(after) {
		t.Fatal("verification does not change the tenant dependents digest; media objects would not be recompiled")
	}
}
