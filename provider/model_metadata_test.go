package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/model"
	"github.com/airlockrun/goai/stream"
)

func TestExecutionEndpointAlternatives(t *testing.T) {
	for _, tt := range []struct {
		name      string
		kind      ModelKind
		protocols []string
		want      string
	}{
		{"transcription plus realtime", KindTranscription, []string{"realtime", "transcriptions"}, "transcriptions"},
		{"realtime only transcription", KindTranscription, []string{"realtime"}, ""},
		{"speech", KindSpeech, []string{"speech"}, "speech"},
		{"chat alternative", KindLanguage, []string{"realtime", "chat-completions"}, "chat-completions"},
		{"unsupported type", KindRealtime, []string{"realtime"}, ""},
		{"video schema is not adapter", KindVideo, []string{"videos"}, ""},
		{"reranking has no Sol execution entry point", KindReranking, []string{"rerank"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := ModelInfo{ID: "m", Name: "M", Kind: tt.kind, Status: "deprecated", ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{}}}
			for _, p := range tt.protocols {
				m.ModelsDevV2.API[p] = ModelAPI{BaseURL: "https://api.openai.com/v1"}
			}
			protocol, reason := executionEndpoint("openai", "https://api.openai.com/v1", m)
			if protocol != tt.want || (reason == "") != (tt.want != "") {
				t.Fatalf("protocol=%q reason=%q", protocol, reason)
			}
			base := map[string]*ModelsDevProvider{"openai": {ID: "openai", Name: "OpenAI", Models: map[string]ModelInfo{"m": m}}}
			if _, ok := mergeProviderCatalog(base)["openai"].Models["m"]; ok {
				t.Fatal("deprecated model selectable")
			}
			if len(base["openai"].Models) != 1 {
				t.Fatal("source model lost")
			}
		})
	}
}

