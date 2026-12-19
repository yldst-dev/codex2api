package admin

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestGatewayHostResolution(t *testing.T) {
	h := newHarness(t)
	h.srv.DetectHostIP = func() string { return "192.168.0.9" }
	tok := h.setup("password123")

	rec, body := h.do(http.MethodGet, "/api/state", tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("state = %d %s", rec.Code, rec.Body.String())
	}
	gw, _ := body["gateway"].(map[string]any)
	if gw["host"] != "127.0.0.1" {
		t.Fatalf("explicit loopback host = %#v", gw["host"])
	}

	h.srv.Listen = "0.0.0.0:8080"
	rec, body = h.do(http.MethodGet, "/api/state", tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("wildcard state = %d %s", rec.Code, rec.Body.String())
	}
	gw, _ = body["gateway"].(map[string]any)
	if gw["host"] != "192.168.0.9" {
		t.Fatalf("wildcard detected host = %#v", gw["host"])
	}

	lanReq := httptest.NewRequest(http.MethodGet, "http://10.0.0.25:8081/api/state", nil)
	if got := h.srv.gatewayHost(lanReq); got != "10.0.0.25" {
		t.Fatalf("lan request host = %q", got)
	}

	h.srv.Listen = "[::]:8080"
	localReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8081/api/state", nil)
	if got := h.srv.gatewayHost(localReq); got != "192.168.0.9" {
		t.Fatalf("ipv6 wildcard detected host = %q", got)
	}
}

func TestCandidateScorePrefersPhysicalPrivateIPv4(t *testing.T) {
	lan := netip.MustParseAddr("192.168.0.9")
	docker := netip.MustParseAddr("172.17.0.1")
	pub4 := netip.MustParseAddr("100.64.0.10")
	ula6 := netip.MustParseAddr("fd00::1")

	if candidateScore(lan, false) <= candidateScore(docker, true) {
		t.Fatal("physical private IPv4 should outrank docker bridge")
	}
	if candidateScore(lan, false) <= candidateScore(pub4, false) {
		t.Fatal("private IPv4 should outrank CGNAT IPv4")
	}
	if candidateScore(pub4, false) <= candidateScore(ula6, false) {
		t.Fatal("IPv4 should outrank IPv6")
	}
}
