package noderelay

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func addrs(raw ...string) []netip.Addr {
	out := make([]netip.Addr, 0, len(raw))
	for _, value := range raw {
		out = append(out, netip.MustParseAddr(value))
	}
	return out
}

func answering(raw ...string) lookupFunc {
	return func(context.Context, string) ([]netip.Addr, error) { return addrs(raw...), nil }
}

func noLookup(t *testing.T) lookupFunc {
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		t.Errorf("unexpected lookup of %q", host)
		return nil, errors.New("unexpected lookup")
	}
}

// mistHostPort reads the host and port of a URL the way HTTP::URL does in
// MistServer's lib/url.cpp.
func mistHostPort(raw string) (host, port string) {
	numeric := func(s string) bool { return strings.Trim(s, "0123456789") == "" }
	start := 0
	if i := strings.Index(raw, "://"); i >= 0 {
		start = i + 3
	} else if strings.HasPrefix(raw, "//") {
		start = 2
	}
	authority := raw[start:]
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	if i := strings.IndexByte(authority, '@'); i >= 0 {
		authority = authority[i+1:]
	}
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return authority[1:], ""
		}
		host = authority[1:end]
		if i := strings.IndexByte(authority[end:], ':'); i >= 0 {
			port = authority[end+i+1:]
			if !numeric(port) {
				host, port = host+":"+port, ""
			}
		}
	} else if i := strings.LastIndexByte(authority, ':'); i >= 0 {
		host, port = authority[:i], authority[i+1:]
		if !numeric(port) {
			host, port = host+":"+port, ""
		}
	} else {
		host = authority
	}
	if host != "" && numeric(host) {
		host, port = "", host
	}
	return host, port
}

// requireSameHost fails unless Go and MistServer read the same host and port.
func requireSameHost(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("Go cannot parse an accepted URL: %q", raw)
	}
	mistHost, mistPort := mistHostPort(raw)
	if parsed.Hostname() != mistHost || parsed.Port() != mistPort {
		t.Fatalf("%q is read as %q port %q by Go and as %q port %q by Mist", raw, parsed.Hostname(), parsed.Port(), mistHost, mistPort)
	}
	if parsed.User != nil || strings.ContainsAny(raw, "@#$\\") {
		t.Fatalf("accepted URL has a user, fragment, variable or backslash: %q", raw)
	}
	return mistHost
}

func TestSourceURLReplacesHostWithCheckedAddress(t *testing.T) {
	const tail = "/live+stream-a_fw1p_0123456789abcdef0123456789abcdef?token=fwsrc.5eed517e-ba5e-da7a-517e-ba5eda7a0001.Ab-_9"
	cases := []struct {
		name, host, want string
		answer           []string
	}{
		{"name", "edge-1.example.com:4200", "93.184.216.34:4200", []string{"93.184.216.34"}},
		{"default port", "edge-1.example.com", "93.184.216.34:4200", []string{"93.184.216.34"}},
		{"another port", "edge_1:14200", "93.184.216.34:14200", []string{"93.184.216.34"}},
		{"private answers are dropped", "edge.example", "93.184.216.34:4200", []string{"10.0.0.1", "127.0.0.1", "93.184.216.34", "fd00::1"}},
		{"IPv4 is preferred", "edge.example", "93.184.216.34:4200", []string{"2606:4700::1111", "93.184.216.34"}},
		{"IPv6 without public IPv4", "edge.example", "[2606:4700::1111]:4200", []string{"10.0.0.1", "2606:4700:0:0::1111"}},
		{"mapped answer", "edge.example", "93.184.216.34:4200", []string{"::ffff:93.184.216.34"}},
		{"NAT64 answer", "edge.example", "[64:ff9b::5db8:d822]:4200", []string{"64:ff9b::5db8:d822"}},
		{"IPv4 literal", "93.184.216.34:4200", "93.184.216.34:4200", nil},
		{"IPv6 literal in another form", "[2606:4700:0000::0:1111]:4200", "[2606:4700::1111]:4200", nil},
		{"upper case IPv6 literal", "[2606:4700::ABCD]", "[2606:4700::abcd]:4200", nil},
		{"mapped literal", "[::ffff:93.184.216.34]:4200", "93.184.216.34:4200", nil},
		{"6to4 literal", "[2002:5db8:d822::1]:4200", "[2002:5db8:d822::1]:4200", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lookup := noLookup(t)
			if tc.answer != nil {
				lookup = answering(tc.answer...)
			}
			d := newDTSC(lookup, time.Now)
			got, err := d.SourceURL(t.Context(), "dtsc://"+tc.host+tail, DTSCOptions{})
			if err != nil || got != "dtsc://"+tc.want+tail {
				t.Fatalf("SourceURL = %q, %v, want %q", got, err, "dtsc://"+tc.want+tail)
			}
			if host := requireSameHost(t, got); !addressAllowed(publicPolicy(), netip.MustParseAddr(host)) {
				t.Fatalf("final host %q is not a public address", host)
			}
		})
	}
}

