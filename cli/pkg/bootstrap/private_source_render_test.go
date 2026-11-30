package bootstrap

import (
	"strings"
	"testing"
)

// Render decides private-source use for the tenant that owns each stream, from
// the owner, class and flag the manifest declares for each cluster.
func TestRenderPrivatePullStreamFollowsOwnerClassAndFlag(t *testing.T) {
	system, systemAlias := TenantRefSystem(), TenantRefAlias(SystemTenantAlias)
	acme, other := TenantRefAlias("acme"), TenantRefAlias("other")
	for _, tc := range []struct {
		name           string
		stream, owner  TenantRef
		class          string
		official, flag bool
		want           bool
	}{
		{"system tenant on its platform cluster", system, system, "platform_official", true, true, true},
		{"both system tenant references", systemAlias, system, "platform_official", true, true, true},
		{"system tenant without the flag", system, system, "platform_official", true, false, false},
		{"customer on a platform cluster", acme, system, "platform_official", true, true, false},
		{"owner of a classless cluster", acme, acme, "", false, true, true},
		{"owner without the flag", acme, acme, "tenant_private", false, false, false},
		{"guest on a private cluster", acme, other, "tenant_private", false, true, true},
		{"guest on a marketplace cluster", acme, other, "third_party_marketplace", false, true, true},
		{"guest on a classless cluster", acme, other, "", false, true, false},
		{"platform cluster with a customer class", acme, acme, "tenant_private", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusters := []Cluster{{ID: "edge-1", Type: "edge", OwnerTenant: tc.owner, Class: tc.class,
				IsPlatformOfficial: tc.official, AllowPrivatePullSources: tc.flag}}
			_, err := pullStreamToRendered(PullStream{PlaybackID: "private", OwnerTenant: tc.stream, Title: "Private",
				SourceURI: "rtsp://10.0.0.5/live", SourceLocation: &SourceLocation{Clusters: []string{"edge-1"}}}, nil, clusters, nil)
			if (err == nil) != tc.want {
				t.Fatalf("render error = %v, want allowed=%v", err, tc.want)
			}
			if err != nil && !strings.Contains(err.Error(), "allow_private_pull_sources") {
				t.Fatalf("refusal %q does not name the capability", err)
			}
		})
	}
}
