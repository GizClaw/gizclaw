package gizwebrtc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/giznet"
	"github.com/pion/webrtc/v4"
)

type allowAllPolicy struct{}

func (allowAllPolicy) AllowPeer(context.Context, giznet.PeerAdmission) bool { return true }
func (allowAllPolicy) AllowService(giznet.PublicKey, uint64) bool {
	return true
}

func TestDialDataChannelOverIPv6(t *testing.T) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var localIPv6 netip.Addr
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err == nil && prefix.Addr().Is6() && prefix.Addr().IsGlobalUnicast() {
			localIPv6 = prefix.Addr()
			break
		}
	}
	if !localIPv6.IsValid() {
		t.Skip("no local unicast IPv6 address")
	}
	serverKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	serverListener, err := (&ListenConfig{
		ICEUDPAddrIPv6: net.JoinHostPort(localIPv6.String(), "0"),
		SecurityPolicy: allowAllPolicy{},
		ICELite:        true,
	}).Listen(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	defer serverListener.Close()

	signaling := httptest.NewUnstartedServer(serverListener.SignalingHandler())
	if err := signaling.Listener.Close(); err != nil {
		t.Fatal(err)
	}
	signaling.Listener, err = net.Listen("tcp6", net.JoinHostPort(localIPv6.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	signaling.Start()
	defer signaling.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var selected *ICECandidatePairObservation
	clientListener, clientConn, err := Dial(ctx, clientKey, serverKey.Public, DialConfig{
		SignalingURL:   signaling.URL + SignalingPath,
		SecurityPolicy: allowAllPolicy{},
		OnTiming:       func(timing DialTiming) { selected = timing.SelectedCandidatePair },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer clientListener.Close()
	defer clientConn.Close()
	if selected == nil || selected.Local.AddressFamily != "ipv6" || selected.Remote.AddressFamily != "ipv6" {
		t.Fatalf("selected ICE pair = %+v, want IPv6 on both ends", selected)
	}

	serverConn := acceptConn(t, serverListener)
	defer serverConn.Close()
	payload := []byte("ipv6")
	if _, err := clientConn.Write(0x42, payload); err != nil {
		t.Fatal(err)
	}
	protocol, received := readDirectPacketWithTimeout(t, serverConn)
	if protocol != 0x42 || !bytes.Equal(received, payload) {
		t.Fatalf("server received protocol %d and payload %q", protocol, received)
	}
}

func TestDialSignalingPacketAndServiceStream(t *testing.T) {
	serverKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(server) error = %v", err)
	}
	clientKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(client) error = %v", err)
	}
	serverListener, err := (&ListenConfig{
		CipherMode:     CipherModePlaintext,
		SecurityPolicy: allowAllPolicy{},
	}).Listen(serverKey)
	if err != nil {
		t.Fatalf("Listen error = %v", err)
	}
	defer serverListener.Close()
	var remoteAddress atomic.Value
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteAddress.Store(r.RemoteAddr)
		// Public proxy headers cannot replace the observed socket address.
		r.Header.Set("X-Gizclaw-Client-IP", "203.0.113.99")
		r.Header.Set("X-Forwarded-For", "203.0.113.99")
		r.Header.Set("Forwarded", "for=203.0.113.99")
		serverListener.SignalingHandler().ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var dialTiming DialTiming
	timingCalls := 0
	clientListener, clientConn, err := Dial(ctx, clientKey, serverKey.Public, DialConfig{
		SignalingURL:   httpServer.URL + SignalingPath,
		CipherMode:     CipherModePlaintext,
		SecurityPolicy: allowAllPolicy{},
		OnTiming: func(timing DialTiming) {
			dialTiming = timing
			timingCalls++
		},
	})
	if err != nil {
		t.Fatalf("Dial error = %v", err)
	}
	defer clientListener.Close()
	defer clientConn.Close()
	if timingCalls != 1 || dialTiming.Attempts != 1 || dialTiming.Total <= 0 || dialTiming.PeerConnectionConstruction <= 0 ||
		dialTiming.HTTPSignaling <= 0 || dialTiming.SetRemoteDescription <= 0 ||
		dialTiming.ICEConnected <= 0 || dialTiming.DTLSConnected <= 0 || dialTiming.DataChannelReady <= 0 ||
		dialTiming.SelectedCandidatePair == nil {
		t.Fatalf("Dial timing calls=%d timing=%+v", timingCalls, dialTiming)
	}
	if pair := dialTiming.SelectedCandidatePair; pair.Local.AddressFamily == "" ||
		pair.Remote.AddressFamily == "" || pair.Local.Component == 0 || pair.Remote.Component == 0 {
		t.Fatalf("selected candidate pair = %+v", pair)
	}

	serverConn := acceptConn(t, serverListener)
	defer serverConn.Close()
	if want, _ := remoteAddress.Load().(string); serverConn.PeerInfo().Endpoint.String() != want {
		t.Fatalf("server endpoint = %v, want signaling source %s", serverConn.PeerInfo().Endpoint, want)
	}

	if _, err := clientConn.Write(0x42, []byte("packet")); err != nil {
		t.Fatalf("client packet Write error = %v", err)
	}
	buf := make([]byte, 64)
	proto, n, err := serverConn.Read(buf)
	if err != nil {
		t.Fatalf("server packet Read error = %v", err)
	}
	if proto != 0x42 || string(buf[:n]) != "packet" {
		t.Fatalf("server packet proto=%d payload=%q", proto, string(buf[:n]))
	}

	opusFrame := []byte{0x00, 0xaa, 0xbb}
	if _, err := clientConn.Write(giznet.ProtocolOpusPacket, opusFrame); err != nil {
		t.Fatalf("client opus Write error = %v", err)
	}
	proto, payload := readDirectPacketWithTimeout(t, serverConn)
	if proto != giznet.ProtocolOpusPacket {
		t.Fatalf("server opus proto=%d, want %d", proto, giznet.ProtocolOpusPacket)
	}
	if string(payload) != string(opusFrame) {
		t.Fatalf("server opus frame = %v, want %v", payload, opusFrame)
	}

	service := serverConn.ListenService(100)
	clientStream, err := clientConn.Dial(100)
	if err != nil {
		t.Fatalf("client Dial(service) error = %v", err)
	}
	defer clientStream.Close()
	serverStreamCh := make(chan any, 1)
	go func() {
		s, err := service.Accept()
		if err != nil {
			serverStreamCh <- err
			return
		}
		serverStreamCh <- s
	}()
	var serverStream any
	select {
	case serverStream = <-serverStreamCh:
	case <-time.After(5 * time.Second):
		t.Fatal("server service Accept timeout")
	}
	if err, ok := serverStream.(error); ok {
		t.Fatalf("server service Accept error = %v", err)
	}
	accepted := serverStream.(interface {
		Read([]byte) (int, error)
		Write([]byte) (int, error)
		Close() error
	})
	defer accepted.Close()
	if _, err := clientStream.Write([]byte("hello stream")); err != nil {
		t.Fatalf("client stream Write error = %v", err)
	}
	n, err = accepted.Read(buf)
	if err != nil {
		t.Fatalf("server stream Read error = %v", err)
	}
	if string(buf[:n]) != "hello stream" {
		t.Fatalf("server stream payload = %q", string(buf[:n]))
	}
	contextService := serverConn.ListenService(101)
	contextStream, err := clientConn.DialContext(ctx, 101)
	if err != nil {
		t.Fatalf("client DialContext(service) error = %v", err)
	}
	defer contextStream.Close()
	contextAccepted, err := contextService.Accept()
	if err != nil {
		t.Fatalf("server context service Accept error = %v", err)
	}
	defer contextAccepted.Close()
	clientInfo := clientConn.PeerInfo()
	serverInfo := serverConn.PeerInfo()
	minimumBytes := uint64(len("packet") + len(opusFrame) + len("hello stream"))
	if clientInfo == nil || clientInfo.TxBytes < minimumBytes {
		t.Fatalf("client TxBytes = %#v, want at least %d", clientInfo, minimumBytes)
	}
	if serverInfo == nil || serverInfo.RxBytes < minimumBytes {
		t.Fatalf("server RxBytes = %#v, want at least %d", serverInfo, minimumBytes)
	}
	diagnostics := clientConn.Diagnostics()
	if diagnostics.PeerConnectionState != webrtc.PeerConnectionStateConnected.String() ||
		diagnostics.ICEConnectionState != webrtc.ICEConnectionStateConnected.String() ||
		diagnostics.SCTPTransportState != webrtc.SCTPTransportStateConnected.String() ||
		diagnostics.SCTPBytesSent == 0 || diagnostics.SCTPBytesReceived == 0 {
		t.Fatalf("client parent diagnostics = %+v", diagnostics)
	}
}

func TestDialPacketDataChannelPolicyNegotiated(t *testing.T) {
	for _, test := range []struct {
		name          string
		policy        PacketDataChannelPolicy
		receiveBuffer uint32
		metricsRole   string
		wantOrdered   bool
	}{
		{name: "public client defaults"},
		{name: "edge upstream audio", policy: PacketDataChannelUnreliable, receiveBuffer: GatewaySCTPReceiveBufferSize, metricsRole: "edge"},
		{name: "ordered timed with default window", policy: PacketDataChannelOrderedTimed, wantOrdered: true},
		{name: "ordered timed with gateway window", policy: PacketDataChannelOrderedTimed, receiveBuffer: GatewaySCTPReceiveBufferSize, wantOrdered: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			serverKey, err := giznet.GenerateKeyPair()
			if err != nil {
				t.Fatal(err)
			}
			clientKey, err := giznet.GenerateKeyPair()
			if err != nil {
				t.Fatal(err)
			}
			listener, err := (&ListenConfig{CipherMode: CipherModePlaintext}).Listen(serverKey)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			httpServer := httptest.NewServer(listener.SignalingHandler())
			defer httpServer.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			clientListener, client, err := Dial(ctx, clientKey, serverKey.Public, DialConfig{
				SignalingURL:            httpServer.URL + SignalingPath,
				CipherMode:              CipherModePlaintext,
				SCTPReceiveBufferSize:   test.receiveBuffer,
				MetricsNodeRole:         test.metricsRole,
				PacketDataChannelPolicy: test.policy,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer clientListener.Close()
			defer client.Close()
			server := acceptConn(t, listener)
			defer server.Close()
			for _, peer := range []struct {
				name string
				conn *Conn
			}{{"dialer", client}, {"acceptor", server}} {
				dc := peer.conn.packetDC
				if dc == nil || dc.Ordered() != test.wantOrdered {
					t.Fatalf("%s Packet DataChannel = %v, want ordered=%t", peer.name, dc, test.wantOrdered)
				}
				if test.wantOrdered {
					if lifetime := dc.MaxPacketLifeTime(); lifetime == nil || *lifetime != 1000 || dc.MaxRetransmits() != nil {
						t.Fatalf("%s policy lifetime=%v retransmits=%v, want one second and no retransmit limit", peer.name, lifetime, dc.MaxRetransmits())
					}
				} else if retries := dc.MaxRetransmits(); retries == nil || *retries != 0 || dc.MaxPacketLifeTime() != nil {
					t.Fatalf("%s policy retransmits=%v lifetime=%v, want zero retries and no lifetime", peer.name, retries, dc.MaxPacketLifeTime())
				}
			}
			for _, pair := range [][2]*Conn{{client, server}, {server, client}} {
				payload := []byte("negotiated packet")
				if _, err := pair[0].Write(0x42, payload); err != nil {
					t.Fatal(err)
				}
				protocol, received := readDirectPacketWithTimeout(t, pair[1])
				if protocol != 0x42 || !bytes.Equal(received, payload) {
					t.Fatalf("Packet Read = %x %q, want 42 %q", protocol, received, payload)
				}
			}
		})
	}
}

func TestDialRejectsUnknownPacketDataChannelPolicyBeforeSignaling(t *testing.T) {
	key, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer httpServer.Close()
	listener, conn, err := Dial(t.Context(), key, key.Public, DialConfig{
		SignalingURL:            httpServer.URL + SignalingPath,
		PacketDataChannelPolicy: PacketDataChannelPolicy(255),
	})
	if err == nil || listener != nil || conn != nil || calls.Load() != 0 {
		t.Fatalf("Dial = %v %v %v; signaling calls=%d, want rejection before signaling", listener, conn, err, calls.Load())
	}
}

func TestInterleavedServiceStreamsDoNotExhaustSCTPReceiveWindow(t *testing.T) {
	serverKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(server) error = %v", err)
	}
	clientKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(client) error = %v", err)
	}
	serverListener, err := (&ListenConfig{
		CipherMode:     CipherModePlaintext,
		SecurityPolicy: allowAllPolicy{},
		GatewaySCTPPeer: func(context.Context, giznet.PublicKey) bool {
			return true
		},
	}).Listen(serverKey)
	if err != nil {
		t.Fatalf("Listen error = %v", err)
	}
	defer serverListener.Close()
	httpServer := httptest.NewServer(serverListener.SignalingHandler())
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	clientListener, clientConn, err := Dial(ctx, clientKey, serverKey.Public, DialConfig{
		SignalingURL:          httpServer.URL + SignalingPath,
		CipherMode:            CipherModePlaintext,
		SecurityPolicy:        allowAllPolicy{},
		SCTPReceiveBufferSize: GatewaySCTPReceiveBufferSize,
	})
	if err != nil {
		t.Fatalf("Dial error = %v", err)
	}
	defer clientListener.Close()
	defer clientConn.Close()
	serverConn := acceptConn(t, serverListener)
	defer serverConn.Close()

	const streamCount = sctpBurstServiceStreams
	clientStreams := make([]net.Conn, streamCount)
	serverStreams := make([]net.Conn, streamCount)
	service := serverConn.ListenService(100)
	defer service.Close()
	for index := range streamCount {
		clientStreams[index], err = clientConn.Dial(100)
		if err != nil {
			t.Fatalf("Dial stream %d error = %v", index, err)
		}
		defer clientStreams[index].Close()
		serverStreams[index], err = service.Accept()
		if err != nil {
			t.Fatalf("Accept stream %d error = %v", index, err)
		}
		defer serverStreams[index].Close()
	}

	payload := bytes.Repeat([]byte{0x5a}, streamWriteHighWater)
	start := make(chan struct{})
	errorsCh := make(chan error, streamCount*2)
	var workers sync.WaitGroup
	streamDeadline, hasStreamDeadline := t.Deadline()
	if hasStreamDeadline {
		streamDeadline = streamDeadline.Add(-time.Second)
	}
	for index := range streamCount {
		if hasStreamDeadline {
			if err := clientStreams[index].SetDeadline(streamDeadline); err != nil {
				t.Fatalf("SetDeadline(client %d) error = %v", index, err)
			}
			if err := serverStreams[index].SetDeadline(streamDeadline); err != nil {
				t.Fatalf("SetDeadline(server %d) error = %v", index, err)
			}
		}
		workers.Go(func() {
			<-start
			if _, err := clientStreams[index].Write(payload); err != nil {
				errorsCh <- fmt.Errorf("write stream %d: %w", index, err)
			}
		})
		workers.Go(func() {
			<-start
			received := make([]byte, len(payload))
			if _, err := io.ReadFull(serverStreams[index], received); err != nil {
				errorsCh <- fmt.Errorf("read stream %d: %w", index, err)
				return
			}
			if !bytes.Equal(received, payload) {
				errorsCh <- fmt.Errorf("read stream %d: payload mismatch", index)
			}
		})
	}
	close(start)
	workers.Wait()
	close(errorsCh)
	for err := range errorsCh {
		t.Error(err)
	}
}

func TestServiceStreamsRotateDataChannelIDsAfterReset(t *testing.T) {
	const negotiatedStreams = uint16(8)
	serverKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(server) error = %v", err)
	}
	clientKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(client) error = %v", err)
	}
	serverListener, err := (&ListenConfig{
		CipherMode:     CipherModePlaintext,
		SecurityPolicy: allowAllPolicy{},
		API:            newLimitedSCTPAPI(negotiatedStreams),
	}).Listen(serverKey)
	if err != nil {
		t.Fatalf("Listen error = %v", err)
	}
	defer serverListener.Close()
	httpServer := httptest.NewServer(serverListener.SignalingHandler())
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clientListener, clientConn, err := Dial(ctx, clientKey, serverKey.Public, DialConfig{
		SignalingURL:   httpServer.URL + SignalingPath,
		CipherMode:     CipherModePlaintext,
		SecurityPolicy: allowAllPolicy{},
		API:            newLimitedSCTPAPI(negotiatedStreams),
	})
	if err != nil {
		t.Fatalf("Dial error = %v", err)
	}
	defer clientListener.Close()
	defer clientConn.Close()
	serverConn := acceptConn(t, serverListener)
	defer serverConn.Close()

	service := serverConn.ListenService(100)
	defer service.Close()
	type streamPair struct {
		client      net.Conn
		server      net.Conn
		dataChannel *webrtc.DataChannel
		id          uint16
	}
	openExchange := func(sequence int) streamPair {
		t.Helper()
		var clientStream net.Conn
		for {
			clientStream, err = clientConn.DialContext(ctx, 100)
			if err == nil {
				break
			}
			if !errors.Is(err, webrtc.ErrMaxDataChannelID) {
				t.Fatalf("DialContext stream %d error = %v", sequence, err)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("wait for reset-complete ID release for stream %d: %v", sequence, ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
		serverStream, err := service.Accept()
		if err != nil {
			_ = clientStream.Close()
			t.Fatalf("Accept stream %d error = %v", sequence, err)
		}
		stream, ok := clientStream.(*dataChannelConn)
		if !ok {
			_ = serverStream.Close()
			_ = clientStream.Close()
			t.Fatalf("client stream %d type = %T", sequence, clientStream)
		}
		dataChannel, ok := stream.flow.(*webrtc.DataChannel)
		if !ok || dataChannel == nil {
			_ = serverStream.Close()
			_ = clientStream.Close()
			t.Fatalf("client stream %d DataChannel = %T", sequence, stream.flow)
		}
		if dataChannel.ID() == nil {
			_ = serverStream.Close()
			_ = clientStream.Close()
			t.Fatalf("client stream %d DataChannel ID is nil", sequence)
		}
		payload := fmt.Appendf(nil, "request-%d", sequence)
		if _, err := clientStream.Write(payload); err != nil {
			_ = serverStream.Close()
			_ = clientStream.Close()
			t.Fatalf("Write stream %d error = %v", sequence, err)
		}
		received := make([]byte, len(payload))
		if _, err := io.ReadFull(serverStream, received); err != nil {
			_ = serverStream.Close()
			_ = clientStream.Close()
			t.Fatalf("Read stream %d error = %v", sequence, err)
		}
		if !bytes.Equal(received, payload) {
			t.Errorf("stream %d payload = %q, want %q", sequence, received, payload)
		}
		response := fmt.Appendf(nil, "response-%d", sequence)
		if _, err := serverStream.Write(response); err != nil {
			_ = serverStream.Close()
			_ = clientStream.Close()
			t.Fatalf("Write response %d error = %v", sequence, err)
		}
		received = make([]byte, len(response))
		if _, err := io.ReadFull(clientStream, received); err != nil {
			_ = serverStream.Close()
			_ = clientStream.Close()
			t.Fatalf("Read response %d error = %v", sequence, err)
		}
		if !bytes.Equal(received, response) {
			t.Errorf("response %d payload = %q, want %q", sequence, received, response)
		}
		return streamPair{
			client:      clientStream,
			server:      serverStream,
			dataChannel: dataChannel,
			id:          *dataChannel.ID(),
		}
	}
	closePair := func(sequence int, pair streamPair) {
		t.Helper()
		if err := pair.server.Close(); err != nil {
			t.Errorf("Close server stream %d error = %v", sequence, err)
		}
		if err := pair.client.Close(); err != nil {
			t.Errorf("Close client stream %d error = %v", sequence, err)
		}
	}

	first := openExchange(0)
	sibling := openExchange(1)
	if first.id == sibling.id {
		t.Fatalf("concurrent DataChannels share ID %d", first.id)
	}
	closePair(0, first)

	const localIDCount = int(negotiatedStreams / 2)
	var replacement *streamPair
	for sequence := 2; sequence < 2+localIDCount*2; sequence++ {
		candidate := openExchange(sequence)
		if candidate.dataChannel == first.dataChannel || candidate.dataChannel == sibling.dataChannel {
			t.Fatal("reused DataChannel object instead of opening a new channel")
		}
		if candidate.id == first.id {
			replacement = &candidate
			break
		}
		closePair(sequence, candidate)
	}
	if replacement == nil {
		t.Fatalf("DataChannel ID %d was not reused after reset completion", first.id)
	}

	siblingPayload := []byte("sibling-still-active")
	if _, err := sibling.client.Write(siblingPayload); err != nil {
		t.Fatalf("Write active sibling after ID reuse: %v", err)
	}
	received := make([]byte, len(siblingPayload))
	if _, err := io.ReadFull(sibling.server, received); err != nil {
		t.Fatalf("Read active sibling after ID reuse: %v", err)
	}
	if !bytes.Equal(received, siblingPayload) {
		t.Fatalf("active sibling payload = %q, want %q", received, siblingPayload)
	}

	closePair(100, *replacement)
	closePair(1, sibling)
	requireServiceStreamsReleased(t, serverConn, 100)
}

func TestNativeChannelsReuseResetIDsWithOrdinaryServiceSibling(t *testing.T) {
	const negotiatedStreams = uint16(8)
	client, server := nativeChannelTestPairWithAPI(t, newLimitedSCTPAPI(negotiatedStreams))
	accepted := make(chan *NativeChannel, 1)
	unregister, err := server.RegisterNativeChannelHandler("giznet/v2/tunnel/", func(channel *NativeChannel) {
		accepted <- channel
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()

	service := server.ListenService(100)
	siblingClient, err := client.Dial(100)
	if err != nil {
		t.Fatal(err)
	}
	defer siblingClient.Close()
	siblingServer, err := service.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer siblingServer.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// More than four times the locally negotiated ID count proves that native
	// opens depend on completed reset reuse instead of cumulative-open quota.
	for sequence := range int(negotiatedStreams) * 2 {
		label := fmt.Sprintf("giznet/v2/tunnel/reset-%d", sequence)
		var outbound *NativeChannel
		for {
			outbound, err = client.OpenNativeChannel(ctx, label, NativeChannelOptions{Ordered: true})
			if err == nil {
				break
			}
			if !errors.Is(err, webrtc.ErrMaxDataChannelID) {
				t.Fatalf("OpenNativeChannel %d: %v", sequence, err)
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
		inbound := <-accepted
		payload := fmt.Appendf(nil, "native-%d", sequence)
		if _, err := outbound.Write(payload); err != nil {
			t.Fatal(err)
		}
		received := make([]byte, len(payload))
		if _, err := io.ReadFull(inbound, received); err != nil || !bytes.Equal(received, payload) {
			t.Fatalf("native %d payload=%q err=%v", sequence, received, err)
		}
		if err := inbound.Close(); err != nil {
			t.Fatal(err)
		}
		if err := outbound.Close(); err != nil {
			t.Fatal(err)
		}
	}

	payload := []byte("ordinary-sibling-live")
	if _, err := siblingClient.Write(payload); err != nil {
		t.Fatal(err)
	}
	received := make([]byte, len(payload))
	if _, err := io.ReadFull(siblingServer, received); err != nil || !bytes.Equal(received, payload) {
		t.Fatalf("ordinary sibling payload=%q err=%v", received, err)
	}
}

func TestDialSignalingWithFixedICEPort(t *testing.T) {
	serverKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(server) error = %v", err)
	}
	serverListener, err := (&ListenConfig{
		ICEAddr:        freeLocalICEAddr(t),
		CipherMode:     CipherModePlaintext,
		SecurityPolicy: allowAllPolicy{},
	}).Listen(serverKey)
	if err != nil {
		t.Fatalf("Listen error = %v", err)
	}
	defer serverListener.Close()
	httpServer := httptest.NewServer(serverListener.SignalingHandler())
	defer httpServer.Close()

	for i := range 2 {
		clientKey, err := giznet.GenerateKeyPair()
		if err != nil {
			t.Fatalf("GenerateKeyPair(client %d) error = %v", i, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		clientListener, clientConn, err := Dial(ctx, clientKey, serverKey.Public, DialConfig{
			SignalingURL:   httpServer.URL + SignalingPath,
			CipherMode:     CipherModePlaintext,
			SecurityPolicy: allowAllPolicy{},
		})
		cancel()
		if err != nil {
			t.Fatalf("Dial client %d error = %v", i, err)
		}
		defer clientListener.Close()
		defer clientConn.Close()

		serverConn := acceptConn(t, serverListener)
		defer serverConn.Close()

		payload := fmt.Sprintf("fixed ice %d", i)
		if _, err := clientConn.Write(0x42, []byte(payload)); err != nil {
			t.Fatalf("client %d packet Write error = %v", i, err)
		}
		buf := make([]byte, 64)
		proto, n, err := serverConn.Read(buf)
		if err != nil {
			t.Fatalf("server packet Read client %d error = %v", i, err)
		}
		if proto != 0x42 || string(buf[:n]) != payload {
			t.Fatalf("server packet client %d proto=%d payload=%q", i, proto, string(buf[:n]))
		}
	}
}

func TestDialSignalingOverTCPOnlyICE(t *testing.T) {
	serverKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(server) error = %v", err)
	}
	clientKey, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(client) error = %v", err)
	}
	iceTCPListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen ICE TCP error = %v", err)
	}
	serverListener, err := (&ListenConfig{
		ICETCPListener:   iceTCPListener,
		PublicICETCPAddr: iceTCPListener.Addr().String(),
		CipherMode:       CipherModePlaintext,
		SecurityPolicy:   allowAllPolicy{},
	}).Listen(serverKey)
	if err != nil {
		t.Fatalf("Listen error = %v", err)
	}
	defer serverListener.Close()
	httpServer := httptest.NewServer(serverListener.SignalingHandler())
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	clientListener, clientConn, err := Dial(ctx, clientKey, serverKey.Public, DialConfig{
		API:            newTCPOnlyClientAPI(),
		SignalingURL:   httpServer.URL + SignalingPath,
		CipherMode:     CipherModePlaintext,
		SecurityPolicy: allowAllPolicy{},
	})
	if err != nil {
		t.Fatalf("Dial error = %v", err)
	}
	defer clientListener.Close()
	defer clientConn.Close()

	serverConn := acceptConn(t, serverListener)
	defer serverConn.Close()

	if _, err := clientConn.Write(0x42, []byte("tcp packet")); err != nil {
		t.Fatalf("client packet Write error = %v", err)
	}
	buf := make([]byte, 64)
	proto, n, err := serverConn.Read(buf)
	if err != nil {
		t.Fatalf("server packet Read error = %v", err)
	}
	if proto != 0x42 || string(buf[:n]) != "tcp packet" {
		t.Fatalf("server packet proto=%d payload=%q", proto, string(buf[:n]))
	}
}

func TestPacketWriteRejectsLargePayload(t *testing.T) {
	if _, err := writePacket(noopPacketRaw{}, giznet.ProtocolServiceStream, nil); !errors.Is(err, giznet.ErrPacketProtocol) {
		t.Fatalf("writePacket service-stream protocol err = %v, want %v", err, giznet.ErrPacketProtocol)
	}
	if _, err := writePacket(nil, 0x40, nil); !errors.Is(err, ErrPacketChannel) {
		t.Fatalf("writePacket nil err = %v, want %v", err, ErrPacketChannel)
	}
	payload := make([]byte, maxPacketMessageSize)
	if _, err := writePacket(noopPacketRaw{}, 0x40, payload); !errors.Is(err, giznet.ErrPacketTooLarge) {
		t.Fatalf("writePacket large err = %v, want %v", err, giznet.ErrPacketTooLarge)
	}
	payload = make([]byte, maxPacketMessageSize-1)
	raw := &recordingPacketRaw{}
	n, err := writePacket(raw, 0x40, payload)
	if err != nil {
		t.Fatalf("writePacket max payload error = %v", err)
	}
	if n != len(payload) || len(raw.writes) != maxPacketMessageSize {
		t.Fatalf("writePacket max payload n=%d write_len=%d, want %d", n, len(raw.writes), maxPacketMessageSize)
	}
}

func TestPacketIgnoresReservedProtocolsOnRead(t *testing.T) {
	for _, protocol := range []byte{0x01, 0x0f, 0x12, 0x3f} {
		t.Run(fmt.Sprintf("write_%02x", protocol), func(t *testing.T) {
			if _, err := writePacket(noopPacketRaw{}, protocol, nil); !errors.Is(err, giznet.ErrPacketProtocol) {
				t.Fatalf("writePacket reserved protocol err = %v, want %v", err, giznet.ErrPacketProtocol)
			}
		})
		t.Run(fmt.Sprintf("read_%02x", protocol), func(t *testing.T) {
			raw := &fakeStreamRaw{reads: [][]byte{{protocol, 'x'}}}
			if _, err := readPacket(raw); !errors.Is(err, errPacketProtocolIgnored) {
				t.Fatalf("readPacket reserved protocol err = %v, want ignored", err)
			}
		})
	}
}

func TestPacketReadIgnoresServiceStreamProtocol(t *testing.T) {
	raw := &fakeStreamRaw{reads: [][]byte{{giznet.ProtocolServiceStream, 'x'}}}
	if _, err := readPacket(raw); !errors.Is(err, errPacketProtocolIgnored) {
		t.Fatalf("readPacket service-stream protocol err = %v, want ignored", err)
	}
}

func TestPacketReadIgnoresOpusDataChannelProtocol(t *testing.T) {
	raw := &fakeStreamRaw{reads: [][]byte{
		{giznet.ProtocolOpusPacket, 'x'},
		{0x42, 'o', 'k'},
	}}
	if _, err := readPacket(raw); !errors.Is(err, errPacketProtocolIgnored) {
		t.Fatalf("readPacket Opus DataChannel protocol err = %v, want ignored", err)
	}
	packet, err := readPacket(raw)
	if err != nil {
		t.Fatalf("readPacket valid protocol after ignored Opus: %v", err)
	}
	if packet.protocol != 0x42 || string(packet.payload) != "ok" {
		t.Fatalf("valid packet after ignored Opus = %#v", packet)
	}
}

func newTCPOnlyClientAPI() *webrtc.API {
	settingEngine := webrtc.SettingEngine{}
	settingEngine.DetachDataChannels()
	settingEngine.SetIncludeLoopbackCandidate(true)
	settingEngine.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4})
	return webrtc.NewAPI(webrtc.WithSettingEngine(settingEngine))
}

func newLimitedSCTPAPI(streams uint16) *webrtc.API {
	settingEngine := webrtc.SettingEngine{}
	settingEngine.DetachDataChannels()
	settingEngine.SetIncludeLoopbackCandidate(true)
	settingEngine.SetSCTPNumStreams(streams, streams)
	return webrtc.NewAPI(webrtc.WithSettingEngine(settingEngine))
}

func requireServiceStreamsReleased(t *testing.T, conn *Conn, service uint64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn.serviceMu.Lock()
		inboundReservations := len(conn.inbound)
		trackedStreams := len(conn.streams[service])
		conn.serviceMu.Unlock()
		if inboundReservations == 0 && trackedStreams == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf(
				"closed streams retained inbound=%d tracked=%d, want zero",
				inboundReservations,
				trackedStreams,
			)
		}
		time.Sleep(time.Millisecond)
	}
}

