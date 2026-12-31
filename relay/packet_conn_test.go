package relay

import (
	"errors"
	"net"
	"testing"
)

// A caller-supplied socket factory is asked for the media socket with the relay
// address, and its error stops the connect.
func TestConnectRelayMediaUsesSuppliedPacketConn(t *testing.T) {
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 3478}
	errProxy := errors.New("proxy refused")
	var asked *net.UDPAddr
	_, err := ConnectRelayMedia(relayAddr, WithPacketConn(func(a *net.UDPAddr) (net.PacketConn, error) {
		asked = a
		return nil, errProxy
	}))
	if asked != relayAddr {
		t.Fatalf("factory asked for %v, want %v", asked, relayAddr)
	}
	if !errors.Is(err, errProxy) {
		t.Fatalf("err = %v, want the factory's error", err)
	}
}

// A factory that returns no socket and no error is an error, not a nil dereference.
func TestConnectRelayMediaRejectsNilPacketConn(t *testing.T) {
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 3478}
	_, err := ConnectRelayMedia(relayAddr, WithPacketConn(func(*net.UDPAddr) (net.PacketConn, error) {
		return nil, nil
	}))
	if err == nil {
		t.Fatal("a nil socket from the factory was accepted")
	}
}

// Whoever watches a connection hears of every read that brought something.
func TestReportingConnReportsWhatItRead(t *testing.T) {
	ours, theirs := net.Pipe()
	defer ours.Close()
	var sizes []int
	conn := &reportingConn{Conn: ours, received: func(n int) { sizes = append(sizes, n) }}
	go func() {
		_, _ = theirs.Write(make([]byte, 5))
		_, _ = theirs.Write(make([]byte, 7))
		_ = theirs.Close()
	}()
	buf := make([]byte, 16)
	for {
		if _, err := conn.Read(buf); err != nil {
			break
		}
	}
	if len(sizes) != 2 || sizes[0] != 5 || sizes[1] != 7 {
		t.Fatalf("reported %v, want [5 7]", sizes)
	}
}
