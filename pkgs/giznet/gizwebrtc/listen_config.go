package gizwebrtc

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/GizClaw/gizclaw-go/pkgs/giznet"
	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
)

type CipherMode string

const (
	CipherModeChaChaPoly CipherMode = "chacha_poly"
	CipherModeAES256GCM  CipherMode = "aes_256_gcm"
	CipherModePlaintext  CipherMode = "plaintext"

	listenerICEUDPReadBufferSize  = 4 * 1024 * 1024
	listenerICEUDPWriteBufferSize = 4 * 1024 * 1024
)

type iceUDPBufferSetter interface {
	SetReadBuffer(int) error
	SetWriteBuffer(int) error
}

type ListenConfig struct {
	// MetricsNodeRole identifies this listener as an application server or an
	// Edge ingress. Values other than "edge" use the application default.
	MetricsNodeRole string
	// MetricsPeerKind classifies authenticated transport identities using local
	// configuration only. Returned labels are limited to device, upstream, admin,
	// and unknown. Nil or unrecognized values use unknown.
	MetricsPeerKind func(giznet.PublicKey) string
	// API optionally supplies a preconfigured Pion API. When nil, Listen
	// builds one from the ICE and cipher settings below.
	API *webrtc.API
	// SCTPReceiveBufferSize overrides Pion's default association receive
	// window. Zero retains the Pion default.
	SCTPReceiveBufferSize uint32
	// GatewaySCTPPeer selects authenticated, admission-bounded associations
	// that need a larger SCTP receive window. It is incompatible with a
	// caller-supplied API because the alternate API must share the listener's
	// ICE muxes. The request context lets an HTTP admission layer bind the
	// selection to the reservation for this signaling request.
	GatewaySCTPPeer func(context.Context, giznet.PublicKey) bool
	// GatewaySCTPReceiveBufferSize is the receive window selected by
	// GatewaySCTPPeer. Zero uses the Edge-to-Server burst profile.
	GatewaySCTPReceiveBufferSize uint32

	// ICEAddr is the UDP/TCP bind address used for shared WebRTC ICE muxes.
	// If empty, Pion uses its default ephemeral ICE sockets.
	ICEAddr string
	// ICEUDPAddr is the UDP bind address used for the shared WebRTC ICE mux.
	// If set, it takes precedence over ICEAddr for UDP.
	ICEUDPAddr string
	// PublicICEUDPAddr is the UDP host:port advertised in answer SDP host
	// candidates when the server is behind a mapped or externally-routable
	// endpoint.
	PublicICEUDPAddr string
	// ICEUDPAddrIPv6 adds a UDP socket bound to a concrete IPv6 address.
	// When set, ICEUDPAddr (or ICEAddr) is bound as IPv4 only.
	ICEUDPAddrIPv6 string
	// PublicICEUDPAddrIPv6 rewrites IPv6 UDP host candidates in the answer.
	PublicICEUDPAddrIPv6 string
	// ICETCPAddr is the TCP bind address used for the shared WebRTC ICE mux.
	// If set, it takes precedence over ICEAddr for TCP.
	ICETCPAddr string
	// ICETCPListener is an already-bound TCP listener used for the shared
	// WebRTC ICE mux. Listen takes ownership of this listener after success and
	// closes it when the returned Listener is closed. ICETCPAddr and ICEAddr
	// must not also request a TCP bind when this is set.
	ICETCPListener net.Listener
	// PublicICETCPAddr is the TCP host:port advertised in answer SDP host
	// candidates when the server is behind a mapped or externally-routable
	// endpoint.
	PublicICETCPAddr string

	SecurityPolicy     giznet.SecurityPolicy
	PeerEventHandler   giznet.PeerEventHandler
	AggregateServices  bool
	ICEServers         []ICEServer
	ICETransportPolicy webrtc.ICETransportPolicy
	CipherMode         CipherMode
	NAT1To1IPs         []string
	ICELite            bool
}

func Listen(key *giznet.KeyPair) (*Listener, error) {
	return new(ListenConfig).Listen(key)
}

func (c *ListenConfig) Listen(key *giznet.KeyPair) (*Listener, error) {
	if key == nil {
		return nil, fmt.Errorf("gizwebrtc: nil key pair")
	}
	if c == nil {
		c = &ListenConfig{}
	}
	if err := validateICEServers(c.ICEServers); err != nil {
		return nil, err
	}
	api := c.API
	var gatewaySCTPAPI *webrtc.API
	var closers []func() error
	if api != nil && (c.SCTPReceiveBufferSize != 0 || c.GatewaySCTPPeer != nil) {
		return nil, fmt.Errorf("gizwebrtc: SCTP receive overrides require the default Pion API")
	}
	if api == nil {
		var err error
		api, gatewaySCTPAPI, closers, err = newPionAPIs(c, c.GatewaySCTPPeer != nil)
		if err != nil {
			return nil, err
		}
	}
	l := &Listener{
		key:            key,
		cfg:            *c,
		api:            api,
		gatewaySCTPAPI: gatewaySCTPAPI,
		closers:        closers,
		acceptCh:       make(chan giznet.Conn, acceptQueueSize),
		closeCh:        make(chan struct{}),
		replaySeen:     make(map[string]int64),
	}
	if l.cfg.CipherMode == "" {
		l.cfg.CipherMode = CipherModeChaChaPoly
	}
	return l, nil
}

