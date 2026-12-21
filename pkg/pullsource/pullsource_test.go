package pullsource

import "testing"

func TestClassify_Public(t *testing.T) {
	publicURIs := []string{
		"https://ntv1.akamaized.net/hls/live/2014075/NASA-NTV1-HLS/master.m3u8",
		"rtsp://example.com/live",
		"srt://example.com:9000",
		"rist://example.com:8000",
		"dtsc://origin.example.com:4200",
		"https://example.com/live/stream.ts",
		"https://example.com/live/stream.webm",
		"https://1.2.3.4/live.m3u8",
		"https://[2606:4700::1]/live.m3u8",
		"https://[64:ff9b::102:304]/live.m3u8", // NAT64 of 1.2.3.4
		"https://123.example.com/live.m3u8",
		"https://cdn1/live.m3u8",
		"dtsc://origin.example.com:4200?token=customer",
	}
	for _, uri := range publicURIs {
		t.Run(uri, func(t *testing.T) {
			class, err := Classify(uri)
			if err != nil {
				t.Fatalf("Classify: %v", err)
			}
			if class != ClassPublic {
				t.Fatalf("class = %s, want public", class)
			}
		})
	}
}

func TestClassify_Private(t *testing.T) {
	// Operator/self-host territory: cluster opt-in required to run the pull.
	privateURIs := []string{
		"tsudp://10.0.0.5:9000",        // RFC1918 unicast
		"tsudp://239.1.2.3:9000",       // global multicast (tsudp-only)
		"tsudp://example.com:9000",     // opens a port on the edge
		"https://10.0.0.1/live.m3u8",   // private HTTPS HLS
		"rtsp://192.168.1.1/live",      // private RTSP
		"https://172.20.0.1/live.m3u8", // RFC1918
		"srt://fc00::1:9000",           // ULA
		"https://100.64.0.1/live.m3u8", // shared address space, also used by meshes
		"https://198.18.0.1/live.m3u8", // benchmarking
		"https://192.0.2.1/live.m3u8",  // documentation
		"https://[::ffff:10.0.0.1]/live.m3u8",
		"https://[64:ff9b::a00:1]/live.m3u8", // NAT64 of 10.0.0.1
		"https://[2002:a00:1::]/live.m3u8",   // 6to4 of 10.0.0.1
		"https://[2001:db8::1]/live.m3u8",    // documentation
		"https://[fec0::1]/live.m3u8",        // site-local
		"https://[4000::1]/live.m3u8",        // outside the public unicast range
	}
	for _, uri := range privateURIs {
		t.Run(uri, func(t *testing.T) {
			class, err := Classify(uri)
			if err != nil {
				t.Fatalf("Classify private URI: %v", err)
			}
			if class != ClassPrivate {
				t.Fatalf("class = %s, want private", class)
			}
		})
	}
}

// .home.arpa names live on a home network, so they need a cluster that takes
// private sources.
func TestClassifyHomeNetworkName(t *testing.T) {
	for _, raw := range []string{"rtsp://camera.home.arpa/live", "https://camera.HOME.ARPA./live.m3u8"} {
		if class, err := Classify(raw); err != nil || class != ClassPrivate {
			t.Errorf("Classify(%q) = %s, %v; want private", raw, class, err)
		}
	}
}

// Only the operator domain itself is internal, not every name ending in the
// same letters.
func TestClassifyOtherDomainEndingLikeTheOperatorDomain(t *testing.T) {
	class, err := Classify("https://otherframeworks.network/live.m3u8")
	if err != nil || class != ClassPublic {
		t.Fatalf("Classify = %s, %v; want public", class, err)
	}
}

