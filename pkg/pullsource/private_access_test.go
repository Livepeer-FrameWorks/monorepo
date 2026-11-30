package pullsource

import (
	"fmt"
	"testing"
)

func TestPrivateSourceAllowed(t *testing.T) {
	const tenant = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	owners := []struct{ name, id string }{
		{"owner", tenant},
		{"guest", "5eed517e-ba5e-da7a-517e-ba5eda7a0002"},
		{"no owner", ""},
	}
	classes := []string{"tenant_private", "third_party_marketplace", "platform_official", "", "future_class"}
	for _, owner := range owners {
		for _, class := range classes {
			for _, flag := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%q/flag=%v", owner.name, class, flag), func(t *testing.T) {
					want := false
					switch {
					case !flag:
					case owner.name == "owner":
						want = true
					case owner.name == "guest":
						want = class == "tenant_private" || class == "third_party_marketplace"
					}
					if got := PrivateSourceAllowed(tenant, owner.id, class, flag); got != want {
						t.Fatalf("PrivateSourceAllowed = %v, want %v", got, want)
					}
				})
			}
		}
	}
}

func TestPrivateSourceAllowedComparesIdentities(t *testing.T) {
	const tenant = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	if !PrivateSourceAllowed(" 5EED517E-BA5E-DA7A-517E-BA5EDA7A0001\n", tenant, "platform_official", true) {
		t.Fatal("the same tenant in another case and with spaces was not its owner")
	}
	for _, missing := range []string{"", "  "} {
		if PrivateSourceAllowed(missing, tenant, "tenant_private", true) {
			t.Fatalf("missing stream tenant %q was allowed", missing)
		}
		if PrivateSourceAllowed(missing, missing, "tenant_private", true) {
			t.Fatalf("two missing tenants %q matched", missing)
		}
	}
}

func TestClusterAllowsPrivateSources(t *testing.T) {
	cluster := Cluster{ID: "c", OwnerTenantID: "tenant-a", Class: "tenant_private", AllowPrivatePullSources: true}
	if !cluster.AllowsPrivateSources("tenant-a") || !cluster.AllowsPrivateSources("tenant-b") {
		t.Fatal("a flagged private cluster refused its owner or a guest")
	}
	for _, class := range []string{"tenant_private", "third_party_marketplace"} {
		conflict := cluster
		conflict.Class, conflict.PlatformOfficial = class, true
		if conflict.AllowsPrivateSources("tenant-a") || conflict.AllowsPrivateSources("tenant-b") {
			t.Fatalf("a platform-official cluster with class %s was allowed", class)
		}
	}
	got := CapabilitiesFor("tenant-b", []Cluster{cluster, {ID: "platform", OwnerTenantID: "system", Class: "platform_official", PlatformOfficial: true, AllowPrivatePullSources: true}})
	if len(got) != 2 || !got[0].AllowPrivatePullSources || got[1].AllowPrivatePullSources {
		t.Fatalf("capabilities for a guest = %+v", got)
	}
}

func TestClassify_SourcesThatOpenAPort(t *testing.T) {
	for uri, want := range map[string]Class{
		"tsudp://example.com:9000":     ClassPrivate,
		"tsudp://8.8.8.8:9000":         ClassPrivate,
		"tsudp://8.8.8.8:9000/eth0":    ClassPrivate,
		"tsudp://127.0.0.1:9000":       ClassBlocked,
		"tsudp://0.0.0.0:9000":         ClassBlocked,
		"tsudp://:9000":                ClassBlocked,
		"TSUDP://example.com:9000":     ClassPrivate,
		"srt://example.com:9000":       ClassPublic,
		"srt://example.com:9000/?a=b":  ClassPublic,
		"srt://user:pw@example.com:90": ClassPublic,
		"srt://a%40b@example.com:9000": ClassPublic,
		"srt://example.com:9000?streamid=a%20b&latency=200&passphrase=mode%3Dlistener": ClassPublic,
		"srt://example.com:9000?passphrase=100%":                                       ClassPublic,
		"srt://example.com:9000?mode=caller":                                           ClassPublic,
		"srt://example.com:9000?mode=client":                                           ClassPublic,
		"srt://example.com:9000?mode=default":                                          ClassPublic,
		"srt://example.com:9000?mode=caller#mode=listener":                             ClassPublic,
		"srt://example.com:9000?mode=listener":                                         ClassPrivate,
		"srt://8.8.8.8:9000?mode=server":                                               ClassPrivate,
		"srt://127.0.0.1:9000?mode=listener":                                           ClassBlocked,
		"srt://0.0.0.0:9000?mode=listener":                                             ClassBlocked,
		"srt://example.com:9000?m%6Fde=%6cistener":                                     ClassPrivate,
		"srt://example.com:9000?x=1;y&mode=listener":                                   ClassPrivate,
		"srt://example.com:9000?x=%zz&mode=listener":                                   ClassPrivate,
		"srt://example.com:9000/?mode=listener":                                        ClassPrivate,
		"srt://example.com:9000?mode=caller&mode=listener":                             ClassPrivate,
		"srt://example.com:9000?mode=listener&mode=caller":                             ClassPrivate,
		"srt://example.com:9000?mode=rendezvouz":                                       ClassPrivate,
		"srt://example.com:9000?mode=rendezvous":                                       ClassPrivate,
		"srt://example.com:9000?mode":                                                  ClassPrivate,
		"srt://example.com:9000?Mode=Listener":                                         ClassPrivate,
		"srt://example.com:9000?adapter=10.0.0.1":                                      ClassPrivate,
		"srt://example.com:9000?mode=caller&adapter=":                                  ClassPublic,
		"srt://example.com:9000?mod%zz=listener":                                       ClassPrivate,
		"srt://a@:9000@example.com":                                                    ClassPrivate,
		"rist://example.com:8000":                                                      ClassPublic,
		"rist://example.com:8000?buffer=1000&cname=a/@b":                               ClassPublic,
		"rist://@example.com:8000":                                                     ClassPrivate,
		"rist://@8.8.8.8:8000?buffer=1000":                                             ClassPrivate,
		"rist://@127.0.0.1:8000":                                                       ClassBlocked,
		"rist://@0.0.0.0:8000":                                                         ClassBlocked,
		"rist://@:8000":                                                                ClassBlocked,
		"rist://public.example:1/@:5000":                                               ClassBlocked,
		"rist://public.example:1/10.0.0.5:5000":                                        ClassBlocked,
		"rist://public.example:1#/@:5000":                                              ClassBlocked,
		"rist://10.0.0.5:5000@public.example":                                          ClassBlocked,
		"rist://@user@public.example:5000":                                             ClassBlocked,
		"https://example.com/live.m3u8?mode=listener":                                  ClassPublic,
		"rtsp://example.com/live?mode=listener":                                        ClassPublic,
		"dtsc://example.com:4200?mode=listener":                                        ClassPublic,
	} {
		t.Run(uri, func(t *testing.T) {
			got, err := Classify(uri)
			if got != want || (err != nil) != (want == ClassBlocked) {
				t.Fatalf("Classify = %s, %v; want %s", got, err, want)
			}
		})
	}
}