func newPionAPI(c *ListenConfig) (*webrtc.API, []func() error, error) {
	api, _, closers, err := newPionAPIs(c, false)
	return api, closers, err
}

func newPionAPIs(c *ListenConfig, includeGatewaySCTP bool) (*webrtc.API, *webrtc.API, []func() error, error) {
	return newPionAPIsWithICEUDPBuffers(
		c,
		includeGatewaySCTP,
		listenerICEUDPReadBufferSize,
		listenerICEUDPWriteBufferSize,
	)
}

func newPionAPIsWithICEUDPBuffers(
	c *ListenConfig,
	includeGatewaySCTP bool,
	iceUDPReadBufferSize int,
	iceUDPWriteBufferSize int,
) (*webrtc.API, *webrtc.API, []func() error, error) {
	var mediaEngine webrtc.MediaEngine
	if err := mediaEngine.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    MediaStreamOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		PayloadType: 111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, nil, nil, fmt.Errorf("gizwebrtc: register opus codec: %w", err)
	}

	settingEngine := webrtc.SettingEngine{}
	settingEngine.DetachDataChannels()
	if c != nil && c.SCTPReceiveBufferSize != 0 {
		settingEngine.SetSCTPMaxReceiveBufferSize(c.SCTPReceiveBufferSize)
	}
	// SetSCTPRTOMax would also cap the established association's DATA/T3 timer
	// and cause spurious congestion-window collapse during synchronized soak
	// traffic. Limit only T1-init and T1-cookie instead.
	settingEngine.SetSCTPHandshakeRTOMax(sctpHandshakeRetransmissionTimeoutMax)
	settingEngine.SetDTLSRetransmissionInterval(dtlsRetransmissionInterval)
	settingEngine.SetICEMaxBindingRequests(iceMaxBindingRequests)
	settingEngine.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	if iceLite(c) {
		settingEngine.SetLite(true)
	}
	if ips := nat1To1IPs(c); len(ips) > 0 {
		settingEngine.SetNAT1To1IPs(ips, webrtc.ICECandidateTypeHost)
	}

	var closers []func() error
	udpAddr, tcpAddr := iceMuxAddrs(c)
	if c != nil && c.ICETCPListener != nil && tcpAddr != "" {
		return nil, nil, nil, fmt.Errorf("gizwebrtc: ICETCPListener conflicts with ICEAddr or ICETCPAddr")
	}
	var networkTypes []webrtc.NetworkType
	udpAddrIPv6 := ""
	if c != nil {
		udpAddrIPv6 = c.ICEUDPAddrIPv6
	}
	if udpAddr != "" || udpAddrIPv6 != "" {
		udpMux, udpNetworks, err := newICEUDPMux(udpAddr, udpAddrIPv6, iceUDPReadBufferSize, iceUDPWriteBufferSize)
		if err != nil {
			return nil, nil, nil, err
		}
		closers = append(closers, udpMux.Close)
		settingEngine.SetICEUDPMux(udpMux)
		networkTypes = append(networkTypes, udpNetworks...)
		if isLoopbackICEAddr(udpAddr) || isLoopbackICEAddr(udpAddrIPv6) {
			settingEngine.SetIncludeLoopbackCandidate(true)
		}
	}

	if tcpAddr != "" || (c != nil && c.ICETCPListener != nil) {
		tcpListener := net.Listener(nil)
		if c != nil {
			tcpListener = c.ICETCPListener
		}
		if tcpAddr != "" && isLoopbackICEAddr(tcpAddr) {
			settingEngine.SetIncludeLoopbackCandidate(true)
		}
		logger := logging.NewDefaultLoggerFactory().NewLogger("gizwebrtc")
		if tcpListener == nil {
			var err error
			tcpListener, err = net.Listen("tcp", tcpAddr)
			if err != nil {
				for _, closeFn := range closers {
					_ = closeFn()
				}
				return nil, nil, nil, fmt.Errorf("gizwebrtc: listen ICE TCP: %w", err)
			}
		}
		if tcpAddr == "" && isLoopbackICEAddr(tcpListener.Addr().String()) {
			settingEngine.SetIncludeLoopbackCandidate(true)
		}
		tcpMux := webrtc.NewICETCPMux(logger, tcpListener, 0)
		closers = append(closers, tcpMux.Close)
		networkTypes = append(networkTypes, webrtc.NetworkTypeTCP4)
		settingEngine.SetICETCPMux(tcpMux)
	}
	if len(networkTypes) > 0 {
		settingEngine.SetNetworkTypes(networkTypes)
	} else {
		settingEngine.SetNetworkTypes([]webrtc.NetworkType{
			webrtc.NetworkTypeUDP4,
		})
	}

	api := webrtc.NewAPI(
		webrtc.WithMediaEngine(&mediaEngine),
		webrtc.WithSettingEngine(settingEngine),
	)
	var gatewaySCTPAPI *webrtc.API
	if includeGatewaySCTP {
		gatewaySettings := settingEngine
		gatewayReceiveBufferSize := c.GatewaySCTPReceiveBufferSize
		if gatewayReceiveBufferSize == 0 {
			gatewayReceiveBufferSize = GatewaySCTPReceiveBufferSize
		}
		gatewaySettings.SetSCTPMaxReceiveBufferSize(gatewayReceiveBufferSize)
		gatewaySCTPAPI = webrtc.NewAPI(
			webrtc.WithMediaEngine(&mediaEngine),
			webrtc.WithSettingEngine(gatewaySettings),
		)
	}
	return api, gatewaySCTPAPI, closers, nil
}