func readDirectPacketWithTimeout(t *testing.T, conn *Conn) (byte, []byte) {
	t.Helper()
	type result struct {
		protocol byte
		payload  []byte
		err      error
	}
	ch := make(chan result, 1)
	go func() {
		buf := make([]byte, maxPacketMessageSize)
		protocol, n, err := conn.Read(buf)
		ch <- result{protocol: protocol, payload: append([]byte(nil), buf[:n]...), err: err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("Read error = %v", res.err)
		}
		return res.protocol, res.payload
	case <-time.After(5 * time.Second):
		t.Fatal("Read timeout")
	}
	return 0, nil
}

func acceptConn(t *testing.T, l *Listener) *Conn {
	t.Helper()
	ch := make(chan giznet.Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			errCh <- err
			return
		}
		ch <- c
	}()
	select {
	case c := <-ch:
		wc, ok := c.(*Conn)
		if !ok {
			t.Fatalf("accepted conn type = %T", c)
		}
		return wc
	case err := <-errCh:
		t.Fatalf("Accept error = %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Accept timeout")
	}
	return nil
}

func freeLocalICEAddr(t *testing.T) string {
	t.Helper()
	for range 20 {
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp: %v", err)
		}
		port := tcp.Addr().(*net.TCPAddr).Port
		udp, err := net.ListenPacket("udp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			_ = udp.Close()
			_ = tcp.Close()
			return fmt.Sprintf("127.0.0.1:%d", port)
		}
		_ = tcp.Close()
	}
	t.Fatal("could not allocate local ICE addr")
	return ""
}

type noopPacketRaw struct{}

func (noopPacketRaw) Read([]byte) (int, error)                  { return 0, nil }
func (noopPacketRaw) Write([]byte) (int, error)                 { return 0, nil }
func (noopPacketRaw) ReadDataChannel([]byte) (int, bool, error) { return 0, false, nil }
func (noopPacketRaw) WriteDataChannel([]byte, bool) (int, error) {
	return 0, nil
}
func (noopPacketRaw) Close() error                     { return nil }
func (noopPacketRaw) SetReadDeadline(time.Time) error  { return nil }
func (noopPacketRaw) SetWriteDeadline(time.Time) error { return nil }

type recordingPacketRaw struct {
	noopPacketRaw
	writes []byte
}

func (r *recordingPacketRaw) WriteDataChannel(data []byte, _ bool) (int, error) {
	r.writes = append(r.writes[:0], data...)
	return len(data), nil
}