func TestSourceURLKeepsPathAndTokenExactly(t *testing.T) {
	for _, tail := range []string{"", "/", "/live+a", "/pull+a-b_c", "/dvr+a", "/bare~name.x", "/view/live+a", "/live+a?token=fwsrc.a.b-_~"} {
		d := newDTSC(answering("93.184.216.34"), time.Now)
		got, err := d.SourceURL(t.Context(), "dtsc://edge.example:4200"+tail, DTSCOptions{})
		if err != nil || got != "dtsc://93.184.216.34:4200"+tail {
			t.Errorf("tail %q gave %q, %v", tail, got, err)
		}
	}
}

func TestSourceURLWithPrivateAddressesAllowed(t *testing.T) {
	const tail = "/live+a?token=fwsrc.a.b"
	cases := []struct {
		name, raw string
		options   DTSCOptions
		answer    []string
		want      string
		err       error
	}{
		{"a name stays as it is", "dtsc://Edge-A" + tail, DTSCOptions{PrivateAllowed: true}, nil, "dtsc://Edge-A" + tail, nil},
		{"a name becomes a private literal", "dtsc://edge-a" + tail, DTSCOptions{PrivateAllowed: true, Literal: true}, []string{"172.18.0.4"}, "dtsc://172.18.0.4:4200" + tail, nil},
		{"a name becomes a shared literal", "dtsc://edge-a" + tail, DTSCOptions{PrivateAllowed: true, Literal: true}, []string{"100.100.100.200", "100.64.0.9"}, "dtsc://100.64.0.9:4200" + tail, nil},
		{"a literal name never leads to this host", "dtsc://edge-a" + tail, DTSCOptions{PrivateAllowed: true, Literal: true}, []string{"127.0.0.1", "::1", "169.254.169.254"}, "", ErrRefused},
		{"private literal", "dtsc://10.0.0.5:4201" + tail, DTSCOptions{PrivateAllowed: true}, nil, "dtsc://10.0.0.5:4201" + tail, nil},
		{"private IPv6 literal", "dtsc://[fd00:0::5]" + tail, DTSCOptions{PrivateAllowed: true}, nil, "dtsc://[fd00::5]:4200" + tail, nil},
		{"loopback literal", "dtsc://127.0.0.1" + tail, DTSCOptions{PrivateAllowed: true}, nil, "", ErrRefused},
		{"mapped loopback literal", "dtsc://[::ffff:127.0.0.1]" + tail, DTSCOptions{PrivateAllowed: true}, nil, "", ErrRefused},
		{"metadata literal", "dtsc://[fd00:ec2::254]" + tail, DTSCOptions{PrivateAllowed: true}, nil, "", ErrRefused},
		{"localhost", "dtsc://LocalHost" + tail, DTSCOptions{PrivateAllowed: true}, nil, "", ErrRefused},
		{"name under localhost", "dtsc://edge.localhost" + tail, DTSCOptions{PrivateAllowed: true, Literal: true}, nil, "", ErrRefused},
		{"metadata name", "dtsc://Metadata.Google.Internal" + tail, DTSCOptions{PrivateAllowed: true}, nil, "", ErrRefused},
		{"a literal request alone stays public", "dtsc://edge-a" + tail, DTSCOptions{Literal: true}, []string{"10.0.0.5"}, "", ErrRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lookup := noLookup(t)
			if tc.answer != nil {
				lookup = answering(tc.answer...)
			}
			got, err := newDTSC(lookup, time.Now).SourceURL(t.Context(), tc.raw, tc.options)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("SourceURL = %q, %v, want %q, %v", got, err, tc.want, tc.err)
			}
			if got != "" {
				requireSameHost(t, got)
			}
		})
	}
}