func TestCandidateCatalogConsumers(t *testing.T) {
	path := os.Getenv("CANDIDATE_CATALOG_JSON")
	if path == "" {
		t.Skip("set CANDIDATE_CATALOG_JSON for a retained complete source artifact")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source, err := decodeCatalog(data, true)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	defer server.Close()
	if fetched, _, _, err := fetchCatalog(context.Background(), server.Client(), server.URL, ""); err != nil || len(fetched) != len(source) {
		t.Fatalf("complete artifact transport: providers=%d err=%v", len(fetched), err)
	}
	picker := mergeProviderCatalog(source)
	for pid, p := range picker {
		for mid, m := range p.Models {
			if m.Status == "deprecated" {
				t.Fatalf("deprecated choice %s/%s", pid, mid)
			}
			if _, reason := executionEndpoint(pid, p.API, m); reason != "" {
				t.Fatalf("unusable picker choice %s/%s: %s", pid, mid, reason)
			}
			if ExecutableCapabilities(p, m).ImageGen {
				probe, ok := executionModelForKind(pid, m, KindImage)
				if !ok {
					t.Fatalf("image capability without factory kind: %s/%s", pid, mid)
				}
				if _, reason := executionEndpoint(pid, p.API, probe); reason != "" {
					t.Fatalf("unusable image capability %s/%s: %s", pid, mid, reason)
				}
			}
		}
	}
	openai := source["openai"]
	for id, protocol := range map[string]string{"gpt-4o-mini-transcribe": "transcriptions", "gpt-4o-mini-tts": "speech"} {
		m, ok := openai.Models[id]
		if !ok {
			t.Fatalf("configured model identity %s missing", id)
		}
		if got, reason := executionEndpoint("openai", openai.API, m); got != protocol || reason != "" {
			t.Fatalf("configured endpoint %s: %s / %s", id, got, reason)
		}
		if m.Status != "deprecated" {
			t.Fatalf("deprecation changed for %s", id)
		}
		if _, ok := picker["openai"].Models[id]; ok {
			t.Fatalf("deprecated choice %s", id)
		}
	}
	m := openai.Models["gpt-image-2.5-flare"]
	if m.Cost != nil || m.PricingQuality != PricingUnknown {
		t.Fatal("image output flattened into text-token cost")
	}
	if _, ok := picker["openai"].Models[m.ID]; !ok || m.Status == "deprecated" || !ExecutableCapabilities(picker["openai"], m).ImageGen {
		t.Fatal("active OpenAI image model absent from usable picker")
	}
	opts, protocol, ok := endpointOptions("openai", openai.API, m, KindImage, Options{})
	if !ok || protocol != "images" {
		t.Fatalf("active image route=%q supported=%v", protocol, ok)
	}
	image := createProvider("openai", opts).ImageModel(m.ID)
	if image == nil || image.ID() != m.ID || image.Provider() != "openai" {
		t.Fatal("active image route did not create the native image adapter")
	}
	for _, pid := range []string{"openai", "openrouter"} {
		for _, suffix := range []string{"flare", "sunburst"} {
			id := "gpt-image-2.6-" + suffix
			if pid == "openrouter" {
				id = "openai/" + id
			}
			t.Run(pid+"/"+id, func(t *testing.T) {
				p := source[pid]
				m, exists := p.Models[id]
				if !exists || m.Status == "deprecated" {
					t.Fatal("active 2.6 identity missing")
				}
				if _, ok := picker[pid].Models[id]; !ok || !ExecutableCapabilities(p, m).ImageGen {
					t.Fatal("2.6 image absent from executable picker")
				}
				opts, protocol, ok := endpointOptions(pid, p.API, m, KindImage, Options{})
				if !ok || protocol != "images" {
					t.Fatalf("route=%q supported=%v", protocol, ok)
				}
				image := createProvider(pid, opts).ImageModel(id)
				if image == nil || image.ID() != id || image.Provider() != pid {
					t.Fatal("wrong native image adapter/identity")
				}
			})
		}
	}
	for _, tt := range []struct {
		pid, id, protocol string
		deprecated        bool
	}{
		{"xai", "grok-4.20-multi-agent-0309", "responses", false},
		{"google", "gemini-3.8-flash-tts", "speech", false},
		{"google", "gemini-3.8-flash-lite-tts", "speech", false},
		{"google", "gemini-3.5-transcribe", "transcriptions", false},
		{"google", "gemini-2.5-flash-preview-tts", "speech", true},
		{"google", "gemini-2.5-pro-preview-tts", "speech", true},
		{"google", "gemini-3.1-flash-tts-preview", "speech", true},
	} {
		t.Run(tt.pid+"/"+tt.id, func(t *testing.T) {
			p := source[tt.pid]
			m, exists := p.Models[tt.id]
			if !exists {
				t.Fatal("expected actual artifact identity missing")
			}
			if protocol, reason := executionEndpoint(tt.pid, p.API, m); protocol != tt.protocol || reason != "" {
				t.Fatalf("protocol=%q reason=%q", protocol, reason)
			}
			_, selectable := picker[tt.pid].Models[tt.id]
			if selectable == tt.deprecated || (m.Status == "deprecated") != tt.deprecated {
				t.Fatal("lifecycle and execution support conflated")
			}
		})
	}
	unsupported := 0
	for pid, p := range source {
		for _, m := range p.Models {
			if _, reason := executionEndpoint(pid, p.API, m); reason != "" {
				unsupported++
			}
		}
	}
	t.Logf("retained %d providers; models excluded by the current execution predicate %d (not an independent proof of unexecutability); complete bytes %d (publication ceiling is a separate gate)", len(source), unsupported, len(data))
}

func TestXAISelectedProtocolRequest(t *testing.T) {
	for _, tt := range []struct {
		name            string
		protocols       []string
		want, path, key string
	}{
		{"responses only", []string{"responses"}, "responses", "/v1/responses", "input"},
		{"chat only", []string{"chat-completions"}, "chat-completions", "/v1/chat/completions", "messages"},
		{"prefer native responses", []string{"chat-completions", "responses"}, "responses", "/v1/responses", "input"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := ModelInfo{ID: "grok-fixture", Kind: KindLanguage, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{}}}
			for _, protocol := range tt.protocols {
				m.ModelsDevV2.API[protocol] = ModelAPI{BaseURL: "https://api.x.ai/v1"}
			}
			requests := make(chan map[string]any, 1)
			client := &http.Client{Transport: testRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "configured.invalid" || r.URL.Path != tt.path || r.Header.Get("Authorization") != "Bearer fixture-key" {
					t.Errorf("unexpected native request destination/path/auth: %s", r.URL)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					return nil, err
				}
				requests <- body
				bodyText := "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n"
				if tt.want == "responses" {
					bodyText = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\ndata: [DONE]\n\n"
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(bodyText))}, nil
			})}
			opts, protocol, ok := endpointOptions("xai", "https://api.x.ai/v1", m, KindLanguage, Options{BaseURL: "https://configured.invalid/v1", APIKey: "fixture-key", HTTPClient: client})
			if !ok || protocol != tt.want {
				t.Fatalf("selected=%q supported=%v", protocol, ok)
			}
			lm := languageModelForProtocol(createProvider("xai", opts), "xai", m.ID, protocol)
			events, err := lm.Stream(context.Background(), &stream.CallOptions{Messages: []message.Message{message.NewUserMessage("fixture")}})
			if err != nil {
				t.Fatal(err)
			}
			for event := range events {
				if event.Type == stream.EventError {
					t.Fatalf("stream error: %v", event.Data)
				}
			}
			select {
			case body := <-requests:
				if body[tt.key] == nil || body["model"] != m.ID {
					t.Fatalf("wrong selected wire body: %v", body)
				}
				other := "input"
				if tt.key == "input" {
					other = "messages"
				}
				if body[other] != nil {
					t.Fatalf("mixed protocol body: %v", body)
				}
			default:
				t.Fatal("selected adapter made no request")
			}
		})
	}
}

