package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-gateway/internal/oauth"
)

func TestTranscriptionsProxyFormatsAuthAndSecurity(t *testing.T) {
	var mu sync.Mutex
	var sawHeaders http.Header
	var sawHost string
	var sawPath string
	var sawFile []byte
	var sawFilename string
	var sawPartType string
	var sawFields map[string]string
	upstreamStatus := http.StatusOK
	upstreamBody := `{"text":"안녕하세요 테스트입니다"}`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fields := map[string]string{}
		var fileBytes []byte
		var filename, partType string
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(part)
			if part.FormName() == "file" {
				fileBytes = data
				filename = part.FileName()
				partType = part.Header.Get("Content-Type")
			} else {
				fields[part.FormName()] = string(data)
			}
			_ = part.Close()
		}
		mu.Lock()
		sawHeaders = r.Header.Clone()
		sawHost = r.Host
		sawPath = r.URL.Path
		sawFile = fileBytes
		sawFilename = filename
		sawPartType = partType
		sawFields = fields
		status := upstreamStatus
		body := upstreamBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "session=secret")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer upstream.Close()

	_, svc, mgr := testStack(t)
	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "oauth-access-token-value",
		RefreshToken: "oauth-refresh-token-value",
		ExpiresAt:    time.Now().Add(time.Hour),
		AccountID:    "acc_123",
	}); err != nil {
		t.Fatal(err)
	}
	created, err := svc.Create(context.Background(), "stt")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	gw := &Gateway{
		Tokens:        mgr,
		Keys:          svc,
		TranscribeURL: upstream.URL + "/backend-api/transcribe",
		Log:           slog.New(slog.NewTextHandler(&logs, nil)),
	}
	server := httptest.NewServer(gw.Handler())
	defer server.Close()

	unauth := postMultipart(t, server.URL+"/v1/audio/transcriptions", "", "voice.wav", "audio/wav", []byte("RIFFdata"), nil)
	if unauth.status != http.StatusUnauthorized {
		t.Fatalf("unauth = %d %s", unauth.status, unauth.body)
	}
	queryKey := postMultipart(t, server.URL+"/v1/audio/transcriptions?api_key="+created.Key, "Bearer "+created.Key, "voice.wav", "audio/wav", []byte("RIFFdata"), nil)
	if queryKey.status != http.StatusBadRequest {
		t.Fatalf("query key = %d %s", queryKey.status, queryKey.body)
	}
	badCT := post(t, server.URL+"/v1/audio/transcriptions", "Bearer "+created.Key, `{"file":"x"}`)
	if badCT.status != http.StatusBadRequest {
		t.Fatalf("bad content-type = %d %s", badCT.status, badCT.body)
	}
	missingFile := postMultipart(t, server.URL+"/v1/audio/transcriptions", "Bearer "+created.Key, "", "", nil, map[string]string{"model": "whisper-1"})
	if missingFile.status != http.StatusBadRequest {
		t.Fatalf("missing file = %d %s", missingFile.status, missingFile.body)
	}
	badFmt := postMultipart(t, server.URL+"/v1/audio/transcriptions", "Bearer "+created.Key, "voice.wav", "audio/wav", []byte("RIFF"), map[string]string{"response_format": "srt"})
	if badFmt.status != http.StatusBadRequest {
		t.Fatalf("bad response_format = %d %s", badFmt.status, badFmt.body)
	}

	okResp := postMultipart(t, server.URL+"/v1/audio/transcriptions", "Bearer "+created.Key, "../dir/clip", "audio/webm; codecs=opus", []byte("WEBM1234"), map[string]string{
		"model":       "gpt-4o-mini-transcribe",
		"language":    "ko",
		"temperature": "0",
	})
	if okResp.status != http.StatusOK || okResp.body != `{"text":"안녕하세요 테스트입니다"}` {
		t.Fatalf("okResp = %d %s", okResp.status, okResp.body)
	}
	if okResp.header.Get("Set-Cookie") != "" || okResp.header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers = %v", okResp.header)
	}
	mu.Lock()
	if sawHeaders.Get("Authorization") != "Bearer oauth-access-token-value" || strings.Contains(sawHeaders.Get("Authorization"), "cg_") {
		t.Fatalf("upstream auth = %s", sawHeaders.Get("Authorization"))
	}
	if sawHeaders.Get("chatgpt-account-id") != "acc_123" || sawHeaders.Get("originator") != oauth.Originator || sawHost != "chatgpt.com" || sawPath != "/backend-api/transcribe" {
		t.Fatalf("upstream meta = host=%s path=%s hdr=%v", sawHost, sawPath, sawHeaders)
	}
	if sawFilename != "clip.webm" || sawPartType != "audio/webm" || string(sawFile) != "WEBM1234" {
		t.Fatalf("upload = filename=%q type=%q bytes=%q", sawFilename, sawPartType, string(sawFile))
	}
	if sawFields["language"] != "ko" || sawFields["model"] != "" || sawFields["temperature"] != "" {
		t.Fatalf("unexpected fields forwarded = %v", sawFields)
	}
	mu.Unlock()

	textResp := postMultipart(t, server.URL+"/audio/transcriptions", "Bearer "+created.Key, "note.m4a", "", []byte("M4A"), map[string]string{
		"response_format": "text",
	})
	if textResp.status != http.StatusOK || textResp.body != "안녕하세요 테스트입니다" || !strings.HasPrefix(textResp.header.Get("Content-Type"), "text/plain") {
		t.Fatalf("textResp = %d %q %v", textResp.status, textResp.body, textResp.header)
	}
	mu.Lock()
	if sawFilename != "note.m4a" || sawPartType != "audio/mp4" {
		t.Fatalf("inferred m4a = %q %q", sawFilename, sawPartType)
	}
	mu.Unlock()

	rawResp := postMultipart(t, server.URL+"/backend-api/transcribe", "Bearer "+created.Key, "voice.wav", "audio/wav", []byte("WAV"), map[string]string{
		"response_format": "text",
	})
	if rawResp.status != http.StatusOK || rawResp.body != `{"text":"안녕하세요 테스트입니다"}` {
		t.Fatalf("rawResp = %d %s", rawResp.status, rawResp.body)
	}

	mu.Lock()
	upstreamStatus = http.StatusBadRequest
	upstreamBody = `{"error":"leaked oauth-access-token-value"}`
	mu.Unlock()
	redacted := postMultipart(t, server.URL+"/v1/audio/transcriptions", "Bearer "+created.Key, "voice.wav", "audio/wav", []byte("WAV"), nil)
	if redacted.status != http.StatusBadRequest || strings.Contains(redacted.body, "oauth-access-token-value") || !strings.Contains(redacted.body, "[redacted]") {
		t.Fatalf("redacted = %d %s", redacted.status, redacted.body)
	}

	redirectHit := false
	redirTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer redirTarget.Close()
	redirUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", redirTarget.URL)
		w.WriteHeader(http.StatusFound)
	}))
	defer redirUpstream.Close()
	gw.TranscribeURL = redirUpstream.URL + "/backend-api/transcribe"
	redirResp := postMultipart(t, server.URL+"/v1/audio/transcriptions", "Bearer "+created.Key, "voice.wav", "audio/wav", []byte("WAV"), nil)
	if redirResp.status != http.StatusFound || redirectHit {
		t.Fatalf("redirect should not be followed: status=%d hit=%v", redirResp.status, redirectHit)
	}

	if strings.Contains(logs.String(), created.Key) || strings.Contains(logs.String(), "oauth-access-token-value") {
		t.Fatalf("logs leaked secret: %s", logs.String())
	}
}

