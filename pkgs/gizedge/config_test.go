package gizedge

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw"
	"github.com/GizClaw/gizclaw-go/pkgs/gizlog"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet/gizhttp"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet/gizwebrtc"
	"github.com/pion/turn/v4"
)

func TestPrepareWorkspaceConfigLoadsOneUpstream(t *testing.T) {
	edgeKey := testKeyPair(t, 0x11)
	upstreamKey := testKeyPair(t, 0x22)
	dir := t.TempDir()
	writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: 127.0.0.1:9821
  endpoint: edge.example.com:9821
  listen-ipv6: "[2001:db8::10]:9821"
  endpoint-ipv6: "[2001:db8::20]:9821"
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: `+upstreamKey.Public.String()+`
http:
  listeners:
    - listen: 127.0.0.1:9821
metrics:
  remote-write-url: https://prometheus.example.test/api/v1/write
  query-url: https://prometheus.example.test
  bearer-token: test-token
`)

	cfg, err := PrepareWorkspaceConfig(dir)
	if err != nil {
		t.Fatalf("PrepareWorkspaceConfig error = %v", err)
	}
	if cfg.KeyPair == nil || !cfg.KeyPair.Public.Equal(edgeKey.Public) {
		t.Fatalf("edge public key = %v, want %v", cfg.KeyPair.Public, edgeKey.Public)
	}
	if cfg.WebRTC.Listen != "127.0.0.1:9821" {
		t.Fatalf("Listen = %q", cfg.WebRTC.Listen)
	}
	if cfg.WebRTC.Endpoint != "edge.example.com:9821" {
		t.Fatalf("Endpoint = %q", cfg.WebRTC.Endpoint)
	}
	if cfg.WebRTC.ListenIPv6 != "[2001:db8::10]:9821" || cfg.WebRTC.EndpointIPv6 != "[2001:db8::20]:9821" {
		t.Fatalf("IPv6 tuples = %q, %q", cfg.WebRTC.ListenIPv6, cfg.WebRTC.EndpointIPv6)
	}
	if len(cfg.Upstreams) != 1 || cfg.Upstreams[0].Endpoint != "server-a.example.com:9820" {
		t.Fatalf("Upstreams = %+v", cfg.Upstreams)
	}
	if !cfg.Upstreams[0].PublicKey.Equal(upstreamKey.Public) {
		t.Fatalf("Upstreams[0].PublicKey = %v, want %v", cfg.Upstreams[0].PublicKey, upstreamKey.Public)
	}
	if cfg.Metrics.RemoteWriteURL != "https://prometheus.example.test/api/v1/write" ||
		cfg.Metrics.QueryURL != "https://prometheus.example.test" || cfg.Metrics.BearerToken != "test-token" {
		t.Fatalf("Metrics = %#v", cfg.Metrics)
	}
}

func TestWebRTCConfigValidateIPv6(t *testing.T) {
	defaultConfig := WebRTCConfig{Listen: "0.0.0.0:9821", Endpoint: "192.0.2.20:9821"}
	validConfig := defaultConfig
	validConfig.ListenIPv6 = "[2001:db8::10]:9821"
	validConfig.EndpointIPv6 = "[2001:db8::20]:9821"
	if err := defaultConfig.validateIPv6(); err != nil {
		t.Fatal(err)
	}
	if err := validConfig.validateIPv6(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, listen, endpoint, wantField string
	}{
		{"missing bind", "", validConfig.EndpointIPv6, "listen-ipv6"},
		{"missing endpoint", validConfig.ListenIPv6, "", "endpoint-ipv6"},
		{"wildcard bind", "[::]:9821", validConfig.EndpointIPv6, "listen-ipv6"},
		{"IPv4 endpoint", validConfig.ListenIPv6, "192.0.2.20:9821", "endpoint-ipv6"},
		{"scoped endpoint", validConfig.ListenIPv6, "[fe80::1%eth1]:9821", "endpoint-ipv6"},
		{"invalid port", validConfig.ListenIPv6, "[2001:db8::20]:0", "endpoint-ipv6"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := defaultConfig
			cfg.ListenIPv6 = test.listen
			cfg.EndpointIPv6 = test.endpoint
			if err := cfg.validateIPv6(); err == nil || !strings.Contains(err.Error(), "webrtc."+test.wantField) {
				t.Fatalf("validateIPv6() = %v, want error for %s", err, test.wantField)
			}
		})
	}
}

func TestPrepareWorkspaceConfigLoadsMultipleHTTPListenersWithTLS(t *testing.T) {
	edgeKey := testKeyPair(t, 0x71)
	upstreamKey := testKeyPair(t, 0x72)
	dir := t.TempDir()
	certFile, keyFile := writeTestTLSFiles(t, dir)
	writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: 127.0.0.1:9821
  endpoint: edge.example.com:9821
upstreams:
  - endpoint: server.example.com:9820
    public-key: `+upstreamKey.Public.String()+`
http:
  listeners:
    - listen: 127.0.0.1:9821
    - listen: 127.0.0.1:443
      tls:
        cert-file: `+certFile+`
        key-file: `+keyFile+`
`)
	cfg, err := PrepareWorkspaceConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.HTTP.Listeners) != 2 || cfg.HTTP.Listeners[1].Listen != "127.0.0.1:443" {
		t.Fatalf("HTTP listeners = %+v", cfg.HTTP.Listeners)
	}
	tlsConfig, err := cfg.HTTP.Listeners[1].TLS.tlsConfig("test")
	if err != nil || tlsConfig == nil || tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("TLS config = %+v, %v", tlsConfig, err)
	}
}

