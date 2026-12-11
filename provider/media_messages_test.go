package provider

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/provider/openai"
	"github.com/airlockrun/goai/provider/openaicompat"
	"github.com/airlockrun/goai/stream"
)

func TestPrepareMediaMessages(t *testing.T) {
	image := message.ToolContentItem{Type: "image-data", MediaType: "image/png", Data: "aW1n"}
	canonical := []message.Message{
		message.NewAssistantMessageWithParts(message.ToolCallPart{ID: "old", Name: "read", Input: json.RawMessage(`{"filePath":"/old"}`)}),
		message.NewToolMessage("old", "read", message.ContentOutput{Value: []message.ToolContentItem{{Type: "text", Text: "original read receipt"}, image}}),
		message.NewAssistantMessageWithParts(message.ToolCallPart{ID: "new", Name: "read", Input: json.RawMessage(`{"filePath":"/new"}`)}),
		message.NewToolMessage("new", "read", message.ContentOutput{Value: []message.ToolContentItem{image}}),
	}
	before, _ := json.Marshal(canonical)
	responses := openai.NewResponsesModel("fixture", openai.ResponsesConfig{Provider: "fixture", URL: "https://fixture.invalid", ConfigureRequest: func(*http.Request) error { return nil }})
	for _, tc := range []struct {
		name         string
		validator    ModelValidator
		bytes, count int
		old, new     bool
	}{
		{"supported", &inputModel{Model: responses, modalities: &ModelModalities{Input: []string{"text", "image"}}}, 8, 2, true, true},
		{"newest bytes", &inputModel{Model: responses, modalities: &ModelModalities{Input: []string{"image"}}}, 4, 2, false, true},
		{"newest count", &inputModel{Model: responses, modalities: &ModelModalities{Input: []string{"image"}}}, 8, 1, false, true},
		{"nonvision replay", &inputModel{Model: responses, modalities: &ModelModalities{Input: []string{"text"}}}, 8, 2, false, false},
		{"user vision not tool vision", &inputModel{Model: openaicompat.New(openaicompat.Options{BaseURL: "https://fixture.invalid"}).Model("fixture"), modalities: &ModelModalities{Input: []string{"image"}}}, 8, 2, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := PrepareMediaMessages(t.Context(), canonical, tc.validator, tc.bytes, tc.count)
			if err != nil {
				t.Fatal(err)
			}
			for i, want := range map[int]bool{1: tc.old, 3: tc.new} {
				result := out[i].Content.Parts[0].(message.ToolResultPart)
				original := canonical[i].Content.Parts[0].(message.ToolResultPart)
				if result.ToolCallID != original.ToolCallID || result.ToolName != original.ToolName {
					t.Fatal("identity changed")
				}
				items := result.Output.(message.ContentOutput).Value
				got := items[len(items)-1]
				if want && (got.Type != "image-data" || got.Data != image.Data) {
					t.Fatal("supported bytes changed")
				}
				if !want && (got.Type != "text" || !strings.Contains(got.Text, "image not supplied to this model")) {
					t.Fatal("omission is not explicit")
				}
			}
			if err := tc.validator.ValidateMessages(out); err != nil {
				t.Fatal(err)
			}
			after, _ := json.Marshal(canonical)
			if string(before) != string(after) {
				t.Fatal("canonical history mutated")
			}
		})
	}
}

func TestPreparedMediaNativeResponsesWire(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: attachmentRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "function_call_output") || !strings.Contains(string(body), "opaque-call") || !strings.Contains(string(body), "data:image/png;base64,aW1n") {
			t.Fatalf("native image encoding lost: %s", body)
		}
		return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"owned fixture"}}`)), Request: req}, nil
	})}
	actual := openai.NewResponsesModel("fixture", openai.ResponsesConfig{Provider: "fixture", URL: "https://fixture.invalid", HTTPClient: client, ConfigureRequest: func(*http.Request) error { return nil }})
	m := &inputModel{Model: actual, modalities: &ModelModalities{Input: []string{"text", "image"}}}
	messages := []message.Message{message.NewToolMessage("opaque-call", "read", message.ContentOutput{Value: []message.ToolContentItem{{Type: "image-data", Data: "aW1n", MediaType: "image/png"}}})}
	prepared, err := PrepareMediaMessages(t.Context(), messages, m, 4, 1)
	if err != nil {
		t.Fatal(err)
	}
	events, _ := m.Stream(t.Context(), &stream.CallOptions{Messages: prepared})
	if events != nil {
		for range events {
		}
	}
	if calls != 1 {
		t.Fatalf("requests=%d", calls)
	}
}