func TestClassify_Blocked(t *testing.T) {
	cases := []struct {
		uri     string
		because string
	}{
		{"https://example.com/live", "unsupported suffix"},
		{"ftp://example.com/live.m3u8", "unsupported scheme"},
		{"http://127.0.0.1$source/x.ts", "variable after a loopback address"},
		{"http://169.254.169.254${source}/x.ts", "variable after a metadata address"},
		{"rist://10.0.0.5$source:8000", "variable after a private address"},
		{"http://10.0.0.$wday/x.ts", "variable as part of an address"},
		{"rtsp://localhost$source/x", "variable after localhost"},
		{"srt://$source:9000", "variable as the host"},
		{"srt://example.com:9000?mo$sourcede=listener", "variable inside a parameter name"},
		{"dtsc://example.com/x?token=fw$sourcesrc.abc", "variable inside a reserved token"},
		{"https://example.com/$custom/live.m3u8", "variable in the path"},
		{"rtsp://user:pa$$word@example.com/live", "dollar sign in a password"},
		{"https://localhost/live.m3u8", "mDNS"},
		{"https://127.0.0.1/live.m3u8", "loopback"},
		{"https://169.254.169.254/latest/meta-data/live.m3u8", "cloud metadata"},
		{"https://something.frameworks.network/live.m3u8", "operator-internal"},
		{"https://something.internal/live.m3u8", "operator-internal"},
		{"https://frameworks.network./live.m3u8", "operator-internal, fully qualified"},
		{"https://db.internal./live.m3u8", "operator-internal, fully qualified"},
		{"https://[::ffff:0:127.0.0.1]/live.m3u8", "IPv4-translated loopback"},
		{"tsudp://127.0.0.1:9000", "loopback on tsudp"},
		{"tsudp://224.0.0.1:9000", "link-local multicast"},
		{"https://224.0.0.1/live.m3u8", "multicast on non-tsudp"},
		{"rist://localhost:8000", "mDNS"},
		{"https://2130706433/live.m3u8", "loopback as one number"},
		{"https://0x7f000001/live.m3u8", "loopback as one hexadecimal number"},
		{"https://127.1/live.m3u8", "shortened loopback"},
		{"https://0177.0.0.1/live.m3u8", "octal loopback"},
		{"https://127.0.0.0x1/live.m3u8", "hexadecimal last part"},
		{"https://0.0.0.1/live.m3u8", "this network"},
		{"https://240.0.0.1/live.m3u8", "reserved"},
		{"https://255.255.255.255/live.m3u8", "broadcast"},
		{"https://100.100.100.200/live.m3u8", "cloud metadata in shared address space"},
		{"https://[fd00:ec2::254]/live.m3u8", "cloud metadata in a unique local address"},
		{"https://[::ffff:127.0.0.1]/live.m3u8", "IPv4-mapped loopback"},
		{"https://[::127.0.0.1]/live.m3u8", "IPv4-compatible loopback"},
		{"https://[64:ff9b::7f00:1]/live.m3u8", "NAT64 loopback"},
		{"https://[64:ff9b::a9fe:a9fe]/live.m3u8", "NAT64 cloud metadata"},
		{"https://[2002:7f00:1::]/live.m3u8", "6to4 loopback"},
		{"https://[fe80::1%25eth0]/live.m3u8", "link-local with a zone"},
		{"tsudp://[ff01::1]:9000", "interface-local multicast"},
		{"dtsc://origin.example.com:4200?token=fwsrc.a.b", "platform relay credential"},
		{"dtsc://origin.example.com:4200?a=1&token=%66wsrc.a.b", "encoded platform relay credential"},
		{"dtsc://origin.example.com:4200?a=%zz;token=fwsrc%2ea.b", "platform relay credential after an invalid escape"},
		{"dtsc://origin.example.com:4200/live#?token=fwsrc.a.b", "platform relay credential after a fragment"},
	}
	for _, tc := range cases {
		t.Run(tc.uri, func(t *testing.T) {
			class, err := Classify(tc.uri)
			if class != ClassBlocked {
				t.Fatalf("expected blocked (%s), got %s", tc.because, class)
			}
			if err == nil {
				t.Fatal("blocked class must return non-nil error")
			}
		})
	}
}

func TestEligiblePullClusters(t *testing.T) {
	clusters := []ClusterCapability{
		{ID: "demo-media", AllowPrivatePullSources: false},
		{ID: "peer-media", AllowPrivatePullSources: false},
		{ID: "selfhost-edge", AllowPrivatePullSources: true},
	}

	t.Run("public allows every cluster", func(t *testing.T) {
		got := EligiblePullClusters(ClassPublic, clusters)
		if len(got) != 3 {
			t.Fatalf("got %d eligible clusters, want 3", len(got))
		}
	})

	t.Run("private restricts to opted-in clusters", func(t *testing.T) {
		got := EligiblePullClusters(ClassPrivate, clusters)
		if len(got) != 1 || got[0].ID != "selfhost-edge" {
			t.Fatalf("private eligibility = %+v, want [selfhost-edge]", got)
		}
	})

	t.Run("blocked yields empty set", func(t *testing.T) {
		got := EligiblePullClusters(ClassBlocked, clusters)
		if len(got) != 0 {
			t.Fatalf("blocked eligibility = %+v, want empty", got)
		}
	})

	t.Run("private + zero opted-in clusters = empty (caller rejects)", func(t *testing.T) {
		platformOnly := []ClusterCapability{
			{ID: "demo-media", AllowPrivatePullSources: false},
			{ID: "peer-media", AllowPrivatePullSources: false},
		}
		got := EligiblePullClusters(ClassPrivate, platformOnly)
		if len(got) != 0 {
			t.Fatalf("private + no opted-in = %+v, want empty", got)
		}
	})
}