func writeTestTLSFiles(t *testing.T, dir string) (string, string) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	certificate := server.TLS.Certificates[0]
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]})
	keyDER, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func TestStartEdgeHTTPServesPlaintextAndTLSListeners(t *testing.T) {
	certFile, keyFile := writeTestTLSFiles(t, t.TempDir())
	runtime, err := startEdgeHTTP([]HTTPListenerConfig{
		{Listen: "127.0.0.1:0"},
		{Listen: "127.0.0.1:0", TLS: HTTPListenerTLSConfig{CertFile: certFile, KeyFile: keyFile}},
	}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.shutdown(time.Second) })
	plainResponse, err := http.Get("http://" + runtime.listeners[0].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = plainResponse.Body.Close()
	tlsClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // Test certificate is self-signed.
	tlsResponse, err := tlsClient.Get("https://" + runtime.listeners[1].Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = tlsResponse.Body.Close()
	if plainResponse.StatusCode != http.StatusOK || tlsResponse.StatusCode != http.StatusOK {
		t.Fatalf("listener statuses = %d, %d", plainResponse.StatusCode, tlsResponse.StatusCode)
	}
}

func TestPrepareWorkspaceConfigLoadsOrderedPluralUpstreams(t *testing.T) {
	edgeKey := testKeyPair(t, 0x12)
	first := testKeyPair(t, 0x13)
	second := testKeyPair(t, 0x14)
	dir := t.TempDir()
	writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: 127.0.0.1:9821
  endpoint: 127.0.0.1:9821
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: `+first.Public.String()+`
  - endpoint: server-b.example.com:9820
    public-key: `+second.Public.String()+`
    ice-transport-policy: relay
    ice-servers:
      - urls: [turn:192.0.2.10:3478?transport=udp]
        username: user
        credential: secret
      - urls: [turn:192.0.2.11:3478?transport=udp]
        username: user
        credential: secret
http:
  listeners:
    - listen: 127.0.0.1:9821
`)
	cfg, err := PrepareWorkspaceConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Upstreams) != 2 || !cfg.Upstreams[0].PublicKey.Equal(first.Public) || !cfg.Upstreams[1].PublicKey.Equal(second.Public) {
		t.Fatalf("ordered upstreams = %+v", cfg.Upstreams)
	}
	if cfg.Upstreams[0].ICETransportPolicy != "" || cfg.Upstreams[1].ICETransportPolicy != "relay" || len(cfg.Upstreams[1].ICEServers) != 2 {
		t.Fatalf("per-Server ICE configuration leaked or was lost: %+v", cfg.Upstreams)
	}
}

func TestConfigRejectsInvalidPluralUpstreams(t *testing.T) {
	edgeKey := testKeyPair(t, 0x15)
	first := testKeyPair(t, 0x16)
	second := testKeyPair(t, 0x17)
	base := Config{
		KeyPair: edgeKey, WebRTC: WebRTCConfig{Listen: "127.0.0.1:9821", Endpoint: "127.0.0.1:9821"},
		HTTP:    HTTPConfig{Listeners: []HTTPListenerConfig{{Listen: "127.0.0.1:9821"}}},
		Gateway: defaultGatewayConfig(),
		Upstreams: []UpstreamConfig{
			{Endpoint: "server-a.example.com:9820", PublicKey: first.Public},
			{Endpoint: "server-b.example.com:9820", PublicKey: second.Public},
		},
	}
	for _, test := range []struct {
		name string
		edit func(*Config)
		want string
	}{
		{name: "duplicate identity", edit: func(cfg *Config) { cfg.Upstreams[1].PublicKey = first.Public }, want: "public-key duplicates"},
		{name: "duplicate endpoint", edit: func(cfg *Config) { cfg.Upstreams[1].Endpoint = cfg.Upstreams[0].Endpoint }, want: "endpoint duplicates"},
		{name: "missing identity", edit: func(cfg *Config) { cfg.Upstreams[1].PublicKey = giznet.PublicKey{} }, want: "missing upstreams[1].public-key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := base
			cfg.Upstreams = append([]UpstreamConfig(nil), base.Upstreams...)
			test.edit(&cfg)
			if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validate() error = %v, want %q", err, test.want)
			}
		})
	}
	file := ConfigFile{Upstreams: &[]UpstreamConfig{}}
	if _, err := prepareConfig(Config{}, file); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("empty upstreams error = %v", err)
	}
}

func TestPrepareWorkspaceConfigIgnoresSingularUpstream(t *testing.T) {
	edgeKey := testKeyPair(t, 0x18)
	upstreamKey := testKeyPair(t, 0x19)
	dir := t.TempDir()
	writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: 0.0.0.0:9821
  endpoint: 0.0.0.0:9821
upstream:
  endpoint: ignored.example.com:1
  public-key: ignored
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: `+upstreamKey.Public.String()+`
http:
  listeners:
    - listen: 0.0.0.0:9821
`)

	cfg, err := PrepareWorkspaceConfig(dir)
	if err != nil {
		t.Fatalf("PrepareWorkspaceConfig error = %v", err)
	}
	if len(cfg.Upstreams) != 1 || cfg.Upstreams[0].Endpoint != "server-a.example.com:9820" ||
		!cfg.Upstreams[0].PublicKey.Equal(upstreamKey.Public) {
		t.Fatalf("Upstreams = %+v, want only the plural configuration", cfg.Upstreams)
	}
}