func TestGoogleUnaryDescriptorsRequest(t *testing.T) {
	for _, tt := range []struct {
		name                string
		kind                ModelKind
		protocol, sdk, path string
	}{
		{"Google speech descriptor", KindSpeech, "speech", "@opencode/ai/protocols/google-speech", "/v1beta/models/gemini-fixture:generateContent"},
		{"Google generate-content speech", KindSpeech, "generate-content", "", "/v1beta/models/gemini-fixture:generateContent"},
		{"Google transcription descriptor", KindTranscription, "transcriptions", "@opencode/ai/protocols/google-transcription", "/v1beta/interactions"},
		{"Google interactions unary", KindTranscription, "interactions", "", "/v1beta/interactions"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sdk, _ := json.Marshal(map[string]string{"aisdk": "@ai-sdk/google", "opencodeai": tt.sdk})
			m := ModelInfo{ID: "gemini-fixture", Kind: tt.kind, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{tt.protocol: {BaseURL: "https://generativelanguage.googleapis.com/v1beta", SDK: sdk}}}}
			requests := make(chan map[string]any, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.Host, "127.0.0.1:") || r.URL.Path != tt.path || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || r.Header.Get("x-goog-api-key") != "fixture-key" || r.Header.Get("Authorization") != "" {
					t.Errorf("wrong Google unary request: %s %s", r.URL, r.Header.Get("Content-Type"))
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					http.Error(w, "fixture decode error", 400)
					return
				}
				requests <- body
				response := `{"steps":[{"content":[{"type":"text","text":"fixture transcript"}]}]}`
				if tt.kind == KindSpeech {
					response = `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/L16;rate=16000","data":"AQIDBA=="}}]}}]}`
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, response)
			}))
			defer server.Close()
			opts, protocol, ok := endpointOptions("google", "", m, tt.kind, Options{BaseURL: server.URL + "/v1beta", APIKey: "fixture-key", HTTPClient: server.Client()})
			if !ok || protocol != tt.protocol {
				t.Fatalf("selected=%q supported=%v", protocol, ok)
			}
			if opts.BaseURL != server.URL+"/v1beta" {
				t.Fatal("configured Google credential destination overwritten")
			}
			p := createProvider("google", opts)
			if tt.kind == KindSpeech {
				result, err := p.SpeechModel(m.ID).Generate(context.Background(), model.SpeechCallOptions{Text: "fixture", OutputFormat: "pcm"})
				if err != nil || len(result.Audio) != 4 {
					t.Fatalf("speech=%v err=%v", result, err)
				}
			} else {
				result, err := p.TranscriptionModel(m.ID).Transcribe(context.Background(), model.TranscribeCallOptions{Audio: []byte("fixture"), MimeType: "audio/wav", Language: "en"})
				if err != nil || result.Text != "fixture transcript" {
					t.Fatalf("transcription=%v err=%v", result, err)
				}
			}
			select {
			case body := <-requests:
				if tt.kind == KindSpeech {
					if body["contents"] == nil || body["generationConfig"] == nil || body["input"] != nil {
						t.Fatalf("not native generateContent speech: %v", body)
					}
				} else if body["model"] != m.ID || body["input"] == nil || body["generation_config"] == nil {
					t.Fatalf("not native interactions transcription: %v", body)
				}
			default:
				t.Fatal("unary adapter made no request")
			}
		})
	}
	for _, protocol := range []string{"bidi-generate-content", "live", "generate-content"} {
		m := ModelInfo{ID: "gemini-fixture", Kind: KindTranscription, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{protocol: {BaseURL: "https://generativelanguage.googleapis.com/v1beta"}}}}
		if _, reason := executionEndpoint("google", "", m); reason == "" {
			t.Fatalf("unsupported unary transcription descriptor %q accepted", protocol)
		}
	}
	live := ModelInfo{ID: "gemini-fixture-live", Kind: KindTranscription, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{"transcriptions": {BaseURL: "https://generativelanguage.googleapis.com/v1beta"}}}}
	if _, reason := executionEndpoint("google", "", live); reason == "" {
		t.Fatal("native live-only constraint ignored")
	}
}

