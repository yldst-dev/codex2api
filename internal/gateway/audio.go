package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"strings"

	"codex-gateway/internal/oauth"
)

const defaultTranscribeURL = "https://chatgpt.com/backend-api/transcribe"

var audioExtToMIME = map[string]string{
	".wav":  "audio/wav",
	".wave": "audio/wav",
	".webm": "audio/webm",
	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".mp4":  "audio/mp4",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".flac": "audio/flac",
}

var audioMIMEToExt = map[string]string{
	"audio/wav":       ".wav",
	"audio/x-wav":     ".wav",
	"audio/wave":      ".wav",
	"audio/webm":      ".webm",
	"video/webm":      ".webm",
	"audio/mpeg":      ".mp3",
	"audio/mp3":       ".mp3",
	"audio/mp4":       ".m4a",
	"audio/x-m4a":     ".m4a",
	"audio/m4a":       ".m4a",
	"audio/ogg":       ".ogg",
	"application/ogg": ".ogg",
	"audio/flac":      ".flac",
	"audio/x-flac":    ".flac",
}

type transcriptionInput struct {
	file           []byte
	filename       string
	contentType    string
	language       string
	responseFormat string
}

func (g *Gateway) transcriptions(w http.ResponseWriter, r *http.Request) {
	access, acc, ok := g.authorize(w, r)
	if !ok {
		return
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "multipart/form-data") || strings.TrimSpace(params["boundary"]) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "Content-Type must be multipart/form-data")
		return
	}
	raw, err := readLimited(w, r.Body, maxBody)
	if err != nil {
		return
	}
	input, err := parseTranscriptionMultipart(raw, params["boundary"])
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	payload, contentType, err := buildTranscribeMultipart(input)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "failed to prepare transcription request")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, g.transcribeBase(), bytes.NewReader(payload))
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream request failed")
		return
	}
	req.Host = "chatgpt.com"
	req.ContentLength = int64(len(payload))
	g.authHeaders(req, access, acc)
	req.Header.Set("version", oauth.ClientVersion())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", contentType)
	copyClientHeaders(r.Header, req.Header)

	resp, err := g.client().Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		g.logger().Warn("upstream transcription request failed")
		writeError(w, http.StatusBadGateway, "api_error", "upstream request failed")
		return
	}
	defer resp.Body.Close()

	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream response failed")
		return
	}
	if len(body) > maxUpstreamBody {
		g.logger().Warn("upstream transcription response exceeded size limit")
		writeError(w, http.StatusBadGateway, "api_error", "upstream response is too large")
		return
	}
	body = redact(body, access)
	rawBackend := strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/backend-api/transcribe")
	if !rawBackend && resp.StatusCode >= 200 && resp.StatusCode < 300 && input.responseFormat == "text" {
		if text, ok := extractTranscriptText(body); ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(resp.StatusCode)
			_, _ = io.WriteString(w, text)
			return
		}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (g *Gateway) transcribeBase() string {
	if strings.TrimSpace(g.TranscribeURL) != "" {
		return g.TranscribeURL
	}
	return defaultTranscribeURL
}

func parseTranscriptionMultipart(raw []byte, boundary string) (*transcriptionInput, error) {
	mr := multipart.NewReader(bytes.NewReader(raw), boundary)
	out := &transcriptionInput{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errors.New("invalid multipart form data")
		}
		name := part.FormName()
		switch name {
		case "file":
			if len(out.file) > 0 {
				_ = part.Close()
				continue
			}
			data, err := io.ReadAll(part)
			_ = part.Close()
			if err != nil {
				return nil, errors.New("could not read audio file")
			}
			out.file = data
			out.filename, out.contentType = normalizeAudioUpload(part.FileName(), part.Header.Get("Content-Type"))
		case "language":
			val, err := readFieldLimited(part, 64)
			_ = part.Close()
			if err != nil {
				return nil, errors.New("language field is invalid")
			}
			if val != "" && !strings.ContainsAny(val, "\r\n") {
				out.language = val
			}
		case "response_format":
			val, err := readFieldLimited(part, 32)
			_ = part.Close()
			if err != nil {
				return nil, errors.New("response_format field is invalid")
			}
			val = strings.ToLower(val)
			switch val {
			case "", "json", "text", "verbose_json":
				out.responseFormat = val
			default:
				return nil, errors.New("unsupported response_format; supported values are json, text, verbose_json")
			}
		default:
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
		}
	}
	if len(out.file) == 0 {
		return nil, errors.New("file is required")
	}
	return out, nil
}

func readFieldLimited(r io.Reader, limit int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > limit {
		return "", errors.New("field too long")
	}
	return strings.TrimSpace(string(data)), nil
}

func normalizeAudioUpload(filename, contentType string) (string, string) {
	name := strings.ReplaceAll(filename, "\\", "/")
	name = path.Base(strings.TrimSpace(name))
	if name == "." || name == "/" || name == "" {
		name = "audio"
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == ';' {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		name = "audio"
	}
	ct := ""
	if parsed, _, err := mime.ParseMediaType(contentType); err == nil {
		ct = strings.ToLower(strings.TrimSpace(parsed))
	}
	ext := strings.ToLower(path.Ext(name))
	if ct == "" || ct == "application/octet-stream" {
		if inferred, ok := audioExtToMIME[ext]; ok {
			ct = inferred
		} else {
			ct = "application/octet-stream"
		}
	}
	if _, known := audioExtToMIME[ext]; !known {
		if inferredExt, ok := audioMIMEToExt[ct]; ok {
			stem := strings.TrimSuffix(name, ext)
			if stem == "" || stem == "." || stem == ".." {
				stem = "audio"
			}
			name = stem + inferredExt
		}
	}
	return name, ct
}

func buildTranscribeMultipart(in *transcriptionInput) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, in.filename))
	hdr.Set("Content-Type", in.contentType)
	part, err := mw.CreatePart(hdr)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(in.file); err != nil {
		return nil, "", err
	}
	if in.language != "" {
		if err := mw.WriteField("language", in.language); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

func extractTranscriptText(body []byte) (string, bool) {
	var payload struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Text == nil {
		return "", false
	}
	return *payload.Text, true
}