func TestPrepareWorkspaceConfigRejectsInvalidIngressPorts(t *testing.T) {
	edgeKey := testKeyPair(t, 0x23)
	upstreamKey := testKeyPair(t, 0x24)
	for _, tc := range []struct {
		name     string
		listen   string
		endpoint string
		want     string
	}{
		{name: "nonnumeric listen", listen: "127.0.0.1:http", endpoint: "192.0.2.10:9821", want: "listen port must be between 1 and 65535"},
		{name: "nonnumeric endpoint", listen: "127.0.0.1:9821", endpoint: "192.0.2.10:not-a-port", want: "endpoint port must be between 1 and 65535"},
		{name: "zero endpoint", listen: "127.0.0.1:9821", endpoint: "192.0.2.10:0", want: "endpoint port must be between 1 and 65535"},
		{name: "overflow endpoint", listen: "127.0.0.1:9821", endpoint: "192.0.2.10:65536", want: "endpoint port must be between 1 and 65535"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: `+tc.listen+`
  endpoint: `+tc.endpoint+`
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: `+upstreamKey.Public.String()+`
http:
  listeners:
    - listen: `+tc.listen+`
`)
			_, err := PrepareWorkspaceConfig(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("PrepareWorkspaceConfig error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestConfigBootstrapUpstreamURLDefaultsHTTP(t *testing.T) {
	cfg := Config{Upstreams: []UpstreamConfig{
		{Endpoint: "server-a.example.com:9822"},
		{Endpoint: "server-b.example.com:9822"},
	}}
	upstreamURL, err := cfg.BootstrapUpstreamURL()
	if err != nil {
		t.Fatalf("BootstrapUpstreamURL error = %v", err)
	}
	if got := upstreamURL.String(); got != "http://server-a.example.com:9822" {
		t.Fatalf("BootstrapUpstreamURL = %q", got)
	}
}

func TestConfigBootstrapUpstreamURLRequiresUpstreams(t *testing.T) {
	if _, err := (Config{}).BootstrapUpstreamURL(); err == nil || !strings.Contains(err.Error(), "upstreams must not be empty") {
		t.Fatalf("BootstrapUpstreamURL error = %v", err)
	}
}

func TestGatewayConfigDefaultsAndBounds(t *testing.T) {
	cfg := applyGatewayDefaults(GatewayConfig{Enabled: true})
	if cfg.MaxSessions != 30000 ||
		cfg.MaxUpstreams != 16 ||
		cfg.SessionsPerUpstream != 2048 ||
		cfg.ChannelsPerSession != 32 ||
		cfg.ChannelsPerUpstream != 8192 ||
		cfg.MaxPendingHandshakes != 64 ||
		cfg.SessionBufferBytes != 1<<20 ||
		cfg.IdleTimeout != 5*time.Minute ||
		cfg.DrainTimeout != 30*time.Second {
		t.Fatalf("gateway defaults = %+v", cfg)
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("default gateway validation error = %v", err)
	}
	tests := []struct {
		name   string
		change func(*GatewayConfig)
		want   string
	}{
		{name: "pool capacity", change: func(cfg *GatewayConfig) {
			cfg.MaxUpstreams = 1
		}, want: "pool capacity"},
		{name: "session cap", change: func(cfg *GatewayConfig) {
			cfg.SessionsPerUpstream = 2049
		}, want: "sessions-per-upstream"},
		{name: "session channels", change: func(cfg *GatewayConfig) {
			cfg.ChannelsPerSession = 2
		}, want: "channels-per-session"},
		{name: "association channels", change: func(cfg *GatewayConfig) {
			cfg.ChannelsPerUpstream = 3*cfg.SessionsPerUpstream - 1
		}, want: "channels-per-upstream"},
		{name: "pending", change: func(cfg *GatewayConfig) {
			cfg.MaxPendingHandshakes = 0
		}, want: "max-pending-handshakes"},
		{name: "pending router cap", change: func(cfg *GatewayConfig) {
			cfg.MaxPendingHandshakes = 2049
		}, want: "max-pending-handshakes"},
		{name: "buffer", change: func(cfg *GatewayConfig) {
			cfg.SessionBufferBytes = 1
		}, want: "session-buffer-bytes"},
		{name: "idle", change: func(cfg *GatewayConfig) {
			cfg.IdleTimeout = 0
		}, want: "idle-timeout"},
		{name: "drain", change: func(cfg *GatewayConfig) {
			cfg.DrainTimeout = 0
		}, want: "drain-timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			invalid := cfg
			tt.change(&invalid)
			if err := invalid.validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validation error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestParseConfigDataRejectsLegacyGatewayAddresses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		value string
		want  string
	}{
		{name: "listen value", key: "ice-udp-listen", value: "0.0.0.0:9824", want: "webrtc.listen"},
		{name: "listen empty", key: "ice-udp-listen", value: `""`, want: "webrtc.listen"},
		{name: "listen null", key: "ice-udp-listen", value: "null", want: "webrtc.listen"},
		{name: "endpoint value", key: "public-ice-udp", value: "192.0.2.10:9824", want: "webrtc.endpoint"},
		{name: "endpoint empty", key: "public-ice-udp", value: `""`, want: "webrtc.endpoint"},
		{name: "endpoint null", key: "public-ice-udp", value: "null", want: "webrtc.endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfigData([]byte("gateway:\n  " + tc.key + ": " + tc.value + "\n"))
			if err == nil || !strings.Contains(err.Error(), "gateway."+tc.key) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("parseConfigData error = %v, want key and replacement", err)
			}
		})
	}
}

func TestParseConfigDataRejectsRemovedTopLevelWebRTCFields(t *testing.T) {
	for _, field := range []string{"listen", "endpoint"} {
		t.Run(field, func(t *testing.T) {
			_, err := parseConfigData([]byte(field + ": 0.0.0.0:9821\n"))
			want := "top-level " + field + " was removed; use webrtc." + field
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("parseConfigData error = %v, want %q", err, want)
			}
		})
	}
}

func TestGatewayConfigRejectsRetiredTunnelKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{name: "streams", yaml: "gateway:\n  streams-per-upstream: 8192\n", want: "use gateway.channels-per-upstream"},
		{name: "envelope", yaml: "gateway:\n  delegated-envelope-validity: 30s\n", want: "is retired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfigData([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("parseConfigData error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestParseConfigDataKeepsUnknownKeysPermissive(t *testing.T) {
	if _, err := parseConfigData([]byte("gateway:\n  future-setting: true\n")); err != nil {
		t.Fatalf("parseConfigData unknown key error = %v", err)
	}
}

func TestPublicGatewayICEAddr(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint string
		want     string
	}{
		{name: "IPv4", endpoint: "192.0.2.10:9821", want: "192.0.2.10:9821"},
		{name: "IPv6", endpoint: "[2001:db8::10]:9821", want: "[2001:db8::10]:9821"},
		{name: "hostname", endpoint: "edge.example.com:9821"},
		{name: "unspecified IPv4", endpoint: "0.0.0.0:9821"},
		{name: "unspecified IPv6", endpoint: "[::]:9821"},
		{name: "nonnumeric port", endpoint: "192.0.2.10:not-a-port"},
		{name: "zero port", endpoint: "192.0.2.10:0"},
		{name: "invalid", endpoint: "not-an-endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := publicGatewayICEAddr(tc.endpoint); got != tc.want {
				t.Fatalf("publicGatewayICEAddr(%q) = %q, want %q", tc.endpoint, got, tc.want)
			}
		})
	}
}

func TestPrepareWorkspaceConfigLoadsWebRTC(t *testing.T) {
	edgeKey := testKeyPair(t, 0x33)
	upstreamKey := testKeyPair(t, 0x44)
	dir := t.TempDir()
	writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: 0.0.0.0:9821
  endpoint: edge.example.com:443
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: `+upstreamKey.Public.String()+`
http:
  listeners:
    - listen: 0.0.0.0:9821
`)

	cfg, err := PrepareWorkspaceConfig(dir)
	if err != nil {
		t.Fatalf("PrepareWorkspaceConfig error = %v", err)
	}
	if cfg.WebRTC.Listen != "0.0.0.0:9821" {
		t.Fatalf("Listen = %q", cfg.WebRTC.Listen)
	}
	if cfg.WebRTC.Endpoint != "edge.example.com:443" {
		t.Fatalf("Endpoint = %q", cfg.WebRTC.Endpoint)
	}
}

func TestPrepareWorkspaceConfigRejectsMissingOrInvalidFields(t *testing.T) {
	edgeKey := testKeyPair(t, 0x55)
	upstreamKey := testKeyPair(t, 0x66)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "missing identity",
			body: `
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: ` + upstreamKey.Public.String() + `
`,
			want: "identity.private-key",
		},
		{
			name: "missing upstream endpoint",
			body: `
identity:
  private-key: ` + edgeKey.Private.String() + `
webrtc:
  listen: 0.0.0.0:9821
  endpoint: 0.0.0.0:9821
upstreams:
  - public-key: ` + upstreamKey.Public.String() + `
http:
  listeners:
    - listen: 0.0.0.0:9821
`,
			want: "upstreams[0].endpoint",
		},
		{
			name: "missing WebRTC listen",
			body: `
identity:
  private-key: ` + edgeKey.Private.String() + `
webrtc:
  endpoint: 0.0.0.0:9821
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: ` + upstreamKey.Public.String() + `
http:
  listeners:
    - listen: 0.0.0.0:9821
`,
			want: "webrtc.listen is required",
		},
		{
			name: "missing WebRTC endpoint",
			body: `
identity:
  private-key: ` + edgeKey.Private.String() + `
webrtc:
  listen: 0.0.0.0:9821
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: ` + upstreamKey.Public.String() + `
http:
  listeners:
    - listen: 0.0.0.0:9821
`,
			want: "webrtc.endpoint is required",
		},
		{
			name: "missing upstream public key",
			body: `
identity:
  private-key: ` + edgeKey.Private.String() + `
webrtc:
  listen: 0.0.0.0:9821
  endpoint: 0.0.0.0:9821
upstreams:
  - endpoint: server-a.example.com:9820
http:
  listeners:
    - listen: 0.0.0.0:9821
`,
			want: "upstreams[0].public-key",
		},
		{
			name: "removed top-level TLS",
			body: `
identity:
  private-key: ` + edgeKey.Private.String() + `
webrtc:
  listen: 0.0.0.0:9821
  endpoint: 0.0.0.0:9821
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: ` + upstreamKey.Public.String() + `
tls:
  cert-source: acme
`,
			want: "top-level tls was removed",
		},
		{
			name: "missing HTTP listeners",
			body: `
identity:
  private-key: ` + edgeKey.Private.String() + `
webrtc:
  listen: 0.0.0.0:9821
  endpoint: 0.0.0.0:9821
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: ` + upstreamKey.Public.String() + `
`,
			want: "http.listeners is required",
		},
		{
			name: "empty HTTP listeners",
			body: `
identity:
  private-key: ` + edgeKey.Private.String() + `
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: ` + upstreamKey.Public.String() + `
http:
  listeners: []
`,
			want: "http.listeners must not be empty",
		},
		{
			name: "partial listener TLS",
			body: `
identity:
  private-key: ` + edgeKey.Private.String() + `
webrtc:
  listen: 0.0.0.0:9821
  endpoint: 0.0.0.0:9821
upstreams:
  - endpoint: server-a.example.com:9820
    public-key: ` + upstreamKey.Public.String() + `
http:
  listeners:
    - listen: 0.0.0.0:9821
      tls:
        cert-file: cert.pem
`,
			want: "requires cert-file and key-file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeConfig(t, dir, tc.body)
			if _, err := PrepareWorkspaceConfig(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("PrepareWorkspaceConfig err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestServeContextForwardsToUpstreamGizHTTP(t *testing.T) {
	edgeKey := testKeyPair(t, 0x77)
	upstreamKey := testKeyPair(t, 0x78)
	upstreamListener, err := (&gizwebrtc.ListenConfig{
		SecurityPolicy: edgeTestSecurityPolicy{
			allowService: func(_ giznet.PublicKey, service uint64) bool {
				return service == gizclaw.ServiceEdgeHTTP
			},
		},
	}).Listen(upstreamKey)
	if err != nil {
		t.Fatalf("Listen upstream: %v", err)
	}
	defer upstreamListener.Close()
	signaling := newTestUpstreamSignalingServer(upstreamListener.SignalingHandler())
	defer signaling.Close()

	accepted := make(chan error, 1)
	go func() {
		conn, err := upstreamListener.Accept()
		if err != nil {
			accepted <- err
			return
		}
		server := gizhttp.NewServer(conn, gizclaw.ServiceEdgeHTTP, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/server-info" {
				t.Errorf("path = %q", r.URL.Path)
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		accepted <- server.Serve()
	}()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("newLocalListener: %v", err)
	}
	listenAddr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("close probe listener: %v", err)
	}

	dir := t.TempDir()
	writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: `+listenAddr+`
  endpoint: `+listenAddr+`
upstreams:
  - endpoint: `+signaling.URL+`
    public-key: `+upstreamKey.Public.String()+`
http:
  listeners:
    - listen: `+listenAddr+`
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeContext(ctx, dir)
	}()
	var lastErr error
	for range 100 {
		resp, err := http.Get("http://" + listenAddr + "/server-info")
		if err == nil {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			cancel()
			if serveErr := <-errCh; serveErr != nil {
				t.Fatalf("ServeContext shutdown error = %v", serveErr)
			}
			if upstreamErr := <-accepted; upstreamErr != nil {
				t.Fatalf("upstream gizhttp server error = %v", upstreamErr)
			}
			return
		}
		lastErr = err
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("edge did not serve request: %v", lastErr)
}

func TestShutdownHTTPServerBoundsActiveStreams(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen error = %v", err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	server := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		enteredOnce.Do(func() {
			close(entered)
		})
		<-release
	})}
	errCh := make(chan error, 1)
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
			err = nil
		}
		errCh <- err
	}()

	reqErr := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String())
		if resp != nil {
			_ = resp.Body.Close()
		}
		reqErr <- err
	}()

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	start := time.Now()
	err = shutdownHTTPServer(server, errCh, 10*time.Millisecond)
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdownHTTPServer error = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shutdownHTTPServer took %s, want bounded shutdown", elapsed)
	}
	select {
	case <-reqErr:
	case <-time.After(time.Second):
		t.Fatal("request did not unblock")
	}
}