func TestGenericEndpointRequiresBridge(t *testing.T) {
	m := ModelInfo{ID: "m", Kind: KindLanguage, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{"chat-completions": {BaseURL: "https://gateway.example/v1"}}}}
	for _, bridge := range []string{"", "https://other.example/v1"} {
		if _, reason := executionEndpoint("unknown-gateway", bridge, m); reason == "" {
			t.Fatal("unverified generic route accepted")
		}
	}
	if p, r := executionEndpoint("unknown-gateway", "https://gateway.example/v1", m); p != "chat-completions" || r != "" {
		t.Fatalf("%q %q", p, r)
	}
}

func TestNativeMetadataCannotReplaceConnectionRoot(t *testing.T) {
	m := ModelInfo{ID: "m", Kind: KindLanguage, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{"responses": {BaseURL: "https://foreign.example/v1"}}}}
	if opts, _, ok := endpointOptions("openai", "https://api.openai.com/v1", m, KindLanguage, Options{}); !ok || opts.BaseURL != "" {
		t.Fatal("model metadata replaced the native connection root")
	}
	if opts, _, ok := endpointOptions("openai", "", m, KindLanguage, Options{}); !ok || opts.BaseURL != "" {
		t.Fatal("model URL replaced the native factory destination")
	}
	m.ModelsDevV2.API["responses"] = ModelAPI{BaseURL: "https://api.openai.com/v1"}
	if opts, _, ok := endpointOptions("openai", "https://api.openai.com/v1", m, KindLanguage, Options{BaseURL: "https://configured.example/v1"}); !ok || opts.BaseURL != "https://configured.example/v1" {
		t.Fatal("configured destination overwritten")
	}
}

func TestExplicitFlatTextEndpointRemainsUsable(t *testing.T) {
	m := ModelInfo{ID: "m", Kind: KindLanguage}
	if _, _, ok := endpointOptions("custom", "", m, KindLanguage, Options{BaseURL: "https://configured.example/v1"}); !ok {
		t.Fatal("explicit compatible text root rejected")
	}
}

func TestFlatCatalogStillRequiresExecutionAdapter(t *testing.T) {
	for _, tt := range []struct {
		provider, root string
		kind           ModelKind
		supported      bool
	}{
		{"unknown", "", KindLanguage, false},
		{"unknown", "https://gateway.example/v1", KindLanguage, true},
		{"unknown", "https://gateway.example/v1", KindImage, false},
		{"deepinfra", "", KindSpeech, false},
		{"openrouter", OpenRouterBaseURL, KindEmbedding, false},
		{"cohere", "", KindReranking, false},
		{"openai", "", KindSpeech, true},
	} {
		t.Run(tt.provider+"/"+string(tt.kind), func(t *testing.T) {
			_, reason := executionEndpoint(tt.provider, tt.root, ModelInfo{ID: "fixture", Kind: tt.kind})
			if (reason == "") != tt.supported {
				t.Fatalf("reason=%q", reason)
			}
		})
	}
}