func TestFilterPlacementClusters(t *testing.T) {
	candidates := []ClusterCapability{
		{ID: "demo-media", AllowPrivatePullSources: false},
		{ID: "peer-media", AllowPrivatePullSources: false},
		{ID: "selfhost-edge", AllowPrivatePullSources: true},
	}

	t.Run("public + empty allowed passes every candidate", func(t *testing.T) {
		eligible, rejects := FilterPlacementClusters(ClassPublic, nil, candidates)
		if len(eligible) != 3 || len(rejects) != 0 {
			t.Fatalf("got eligible=%d rejects=%d", len(eligible), len(rejects))
		}
	})

	t.Run("public + pin intersects", func(t *testing.T) {
		eligible, rejects := FilterPlacementClusters(ClassPublic, []string{"peer-media"}, candidates)
		if len(rejects) != 0 || len(eligible) != 1 || eligible[0].ID != "peer-media" {
			t.Fatalf("got eligible=%+v rejects=%+v", eligible, rejects)
		}
	})

	t.Run("public + unknown id rejected", func(t *testing.T) {
		_, rejects := FilterPlacementClusters(ClassPublic, []string{"ghost-cluster"}, candidates)
		if len(rejects) != 1 || rejects[0].Reason != PlacementRejectUnknownCluster || rejects[0].ClusterID != "ghost-cluster" {
			t.Fatalf("got rejects=%+v", rejects)
		}
	})

	t.Run("private + empty allowed rejects with empty_for_private", func(t *testing.T) {
		eligible, rejects := FilterPlacementClusters(ClassPrivate, nil, candidates)
		if len(eligible) != 0 || len(rejects) != 1 || rejects[0].Reason != PlacementRejectEmptyForPrivate {
			t.Fatalf("got eligible=%+v rejects=%+v", eligible, rejects)
		}
	})

	t.Run("private + opted-in cluster passes", func(t *testing.T) {
		eligible, rejects := FilterPlacementClusters(ClassPrivate, []string{"selfhost-edge"}, candidates)
		if len(rejects) != 0 || len(eligible) != 1 || eligible[0].ID != "selfhost-edge" {
			t.Fatalf("got eligible=%+v rejects=%+v", eligible, rejects)
		}
	})

	t.Run("private + non-opted cluster rejected for missing capability", func(t *testing.T) {
		_, rejects := FilterPlacementClusters(ClassPrivate, []string{"demo-media"}, candidates)
		if len(rejects) != 1 || rejects[0].Reason != PlacementRejectMissingPrivateCapability || rejects[0].ClusterID != "demo-media" {
			t.Fatalf("got rejects=%+v", rejects)
		}
	})

	t.Run("private + unknown id rejected as unknown", func(t *testing.T) {
		_, rejects := FilterPlacementClusters(ClassPrivate, []string{"ghost"}, candidates)
		if len(rejects) != 1 || rejects[0].Reason != PlacementRejectUnknownCluster {
			t.Fatalf("got rejects=%+v", rejects)
		}
	})

	t.Run("duplicates collapse", func(t *testing.T) {
		eligible, rejects := FilterPlacementClusters(ClassPublic, []string{"peer-media", "peer-media", ""}, candidates)
		if len(rejects) != 0 || len(eligible) != 1 {
			t.Fatalf("got eligible=%+v rejects=%+v", eligible, rejects)
		}
	})

	t.Run("blocked class always empty", func(t *testing.T) {
		eligible, rejects := FilterPlacementClusters(ClassBlocked, []string{"selfhost-edge"}, candidates)
		if len(eligible) != 0 || len(rejects) != 0 {
			t.Fatalf("got eligible=%+v rejects=%+v", eligible, rejects)
		}
	})
}

func TestRedact(t *testing.T) {
	got := Redact("rtsp://user:pass@example.com/live")
	if got != "rtsp://example.com" {
		t.Fatalf("Redact = %q", got)
	}
}

func TestValidate_BackCompatBoolHelper(t *testing.T) {
	if !IsValid("https://example.com/live.m3u8") {
		t.Fatal("public URI should pass IsValid")
	}
	if IsValid("https://localhost/live.m3u8") {
		t.Fatal("blocked URI should not pass IsValid")
	}
	if !IsValid("tsudp://10.0.0.5:9000") {
		t.Fatal("private URI passes scheme/syntax — IsValid should return true; cluster eligibility is a separate decision")
	}
}