func TestUpstreamTransportReconnectsAfterClosedConn(t *testing.T) {
	edgeKey := testKeyPair(t, 0x79)
	upstreamKey := testKeyPair(t, 0x7a)
	var mu sync.Mutex
	var signalingHandler http.Handler
	var loginRequests int
	var signalingRequests int
	signaling := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			mu.Lock()
			loginRequests++
			mu.Unlock()
			http.Error(w, "edge should not login before signaling", http.StatusInternalServerError)
			return
		}
		if r.URL.Path == gizwebrtc.SignalingPath {
			mu.Lock()
			signalingRequests++
			mu.Unlock()
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("signaling Authorization = %q, want signed offer without bearer session", got)
				http.Error(w, "unexpected bearer session", http.StatusUnauthorized)
				return
			}
			if got := r.Header.Get("X-Giznet-Public-Key"); got != edgeKey.Public.String() {
				t.Errorf("signaling X-Giznet-Public-Key = %q, want edge public key", got)
				http.Error(w, "missing signed offer public key", http.StatusUnauthorized)
				return
			}
		}
		mu.Lock()
		handler := signalingHandler
		mu.Unlock()
		if handler == nil {
			http.Error(w, "no signaling handler", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(signaling.Close)

	cfg := Config{
		KeyPair: edgeKey,
		selectedUpstream: UpstreamConfig{
			Endpoint:  signaling.URL,
			PublicKey: upstreamKey.Public,
		},
	}
	upstreamURL, err := cfg.selectedUpstreamURL()
	if err != nil {
		t.Fatalf("UpstreamURL error = %v", err)
	}
	type testUpstream struct {
		name     string
		listener giznet.Listener
		connCh   chan giznet.Conn
		doneCh   chan struct{}

		mu       sync.Mutex
		conn     giznet.Conn
		serveErr error
	}
	startUpstream := func(name, body string) *testUpstream {
		t.Helper()
		upstreamListener, err := (&gizwebrtc.ListenConfig{
			SecurityPolicy: edgeTestSecurityPolicy{
				allowService: func(_ giznet.PublicKey, service uint64) bool {
					return service == gizclaw.ServiceEdgeHTTP
				},
			},
		}).Listen(upstreamKey)
		if err != nil {
			t.Fatalf("Listen upstream: %v", err)
		}
		mu.Lock()
		signalingHandler = upstreamListener.SignalingHandler()
		mu.Unlock()

		upstream := &testUpstream{
			name:     name,
			listener: upstreamListener,
			connCh:   make(chan giznet.Conn, 1),
			doneCh:   make(chan struct{}),
		}
		go func() {
			defer close(upstream.doneCh)
			conn, err := upstreamListener.Accept()
			if err != nil {
				upstream.mu.Lock()
				upstream.serveErr = err
				upstream.mu.Unlock()
				return
			}
			upstream.mu.Lock()
			upstream.conn = conn
			upstream.mu.Unlock()
			upstream.connCh <- conn
			server := gizhttp.NewServer(conn, gizclaw.ServiceEdgeHTTP, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			err = server.Serve()
			upstream.mu.Lock()
			upstream.serveErr = err
			upstream.mu.Unlock()
		}()
		t.Cleanup(func() {
			upstream.mu.Lock()
			conn := upstream.conn
			upstream.mu.Unlock()
			if conn != nil {
				_ = conn.Close()
			}
			_ = upstream.listener.Close()
			select {
			case <-upstream.doneCh:
				upstream.mu.Lock()
				err := upstream.serveErr
				upstream.mu.Unlock()
				if err != nil && !errors.Is(err, giznet.ErrClosed) {
					t.Errorf("%s upstream shutdown error = %v", upstream.name, err)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("%s upstream shutdown timed out", upstream.name)
			}
		})
		return upstream
	}
	waitUpstreamConn := func(upstream *testUpstream) giznet.Conn {
		t.Helper()
		select {
		case conn := <-upstream.connCh:
			return conn
		case <-upstream.doneCh:
			upstream.mu.Lock()
			err := upstream.serveErr
			upstream.mu.Unlock()
			t.Fatalf("%s upstream accept error = %v", upstream.name, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s upstream accept timed out", upstream.name)
		}
		return nil
	}

	first := startUpstream("first", "first")
	ctx := t.Context()
	transport, err := newUpstreamTransport(ctx, cfg, upstreamURL, nil)
	if err != nil {
		t.Fatalf("newUpstreamTransport error = %v", err)
	}
	defer transport.Close()

	firstConn := waitUpstreamConn(first)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	if got := edgeHTTPGetBody(t, client); got != "first" {
		t.Fatalf("first body = %q", got)
	}

	second := startUpstream("second", "second")
	transport.mu.Lock()
	staleConn := transport.conn
	transport.mu.Unlock()
	if staleConn == nil {
		t.Fatal("transport client connection = nil")
	}
	if err := staleConn.Close(); err != nil {
		t.Fatalf("close stale transport connection: %v", err)
	}
	if got := edgeHTTPGetBody(t, client); got != "second" {
		t.Fatalf("second body = %q", got)
	}
	secondConn := waitUpstreamConn(second)
	if firstConn == secondConn {
		t.Fatal("replacement upstream reused the first connection")
	}
	mu.Lock()
	gotLogins := loginRequests
	gotSignaling := signalingRequests
	mu.Unlock()
	if gotLogins != 0 {
		t.Fatalf("login requests = %d, want 0", gotLogins)
	}
	if gotSignaling != 2 {
		t.Fatalf("signaling requests = %d, want 2", gotSignaling)
	}
}

func TestUpstreamTransportKeepsHealthyConnectionOnCanceledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://gizclaw/server-info", nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext error = %v", err)
	}
	conn := &failingGiznetConn{dialErr: context.Canceled, state: giznet.PeerStateEstablished}
	transport := &upstreamTransport{conn: conn, connEpoch: 1}

	if _, err := transport.RoundTrip(req); err == nil {
		t.Fatal("RoundTrip error = nil, want canceled request error")
	}
	if conn.closed {
		t.Fatal("canceled request closed the healthy shared upstream conn")
	}
	if transport.conn != conn {
		t.Fatal("canceled request cleared the healthy shared upstream conn")
	}
}

func TestUpstreamTransportResetsHealthyConnectionOnServerInfoDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://gizclaw/server-info", nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext error = %v", err)
	}
	conn := &failingGiznetConn{state: giznet.PeerStateEstablished}
	transport := &upstreamTransport{conn: conn, connEpoch: 1}

	if _, err := transport.RoundTrip(req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RoundTrip error = %v, want deadline exceeded", err)
	}
	if !conn.closed || transport.conn != nil {
		t.Fatalf("timed-out discovery retained upstream: closed=%t conn=%v", conn.closed, transport.conn)
	}
}

