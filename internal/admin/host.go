package admin

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

func (s *Server) gatewayHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(s.listen())
	if err != nil {
		host = s.listen()
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if !isWildcardHost(host) {
		return host
	}
	if reqHost := requestHostIP(r); reqHost != "" {
		return reqHost
	}
	if s.DetectHostIP != nil {
		return strings.Trim(strings.TrimSpace(s.DetectHostIP()), "[]")
	}
	return detectHostIP()
}

func isWildcardHost(host string) bool {
	return host == "" || host == "0.0.0.0" || host == "::"
}

func requestHostIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() {
		return ""
	}
	return addr.String()
}

func detectHostIP() string {
	if ip := dialRouteIP(); ip != "" {
		return ip
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	bestScore := 0
	bestIP := ""
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		virtual := isVirtualBridge(iface.Name)
		for _, raw := range addrs {
			addr := interfaceAddrIP(raw)
			if !addr.IsValid() {
				continue
			}
			score := candidateScore(addr, virtual)
			if score > bestScore {
				bestScore = score
				bestIP = addr.String()
			}
		}
	}
	return bestIP
}

func dialRouteIP() string {
	conn, err := net.Dial("udp4", "192.0.2.1:80")
	if err != nil {
		return ""
	}
	defer conn.Close()
	udp, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || udp == nil {
		return ""
	}
	addr, ok := netip.AddrFromSlice(udp.IP)
	if !ok {
		return ""
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() {
		return ""
	}
	return addr.String()
}

func interfaceAddrIP(raw net.Addr) netip.Addr {
	var ip net.IP
	switch v := raw.(type) {
	case *net.IPNet:
		ip = v.IP
	case *net.IPAddr:
		ip = v.IP
	default:
		return netip.Addr{}
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return netip.Addr{}
	}
	return addr
}

func candidateScore(addr netip.Addr, virtual bool) int {
	score := 0
	switch {
	case addr.Is4() && addr.IsPrivate():
		score = 40
	case addr.Is4():
		score = 30
	case addr.Is6() && addr.IsPrivate():
		score = 20
	case addr.Is6():
		score = 10
	}
	if virtual && score > 5 {
		score -= 5
	}
	return score
}

func isVirtualBridge(name string) bool {
	lower := strings.ToLower(name)
	for _, prefix := range []string{"docker", "br-", "veth", "virbr", "cni", "flannel", "podman", "bridge"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}
