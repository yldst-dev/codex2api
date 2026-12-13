package gateway

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"codex-gateway/internal/oauth"
	"codex-gateway/internal/store"
)

const (
	defaultRealtimeURL      = "https://api.openai.com/v1/realtime"
	defaultLiveURL          = "https://api.openai.com/v1/live"
	defaultRealtimeCallsURL = "https://chatgpt.com/backend-api/codex/realtime/calls"
)

var realtimePassthroughHeaders = map[string]struct{}{
	"accept-language":         {},
	"conversation_id":         {},
	"openai-alpha":            {},
	"openai-beta":             {},
	"session-id":              {},
	"session_id":              {},
	"thread-id":               {},
	"voice-session-id":        {},
	"x-codex-beta-features":   {},
	"x-codex-installation-id": {},
	"x-codex-turn-metadata":   {},
	"x-codex-turn-state":      {},
	"x-codex-window-id":       {},
	"x-oai-attestation":       {},
	"x-session-id":            {},
}

var realtimeQueryAllowlist = []string{
	"model",
	"intent",
	"call_id",
	"architecture",
	"session_id",
}

func (g *Gateway) realtimeWS(w http.ResponseWriter, r *http.Request) {
	g.proxyRealtimeWS(w, r, g.realtimeBase(), "", false)
}

func (g *Gateway) liveWS(w http.ResponseWriter, r *http.Request) {
	g.proxyRealtimeWS(w, r, g.liveBase(), "", false)
}

func (g *Gateway) liveCallWS(w http.ResponseWriter, r *http.Request) {
	g.proxyRealtimeWS(w, r, g.liveBase(), r.PathValue("call_id"), true)
}

func (g *Gateway) proxyRealtimeWS(w http.ResponseWriter, r *http.Request, baseURL, callID string, requireCallID bool) {
	access, acc, ok := g.authorize(w, r)
	if !ok {
		return
	}
	if requireCallID && !validRealtimeCallID(callID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid realtime call id")
		return
	}
	if !isWebSocketUpgrade(r) {
		w.Header().Set("Upgrade", "websocket")
		writeError(w, http.StatusUpgradeRequired, "invalid_request_error", "WebSocket upgrade is required")
		return
	}
	target, err := buildRealtimeTargetURL(baseURL, callID, r.URL.Query(), false)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream URL is invalid")
		return
	}

	proxy := &httputil.ReverseProxy{
		Transport: g.wsTransport(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = target
			pr.Out.Host = target.Host
			pr.Out.Header = buildRealtimeWSHeaders(pr.In.Header, access, acc)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusSwitchingProtocols {
				stripSensitiveResponseHeaders(resp.Header)
				return nil
			}
			filtered := make(http.Header)
			copyResponseHeaders(filtered, resp.Header)
			filtered.Set("X-Content-Type-Options", "nosniff")
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			if len(body) > maxUpstreamBody {
				return errors.New("upstream response is too large")
			}
			body = redact(body, access)
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			filtered.Set("Content-Length", strconv.Itoa(len(body)))
			resp.Header = filtered
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			if req.Context().Err() != nil {
				return
			}
			g.logger().Warn("upstream realtime websocket failed")
			writeError(rw, http.StatusBadGateway, "api_error", "upstream realtime connection failed")
		},
	}
	proxy.ServeHTTP(w, r)
}

