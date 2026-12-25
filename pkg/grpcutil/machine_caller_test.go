package grpcutil

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

type textAddr string

func (a textAddr) Network() string { return "tcp" }
func (a textAddr) String() string  { return string(a) }

func TestCalledFromMachine(t *testing.T) {
	const recorded = "10.88.0.7"
	for _, tc := range []struct {
		name, peer, recorded string
		want                 bool
	}{
		{"its own address", "10.88.0.7:40112", recorded, true},
		{"its own address on an IPv6 socket", "[::ffff:10.88.0.7]:40112", recorded, true},
		{"another machine", "10.88.0.8:40112", recorded, false},
		{"IPv4 loopback", "127.0.0.1:40112", "127.0.0.1", false},
		{"any other loopback address", "127.9.9.9:40112", "127.9.9.9", false},
		{"IPv6 loopback", "[::1]:40112", "::1", false},
		{"loopback mapped to IPv6", "[::ffff:127.0.0.1]:40112", "127.0.0.1", false},
		{"IPv6 address", "[fd00::7]:40112", "fd00::7", true},
		{"IPv6 address written differently", "[fd00::7]:40112", "fd00:0:0::0007", true},
		{"link-local address with a zone", "[fe80::7%eth0]:40112", "fe80::7", true},
		{"recorded as a prefix of one address", "10.88.0.7:40112", "10.88.0.7/32", true},
		{"recorded as a network", "10.88.0.7:40112", "10.88.0.7/24", false},
		{"no recorded address", "10.88.0.7:40112", "", false},
		{"malformed recorded address", "10.88.0.7:40112", "10.88.0", false},
		{"a name instead of an address", "machine:40112", recorded, false},
		{"an in-memory connection", "bufconn", recorded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: textAddr(tc.peer)})
			if got := CalledFromMachine(ctx, tc.recorded); got != tc.want {
				t.Fatalf("CalledFromMachine(%s, %q) = %v, want %v", tc.peer, tc.recorded, got, tc.want)
			}
		})
	}
	if CalledFromMachine(context.Background(), recorded) {
		t.Fatal("a call without a connection address counted as the machine")
	}
	forwarded := metadata.NewIncomingContext(
		peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("10.88.0.8"), Port: 1}}),
		metadata.Pairs("x-forwarded-for", recorded, "x-real-ip", recorded))
	if CalledFromMachine(forwarded, recorded) {
		t.Fatal("request metadata was used as the caller's address")
	}
}

// A connection to one of the host's own addresses has that address as its
// source, so a machine that calls a server on itself by its private address
// is recognized.
func TestConnectionToOwnAddressComesFromThatAddress(t *testing.T) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.To4() == nil || ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() {
			continue
		}
		listener, listenErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(ipnet.IP.String(), "0"))
		if listenErr != nil {
			continue
		}
		defer listener.Close()
		client, dialErr := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		defer client.Close()
		served, acceptErr := listener.Accept()
		if acceptErr != nil {
			t.Fatal(acceptErr)
		}
		defer served.Close()
		ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: served.RemoteAddr()})
		if !CalledFromMachine(ctx, ipnet.IP.String()) {
			t.Fatalf("a connection to %s came from %s", ipnet.IP, served.RemoteAddr())
		}
		return
	}
	t.Skip("this host has no address besides loopback")
}