// refusedURLs are URLs that break the URL rules, whatever addresses are allowed.
var refusedURLs = []string{
	"", "edge.example", "//edge.example/live+a", "DTSC://edge.example/a", "dtscs://edge.example/a", "http://edge.example/a",
	"dtsc:edge.example/a", "dtsc:///a", "dtsc://", "dtsc://?token=fwsrc.a", " dtsc://edge.example/a", "dtsc://edge.example/a\n",
	"dtsc://user@edge.example/a", "dtsc://user:pass@edge.example/a", "dtsc://@edge.example/a", "dtsc://edge.example@10.0.0.1/a",
	"dtsc://edge.example/a#", "dtsc://edge.example/a#b", "dtsc://edge.example#/a", "dtsc://edge.example\\@10.0.0.1/a",
	"dtsc://$host/a", "dtsc://edge.example/$stream", "dtsc://edge.example/a?token=fwsrc.$a", "dtsc://edge.example/%24stream",
	"dtsc://edge.example:/a", "dtsc://edge.example:0/a", "dtsc://edge.example:65536/a", "dtsc://edge.example:04200/a",
	"dtsc://edge.example:+4200/a", "dtsc://edge.example:4200x/a", "dtsc://edge.example:4200:4201/a", "dtsc://edge.example:dtsc/a",
	"dtsc://edge.example:99999999999999999999/a",
	"dtsc://edge.example/a?", "dtsc://edge.example/a?token=", "dtsc://edge.example/a?token", "dtsc://edge.example/a?sync=1",
	"dtsc://edge.example/a?token=a&token=b", "dtsc://edge.example/a?token=a&sync=1", "dtsc://edge.example/a?sync=1&token=a",
	"dtsc://edge.example/a?token=a;token=b", "dtsc://edge.example/a?token=a=b", "dtsc://edge.example/a?token=a+b",
	"dtsc://edge.example/a?token=a%2eb", "dtsc://edge.example/a?Token=a", "dtsc://edge.example/a?token=a?token=b",
	"dtsc://edge.example?token=fwsrc.a",
	"dtsc://edge.example//a", "dtsc://edge.example/a/", "dtsc://edge.example/./a", "dtsc://edge.example/../a", "dtsc://edge.example/a/..",
	"dtsc://edge.example/a b", "dtsc://edge.example/a\x00b", "dtsc://edge.example/a%2fb", "dtsc://edge.example/é", "dtsc://é.example/a",
	"dtsc://2130706433/a", "dtsc://127.1/a", "dtsc://0x7f000001/a", "dtsc://0177.0.0.1/a", "dtsc://127.0.0.0x1/a", "dtsc://edge.1/a",
	"dtsc://1.2.3.4./a", "dtsc://1.2.3.4.5/a", "dtsc://01.2.3.4/a", "dtsc://4200/a", "dtsc://4200:4200/a",
	"dtsc://edge.example./a", "dtsc://.edge.example/a", "dtsc://edge..example/a", "dtsc://-edge.example/a", "dtsc://edge-.example/a",
	"dtsc://edge%2eexample/a", "dtsc://edge,example/a", "dtsc://*/a",
	"dtsc://" + strings.Repeat("a", 64) + ".example/a", "dtsc://" + strings.Repeat("a.", 130) + "example/a",
	"dtsc://edge.example/" + strings.Repeat("a", 4096),
	"dtsc://[2606:4700::1111/a", "dtsc://2606:4700::1111]/a", "dtsc://[2606:4700::1111]4200/a", "dtsc://[2606:4700::1111]x:4200/a",
	"dtsc://[2606:4700::1111]:/a", "dtsc://[2606:4700::1111]:0/a", "dtsc://x[2606:4700::1111]/a", "dtsc://[]/a", "dtsc://[[2606:4700::1111]]/a",
	"dtsc://2606:4700::1111/a", "dtsc://[93.184.216.34]/a", "dtsc://[edge.example]/a",
	"dtsc://[fe80::1%25eth0]/a", "dtsc://[fe80::1%eth0]/a", "dtsc://[2606:4700::1111%25eth0]/a",
}

func TestSourceURLRefusesUnsafeURLs(t *testing.T) {
	for _, options := range []DTSCOptions{{}, {PrivateAllowed: true}, {PrivateAllowed: true, Literal: true}} {
		d := newDTSC(noLookup(t), time.Now)
		for _, raw := range refusedURLs {
			if got, err := d.SourceURL(t.Context(), raw, options); got != "" || !errors.Is(err, ErrRefused) {
				t.Errorf("SourceURL(%.80q, %+v) = %q, %v, want ErrRefused", raw, options, got, err)
			}
		}
	}
}

func TestSourceURLRefusesNonPublicAddresses(t *testing.T) {
	for _, address := range []string{
		"10.0.0.1", "172.16.0.1", "192.168.1.1", "100.64.0.1", "127.0.0.1", "0.0.0.0", "169.254.169.254", "224.0.0.1", "240.0.0.1",
		"fd00::1", "fe80::1", "::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "64:ff9b:1::a00:1", "2002:a00:1::1", "5f00::1",
	} {
		host := address
		if strings.Contains(address, ":") {
			host = "[" + address + "]"
		}
		if got, err := newDTSC(noLookup(t), time.Now).SourceURL(t.Context(), "dtsc://"+host+"/a", DTSCOptions{}); got != "" || !errors.Is(err, ErrRefused) {
			t.Errorf("literal %s = %q, %v, want ErrRefused", address, got, err)
		}
		if got, err := newDTSC(answering(address), time.Now).SourceURL(t.Context(), "dtsc://edge.example/a", DTSCOptions{}); got != "" || !errors.Is(err, ErrRefused) {
			t.Errorf("name leading to %s = %q, %v, want ErrRefused", address, got, err)
		}
	}
}

