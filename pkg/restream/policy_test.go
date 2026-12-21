package restream

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
)

func TestDestinationPolicy(t *testing.T) {
	private := net.ParseIP("10.20.30.40")
	public := net.ParseIP("1.1.1.1")
	policy := DestinationPolicy{LookupIP: func(_ context.Context, host string) ([]net.IP, error) {
		if host == "mixed.example" {
			return []net.IP{public, private}, nil
		}
		return []net.IP{public}, nil
	}}

	for _, raw := range []string{"rtmp://127.0.0.1/live", "rtmp://169.254.169.254/live", "rtmp://169.254.170.2/live", "rtmp://100.100.100.200/live", "rtmp://[fd00:ec2::254]/live", "rtmp://metadata.google.internal/live", "rtmp://10.20.30.40/live", "rtmp://[::1]/live", "rtmp://mixed.example/live"} {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.ValidateURI(context.Background(), parsed); err == nil {
			t.Errorf("ValidateURI(%q) succeeded, want rejection", raw)
		}
	}

	parsed, _ := url.Parse("rtmps://public.example/live")
	if err := policy.ValidateURI(context.Background(), parsed); err != nil {
		t.Fatalf("public destination rejected: %v", err)
	}

	_, allowed, _ := net.ParseCIDR("10.20.0.0/16")
	policy.AllowedCIDRs = []*net.IPNet{allowed}
	parsed, _ = url.Parse("rtmp://10.20.30.40/live")
	if err := policy.ValidateURI(context.Background(), parsed); err != nil {
		t.Fatalf("explicit CIDR exception rejected: %v", err)
	}
	parsed, _ = url.Parse("rtmp://169.254.169.254/live")
	if err := policy.ValidateURI(context.Background(), parsed); err == nil {
		t.Fatal("metadata endpoint must remain forbidden even with a broad exception")
	}

	_, deniedPublic, _ := net.ParseCIDR("1.1.1.0/24")
	policy.DeniedCIDRs = []*net.IPNet{deniedPublic, allowed}
	for _, raw := range []string{"rtmp://1.1.1.1/live", "rtmp://10.20.30.40/live"} {
		parsed, _ = url.Parse(raw)
		if err := policy.ValidateURI(context.Background(), parsed); err == nil {
			t.Fatalf("operator-denied destination %q was accepted", raw)
		}
	}
}

func TestDestinationPolicyRejectsHostsMistWouldRewrite(t *testing.T) {
	policy := DestinationPolicy{LookupIP: func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("1.2.3.4")}, nil
	}}
	for _, raw := range []string{
		"rtmp://127.0.0.1$source/live/key", "rtmp://internal$source.example.com/live/key",
		"rtmp://10.0.0.$wday/live/key", "srt://${source}host.example.com:9000",
	} {
		parsed, err := url.Parse(raw)
		if err != nil {
			continue // Both callers refuse a target that does not parse.
		}
		if err := policy.ValidateHost(parsed.Hostname()); err == nil {
			t.Errorf("ValidateHost accepted the host of %q", raw)
		}
		if err := policy.ValidateURI(context.Background(), parsed); err == nil || errors.Is(err, ErrDestinationResolution) {
			t.Errorf("ValidateURI(%q) = %v, want a final refusal", raw, err)
		}
	}
	parsed, err := url.Parse("rtmp://live.example.com/app/key$with$dollars")
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.ValidateURI(context.Background(), parsed); err != nil {
		t.Errorf("a stream key with a dollar sign was refused: %v", err)
	}
}

// The C resolver Mist and cgo use reads a host whose last label is a number
// as an IPv4 address in inet_aton form (127.1, 2130706433, 0x7f000001,
// 0177.0.0.1), and resolves a zoned IPv6 literal to that address; Go's own
// resolver sends both to DNS instead. Every such spelling must be refused
// without DNS, whatever address it stands for.
func TestDestinationPolicyRefusesHostSpellingsResolversReadAsAddresses(t *testing.T) {
	policy := DestinationPolicy{LookupIP: func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("1.2.3.4")}, nil
	}}
	for _, host := range []string{
		"127.1", "2130706433", "0x7f000001", "0X7F000001", "0177.0.0.1", "010.0.0.1", "10.1",
		"169.254.43518", "example.123", "fe80::1%eth0", "fe80::1%25eth0",
	} {
		if err := policy.ValidateHost(host); err == nil {
			t.Errorf("ValidateHost(%q) succeeded, want refusal", host)
		}
		parsed := &url.URL{Scheme: "rtmp", Host: host, Path: "/live"}
		if strings.Contains(host, ":") {
			parsed.Host = "[" + host + "]"
		}
		if err := policy.ValidateURI(context.Background(), parsed); err == nil || errors.Is(err, ErrDestinationResolution) {
			t.Errorf("ValidateURI(%q) = %v, want a final refusal", host, err)
		}
	}
	for _, host := range []string{"1.2.3.4", "123.example.com", "cdn1", "live.example.com", "2606:4700::1"} {
		if err := policy.ValidateHost(host); err != nil {
			t.Errorf("ValidateHost(%q) = %v, want accepted", host, err)
		}
	}
}