func (g *Gateway) realtimeCalls(w http.ResponseWriter, r *http.Request) {
	access, acc, ok := g.authorize(w, r)
	if !ok {
		return
	}
	raw, err := readLimited(w, r.Body, maxBody)
	if err != nil {
		return
	}
	payload, contentType, err := prepareRealtimeCallBody(r.Header.Get("Content-Type"), raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	isLivePost := strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/live")
	target, err := buildRealtimeTargetURL(g.realtimeCallsBase(), "", r.URL.Query(), isLivePost)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream URL is invalid")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream request failed")
		return
	}
	req.Host = "chatgpt.com"
	req.ContentLength = int64(len(payload))
	g.authHeaders(req, access, acc)
	req.Header.Set("version", oauth.ClientVersion())
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/sdp, application/json")
	copyRealtimeHeaders(r.Header, req.Header)
	if (isLivePost || strings.EqualFold(target.Query().Get("architecture"), "avas")) && req.Header.Get("openai-alpha") == "" {
		req.Header.Set("openai-alpha", "quicksilver=v2")
	}

	resp, err := g.client().Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		g.logger().Warn("upstream realtime call request failed")
		writeError(w, http.StatusBadGateway, "api_error", "upstream request failed")
		return
	}
	defer resp.Body.Close()

	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if loc := resp.Header.Get("Location"); loc != "" && !strings.ContainsAny(loc, "\r\n") {
			w.Header().Set("Location", string(redact([]byte(loc), access)))
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream response failed")
		return
	}
	if len(body) > maxUpstreamBody {
		g.logger().Warn("upstream realtime call response exceeded size limit")
		writeError(w, http.StatusBadGateway, "api_error", "upstream response is too large")
		return
	}
	body = redact(body, access)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (g *Gateway) realtimeBase() string {
	if strings.TrimSpace(g.RealtimeURL) != "" {
		return g.RealtimeURL
	}
	return defaultRealtimeURL
}

func (g *Gateway) liveBase() string {
	if strings.TrimSpace(g.LiveURL) != "" {
		return g.LiveURL
	}
	return defaultLiveURL
}

func (g *Gateway) realtimeCallsBase() string {
	if strings.TrimSpace(g.RealtimeCallsURL) != "" {
		return g.RealtimeCallsURL
	}
	return defaultRealtimeCallsURL
}

func (g *Gateway) wsTransport() http.RoundTripper {
	if g.Client != nil && g.Client.Transport != nil {
		if tr, ok := g.Client.Transport.(*http.Transport); ok {
			cloned := tr.Clone()
			cloned.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
			return cloned
		}
		return g.Client.Transport
	}
	g.wsTransportOnce.Do(func() {
		g.wsTransportOwn = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout: 15 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          10,
			TLSNextProto:          make(map[string]func(string, *tls.Conn) http.RoundTripper),
		}
	})
	return g.wsTransportOwn
}

func buildRealtimeTargetURL(rawBase, callID string, incoming url.Values, defaultQuicksilverAvas bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawBase))
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(u.Scheme) {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return nil, errors.New("unsupported upstream scheme")
	}
	if u.Host == "" {
		return nil, errors.New("missing upstream host")
	}
	if callID != "" {
		u.Path = strings.TrimRight(u.Path, "/") + "/" + callID
	}
	q := u.Query()
	for _, key := range realtimeQueryAllowlist {
		val := strings.TrimSpace(incoming.Get(key))
		if val == "" || len(val) > 256 || strings.ContainsAny(val, "\r\n") {
			continue
		}
		q.Set(key, val)
	}
	if defaultQuicksilverAvas {
		if q.Get("intent") == "" {
			q.Set("intent", "quicksilver")
		}
		if q.Get("architecture") == "" {
			q.Set("architecture", "avas")
		}
	}
	u.RawQuery = q.Encode()
	return u, nil
}

func buildRealtimeWSHeaders(src http.Header, access string, acc *store.OAuthAccount) http.Header {
	dst := make(http.Header)
	dst.Set("Connection", "Upgrade")
	dst.Set("Upgrade", "websocket")
	for _, name := range []string{"Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions"} {
		for _, value := range src.Values(name) {
			if value != "" && !strings.ContainsAny(value, "\r\n") {
				dst.Add(name, value)
			}
		}
	}
	if protocols := filterWebSocketProtocols(src.Values("Sec-WebSocket-Protocol")); len(protocols) > 0 {
		dst.Set("Sec-WebSocket-Protocol", strings.Join(protocols, ", "))
	}
	copyRealtimeHeaders(src, dst)
	dst.Set("Authorization", "Bearer "+access)
	dst.Set("chatgpt-account-id", acc.AccountID)
	dst.Set("User-Agent", oauth.ClientUserAgent())
	dst.Set("originator", oauth.Originator)
	dst.Set("version", oauth.ClientVersion())
	return dst
}

