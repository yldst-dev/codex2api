package gateway

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

//go:embed instructions.txt
var defaultInstructions string

func prepareBody(body []byte) ([]byte, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, errors.New("request body is empty")
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return nil, errors.New("request body must be a JSON object")
	}
	needInstructions := !nonEmptyJSONString(root["instructions"])
	needEffort := effortIsMinimal(root["reasoning"])
	input, inputChanged, err := normalizeInput(root["input"])
	if err != nil {
		return nil, err
	}
	if !needInstructions && !needEffort && !inputChanged {
		return body, nil
	}
	if inputChanged {
		root["input"] = input
	}
	if needInstructions {
		encoded, err := marshalJSON(strings.TrimSpace(defaultInstructions))
		if err != nil {
			return nil, err
		}
		root["instructions"] = encoded
	}
	if needEffort {
		var reasoning map[string]json.RawMessage
		if err := json.Unmarshal(root["reasoning"], &reasoning); err != nil || reasoning == nil {
			return nil, errors.New("reasoning must be a JSON object")
		}
		reasoning["effort"] = json.RawMessage(`"none"`)
		encoded, err := marshalJSON(reasoning)
		if err != nil {
			return nil, err
		}
		root["reasoning"] = encoded
	}
	return marshalJSON(root)
}

func normalizeInput(raw json.RawMessage) (json.RawMessage, bool, error) {
	var items []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return raw, false, nil
	}
	changed := false
	for i, item := range items {
		next, ok, err := normalizeMessage(item)
		if err != nil {
			return nil, false, fmt.Errorf("input[%d].%w", i, err)
		}
		if ok {
			items[i] = next
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	out, err := marshalJSON(items)
	return out, true, err
}

func normalizeMessage(raw json.RawMessage) (json.RawMessage, bool, error) {
	var msg map[string]json.RawMessage
	if json.Unmarshal(raw, &msg) != nil || msg == nil {
		return raw, false, nil
	}
	var parts []json.RawMessage
	if json.Unmarshal(msg["content"], &parts) != nil {
		return raw, false, nil
	}
	var role string
	_ = json.Unmarshal(msg["role"], &role)
	changed := false
	for i, part := range parts {
		next, ok, err := normalizePart(part, role)
		if err != nil {
			return nil, false, fmt.Errorf("content[%d]: %w", i, err)
		}
		if ok {
			parts[i] = next
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	content, err := marshalJSON(parts)
	if err != nil {
		return nil, false, err
	}
	msg["content"] = content
	out, err := marshalJSON(msg)
	return out, true, err
}

func normalizePart(raw json.RawMessage, role string) (json.RawMessage, bool, error) {
	var part map[string]json.RawMessage
	if json.Unmarshal(raw, &part) != nil || part == nil {
		return raw, false, nil
	}
	var kind string
	_ = json.Unmarshal(part["type"], &kind)
	switch kind {
	case "text":
		textType := "input_text"
		if role == "assistant" {
			textType = "output_text"
		}
		part["type"] = json.RawMessage(`"` + textType + `"`)
	case "image_url", "input_image":
		if kind == "input_image" && len(part["image_url"]) == 0 {
			return raw, false, nil
		}
		url, detail, isObject, err := imageURL(part["image_url"])
		if err != nil {
			return nil, false, err
		}
		if kind == "input_image" && !isObject {
			return raw, false, nil
		}
		part["type"] = json.RawMessage(`"input_image"`)
		encoded, err := marshalJSON(url)
		if err != nil {
			return nil, false, err
		}
		part["image_url"] = encoded
		if detail != "" && len(part["detail"]) == 0 {
			encoded, err := marshalJSON(detail)
			if err != nil {
				return nil, false, err
			}
			part["detail"] = encoded
		}
	default:
		return raw, false, nil
	}
	out, err := marshalJSON(part)
	return out, true, err
}

func imageURL(raw json.RawMessage) (url, detail string, isObject bool, err error) {
	if len(raw) == 0 {
		return "", "", false, errors.New("image_url is missing")
	}
	if json.Unmarshal(raw, &url) == nil {
		return url, "", false, nil
	}
	var obj struct {
		URL    string `json:"url"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(raw, &obj) != nil || strings.TrimSpace(obj.URL) == "" {
		return "", "", false, errors.New("image_url must be a URL string or an object with a url")
	}
	return obj.URL, obj.Detail, true, nil
}

func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func nonEmptyJSONString(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	return strings.TrimSpace(value) != ""
}

func effortIsMinimal(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var reasoning struct {
		Effort string `json:"effort"`
	}
	if err := json.Unmarshal(raw, &reasoning); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(reasoning.Effort), "minimal")
}

func codexManifestToOpenAIList(body []byte) []byte {
	var envelope struct {
		Models []struct {
			Slug string `json:"slug"`
			ID   string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || len(envelope.Models) == 0 {
		return body
	}
	type item struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := make([]item, 0, len(envelope.Models))
	for _, model := range envelope.Models {
		id := strings.TrimSpace(model.Slug)
		if id == "" {
			id = strings.TrimSpace(model.ID)
		}
		if id == "" {
			continue
		}
		data = append(data, item{ID: id, Object: "model", OwnedBy: "openai"})
	}
	if len(data) == 0 {
		return body
	}
	out, err := json.Marshal(map[string]any{"object": "list", "data": data})
	if err != nil {
		return body
	}
	return out
}