func TestDestinationPolicyRejectsSharedAndThisNetworkRanges(t *testing.T) {
	policy := DestinationPolicy{}
	for _, raw := range []string{"100.64.0.1", "100.127.255.254", "0.1.2.3", "::ffff:100.64.0.1"} {
		if err := policy.ValidateHost(raw); err == nil {
			t.Errorf("ValidateHost(%q) succeeded, want rejection", raw)
		}
	}
	for _, raw := range []string{"100.63.255.255", "100.128.0.1"} {
		if err := policy.ValidateHost(raw); err != nil {
			t.Errorf("ValidateHost(%q) rejected a public address: %v", raw, err)
		}
	}
	_, shared, _ := net.ParseCIDR("100.64.0.0/10")
	policy.AllowedCIDRs = []*net.IPNet{shared}
	if err := policy.ValidateHost("100.64.0.1"); err != nil {
		t.Fatalf("explicit CIDR exception rejected: %v", err)
	}
}

// TestDestinationPolicyRejectsTranslatedAndReservedIPv6 covers the IPv6
// forms Go classifies as global unicast that reach a non-public or unknown
// IPv4 destination, and the reserved ranges no tenant destination lives in.
func TestDestinationPolicyRejectsTranslatedAndReservedIPv6(t *testing.T) {
	policy := DestinationPolicy{}
	for _, raw := range []string{
		"64:ff9b::7f00:1",        // NAT64 well-known prefix embedding 127.0.0.1
		"64:ff9b::a9fe:a9fe",     // NAT64 embedding the metadata address
		"64:ff9b::10.1.2.3",      // NAT64 embedding a private address
		"64:ff9b::100.64.0.1",    // NAT64 embedding shared address space
		"64:ff9b:1::1.1.1.1",     // NAT64 local-use prefix
		"::10.1.2.3",             // IPv4-compatible
		"::1.1.1.1",              // IPv4-compatible, public embedded address
		"::7f00:1",               // IPv4-compatible loopback
		"fec0::1",                // site-local
		"2002:0a00:0001::1",      // 6to4 embedding 10.0.0.1
		"2002:7f00:0001::1",      // 6to4 embedding 127.0.0.1
		"2002:a9fe:a9fe::1",      // 6to4 embedding the metadata address
		"2001:0:4136:e378::1",    // Teredo
		"2001:db8::1",            // documentation
		"3fff::1",                // documentation
		"100::1",                 // discard-only
		"2001:2::1",              // benchmarking
		"192.0.2.1",              // documentation
		"198.51.100.1",           // documentation
		"203.0.113.1",            // documentation
		"198.18.0.1",             // benchmarking
		"192.0.0.1",              // IETF protocol assignments
		"240.0.0.1",              // reserved
		"::ffff:10.1.2.3",        // IPv4-mapped private
		"::ffff:169.254.169.254", // IPv4-mapped metadata
		"::ffff:0:127.0.0.1",     // IPv4-translated (SIIT) loopback
		"::ffff:0:10.1.2.3",      // IPv4-translated private
		"2001:10::1",             // ORCHID
		"4000::1",                // outside the assigned global unicast space
		"5f00::1",                // segment routing
		"192.88.99.1",            // 6to4 relay anycast
		"168.63.129.16",          // Azure host endpoint
		"64:ff9b::168.63.129.16", // NAT64 embedding the Azure host endpoint
	} {
		if err := policy.ValidateHost(raw); err == nil {
			t.Errorf("ValidateHost(%q) succeeded, want rejection", raw)
		}
	}
	for _, raw := range []string{
		"64:ff9b::1.1.1.1",  // NAT64 to a public address (DNS64 on an IPv6-only host)
		"2002:0101:0101::1", // 6to4 embedding 1.1.1.1
		"2606:4700:4700::1111",
		"1.1.1.1",
	} {
		if err := policy.ValidateHost(raw); err != nil {
			t.Errorf("ValidateHost(%q) rejected a public destination: %v", raw, err)
		}
	}

	_, private, _ := net.ParseCIDR("10.0.0.0/8")
	allowPrivate := DestinationPolicy{AllowedCIDRs: []*net.IPNet{private}}
	if err := allowPrivate.ValidateHost("64:ff9b::10.1.2.3"); err != nil {
		t.Fatalf("an exception for the embedded IPv4 must apply to its NAT64 form: %v", err)
	}
	if err := allowPrivate.ValidateHost("64:ff9b::a9fe:a9fe"); err == nil {
		t.Fatal("the metadata address must stay forbidden through NAT64 even with an exception")
	}

	dial := policy.DialControl()
	if err := dial("tcp6", "[64:ff9b::7f00:1]:443", nil); !errors.Is(err, ErrDialBlocked) {
		t.Fatalf("dial to NAT64 loopback = %v, want ErrDialBlocked", err)
	}
}

