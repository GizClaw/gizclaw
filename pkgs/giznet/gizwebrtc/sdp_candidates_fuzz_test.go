package gizwebrtc

import (
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/pion/ice/v4"
)

func FuzzRewriteHostCandidate(f *testing.F) {
	for _, seed := range []string{
		"candidate:0 1 UDP 2130706431 10.0.0.2 9820 typ host generation 0",
		"candidate:1 1 UDP 2130706431 fd00::2 9820 typ host",
		"candidate:2 1 TCP 1671430143 172.18.0.2 9820 typ host tcptype passive",
		"candidate:3 1 UDP 1694498815 198.51.100.1 50000 typ srflx raddr 172.18.0.2 rport 9820",
		"candidate:0 1 UDP",
		"",
	} {
		f.Add(seed)
	}

	addrs := map[ice.NetworkType]netip.AddrPort{
		ice.NetworkTypeUDP4: netip.MustParseAddrPort("192.0.2.20:19820"),
		ice.NetworkTypeTCP4: netip.MustParseAddrPort("192.0.2.20:19821"),
		ice.NetworkTypeUDP6: netip.MustParseAddrPort("[2001:db8::20]:19820"),
	}
	f.Fuzz(func(t *testing.T, value string) {
		if len(value) > 1024 {
			return
		}
		rewritten, changed, err := rewriteHostCandidate(value, addrs)
		if err != nil {
			return
		}
		if !changed {
			return
		}
		fields := strings.Fields(rewritten)
		if len(fields) < 6 {
			t.Fatalf("rewritten candidate has too few fields: %q", rewritten)
		}
		candidate, err := ice.UnmarshalCandidate(value)
		if err != nil {
			t.Fatal(err)
		}
		want := addrs[candidate.NetworkType()]
		if fields[4] != want.Addr().String() || fields[5] != strconv.Itoa(int(want.Port())) {
			t.Fatalf("rewritten candidate = %q, want endpoint %v", rewritten, want)
		}
	})
}

func FuzzRewriteSDPHostCandidates(f *testing.F) {
	for _, seed := range []string{
		"v=0\r\ns=-\r\nt=0 0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=candidate:0 1 UDP 2130706431 10.0.0.2 9820 typ host generation 0\r\n",
		"v=0\r\ns=-\r\nt=0 0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=candidate:1 1 TCP 1671430143 172.18.0.2 9820 typ host tcptype passive\r\n",
		"not an sdp",
		"",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, rawSDP string) {
		if len(rawSDP) > 4096 {
			return
		}
		_, _ = rewriteSDPHostCandidates(rawSDP, "192.0.2.20:19820", "192.0.2.20:19821", "[2001:db8::20]:19820")
	})
}
