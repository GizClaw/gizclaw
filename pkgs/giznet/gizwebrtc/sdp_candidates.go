package gizwebrtc

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/pion/ice/v4"
	"github.com/pion/sdp/v3"
)

func rewriteSDPHostCandidates(rawSDP, publicUDPAddr, publicTCPAddr, publicUDPAddrIPv6 string) (string, error) {
	addrs := make(map[ice.NetworkType]netip.AddrPort)
	for _, endpoint := range []struct {
		addr       string
		ipv4, ipv6 ice.NetworkType
	}{
		{publicUDPAddr, ice.NetworkTypeUDP4, ice.NetworkTypeUDP6},
		{publicTCPAddr, ice.NetworkTypeTCP4, ice.NetworkTypeTCP6},
		{publicUDPAddrIPv6, ice.NetworkTypeUDP4, ice.NetworkTypeUDP6},
	} {
		addr, err := parsePublicICEAddr(endpoint.addr)
		if err != nil {
			return "", err
		}
		if !addr.IsValid() {
			continue
		}
		network := endpoint.ipv6
		if addr.Addr().Is4() {
			network = endpoint.ipv4
		}
		addrs[network] = addr
	}
	if len(addrs) == 0 {
		return rawSDP, nil
	}

	var desc sdp.SessionDescription
	if err := desc.UnmarshalString(rawSDP); err != nil {
		return "", fmt.Errorf("gizwebrtc: parse answer sdp for public ICE endpoint: %w", err)
	}

	changed, err := rewriteCandidateAttributes(desc.Attributes, addrs)
	if err != nil {
		return "", err
	}
	desc.Attributes = changed
	for _, media := range desc.MediaDescriptions {
		attrs, err := rewriteCandidateAttributes(media.Attributes, addrs)
		if err != nil {
			return "", err
		}
		media.Attributes = attrs
	}

	out, err := desc.Marshal()
	if err != nil {
		return "", fmt.Errorf("gizwebrtc: marshal answer sdp with public ICE endpoint: %w", err)
	}
	return string(out), nil
}

func parsePublicICEAddr(addr string) (netip.AddrPort, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return netip.AddrPort{}, nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("gizwebrtc: invalid public ICE address: %w", err)
	}
	if strings.TrimSpace(host) == "" {
		return netip.AddrPort{}, fmt.Errorf("gizwebrtc: public ICE address host is empty")
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.IsUnspecified() || ip.Zone() != "" {
		return netip.AddrPort{}, nil
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("gizwebrtc: public ICE address port is invalid: %w", err)
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(portNumber)), nil
}

func rewriteCandidateAttributes(attrs []sdp.Attribute, addrs map[ice.NetworkType]netip.AddrPort) ([]sdp.Attribute, error) {
	out := make([]sdp.Attribute, len(attrs))
	copy(out, attrs)
	for i := range out {
		if !out[i].IsICECandidate() {
			continue
		}
		value, changed, err := rewriteHostCandidate(out[i].Value, addrs)
		if err != nil {
			return nil, err
		}
		if changed {
			out[i].Value = value
		}
	}
	return out, nil
}

func rewriteHostCandidate(value string, addrs map[ice.NetworkType]netip.AddrPort) (string, bool, error) {
	candidate, err := ice.UnmarshalCandidate(value)
	if err != nil {
		return "", false, fmt.Errorf("gizwebrtc: parse answer ICE candidate: %w", err)
	}
	if candidate.Type() != ice.CandidateTypeHost {
		return value, false, nil
	}
	endpoint, ok := addrs[candidate.NetworkType()]
	if !ok {
		return value, false, nil
	}

	fields := strings.Fields(value)
	if len(fields) < 6 {
		return "", false, fmt.Errorf("gizwebrtc: malformed answer ICE candidate %q", value)
	}
	fields[4] = endpoint.Addr().String()
	fields[5] = strconv.Itoa(int(endpoint.Port()))
	return strings.Join(fields, " "), true, nil
}