func TestUpstreamTransportResetsClosedConnectionOnCanceledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://gizclaw/server-info", nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext error = %v", err)
	}
	conn := &failingGiznetConn{dialErr: giznet.ErrConnClosed, state: giznet.PeerStateOffline}
	selector, err := newUpstreamRelaySelector(testUpstreamRelayConfig(t))
	if err != nil {
		t.Fatalf("newUpstreamRelaySelector error = %v", err)
	}
	transport := &upstreamTransport{
		ctx:          context.Background(),
		conn:         conn,
		relayAttempt: selector.markSuccess(0),
		connEpoch:    1,
	}

	if _, err := transport.RoundTrip(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("RoundTrip error = %v, want context canceled", err)
	}
	if !conn.closed || transport.conn != nil {
		t.Fatalf("closed upstream remained cached: closed=%t conn=%v", conn.closed, transport.conn)
	}
	if selector.members[0].failures != 0 {
		t.Fatal("canceled request penalized its relay")
	}
}

func TestUpstreamTransportReportsPhysicalRelayFailure(t *testing.T) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://gizclaw/login", nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext error = %v", err)
	}
	conn := &failingGiznetConn{dialErr: giznet.ErrConnClosed, state: giznet.PeerStateOffline}
	selector, err := newUpstreamRelaySelector(testUpstreamRelayConfig(t))
	if err != nil {
		t.Fatalf("newUpstreamRelaySelector error = %v", err)
	}
	transport := &upstreamTransport{
		ctx:          context.Background(),
		conn:         conn,
		relayAttempt: selector.markSuccess(0),
		connEpoch:    1,
	}

	if _, err := transport.RoundTrip(req); !errors.Is(err, giznet.ErrConnClosed) {
		t.Fatalf("RoundTrip error = %v, want giznet.ErrConnClosed", err)
	}
	if selector.members[0].failures != 1 {
		t.Fatalf("relay failure count = %d, want 1", selector.members[0].failures)
	}
}

func TestUpstreamTransportDoesNotResetReplacementConnection(t *testing.T) {
	replacement := &failingGiznetConn{state: giznet.PeerStateEstablished}
	transport := &upstreamTransport{conn: replacement, connEpoch: 2}
	transport.resetConn(1, false)
	if replacement.closed || transport.conn != replacement {
		t.Fatal("stale request reset the replacement upstream connection")
	}
}

func edgeHTTPGetBody(t *testing.T, client *http.Client) string {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://gizclaw/server-info", nil)
	if err != nil {
		t.Fatalf("http.NewRequest error = %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do error = %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, string(body))
	}
	return string(body)
}

type failingGiznetConn struct {
	dialErr   error
	readErr   error
	closed    bool
	state     giznet.PeerState
	publicKey giznet.PublicKey
}

func (c *failingGiznetConn) Dial(uint64) (net.Conn, error) {
	return nil, c.dialErr
}

func (c *failingGiznetConn) DialContext(ctx context.Context, _ uint64) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, c.dialErr
}

func (c *failingGiznetConn) ListenService(uint64) giznet.ServiceListener {
	return nil
}

func (c *failingGiznetConn) CloseService(uint64) error       { return nil }
func (c *failingGiznetConn) Read([]byte) (byte, int, error)  { return 0, 0, c.readErr }
func (c *failingGiznetConn) Write(byte, []byte) (int, error) { return 0, nil }
func (c *failingGiznetConn) PublicKey() giznet.PublicKey     { return c.publicKey }
func (c *failingGiznetConn) PeerInfo() *giznet.PeerInfo      { return &giznet.PeerInfo{State: c.state} }

func (c *failingGiznetConn) Close() error {
	if c.closed {
		return errors.New("already closed")
	}
	c.closed = true
	return nil
}

