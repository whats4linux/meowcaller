package meowcaller

import (
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/datachannel"
	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/selfsign"
	"github.com/pion/logging"
	"github.com/pion/sctp"
	waBinary "go.mau.fi/whatsmeow/binary"

	"github.com/purpshell/meowcaller/relay"
	"github.com/purpshell/meowcaller/stun"
)

// What a quietRelay sends. All but the first come with a pong every few
// milliseconds, so that the relay is heard in every tick and only the peer's own
// packets keep an unmuted call up.
const (
	relaySilent  = iota // nothing, but its SCTP acknowledges our packets
	relayAnswers        // pongs only: the relay is there, the peer is not
	relayTalks          // our packets played back: the peer sends audio
	relayReports        // RTCP packets: the peer sends reports only
)

// quietRelay is a relay on this machine that accepts a call's media connection.
type quietRelay struct {
	port int
	mode atomic.Int32
	got  atomic.Uint64
	play chan []byte // packets to send to the call, if a test sets it
}

func newQuietRelay(t *testing.T, mode int32) *quietRelay {
	t.Helper()
	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := dtls.ListenWithOptions("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, dtls.WithCertificates(cert))
	if err != nil {
		t.Fatal(err)
	}
	r := &quietRelay{port: ln.Addr().(*net.UDPAddr).Port}
	r.mode.Store(mode)
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go r.serve(c)
		}
	}()
	return r
}

func (r *quietRelay) serve(c net.Conn) {
	assoc, err := sctp.ServerWithOptions(sctp.WithNetConn(c), sctp.WithName("relay"))
	if err != nil {
		return
	}
	stream, err := assoc.OpenStream(0, sctp.PayloadTypeWebRTCBinary)
	if err != nil {
		return
	}
	stream.SetReliabilityParams(true, sctp.ReliabilityTypeRexmit, 0)
	dc, err := datachannel.Client(stream, &datachannel.Config{Negotiated: true, LoggerFactory: logging.NewDefaultLoggerFactory()})
	if err != nil {
		return
	}
	pong := make([]byte, 20)
	binary.BigEndian.PutUint16(pong, stun.MsgWhatsappPong)
	binary.BigEndian.PutUint32(pong[4:], 0x2112A442)
	report := make([]byte, 28)
	report[0], report[1] = 0x80, 200
	done := make(chan struct{})
	defer close(done)
	go func() {
		pace := time.NewTicker(3 * time.Millisecond)
		defer pace.Stop()
		for {
			select {
			case <-done:
				return
			case packet := <-r.play:
				_, _ = dc.Write(packet)
			case <-pace.C:
				if r.mode.Load() != relaySilent {
					_, _ = dc.Write(pong)
				}
			}
		}
	}()
	buf := make([]byte, 1500)
	for {
		n, err := dc.Read(buf)
		if err != nil {
			return
		}
		r.got.Add(1)
		switch r.mode.Load() {
		case relayTalks:
			_, _ = dc.Write(buf[:n])
		case relayReports:
			_, _ = dc.Write(report)
		}
	}
}

func (r *quietRelay) transport() *waBinary.Node {
	node := transportWithRelay()
	te2 := &node.Content.([]waBinary.Node)[0].Content.([]waBinary.Node)[3]
	te2.Content = []byte{127, 0, 0, 1, byte(r.port >> 8), byte(r.port)}
	return node
}

// lossySocket is a UDP socket whose packets vanish while lost is set.
type lossySocket struct {
	net.PacketConn
	lost   atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func newLossySocket(t *testing.T) *lossySocket {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return &lossySocket{PacketConn: conn, closed: make(chan struct{})}
}

func (s *lossySocket) WriteTo(p []byte, addr net.Addr) (int, error) {
	if s.lost.Load() {
		return len(p), nil
	}
	return s.PacketConn.WriteTo(p, addr)
}

func (s *lossySocket) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := s.PacketConn.ReadFrom(p)
		if err != nil || !s.lost.Load() {
			return n, addr, err
		}
	}
}

func (s *lossySocket) Close() error {
	s.once.Do(func() { close(s.closed) })
	return s.PacketConn.Close()
}

// TestRelayConnectionRecoversFromADropout takes the network away for 8 s. Without
// a cap on SCTP's backoff nothing is sent for 7 s more.
func TestRelayConnectionRecoversFromADropout(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 9 s")
	}
	t.Parallel()
	r := newQuietRelay(t, relayAnswers)
	socket := newLossySocket(t)
	ch, err := relay.ConnectRelayMedia(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: r.port},
		relay.WithPacketConn(func(*net.UDPAddr) (net.PacketConn, error) { return socket, nil }))
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(60 * time.Millisecond):
				_, _ = ch.Send(make([]byte, 100))
			}
		}
	}()
	time.Sleep(500 * time.Millisecond)
	socket.lost.Store(true)
	time.Sleep(8 * time.Second)
	before := r.got.Load()
	socket.lost.Store(false)
	start := time.Now()
	for r.got.Load() < before+3 {
		if time.Since(start) > 4*time.Second {
			t.Fatal("still nothing 4 s after the network came back")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