func filterWebSocketProtocols(values []string) []string {
	var kept []string
	for _, header := range values {
		for _, item := range strings.Split(header, ",") {
			proto := strings.TrimSpace(item)
			if proto == "" || strings.ContainsAny(proto, "\r\n") {
				continue
			}
			if strings.HasPrefix(strings.ToLower(proto), "openai-insecure-api-key.") {
				continue
			}
			kept = append(kept, proto)
		}
	}
	return kept
}

func copyRealtimeHeaders(src, dst http.Header) {
	for key, values := range src {
		if _, ok := realtimePassthroughHeaders[strings.ToLower(key)]; !ok {
			continue
		}
		for _, value := range values {
			if value == "" || strings.ContainsAny(value, "\r\n") {
				continue
			}
			dst.Add(key, value)
		}
	}
}

func stripSensitiveResponseHeaders(h http.Header) {
	h.Del("Set-Cookie")
	h.Del("Authorization")
	h.Del("Www-Authenticate")
	h.Del("Proxy-Authenticate")
}

func isWebSocketUpgrade(r *http.Request) bool {
	if !headerContainsToken(r.Header["Connection"], "upgrade") {
		return false
	}
	return headerContainsToken(r.Header["Upgrade"], "websocket")
}

func headerContainsToken(values []string, target string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), target) {
				return true
			}
		}
	}
	return false
}

func validRealtimeCallID(callID string) bool {
	if callID == "" || len(callID) > 128 || callID == "." || callID == ".." {
		return false
	}
	for _, c := range callID {
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

func prepareRealtimeCallBody(rawContentType string, raw []byte) ([]byte, string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, "", errors.New("request body is empty")
	}
	mediaType, params, err := mime.ParseMediaType(rawContentType)
	if err != nil {
		return nil, "", errors.New("Content-Type must be application/json, multipart/form-data, or application/sdp")
	}
	switch strings.ToLower(mediaType) {
	case "application/json":
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return nil, "", errors.New("request body must be a JSON object")
		}
		return raw, "application/json", nil
	case "application/sdp":
		return raw, "application/sdp", nil
	case "multipart/form-data":
		boundary := strings.TrimSpace(params["boundary"])
		if boundary == "" {
			return nil, "", errors.New("multipart boundary is missing")
		}
		return multipartRealtimeCallToJSON(raw, boundary)
	default:
		return nil, "", errors.New("Content-Type must be application/json, multipart/form-data, or application/sdp")
	}
}

func multipartRealtimeCallToJSON(raw []byte, boundary string) ([]byte, string, error) {
	mr := multipart.NewReader(bytes.NewReader(raw), boundary)
	var sdp string
	var session map[string]json.RawMessage
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", errors.New("invalid multipart form data")
		}
		data, readErr := io.ReadAll(part)
		name := part.FormName()
		_ = part.Close()
		if readErr != nil {
			return nil, "", errors.New("could not read multipart field")
		}
		switch name {
		case "sdp":
			sdp = string(data)
		case "session":
			if len(bytes.TrimSpace(data)) == 0 {
				continue
			}
			var parsed map[string]json.RawMessage
			if err := json.Unmarshal(data, &parsed); err != nil || parsed == nil {
				return nil, "", errors.New("session field must be a JSON object")
			}
			delete(parsed, "id")
			session = parsed
		}
	}
	if strings.TrimSpace(sdp) == "" {
		return nil, "", errors.New("sdp field is required")
	}
	payload := map[string]any{"sdp": sdp}
	if session != nil {
		payload["session"] = session
	}
	out, err := marshalJSON(payload)
	if err != nil {
		return nil, "", errors.New("failed to encode realtime call payload")
	}
	return out, "application/json", nil
}