func TestEdgeCORSHandlerHandlesBrowserPreflight(t *testing.T) {
	called := false
	handler := edgeCORSHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))

	req := httptest.NewRequest(http.MethodOptions, "/gizclaw/v1/api-keys/key_0123456789012345678901", nil)
	req.Header.Set("Origin", "wails://wails.localhost")
	req.Header.Set("Access-Control-Request-Method", http.MethodDelete)
	req.Header.Set("Access-Control-Request-Headers", "authorization,content-type,x-giznet-nonce,x-giznet-public-key,x-giznet-timestamp")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if called {
		t.Fatal("preflight should not reach upstream proxy")
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "wails://wails.localhost" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Authorization") || !strings.Contains(got, "X-Request-ID") || strings.Contains(got, "X-Public-Key") {
		t.Fatalf("Access-Control-Allow-Headers = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, "X-Request-ID") {
		t.Fatalf("Access-Control-Expose-Headers = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "GET,POST,PUT,DELETE,OPTIONS" {
		t.Fatalf("Access-Control-Allow-Methods = %q", got)
	}
}

func TestEdgeCORSHandlerAllowsDevicePUTWithoutBypassingAuthorization(t *testing.T) {
	const path = "/gizclaw/v1/device/volume"
	const origin = "http://127.0.0.1:40000"
	const body = `{"volume":50}`
	forwarded := 0
	handler := edgeIngressHandler(newPeerHTTPProxy("edge.example.com:9821", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		forwarded++
		if req.Method != http.MethodPut || req.URL.Path != path {
			t.Fatalf("forwarded request = %s %s", req.Method, req.URL.Path)
		}
		payload, err := io.ReadAll(req.Body)
		if err != nil || string(payload) != body {
			t.Fatalf("forwarded body = %q, err=%v", payload, err)
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatal("Edge added an authorization credential")
		}
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header: http.Header{
				"Access-Control-Allow-Origin":      []string{"https://upstream.invalid"},
				"Access-Control-Allow-Methods":     []string{"GET"},
				"Access-Control-Allow-Credentials": []string{"true"},
			},
			Body:    io.NopCloser(strings.NewReader("authentication required")),
			Request: req,
		}, nil
	})), nil)
	preflight := httptest.NewRequest(http.MethodOptions, path, nil)
	preflight.Header.Set("Origin", origin)
	preflight.Header.Set("Access-Control-Request-Method", http.MethodPut)
	preflight.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, preflight)
	if rec.Code != http.StatusNoContent || forwarded != 0 {
		t.Fatalf("preflight = %d, forwarded=%d", rec.Code, forwarded)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, http.MethodPut) {
		t.Fatalf("PUT absent from preflight methods: %q", got)
	}
	request := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	request.Header.Set("Origin", origin)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusUnauthorized || forwarded != 1 {
		t.Fatalf("PUT = %d, forwarded=%d", rec.Code, forwarded)
	}
	if got := rec.Result().Header.Values("Access-Control-Allow-Origin"); len(got) != 1 || got[0] != origin {
		t.Fatalf("unauthorized PUT CORS origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, http.MethodPut) {
		t.Fatalf("upstream replaced Edge PUT methods: %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("upstream credential policy leaked: %q", got)
	}
	if got := rec.Body.String(); got != "authentication required" {
		t.Fatalf("upstream unauthorized body changed: %q", got)
	}
}

func TestEdgeIngressHandlerAddsCORSHeadersToGatewayErrors(t *testing.T) {
	fallbackCalled := false
	handler := edgeIngressHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		fallbackCalled = true
	}), &Gateway{})
	req := httptest.NewRequest(http.MethodPost, gizwebrtc.SignalingPath, nil)
	req.Header.Set("Origin", "https://app.example.com")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if fallbackCalled {
		t.Fatal("gateway forwarded an unidentified signaling offer")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") {
		t.Fatalf("Vary = %q", got)
	}
}

func TestEdgeCORSHandlerAddsHeadersToForwardedRequests(t *testing.T) {
	handler := edgeIngressHandler(newPeerHTTPProxy("edge.example.com:9821", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		header := http.Header{}
		header.Add("Access-Control-Allow-Origin", "https://upstream.example")
		header.Add("Access-Control-Allow-Origin", "https://duplicate.example")
		header.Set("Access-Control-Allow-Methods", "GET")
		header.Set("Access-Control-Allow-Credentials", "true")
		header.Set("Access-Control-Max-Age", "600")
		header["access-control-allow-private-network"] = []string{"true"}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    req,
		}, nil
	})), nil)

	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	req.Header.Set("Origin", "wails://wails.localhost")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Result().Header.Values("Access-Control-Allow-Origin"); len(got) != 1 || got[0] != "wails://wails.localhost" {
		t.Fatalf("Access-Control-Allow-Origin values = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, http.MethodDelete) {
		t.Fatalf("Access-Control-Allow-Methods = %q, want edge methods", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("Access-Control-Allow-Credentials = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Max-Age"); got != "" {
		t.Fatalf("Access-Control-Max-Age = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Private-Network"); got != "" {
		t.Fatalf("Access-Control-Allow-Private-Network = %q", got)
	}
}

func TestEdgeCORSHandlerAddsHeadersToProxyErrors(t *testing.T) {
	handler := edgeIngressHandler(newPeerHTTPProxy("edge.example.com:9821", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("upstream unavailable")
	})), nil)
	req := httptest.NewRequest(http.MethodGet, "/server-info", nil)
	req.Header.Set("Origin", "https://any.example")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("GET status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://any.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
}

func TestEdgeProxyRewritesServerInfoEndpoint(t *testing.T) {
	handler := edgeIngressHandler(newPeerHTTPProxy("edge.example.com:9821", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/server-info" {
			t.Fatalf("request path = %q, want /server-info", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"endpoint":"server.internal:9820","public_key":"server-key","signaling_path":"/custom/offer","ice_servers":[{"urls":["turn:edge.example.com:3478"]}]}`)),
			Request:    req,
		}, nil
	}), &serverInfoTransport{
		Mode:          "edge-gateway",
		Endpoint:      "https://ap.gizclaw.com",
		PublicKey:     "edge-key",
		SignalingPath: gizwebrtc.SignalingPath,
	}), nil)

	req := httptest.NewRequest(http.MethodGet, "http://edge.example.com:9821/server-info", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := body["endpoint"]; got != "edge.example.com:9821" {
		t.Fatalf("endpoint = %q, want edge.example.com:9821", got)
	}
	transport, ok := body["transport"].(map[string]any)
	if !ok || transport["endpoint"] != "http://edge.example.com:9821" {
		t.Fatalf("transport = %#v", body["transport"])
	}
	if got := body["signaling_path"]; got != gizwebrtc.SignalingPath {
		t.Fatalf("signaling_path = %q, want %q", got, gizwebrtc.SignalingPath)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want *", got)
	}
	if got := rec.Header().Get("Content-Length"); got == "" {
		t.Fatal("Content-Length was not set after rewrite")
	}
}

func TestEdgeProxyMapsAPIKeyRoutingErrorsWithoutLeakingDetails(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{name: "unauthorized", err: fmt.Errorf("%w: secret", errAPIKeyUnauthorized), status: http.StatusUnauthorized, code: "INVALID_API_KEY"},
		{name: "owner unavailable", err: errAPIKeyOwnerUnavailable, status: http.StatusForbidden, code: "API_KEY_OWNER_UNAVAILABLE"},
		{name: "target unconfigured", err: errAPIKeyTargetUnconfigured, status: http.StatusServiceUnavailable, code: "API_KEY_SERVER_UNAVAILABLE"},
		{name: "target unavailable", err: errAPIKeyTargetUnavailable, status: http.StatusServiceUnavailable, code: "API_KEY_SERVER_UNAVAILABLE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := newPeerHTTPProxy("edge.example.com:9821", roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, test.err
			}))
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/openai/v1/models", nil))
			if recorder.Code != test.status || !strings.Contains(recorder.Body.String(), test.code) {
				t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), "secret") {
				t.Fatal("proxy response exposed upstream error details")
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUpstreamSignalingURLDefaultsWebRTCPath(t *testing.T) {
	upstreamURL, err := (&Config{selectedUpstream: UpstreamConfig{Endpoint: "http://server:9822"}}).selectedUpstreamURL()
	if err != nil {
		t.Fatalf("UpstreamURL error = %v", err)
	}
	if got := upstreamSignalingURL(upstreamURL); got != "http://server:9822/webrtc/v1/offer" {
		t.Fatalf("upstreamSignalingURL = %q", got)
	}
}

func TestUpstreamSignalingURLPreservesConfiguredPath(t *testing.T) {
	upstreamURL, err := (&Config{selectedUpstream: UpstreamConfig{Endpoint: "http://server:9822/custom-offer"}}).selectedUpstreamURL()
	if err != nil {
		t.Fatalf("UpstreamURL error = %v", err)
	}
	if got := upstreamSignalingURL(upstreamURL); got != "http://server:9822/custom-offer" {
		t.Fatalf("upstreamSignalingURL = %q", got)
	}
}

func TestTURNRelayBindAddressFollowsListenHost(t *testing.T) {
	tests := []struct {
		name   string
		listen string
		want   string
	}{
		{name: "wildcard", listen: "0.0.0.0:9823", want: "0.0.0.0"},
		{name: "ipv4", listen: "127.0.0.1:9823", want: "127.0.0.1"},
		{name: "ipv6", listen: "[::1]:9823", want: "::1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := turnRelayBindAddress(tc.listen)
			if err != nil {
				t.Fatalf("turnRelayBindAddress error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("turnRelayBindAddress = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTURNAcceptsShortLivedRESTCredentials(t *testing.T) {
	cfg := TURNConfig{
		Realm:      "gizclaw-e2e",
		Username:   "edge",
		Credential: "shared-secret",
	}
	now := time.Unix(1_700_000_000, 0)
	username := "1700000060:edge"
	credential, ok := turnRESTCredential(cfg, username, now)
	if !ok {
		t.Fatal("turnRESTCredential rejected fresh credential")
	}
	key, ok := turnAuthKey(cfg, username, cfg.Realm, now)
	if !ok {
		t.Fatal("turnAuthKey rejected fresh credential")
	}
	want := turn.GenerateAuthKey(username, cfg.Realm, credential)
	if !bytes.Equal(key, want) {
		t.Fatalf("auth key = %x, want %x", key, want)
	}
	if _, ok := turnAuthKey(cfg, "1699999999:edge", cfg.Realm, now); ok {
		t.Fatal("expired credential was accepted")
	}
	if _, ok := turnAuthKey(cfg, username, "other-realm", now); ok {
		t.Fatal("wrong realm was accepted")
	}
}

func newTestUpstreamSignalingServer(handler http.Handler) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"edge-session","token_type":"Bearer","expires_at":4102444800000}`))
			return
		}
		handler.ServeHTTP(w, r)
	}))
}