// TestDialControlRefusesRebindingAtConnect models DNS rebinding: the host
// resolves to a public address when validated and to loopback when dialed.
// ValidateURI accepts it; the dialer's Control hook refuses the connect.
func TestDialControlRefusesRebindingAtConnect(t *testing.T) {
	listener, listenErr := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if listenErr != nil {
		t.Fatal(listenErr)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())

	policy := DestinationPolicy{LookupIP: func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}}
	parsed, _ := url.Parse("https://rebind.example:" + port + "/hook")
	if err := policy.ValidateURI(context.Background(), parsed); err != nil {
		t.Fatalf("validation-time answer is public and must pass: %v", err)
	}

	dialer := &net.Dialer{Control: policy.DialControl()}
	// The second resolution answers loopback, as a rebinding server would.
	_, err := dialer.DialContext(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", port))
	if !errors.Is(err, ErrDialBlocked) {
		t.Fatalf("dial to the rebound loopback address = %v, want ErrDialBlocked", err)
	}

	allowed := DestinationPolicy{AllowedCIDRs: []*net.IPNet{{IP: net.ParseIP("127.0.0.1").To4(), Mask: net.CIDRMask(32, 32)}}}
	conn, err := (&net.Dialer{Control: allowed.DialControl()}).DialContext(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		t.Fatalf("positive control: an explicitly allowed address must connect: %v", err)
	}
	_ = conn.Close()
}

// The webhook policy has no exceptions and resolves through the system
// resolver: an IP literal needs no lookup, and private or translated-private
// answers are refused.
func TestPublicDestinationPolicy(t *testing.T) {
	policy := PublicDestinationPolicy()
	if policy.AllowPrivate || len(policy.AllowedCIDRs) != 0 || len(policy.DeniedCIDRs) != 0 || policy.LookupIP == nil {
		t.Fatalf("webhook policy = %+v, want no exceptions and a resolver", policy)
	}
	for _, raw := range []string{"https://10.0.0.1/x", "https://[64:ff9b::a00:1]/x", "https://[2002:a00:1::1]/x"} {
		parsed, _ := url.Parse(raw)
		if err := policy.ValidateURI(context.Background(), parsed); err == nil {
			t.Errorf("ValidateURI(%q) accepted a non-public destination", raw)
		}
	}
	parsed, _ := url.Parse("https://93.184.216.34/x")
	if err := policy.ValidateURI(context.Background(), parsed); err != nil {
		t.Fatalf("public literal rejected: %v", err)
	}
}

// Provider metadata endpoints stay refused when private destinations and a
// range around them are allowed.
func TestMetadataEndpointsHaveNoException(t *testing.T) {
	_, ula, _ := net.ParseCIDR("fc00::/7")
	_, azure, _ := net.ParseCIDR("168.63.0.0/16")
	policy := DestinationPolicy{AllowPrivate: true, AllowedCIDRs: []*net.IPNet{ula, azure}}
	for _, raw := range []string{"fd00:ec2::254", "fd20:ce::254", "168.63.129.16"} {
		if err := policy.ValidateHost(raw); err == nil {
			t.Errorf("ValidateHost(%q) succeeded, want rejection", raw)
		}
	}
	for _, raw := range []string{"fd20:ce::1", "168.63.0.1", "10.0.0.8"} {
		if err := policy.ValidateHost(raw); err != nil {
			t.Errorf("ValidateHost(%q) = %v, want accepted", raw, err)
		}
	}
}