func newICEUDPMux(addr, addrIPv6 string, readSize, writeSize int) (ice.UDPMux, []webrtc.NetworkType, error) {
	if addrIPv6 != "" {
		host, _, err := net.SplitHostPort(addrIPv6)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || ip.To4() != nil || ip.IsUnspecified() {
			return nil, nil, fmt.Errorf("gizwebrtc: ICE IPv6 bind must use a concrete IPv6 address: %q", addrIPv6)
		}
		ipv6Socket, err := listenICEUDP("udp6", addrIPv6, readSize, writeSize)
		if err != nil {
			return nil, nil, err
		}
		if addr == "" {
			return ipv6Socket, []webrtc.NetworkType{webrtc.NetworkTypeUDP6}, nil
		}
		ipv4Socket, err := listenICEUDP("udp4", addr, readSize, writeSize)
		if err != nil {
			_ = ipv6Socket.Close()
			return nil, nil, err
		}
		return ice.NewMultiUDPMuxDefault(ipv4Socket, ipv6Socket), []webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6}, nil
	}

	host, _, _ := net.SplitHostPort(addr)
	network := "udp"
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		network = "udp4"
	}
	mux, err := listenICEUDP(network, addr, readSize, writeSize)
	if err != nil {
		return nil, nil, err
	}
	local := mux.LocalAddr().(*net.UDPAddr)
	if local.IP.To4() != nil {
		return mux, []webrtc.NetworkType{webrtc.NetworkTypeUDP4}, nil
	}
	if local.IP.IsUnspecified() {
		return mux, []webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6}, nil
	}
	return mux, []webrtc.NetworkType{webrtc.NetworkTypeUDP6}, nil
}

func listenICEUDP(network, addr string, readSize, writeSize int) (*ice.UDPMuxDefault, error) {
	bind, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return nil, fmt.Errorf("gizwebrtc: resolve ICE UDP bind: %w", err)
	}
	socket, err := net.ListenUDP(network, bind)
	if err != nil {
		return nil, fmt.Errorf("gizwebrtc: listen ICE UDP: %w", err)
	}
	if err := configureICEUDPBuffers(socket, readSize, writeSize); err != nil {
		_ = socket.Close()
		return nil, err
	}
	return ice.NewUDPMuxDefault(ice.UDPMuxParams{
		Logger:  logging.NewDefaultLoggerFactory().NewLogger("gizwebrtc"),
		UDPConn: socket,
	}), nil
}

func configureICEUDPBuffers(conn iceUDPBufferSetter, readSize int, writeSize int) error {
	if err := conn.SetReadBuffer(readSize); err != nil {
		return fmt.Errorf("gizwebrtc: size ICE UDP read buffer: %w", err)
	}
	if err := conn.SetWriteBuffer(writeSize); err != nil {
		return fmt.Errorf("gizwebrtc: size ICE UDP write buffer: %w", err)
	}
	return nil
}

func iceLite(c *ListenConfig) bool {
	return c != nil && c.ICELite
}

func nat1To1IPs(c *ListenConfig) []string {
	if c != nil && len(c.NAT1To1IPs) > 0 {
		return c.NAT1To1IPs
	}
	return nil
}

func iceMuxAddrs(c *ListenConfig) (udpAddr string, tcpAddr string) {
	if c == nil {
		udpAddr = ""
		tcpAddr = ""
	} else {
		udpAddr = c.ICEUDPAddr
		tcpAddr = c.ICETCPAddr
		if c.ICEAddr != "" {
			if udpAddr == "" {
				udpAddr = c.ICEAddr
			}
			if tcpAddr == "" {
				tcpAddr = c.ICEAddr
			}
		}
	}
	return udpAddr, tcpAddr
}

func isLoopbackICEAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