func TestE2EEdgeWorkspaceTemplateParses(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "tests", "gizclaw-e2e", "testdata", "edge-workspace", "config.yaml.template"))
	if err != nil {
		t.Fatalf("ReadFile edge template: %v", err)
	}
	body := strings.NewReplacer(
		"${GIZCLAW_E2E_EDGE_PRIVATE_KEY}", testKeyPair(t, 0x87).Private.String(),
		"${GIZCLAW_E2E_SERVER_ENDPOINT}", "127.0.0.1:9821",
		"${GIZCLAW_E2E_EDGE_ENDPOINT}", "127.0.0.1:9821",
		"${GIZCLAW_E2E_EDGE_UPSTREAM_ENDPOINT}", "http://server:9822",
		"${GIZCLAW_E2E_EDGE_UPSTREAM_PUBLIC_KEY}", testKeyPair(t, 0x88).Public.String(),
		"${GIZCLAW_E2E_GATEWAY_MAX_SESSIONS}", "30000",
		"${GIZCLAW_E2E_GATEWAY_MAX_UPSTREAMS}", "16",
		"${GIZCLAW_E2E_GATEWAY_SESSIONS_PER_UPSTREAM}", "2048",
		"${GIZCLAW_E2E_GATEWAY_CHANNELS_PER_SESSION}", "32",
		"${GIZCLAW_E2E_GATEWAY_CHANNELS_PER_UPSTREAM}", "8192",
		"${GIZCLAW_E2E_GATEWAY_MAX_PENDING_HANDSHAKES}", "512",
		"${GIZCLAW_E2E_TURN_ENDPOINT}", "127.0.0.1:3478",
		"${GIZCLAW_E2E_TURN_RELAY_ADDRESS}", "127.0.0.1",
		"${GIZCLAW_E2E_TURN_REALM}", "gizclaw-e2e",
		"${GIZCLAW_E2E_TURN_USERNAME}", "user",
		"${GIZCLAW_E2E_TURN_CREDENTIAL}", "pass",
		"${GIZCLAW_E2E_TURN_RELAY_MIN_PORT}", "36000",
		"${GIZCLAW_E2E_TURN_RELAY_MAX_PORT}", "36019",
	).Replace(string(data))
	if strings.Contains(body, "${") {
		t.Fatalf("edge template contains an unrendered variable: %s", body)
	}
	fileCfg, err := parseConfigData([]byte(body))
	if err != nil {
		t.Fatalf("parseConfigData edge template: %v", err)
	}
	if _, err := prepareConfig(Config{}, fileCfg); err != nil {
		t.Fatalf("prepareConfig edge template: %v", err)
	}
}

