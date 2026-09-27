package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPrepareBodyPatchesOnlyWhenNeeded(t *testing.T) {
	original := []byte(`{"model":"m","input":"hi","instructions":"keep"}`)
	got, err := prepareBody(original)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("body changed: %s", got)
	}
	patched, err := prepareBody([]byte(`{"model":"m","input":"hi","reasoning":{"effort":"minimal"}}`))
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(patched, &body); err != nil {
		t.Fatal(err)
	}
	instructions, _ := body["instructions"].(string)
	if strings.TrimSpace(instructions) == "" {
		t.Fatal("missing instructions")
	}
	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning["effort"] != "none" {
		t.Fatalf("effort = %#v", reasoning["effort"])
	}
}

func TestPrepareBodyKeepsUntouchedValuesVerbatim(t *testing.T) {
	patched, err := prepareBody([]byte(`{"seed":12345678901234567890,"input":[{"role":"user","content":"a<b && c>d"}],"reasoning":{"effort":"minimal","summary":"auto"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"seed":12345678901234567890`, `"a<b && c>d"`, `"summary":"auto"`, `"effort":"none"`} {
		if !strings.Contains(string(patched), want) {
			t.Fatalf("missing %s in %s", want, patched)
		}
	}
}

func TestPrepareBodyConvertsChatStyleImageParts(t *testing.T) {
	in := `{"model":"m","instructions":"keep","input":[` +
		`{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA","detail":"low"}}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"a cat"}]},` +
		`{"role":"user","content":[{"type":"image_url","image_url":"https://example.com/a.png"},{"type":"input_image","image_url":{"url":"https://example.com/b.png"}}]}]}`
	out, err := prepareBody([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Input []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"input"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatal(err)
	}
	want := [][]map[string]any{
		{{"type": "input_text", "text": "what is this?"}, {"type": "input_image", "image_url": "data:image/png;base64,AAAA", "detail": "low"}},
		{{"type": "output_text", "text": "a cat"}},
		{{"type": "input_image", "image_url": "https://example.com/a.png"}, {"type": "input_image", "image_url": "https://example.com/b.png"}},
	}
	for i, parts := range want {
		for j, part := range parts {
			got := body.Input[i].Content[j]
			if len(got) != len(part) {
				t.Fatalf("input[%d].content[%d] = %v", i, j, got)
			}
			for k, v := range part {
				if got[k] != v {
					t.Fatalf("input[%d].content[%d].%s = %v, want %v", i, j, k, got[k], v)
				}
			}
		}
	}
	if body.Instructions != "keep" {
		t.Fatalf("instructions = %q", body.Instructions)
	}
}

func TestPrepareBodyLeavesResponsesPartsVerbatim(t *testing.T) {
	for _, in := range []string{
		`{"instructions":"keep","input":[{"role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"high"}]}]}`,
		`{"instructions":"keep","input":[{"role":"user","content":[{"type":"input_image","file_id":"file_123"}]}]}`,
		`{"instructions":"keep","input":[{"role":"user","content":"plain string"}]}`,
		`{"instructions":"keep","input":"hi"}`,
	} {
		out, err := prepareBody([]byte(in))
		if err != nil || string(out) != in {
			t.Fatalf("changed %s -> %s (%v)", in, out, err)
		}
	}
}

func TestPrepareBodyRejectsBrokenImageParts(t *testing.T) {
	for _, in := range []string{
		`{"instructions":"keep","input":[{"role":"user","content":[{"type":"image_url"}]}]}`,
		`{"instructions":"keep","input":[{"role":"user","content":[{"type":"image_url","image_url":{"detail":"low"}}]}]}`,
		`{"instructions":"keep","input":[{"role":"user","content":[{"type":"image_url","image_url":42}]}]}`,
	} {
		if _, err := prepareBody([]byte(in)); err == nil || !strings.Contains(err.Error(), "input[0].content[0]") {
			t.Fatalf("%s -> %v", in, err)
		}
	}
}
