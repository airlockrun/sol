package provider

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	goaiprovider "github.com/airlockrun/goai/provider"
)

const (
	PricingBaseTextEstimate = "base_text_estimate"
	PricingUnknown          = "unknown"
)

// ModelMetadataV2 preserves the upstream dimensions without treating them as
// flat token prices or claiming that every published API is executable.
type ModelMetadataV2 struct {
	Type           string              `json:"type"`
	Source         string              `json:"source"`
	ProviderID     string              `json:"provider_id"`
	API            map[string]ModelAPI `json:"api"`
	RecommendedAPI string              `json:"recommended_api,omitempty"`
	Cost           json.RawMessage     `json:"cost,omitempty"`
	Modalities     json.RawMessage     `json:"modalities,omitempty"`
	Capabilities   json.RawMessage     `json:"capabilities,omitempty"`
	Limit          json.RawMessage     `json:"limit,omitempty"`
}

type ModelAPI struct {
	BaseURL       string          `json:"base_url"`
	Path          string          `json:"path,omitempty"`
	SDK           json.RawMessage `json:"sdk,omitempty"`
	Compatibility json.RawMessage `json:"compatibility,omitempty"`
	Capabilities  json.RawMessage `json:"capabilities,omitempty"`
}

// TextCostEstimate returns a complete base text-token pair, never a media-unit
// price or an incomplete pair whose missing side could be mistaken for zero.
func (m ModelInfo) TextCostEstimate() *ModelCost {
	if m.Cost == nil || m.Cost.Input == nil || m.Cost.Output == nil || m.PricingQuality == PricingUnknown {
		return nil
	}
	if m.ModelsDevV2 == nil && m.Kind != KindLanguage && m.Kind != KindEmbedding {
		return nil
	}
	return m.Cost
}

// ExecutionUnsupportedReason describes transport support independently of feed
// lifecycle status. Deprecated models may still resolve for configured callers.
func ExecutionUnsupportedReason(providerID string, m ModelInfo) string {
	p, ok := GetProviderInfo(providerID)
	if !ok {
		return "provider is absent from the catalog"
	}
	_, reason := executionEndpoint(providerID, p.API, m)
	return reason
}