func TestPrepareWorkspaceConfigLoadsHTTPPublicEndpoint(t *testing.T) {
	edgeKey := testKeyPair(t, 0x73)
	upstreamKey := testKeyPair(t, 0x74)
	dir := t.TempDir()
	writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: 127.0.0.1:9821
  endpoint: edge.example.com:9821
upstreams:
  - endpoint: server.example.com:9820
    public-key: `+upstreamKey.Public.String()+`
http:
  endpoint: https://edge.example.com/api/
  listeners:
    - listen: 127.0.0.1:9821
`)
	cfg, err := PrepareWorkspaceConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTP.Endpoint != "https://edge.example.com/api" {
		t.Fatalf("HTTP endpoint = %q", cfg.HTTP.Endpoint)
	}
}

func TestPrepareWorkspaceConfigRejectsInvalidHTTPEndpoint(t *testing.T) {
	edgeKey := testKeyPair(t, 0x75)
	upstreamKey := testKeyPair(t, 0x76)
	for _, endpoint := range []string{
		"edge.example.com:9821",
		"ftp://edge.example.com",
		"https://",
		"https://user@edge.example.com",
		"https://edge.example.com?",
		"https://edge.example.com?region=ap",
		"https://edge.example.com#",
		"https://edge.example.com#gateway",
		"https://edge.example.com:",
		"https://edge.example.com:0",
		"https://edge.example.com:65536",
		"https://edge.example.com/api//v1",
	} {
		t.Run(endpoint, func(t *testing.T) {
			dir := t.TempDir()
			writeConfig(t, dir, `
identity:
  private-key: `+edgeKey.Private.String()+`
webrtc:
  listen: 127.0.0.1:9821
  endpoint: edge.example.com:9821
upstreams:
  - endpoint: server.example.com:9820
    public-key: `+upstreamKey.Public.String()+`
http:
  endpoint: '`+endpoint+`'
  listeners:
    - listen: 127.0.0.1:9821
`)
			if _, err := PrepareWorkspaceConfig(dir); err == nil || !strings.Contains(err.Error(), "http.endpoint") {
				t.Fatalf("PrepareWorkspaceConfig endpoint %q error = %v", endpoint, err)
			}
		})
	}
}

func TestPublicHTTPEndpointFallsBackToWebRTC(t *testing.T) {
	cfg := Config{WebRTC: WebRTCConfig{Endpoint: "edge.example.com:9821"}}
	if got := cfg.publicHTTPEndpoint(); got != "edge.example.com:9821" {
		t.Fatalf("public HTTP endpoint = %q", got)
	}
	cfg.HTTP.Endpoint = "https://ap.gizclaw.com"
	if got := cfg.publicHTTPEndpoint(); got != "https://ap.gizclaw.com" {
		t.Fatalf("public HTTP endpoint = %q", got)
	}
}

func writeConfig(t *testing.T, dir string, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, workspaceConfigFile), []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func testKeyPair(t *testing.T, seed byte) *giznet.KeyPair {
	t.Helper()
	var key giznet.Key
	for i := range key {
		key[i] = seed
	}
	keyPair, err := giznet.NewKeyPair(key)
	if err != nil {
		t.Fatalf("NewKeyPair error = %v", err)
	}
	return keyPair
}

type edgeTestSecurityPolicy struct {
	allowService func(giznet.PublicKey, uint64) bool
}

func (p edgeTestSecurityPolicy) AllowPeer(context.Context, giznet.PeerAdmission) bool {
	return true
}

func (p edgeTestSecurityPolicy) AllowService(publicKey giznet.PublicKey, service uint64) bool {
	return p.allowService == nil || p.allowService(publicKey, service)
}

func TestPeerHTTPProxyPreservesSignalingOrigin(t *testing.T) {
	for _, prefix := range []string{"", "/api"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			configured := &serverInfoTransport{
				Mode: "edge-gateway", Endpoint: "https://published.example" + prefix,
				PublicKey: "edge-key", SignalingPath: gizwebrtc.SignalingPath,
			}
			handler := newPeerHTTPProxy("192.0.2.10:9821", roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
					Body: io.NopCloser(strings.NewReader(`{"public_key":"server-key"}`)),
				}, nil
			}), configured)
			for _, origin := range []string{
				"http://edge.example:9821", "https://edge.example:9821",
				"https://edge.example:443", "https://edge.example",
				"http://127.0.0.1:9821", "http://localhost:9821", "https://EDGE.example.:443",
				"http://[2001:db8::1]:9821", "https://[2001:db8::1]:8443",
			} {
				t.Run(origin, func(t *testing.T) {
					t.Parallel()
					req := httptest.NewRequest(http.MethodGet, origin+"/server-info", nil)
					// Real ingress requests use origin-form URLs, with the authority in Host.
					req.URL.Scheme = ""
					req.URL.Host = ""
					req.Header.Set("Forwarded", "proto=https;host=wrong.example:443")
					req.Header.Set("X-Forwarded-Proto", "https")
					req.Header.Set("X-Forwarded-Host", "wrong.example:443")
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, req)
					if response.Code != http.StatusOK {
						t.Fatalf("status = %d: %s", response.Code, response.Body.String())
					}
					var info struct {
						Endpoint  string              `json:"endpoint"`
						Transport serverInfoTransport `json:"transport"`
					}
					if err := json.NewDecoder(response.Body).Decode(&info); err != nil {
						t.Fatal(err)
					}
					if got, want := info.Transport.Endpoint+info.Transport.SignalingPath, origin+prefix+gizwebrtc.SignalingPath; got != want {
						t.Fatalf("signaling URL = %q, want %q", got, want)
					}
					if info.Endpoint != "192.0.2.10:9821" || configured.Endpoint != "https://published.example"+prefix {
						t.Fatalf("ICE or shared configuration changed: %#v, %#v", info, configured)
					}
				})
			}
		})
	}
}

func TestPeerHTTPProxyRejectsInvalidSignalingAuthority(t *testing.T) {
	handler := newPeerHTTPProxy("edge:9821", roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid Host reached upstream")
		return nil, nil
	}), &serverInfoTransport{Mode: "edge-gateway", Endpoint: "https://configured.example"})
	for _, host := range []string{
		"", "edge.example:", "edge.example:0", "edge.example:65536", "edge.example:abc",
		"[::1", "[not-ip]:9821", "[127.0.0.1]:9821", "::1", "edge.example/path",
		"user@edge.example", "edge.example?", "edge.example#", "edge example", ".", "-edge.example",
		"edge..example", "edge.example\n", "edge.example%20", "[fe80::1%25en0]:9821",
	} {
		t.Run(host, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/server-info", nil)
			req.Host = host
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != http.StatusBadRequest || response.Body.String() != "invalid request Host\n" {
				t.Fatalf("response = %d %q", response.Code, response.Body.String())
			}
		})
	}
}

func TestPeerHTTPProxyGeneratesAndPropagatesRequestIdentity(t *testing.T) {
	var forwarded string
	handler := newPeerHTTPProxy("edge:9821", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		forwarded = req.Header.Get("X-Request-ID")
		if req.Header.Get(gizlog.ClientIPHeader) != "192.0.2.1" {
			t.Error("client socket IP not forwarded")
		}
		if len(forwarded) != 32 || forwarded == strings.Repeat("a", 32) || gizlog.RequestID(req.Context()) != forwarded {
			t.Error("untrusted or missing request ID")
		}
		if req.Header.Get(gizlog.AuthenticatedPeerHeader) != "" || req.Header.Get(gizlog.APIKeyNameHeader) != "" {
			t.Error("client identity forwarded")
		}
		return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{gizlog.AuthenticatedPeerHeader: []string{"authenticated-owner"}, gizlog.APIKeyNameHeader: []string{"key_name"}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	}))
	req := httptest.NewRequest(http.MethodGet, "http://edge.example/gizclaw/v1/device", nil)
	req.Header.Set("X-Request-ID", strings.Repeat("a", 32))
	req.Header.Set(gizlog.ClientIPHeader, "203.0.113.99")
	req.Header.Set(gizlog.AuthenticatedPeerHeader, "forged")
	req.Header.Set(gizlog.APIKeyNameHeader, "forged")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Header().Get("X-Request-ID") != forwarded || rec.Header().Get(gizlog.AuthenticatedPeerHeader) != "" || rec.Header().Get(gizlog.APIKeyNameHeader) != "" {
		t.Fatalf("public response headers: %v", rec.Header())
	}
}