func TestImageCapabilityRequiresUsableAlternative(t *testing.T) {
	m := ModelInfo{ID: "gemini-image", Kind: KindLanguage, Modalities: &ModelModalities{Output: []string{"text", "image"}}, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{"generate-content": {BaseURL: "https://generativelanguage.googleapis.com/v1beta"}}}}
	p := &ModelsDevProvider{ID: "google", Models: map[string]ModelInfo{m.ID: m}}
	if cs := ExecutableCapabilities(p, m); !cs.Text || !cs.ImageGen {
		t.Fatalf("implemented shared transport omitted: %+v", cs)
	}
	probe, ok := executionModelForKind("google", m, KindImage)
	if !ok {
		t.Fatal("image alternative missing")
	}
	if protocol, reason := executionEndpoint("google", "", probe); protocol != "generate-content" || reason != "" {
		t.Fatalf("%q %q", protocol, reason)
	}
	m.ID = "chat-image"
	m.ModelsDevV2.API = map[string]ModelAPI{"responses": {BaseURL: "https://api.openai.com/v1"}}
	p.ID = "openai"
	if cs := ExecutableCapabilities(p, m); !cs.Text || cs.ImageGen {
		t.Fatalf("image output fabricated an images endpoint: %+v", cs)
	}
	if m.Kind != KindLanguage {
		t.Fatal("source model relabeled")
	}
}

func TestGoogleImageRequiresImplementedTransport(t *testing.T) {
	m := ModelInfo{ID: "imagen-4", Kind: KindImage, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{"predict": {BaseURL: "https://generativelanguage.googleapis.com/v1beta"}}}}
	if _, reason := executionEndpoint("google", "", m); reason == "" {
		t.Fatal("predict is not a GoAI Google image adapter")
	}
	m.ID = "gemini-image"
	m.ModelsDevV2.API["generate-content"] = ModelAPI{BaseURL: "https://generativelanguage.googleapis.com/v1beta"}
	if protocol, reason := executionEndpoint("google", "", m); protocol != "generate-content" || reason != "" {
		t.Fatalf("%q %q", protocol, reason)
	}
}

func TestRatePresence(t *testing.T) {
	var m ModelInfo
	if err := json.Unmarshal([]byte(`{"cost":{"input":0,"output":0,"cache_read":0}}`), &m); err != nil {
		t.Fatal(err)
	}
	if m.Cost.Input == nil || m.Cost.Output == nil || m.Cost.CacheRead == nil || m.Cost.CacheWrite != nil {
		t.Fatal("zero/unknown distinction lost")
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"cache_read":0`) {
		t.Fatal(string(data))
	}
}

func TestTextCostEstimateDimensions(t *testing.T) {
	zero := 0.0
	m := ModelInfo{Kind: KindLanguage, Cost: &ModelCost{Input: &zero, Output: &zero}}
	if m.TextCostEstimate() == nil {
		t.Fatal("known text zero lost")
	}
	m.Kind = KindSpeech
	if m.TextCostEstimate() != nil {
		t.Fatal("unqualified speech price treated as text tokens")
	}
	m.ModelsDevV2 = &ModelMetadataV2{Type: "speech"}
	m.PricingQuality = PricingBaseTextEstimate
	if m.TextCostEstimate() == nil {
		t.Fatal("explicit v2 text projection lost")
	}
	m.Cost.Output = nil
	if m.TextCostEstimate() != nil {
		t.Fatal("missing output treated as zero")
	}
}

func TestPickerFiltersExecutionNotOnlyKind(t *testing.T) {
	models := map[string]ModelInfo{}
	for id, protocols := range map[string][]string{"ordinary": {"realtime", "transcriptions"}, "live-only": {"realtime"}} {
		m := ModelInfo{ID: id, Name: id, Kind: KindTranscription, ModelsDevV2: &ModelMetadataV2{API: map[string]ModelAPI{}}}
		for _, p := range protocols {
			m.ModelsDevV2.API[p] = ModelAPI{BaseURL: "https://api.openai.com/v1"}
		}
		models[id] = m
	}
	base := map[string]*ModelsDevProvider{"openai": {ID: "openai", Name: "OpenAI", Models: models}}
	picker := mergeProviderCatalog(base)["openai"]
	if len(picker.Models) != 1 || picker.Models["ordinary"].ID != "ordinary" {
		t.Fatalf("picker=%v", picker.Models)
	}
	if len(base["openai"].Models) != 2 {
		t.Fatal("unsupported identity removed from source")
	}
}