// Names no public resolver answers are refused before DNS, so also when a
// target is saved. A private exception admits the private-use ones, which can
// be a customer's; loopback names need a range that covers loopback.
func TestValidateHostSpecialUseNames(t *testing.T) {
	cidr := func(raw string) []*net.IPNet {
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			t.Fatal(err)
		}
		return []*net.IPNet{network}
	}
	loopback := []string{"localhost", "localhost.", "LOCALHOST", "a.localhost", "a.localhost."}
	private := []string{"internal", "db.internal", "db.internal.", "printer.local", "Printer.Local.", "nas.home.arpa", "home.arpa."}
	public := []string{"receiver.example", "localhost.example", "mylocalhost.example", "notlocal.example", "local.example", "internal.example", "arpa.example"}
	for name, tc := range map[string]struct {
		policy                    DestinationPolicy
		privateNames, loopbackToo bool
	}{
		"public":         {DestinationPolicy{}, false, false},
		"private":        {DestinationPolicy{AllowPrivate: true}, true, false},
		"named range":    {DestinationPolicy{AllowedCIDRs: cidr("10.0.0.0/8")}, true, false},
		"named loopback": {DestinationPolicy{AllowedCIDRs: cidr("127.0.0.0/8")}, true, true},
		"IPv6 loopback":  {DestinationPolicy{AllowedCIDRs: cidr("::1/128")}, true, true},
	} {
		for hosts, want := range map[*[]string]bool{&loopback: tc.loopbackToo, &private: tc.privateNames, &public: true} {
			for _, host := range *hosts {
				if err := tc.policy.ValidateHost(host); (err == nil) != want {
					t.Errorf("%s: ValidateHost(%q) = %v, want accepted=%v", name, host, err, want)
				}
			}
		}
	}
}

func TestDestinationResolutionFailureIsRetryable(t *testing.T) {
	policy := DestinationPolicy{LookupIP: func(context.Context, string) ([]net.IP, error) {
		return nil, errors.New("temporary resolver failure")
	}}
	parsed, _ := url.Parse("rtmp://unavailable.example/live")
	err := policy.ValidateURI(context.Background(), parsed)
	if !errors.Is(err, ErrDestinationResolution) {
		t.Fatalf("resolution failure must retain retryable classification: %v", err)
	}
}

func TestDestinationPolicyFromValuesParsesAllowAndDenyCIDRs(t *testing.T) {
	policy, err := DestinationPolicyFromValues("true", "10.0.0.0/8,192.0.2.10", "10.20.0.0/16,203.0.113.0/24")
	if err != nil {
		t.Fatal(err)
	}
	if !policy.AllowPrivate || len(policy.AllowedCIDRs) != 2 || len(policy.DeniedCIDRs) != 2 {
		t.Fatalf("unexpected policy: %+v", policy)
	}

	if _, err := DestinationPolicyFromValues("true", "", "not-a-network"); err == nil {
		t.Fatal("invalid deny CIDR must fail closed")
	}
}

// A nonexistent host keeps the retryable classification for dialing callers,
// which may see the name published later, and is marked
// ErrDestinationNotFound so a save-time check can refuse it.
func TestDestinationNotFoundStaysRetryableAndIsMarked(t *testing.T) {
	policy := DestinationPolicy{LookupIP: func(_ context.Context, host string) ([]net.IP, error) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}}
	parsed, _ := url.Parse("rtmp://missing.example/live")
	err := policy.ValidateURI(context.Background(), parsed)
	if !errors.Is(err, ErrDestinationResolution) || !errors.Is(err, ErrDestinationNotFound) {
		t.Fatalf("nonexistent host = %v, want ErrDestinationResolution and ErrDestinationNotFound", err)
	}
	policy.LookupIP = func(_ context.Context, host string) ([]net.IP, error) {
		return nil, &net.DNSError{Err: "server misbehaving", Name: host, IsTemporary: true}
	}
	if err := policy.ValidateURI(context.Background(), parsed); errors.Is(err, ErrDestinationNotFound) {
		t.Fatalf("temporary resolver failure = %v, must not be ErrDestinationNotFound", err)
	}
}