func executionEndpoint(providerID, bridgeURL string, m ModelInfo) (string, string) {
	if _, reserved := reservedProviders[providerID]; reserved {
		return "", "reserved provider models require runtime configuration"
	}
	switch m.Kind {
	case KindRealtime, KindDecision, KindExtraction, KindAudio, KindVideo, KindReranking:
		return "", fmt.Sprintf("Sol has no %s execution adapter", m.Kind)
	}
	if providerID == "google" && m.Kind == KindImage && !strings.HasPrefix(m.ID, "gemini-") {
		return "", "Google image adapter requires a gemini- model ID"
	}
	if m.ModelsDevV2 == nil {
		if _, native := providerFactories[providerID]; !native {
			parsed, err := url.Parse(bridgeURL)
			if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || strings.Contains(bridgeURL, "${") {
				return "", "provider requires an explicit usable connection root"
			}
			if m.Kind != KindLanguage {
				return "", "non-text endpoint requires protocol metadata or a registered adapter"
			}
		}
		root := bridgeURL
		if _, native := providerFactories[providerID]; native {
			root = ""
		}
		if supportsModel(createProvider(providerID, Options{BaseURL: root}), m) {
			return "", ""
		}
		return "", fmt.Sprintf("provider %s has no registered %s adapter", providerID, m.Kind)
	}
	// Native providers determine wire formats. Generic providers only use the
	// explicit v1 connection bridge and the chat-completions protocol.
	var protocols []string
	switch providerID {
	case "openai", "xai":
		switch m.Kind {
		case KindLanguage:
			protocols = []string{"responses", "chat-completions"}
		case KindImage:
			protocols = []string{"images"}
		case KindEmbedding:
			protocols = []string{"embeddings"}
		case KindSpeech:
			protocols = []string{"speech"}
		case KindTranscription:
			protocols = []string{"transcriptions"}
		}
	case "google":
		switch m.Kind {
		case KindLanguage:
			protocols = []string{"generate-content"}
		case KindSpeech:
			protocols = []string{"speech", "generate-content"}
		case KindTranscription:
			if strings.HasSuffix(m.ID, "-live") {
				return "", "Google live models require streaming transcription"
			}
			protocols = []string{"transcriptions", "interactions"}
		case KindImage:
			if strings.HasPrefix(m.ID, "gemini-") {
				protocols = []string{"generate-content"}
			}
		case KindEmbedding:
			protocols = []string{"embed-content"}
		}
	case "anthropic":
		if m.Kind == KindLanguage {
			protocols = []string{"messages"}
		}
	case "cohere":
		switch m.Kind {
		case KindLanguage:
			protocols = []string{"cohere-chat"}
		case KindEmbedding:
			protocols = []string{"embeddings"}
		}
	default:
		if _, native := providerFactories[providerID]; native {
			// Protocol names here match the existing native implementations; actual
			// capability constructors below reject nil adapters.
			switch m.Kind {
			case KindLanguage:
				protocols = []string{"chat-completions"}
			case KindImage:
				protocols = []string{"images"}
			case KindEmbedding:
				protocols = []string{"embeddings"}
			case KindSpeech:
				protocols = []string{"speech"}
			case KindTranscription:
				protocols = []string{"transcriptions"}
			}
		} else if m.Kind == KindLanguage && bridgeURL != "" {
			protocols = []string{"chat-completions"}
		}
	}
	for _, protocol := range protocols {
		api, ok := m.ModelsDevV2.API[protocol]
		if !ok || api.Path != "" || api.BaseURL == "" || strings.Contains(api.BaseURL, "${") {
			continue
		}
		parsed, err := url.Parse(api.BaseURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
			continue
		}
		_, native := providerFactories[providerID]
		if !native && strings.TrimRight(api.BaseURL, "/") != strings.TrimRight(bridgeURL, "/") {
			continue
		}
		// Protocol metadata does not grant a credential destination. Native
		// factories retain their roots; generic routing requires the bridge.
		root := bridgeURL
		if native {
			root = ""
		}
		if supportsModel(createProvider(providerID, Options{BaseURL: root}), m) {
			return protocol, ""
		}
	}
	available := make([]string, 0, len(m.ModelsDevV2.API))
	for protocol := range m.ModelsDevV2.API {
		available = append(available, protocol)
	}
	sort.Strings(available)
	return "", fmt.Sprintf("no supported %s endpoint for provider %s; available protocols: %s", m.Kind, providerID, strings.Join(available, ", "))
}

func supportsModel(p goaiprovider.Provider, m ModelInfo) bool {
	switch m.Kind {
	case KindLanguage:
		return p.Model(m.ID) != nil
	case KindImage:
		return p.ImageModel(m.ID) != nil
	case KindEmbedding:
		return p.EmbeddingModel(m.ID) != nil
	case KindSpeech:
		return p.SpeechModel(m.ID) != nil
	case KindTranscription:
		return p.TranscriptionModel(m.ID) != nil
	default:
		return false
	}
}

func modelEndpointOptions(providerID, modelID string, kind ModelKind, opts Options) (Options, string, bool) {
	m, ok := GetModelInfo(providerID, modelID)
	if !ok {
		return opts, "", true
	}
	p, found := GetProviderInfo(providerID)
	if !found {
		return opts, "", false
	}
	return endpointOptions(providerID, p.API, *m, kind, opts)
}

func endpointOptions(providerID, bridgeURL string, m ModelInfo, kind ModelKind, opts Options) (Options, string, bool) {
	probe, ok := executionModelForKind(providerID, m, kind)
	if !ok {
		return opts, "", false
	}
	root := bridgeURL
	if m.ModelsDevV2 == nil && opts.BaseURL != "" {
		root = opts.BaseURL
	}
	protocol, reason := executionEndpoint(providerID, root, probe)
	if reason != "" {
		return opts, "", false
	}
	if opts.BaseURL == "" && m.ModelsDevV2 != nil {
		if _, native := providerFactories[providerID]; !native {
			opts.BaseURL = bridgeURL
		}
	}
	return opts, protocol, true
}

func executionModelForKind(providerID string, m ModelInfo, kind ModelKind) (ModelInfo, bool) {
	if m.Kind == kind {
		return m, true
	}
	if kind == KindImage && m.Kind == KindLanguage && m.Modalities != nil && containsStr(m.Modalities.Output, "image") && (m.ModelsDevV2 != nil || providerID == "google") {
		m.Kind = KindImage
		return m, true
	}
	return m, false
}