func TestRealtimeAndLiveWebSocketProxy(t *testing.T) {
	var mu sync.Mutex
	var sawPath string
	var sawQuery string
	var sawHost string
	var sawHeaders http.Header
	rejectNext := false

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sawPath = r.URL.Path
		sawQuery = r.URL.RawQuery
		sawHost = r.Host
		sawHeaders = r.Header.Clone()
		shouldReject := rejectNext
		mu.Unlock()

		if shouldReject {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Set-Cookie", "secret=1")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"denied oauth-access-token-value"}`)
			return
		}

		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("upstream ResponseWriter is not hijackable")
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		accept := wsAcceptKey(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\nSet-Cookie: should-not-leak=1\r\n\r\n")
		_ = rw.Flush()

		buf := make([]byte, 64)
		n, err := rw.Read(buf)
		if err != nil {
			return
		}
		_, _ = rw.Write([]byte("echo:" + string(buf[:n])))
		_ = rw.Flush()
	}))
	defer upstream.Close()

	_, svc, mgr := testStack(t)
	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "oauth-access-token-value",
		RefreshToken: "oauth-refresh-token-value",
		ExpiresAt:    time.Now().Add(time.Hour),
		AccountID:    "acc_123",
	}); err != nil {
		t.Fatal(err)
	}
	created, err := svc.Create(context.Background(), "rt")
	if err != nil {
		t.Fatal(err)
	}
	gw := &Gateway{
		Tokens:      mgr,
		Keys:        svc,
		RealtimeURL: upstream.URL + "/v1/realtime",
		LiveURL:     upstream.URL + "/v1/live",
	}
	server := httptest.NewServer(gw.Handler())
	defer server.Close()

	if resp := get(t, server.URL+"/v1/realtime?model=gpt-realtime-1.5", ""); resp.status != http.StatusUnauthorized {
		t.Fatalf("unauth realtime = %d %s", resp.status, resp.body)
	}
	if resp := get(t, server.URL+"/v1/live/bad%20id", ""); resp.status != http.StatusUnauthorized {
		t.Fatalf("unauth bad call id should return 401, got %d", resp.status)
	}
	if resp := get(t, server.URL+"/v1/live/bad%20id", "Bearer "+created.Key); resp.status != http.StatusBadRequest {
		t.Fatalf("auth bad call id = %d %s", resp.status, resp.body)
	}
	if resp := get(t, server.URL+"/v1/realtime?api_key="+created.Key, "Bearer "+created.Key); resp.status != http.StatusBadRequest {
		t.Fatalf("query key realtime = %d", resp.status)
	}
	if resp := get(t, server.URL+"/v1/realtime?model=gpt-realtime-1.5", "Bearer "+created.Key); resp.status != http.StatusUpgradeRequired {
		t.Fatalf("non-upgrade realtime = %d %s", resp.status, resp.body)
	}

	headers := map[string]string{
		"Authorization":          "Bearer " + created.Key,
		"OpenAI-Beta":            "realtime=v1",
		"openai-alpha":           "quicksilver=v1",
		"x-session-id":           "sess_ws_1",
		"Sec-WebSocket-Protocol": "realtime, openai-insecure-api-key.cg_leaked",
		"Cookie":                 "client_cookie=stripme",
	}
	respHdr, conn, br := dialWebSocketUpgrade(t, server.URL, "/v1/realtime?model=gpt-realtime-1.5&intent=quicksilver&ignored=drop", headers)
	if respHdr.Get("Set-Cookie") != "" {
		t.Fatalf("Set-Cookie leaked on 101: %v", respHdr)
	}
	_, _ = conn.Write([]byte("ping-audio"))
	reply := make([]byte, 32)
	n, err := br.Read(reply)
	_ = conn.Close()
	if err != nil || string(reply[:n]) != "echo:ping-audio" {
		t.Fatalf("ws relay = %q err=%v", string(reply[:n]), err)
	}
	mu.Lock()
	if sawPath != "/v1/realtime" || sawHost != strings.TrimPrefix(upstream.URL, "http://") {
		t.Fatalf("ws target = host=%s path=%s", sawHost, sawPath)
	}
	if !strings.Contains(sawQuery, "model=gpt-realtime-1.5") || !strings.Contains(sawQuery, "intent=quicksilver") || strings.Contains(sawQuery, "ignored=") {
		t.Fatalf("ws query = %s", sawQuery)
	}
	if sawHeaders.Get("Authorization") != "Bearer oauth-access-token-value" || sawHeaders.Get("chatgpt-account-id") != "acc_123" {
		t.Fatalf("ws auth headers = %v", sawHeaders)
	}
	if sawHeaders.Get("openai-alpha") != "quicksilver=v1" || sawHeaders.Get("x-session-id") != "sess_ws_1" || sawHeaders.Get("OpenAI-Beta") != "realtime=v1" {
		t.Fatalf("ws realtime headers = %v", sawHeaders)
	}
	if sawHeaders.Get("Cookie") != "" || strings.Contains(sawHeaders.Get("Sec-WebSocket-Protocol"), "openai-insecure-api-key") || sawHeaders.Get("Sec-WebSocket-Protocol") != "realtime" {
		t.Fatalf("ws protocol/cookie leak = %v", sawHeaders)
	}
	mu.Unlock()

	_, conn2, br2 := dialWebSocketUpgrade(t, server.URL, "/v1/live/rtc_call_42?model=gpt-live-1.1-codex", map[string]string{
		"Authorization": "Bearer " + created.Key,
		"openai-alpha":  "quicksilver=v2",
	})
	_, _ = conn2.Write([]byte("live-msg"))
	n, err = br2.Read(reply)
	_ = conn2.Close()
	if err != nil || string(reply[:n]) != "echo:live-msg" {
		t.Fatalf("live ws relay = %q err=%v", string(reply[:n]), err)
	}
	mu.Lock()
	if sawPath != "/v1/live/rtc_call_42" || sawQuery != "model=gpt-live-1.1-codex" || sawHeaders.Get("openai-alpha") != "quicksilver=v2" {
		t.Fatalf("live target = path=%s query=%s alpha=%s", sawPath, sawQuery, sawHeaders.Get("openai-alpha"))
	}
	rejectNext = true
	mu.Unlock()

	rawStatus, rawBody, rawHdr := dialWebSocketRaw(t, server.URL, "/v1/live?model=gpt-live-1.1-codex", map[string]string{
		"Authorization": "Bearer " + created.Key,
	})
	if rawStatus != http.StatusForbidden || strings.Contains(rawBody, "oauth-access-token-value") || !strings.Contains(rawBody, "[redacted]") || rawHdr.Get("Set-Cookie") != "" || rawHdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("rejected ws = %d %q %v", rawStatus, rawBody, rawHdr)
	}
}