func TestSourceURLErrorsHaveNoTokenOrHost(t *testing.T) {
	const secret = "fwsrc.SECRET-VALUE"
	failing := func(_ context.Context, host string) ([]netip.Addr, error) {
		return nil, &net.DNSError{Err: "failed for " + secret, Name: host}
	}
	for _, raw := range []string{
		"dtsc://edge.example/a?token=" + secret,
		"dtsc://edge.example/a?token=" + secret + "&token=" + secret,
		"dtsc://10.0.0.1/a?token=" + secret,
		"dtsc://edge.example:bad/a?token=" + secret,
		"dtsc://edge.example/%zz?token=" + secret,
		"\x7f" + secret,
	} {
		_, err := newDTSC(failing, time.Now).SourceURL(t.Context(), raw, DTSCOptions{})
		if err == nil {
			t.Fatalf("%.40q was accepted", raw)
		}
		for unwrapped := err; unwrapped != nil; unwrapped = errors.Unwrap(unwrapped) {
			if text := unwrapped.Error(); strings.Contains(text, "SECRET") || strings.Contains(text, "edge.example") || strings.Contains(text, "10.0.0.1") {
				t.Errorf("error shows the URL: %q", text)
			}
		}
	}
}

func TestZeroDTSCIsUnavailable(t *testing.T) {
	var d DTSC
	if got, err := d.SourceURL(t.Context(), "dtsc://edge.example/a", DTSCOptions{}); got != "" || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("SourceURL = %q, %v, want ErrUnavailable", got, err)
	}
}

// The address in the final URL is the one that is connected to, whatever the
// name leads to by then.
func TestSourceURLConnectsOnlyToCheckedAddress(t *testing.T) {
	checked := newCountingListener(t, "127.0.0.1:0")
	other := newCountingListener(t, "[::1]:"+checked.port)
	var changed atomic.Bool
	var lookups atomic.Int64
	d := newDTSC(func(context.Context, string) ([]netip.Addr, error) {
		lookups.Add(1)
		if changed.Load() {
			return addrs("::1"), nil
		}
		return addrs("127.0.0.1", "::1"), nil
	}, time.Now)
	d.public.AllowedCIDRs = []*net.IPNet{{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(32, 32)}}

	final, err := d.SourceURL(t.Context(), "dtsc://edge.example:"+checked.port+"/a", DTSCOptions{})
	if err != nil {
		t.Fatal(err)
	}
	changed.Store(true)
	host, port := mistHostPort(final)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", net.JoinHostPort(host, port))
	if err != nil {
		t.Fatal(err)
	}
	if remote := conn.RemoteAddr().String(); remote != "127.0.0.1:"+checked.port {
		t.Errorf("connected to %s", remote)
	}
	_ = conn.Close()
	checked.requireConnections(t, 1)
	other.requireConnections(t, 0)
	if got := lookups.Load(); got != 1 {
		t.Errorf("%d lookups, want 1", got)
	}
}

func FuzzSourceURL(f *testing.F) {
	for _, raw := range refusedURLs {
		f.Add(raw)
	}
	for _, raw := range []string{"dtsc://edge.example:4200/live+a?token=fwsrc.a", "dtsc://93.184.216.34/a", "dtsc://[2606:4700::1111]:4200/a", "dtsc://[fd00::1]/a"} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		for _, options := range []DTSCOptions{{}, {PrivateAllowed: true}, {PrivateAllowed: true, Literal: true}} {
			d := newDTSC(answering("10.0.0.1", "93.184.216.34"), time.Now)
			final, err := d.SourceURL(t.Context(), raw, options)
			if err != nil {
				if final != "" {
					t.Fatalf("an error came with the URL %q", final)
				}
				continue
			}
			host := requireSameHost(t, final)
			address, parseErr := netip.ParseAddr(host)
			switch {
			case !options.PrivateAllowed && (parseErr != nil || !addressAllowed(publicPolicy(), address)):
				t.Fatalf("%q became %q", raw, final)
			case options.Literal && parseErr != nil:
				t.Fatalf("%q kept a name in %q", raw, final)
			case parseErr == nil && !addressAllowed(privatePolicy(), address):
				t.Fatalf("%q became %q", raw, final)
			}
			_, before, _ := strings.Cut(strings.TrimPrefix(raw, "dtsc://"), "/")
			_, after, _ := strings.Cut(strings.TrimPrefix(final, "dtsc://"), "/")
			if before != after {
				t.Fatalf("the path or token of %q changed to %q", raw, final)
			}
		}
	})
}