func TestRealtimeCallsProxyJSONMultipartAndSDP(t *testing.T) {
	var mu sync.Mutex
	var sawPath string
	var sawQuery string
	var sawContentType string
	var sawBody []byte
	var sawHeaders http.Header
	upstreamStatus := http.StatusCreated
	upstreamLocation := "/v1/realtime/calls/rtc_98765"
	upstreamRespBody := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\n"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sawPath = r.URL.Path
		sawQuery = r.URL.RawQuery
		sawContentType = r.Header.Get("Content-Type")
		sawBody = append([]byte(nil), body...)
		sawHeaders = r.Header.Clone()
		status := upstreamStatus
		loc := upstreamLocation
		respBody := upstreamRespBody
		mu.Unlock()
		if loc != "" {
			w.Header().Set("Location", loc)
		}
		w.Header().Set("Content-Type", "application/sdp")
		w.Header().Set("Set-Cookie", "drop=me")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))
	defer upstream.Close()

	_, svc, mgr := testStack(t)
	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "oauth-access-token-value",
		RefreshToken: "oauth-refresh-token-value",
		ExpiresAt:    time.Now().Add(time.Hour),
		AccountID:    "acc_123",
	}); err != nil {
		t.Fatal(err)
	}
	created, err := svc.Create(context.Background(), "calls")
	if err != nil {
		t.Fatal(err)
	}
	gw := &Gateway{
		Tokens:           mgr,
		Keys:             svc,
		RealtimeCallsURL: upstream.URL + "/backend-api/codex/realtime/calls",
	}
	server := httptest.NewServer(gw.Handler())
	defer server.Close()

	if resp := post(t, server.URL+"/v1/realtime/calls", "", `{"sdp":"v=0\r\n"}`); resp.status != http.StatusUnauthorized {
		t.Fatalf("unauth call = %d", resp.status)
	}

	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("sdp", "v=offer\r\n")
	_ = mw.WriteField("session", `{"id":"drop-me","type":"realtime","model":"gpt-live-1.1-codex"}`)
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/live", &mp)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+created.Key)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("openai-alpha", "quicksilver=v2")
	req.Header.Set("x-session-id", "sess_call_1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || string(bodyBytes) != upstreamRespBody {
		t.Fatalf("multipart live call = %d %q", resp.StatusCode, string(bodyBytes))
	}
	if resp.Header.Get("Location") != "/v1/realtime/calls/rtc_98765" || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("live call headers = %v", resp.Header)
	}
	mu.Lock()
	if sawPath != "/backend-api/codex/realtime/calls" || sawContentType != "application/json" {
		t.Fatalf("backend shape = path=%s ct=%s", sawPath, sawContentType)
	}
	if !strings.Contains(sawQuery, "intent=quicksilver") || !strings.Contains(sawQuery, "architecture=avas") {
		t.Fatalf("backend query = %s", sawQuery)
	}
	if sawHeaders.Get("Authorization") != "Bearer oauth-access-token-value" || sawHeaders.Get("openai-alpha") != "quicksilver=v2" || sawHeaders.Get("x-session-id") != "sess_call_1" {
		t.Fatalf("backend headers = %v", sawHeaders)
	}
	var decoded map[string]any
	if err := json.Unmarshal(sawBody, &decoded); err != nil {
		t.Fatalf("backend body not json: %v %s", err, string(sawBody))
	}
	sessMap, _ := decoded["session"].(map[string]any)
	if decoded["sdp"] != "v=offer\r\n" || sessMap["model"] != "gpt-live-1.1-codex" || sessMap["id"] != nil {
		t.Fatalf("decoded payload = %#v", decoded)
	}
	mu.Unlock()

	sdpReq, err := http.NewRequest(http.MethodPost, server.URL+"/v1/realtime/calls", strings.NewReader("v=raw-sdp\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	sdpReq.Header.Set("Authorization", "Bearer "+created.Key)
	sdpReq.Header.Set("Content-Type", "application/sdp")
	sdpResp, err := http.DefaultClient.Do(sdpReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = sdpResp.Body.Close()
	if sdpResp.StatusCode != http.StatusCreated {
		t.Fatalf("sdp status = %d", sdpResp.StatusCode)
	}
	mu.Lock()
	if sawContentType != "application/sdp" || string(sawBody) != "v=raw-sdp\r\n" {
		t.Fatalf("sdp upstream = ct=%s body=%q", sawContentType, string(sawBody))
	}
	upstreamStatus = http.StatusFound
	upstreamLocation = "https://evil.example/steal"
	upstreamRespBody = "oauth-access-token-value"
	mu.Unlock()

	redir := post(t, server.URL+"/backend-api/codex/realtime/calls", "Bearer "+created.Key, `{"sdp":"v=0\r\n"}`)
	if redir.status != http.StatusFound || redir.header.Get("Location") != "" || strings.Contains(redir.body, "oauth-access-token-value") {
		t.Fatalf("redirect handling = %d loc=%q body=%q", redir.status, redir.header.Get("Location"), redir.body)
	}
}

func postMultipart(t *testing.T, targetURL, auth, filename, fileCT string, fileBytes []byte, fields map[string]string) recorded {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if fileBytes != nil {
		hdr := make(textproto.MIMEHeader)
		hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
		if fileCT != "" {
			hdr.Set("Content-Type", fileCT)
		}
		part, err := mw.CreatePart(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(fileBytes); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, targetURL, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return recorded{status: resp.StatusCode, body: string(data), header: resp.Header.Clone()}
}

func dialWebSocketUpgrade(t *testing.T, serverURL, reqPath string, headers map[string]string) (http.Header, net.Conn, *bufio.Reader) {
	t.Helper()
	addr := strings.TrimPrefix(serverURL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	var req strings.Builder
	req.WriteString("GET " + reqPath + " HTTP/1.1\r\n")
	req.WriteString("Host: " + addr + "\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	req.WriteString("Sec-WebSocket-Key: " + key + "\r\n")
	for k, v := range headers {
		req.WriteString(k + ": " + v + "\r\n")
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = conn.Close()
		t.Fatalf("expected 101, got %d %s", resp.StatusCode, string(body))
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != wsAcceptKey(key) {
		_ = conn.Close()
		t.Fatalf("bad Sec-WebSocket-Accept: %s", resp.Header.Get("Sec-WebSocket-Accept"))
	}
	return resp.Header, conn, br
}

func dialWebSocketRaw(t *testing.T, serverURL, reqPath string, headers map[string]string) (int, string, http.Header) {
	t.Helper()
	addr := strings.TrimPrefix(serverURL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	var req strings.Builder
	req.WriteString("GET " + reqPath + " HTTP/1.1\r\n")
	req.WriteString("Host: " + addr + "\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	req.WriteString("Sec-WebSocket-Key: " + key + "\r\n")
	for k, v := range headers {
		req.WriteString(k + ": " + v + "\r\n")
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(body), resp.Header
}

func wsAcceptKey(clientKey string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, clientKey+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}
