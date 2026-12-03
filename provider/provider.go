// Package provider implements the multi-provider system for sol.
// This matches opencode's provider architecture for supporting multiple LLM providers.
// Provider information comes from the validated Airlock model catalog.
package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/model"
	"github.com/airlockrun/goai/provider"
	"github.com/airlockrun/goai/provider/anthropic"
	"github.com/airlockrun/goai/provider/assemblyai"
	"github.com/airlockrun/goai/provider/baseten"
	"github.com/airlockrun/goai/provider/cerebras"
	"github.com/airlockrun/goai/provider/cohere"
	"github.com/airlockrun/goai/provider/deepgram"
	"github.com/airlockrun/goai/provider/deepinfra"
	"github.com/airlockrun/goai/provider/deepseek"
	"github.com/airlockrun/goai/provider/elevenlabs"
	"github.com/airlockrun/goai/provider/fal"
	"github.com/airlockrun/goai/provider/fireworks"
	"github.com/airlockrun/goai/provider/google"
	"github.com/airlockrun/goai/provider/groq"
	"github.com/airlockrun/goai/provider/huggingface"
	"github.com/airlockrun/goai/provider/hume"
	"github.com/airlockrun/goai/provider/lmnt"
	"github.com/airlockrun/goai/provider/luma"
	"github.com/airlockrun/goai/provider/mistral"
	"github.com/airlockrun/goai/provider/openai"
	"github.com/airlockrun/goai/provider/openaicompat"
	goaiopenrouter "github.com/airlockrun/goai/provider/openrouter"
	"github.com/airlockrun/goai/provider/perplexity"
	"github.com/airlockrun/goai/provider/proxy"
	"github.com/airlockrun/goai/provider/replicate"
	"github.com/airlockrun/goai/provider/revai"
	"github.com/airlockrun/goai/provider/togetherai"
	"github.com/airlockrun/goai/provider/xai"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/tool"
)

// ParseModel parses a "provider/model" string into provider and model IDs.
// This matches opencode's parseModel function.
// Examples:
//   - "openai/gpt-4o-mini" → ("openai", "gpt-4o-mini")
//   - "anthropic/claude-3-5-sonnet" → ("anthropic", "claude-3-5-sonnet")
//   - "gpt-4o-mini" → ("openai", "gpt-4o-mini")  // defaults to openai
func ParseModel(model string) (providerID, modelID string) {
	parts := strings.SplitN(model, "/", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	// Default to openai if no provider specified
	return "openai", model
}

// Options holds configuration for creating a provider.
type Options struct {
	// InputModalities overrides the catalog input declaration for this selected
	// model. Custom endpoints use their explicitly confirmed vision setting.
	// Model input declarations do not establish endpoint transport support.
	InputModalities *ModelModalities
	APIKey          string
	// BaseURL selects an explicit provider endpoint. Generic provider construction
	// panics when neither BaseURL nor the catalog declares an endpoint.
	BaseURL string

	// HTTPClient sends language requests for OpenAI, Google, xAI, Moonshot and
	// the explicit openai-compatible provider.
	HTTPClient *http.Client

	// SupportsStructuredOutputs controls native json_schema response formats for
	// the explicit openai-compatible provider. Nil defaults to false for that
	// provider.
	SupportsStructuredOutputs *bool

	// IncludeUsage controls stream_options.include_usage for the explicit
	// openai-compatible provider. Nil defaults to false for that provider.
	IncludeUsage *bool
}

// ProxyOptions holds configuration for creating a proxy-backed model.
type ProxyOptions struct {
	BaseURL string // Proxy server URL (e.g., "http://localhost:8080")
	Token   string // Bearer token for authentication
}

// CreateModel creates a language model from provider and model IDs.
// This is the main entry point for getting a model instance.
func CreateModel(providerID, modelID string, opts Options) stream.Model {
	opts, protocol, ok := modelEndpointOptions(providerID, modelID, KindLanguage, opts)
	if !ok {
		return nil
	}
	p := createProvider(providerID, opts)
	m := languageModelForProtocol(p, providerID, modelID, protocol)
	if m == nil {
		return nil
	}
	modalities := opts.InputModalities
	if modalities == nil {
		modalities = InputModalities(providerID, modelID)
	} else {
		modalities = &ModelModalities{Input: append([]string(nil), modalities.Input...)}
	}
	return &inputModel{Model: m, modalities: modalities}
}

func languageModelForProtocol(p provider.Provider, providerID, modelID, protocol string) stream.Model {
	if protocol == "chat-completions" {
		switch providerID {
		case "openai":
			return p.(*openai.Provider).Chat(modelID)
		case "xai":
			return p.(*xai.Provider).Chat(modelID)
		}
	}
	return p.Model(modelID)
}

// CreateProxyModel creates a model that proxies LLM calls through an Airlock-compatible endpoint.
// The full model string (e.g., "anthropic/claude-sonnet-4-20250514") is passed to the proxy
// which resolves credentials and forwards to the real provider.
func CreateProxyModel(fullModelID string, opts ProxyOptions) stream.Model {
	return proxy.Model(fullModelID, proxy.Options{
		BaseURL: opts.BaseURL,
		Token:   opts.Token,
	})
}

// providerFactory builds a goai provider from sol's generic Options.
type providerFactory func(Options) provider.Provider

// providerFactories registers each goai provider sol can dispatch by ID.
// Mirrors ai-sdk's createProviderRegistry pattern (the registry itself
// is the dispatch surface; each provider package stays decoupled).
// Adapted for Go: the table is populated at init time rather than
// hand-rolled by each caller.
//
// IMPORTANT: every provider that has a dedicated goai package must be
// registered here. Falling through to the default would route the call
// to OpenAI's API with the wrong API key — and skip provider-specific
// message conversion (e.g. DeepSeek's reasoning_content rules).
var providerFactories = map[string]providerFactory{
	// Direct providers (each has its own wire format).
	"openai": func(o Options) provider.Provider {
		return openai.New(provider.Options{APIKey: o.APIKey, BaseURL: o.BaseURL, HTTPClient: o.HTTPClient})
	},
	"anthropic": func(o Options) provider.Provider {
		return anthropic.New(anthropic.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"google": func(o Options) provider.Provider {
		return google.New(google.Options{APIKey: o.APIKey, BaseURL: o.BaseURL, HTTPClient: o.HTTPClient})
	},
	"mistral": func(o Options) provider.Provider {
		return mistral.New(mistral.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"cohere": func(o Options) provider.Provider {
		return cohere.New(cohere.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},

	// OpenAI-compatible providers — must NOT fall through to the openai
	// package because their endpoints, default base URLs, and (for
	// deepseek) message conversion are all different.
	"deepseek": func(o Options) provider.Provider {
		return deepseek.New(deepseek.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"groq": func(o Options) provider.Provider { return groq.New(groq.Options{APIKey: o.APIKey, BaseURL: o.BaseURL}) },
	"fireworks": func(o Options) provider.Provider {
		return fireworks.New(fireworks.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"fireworks-ai": func(o Options) provider.Provider {
		return fireworks.New(fireworks.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"cerebras": func(o Options) provider.Provider {
		return cerebras.New(cerebras.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"perplexity": func(o Options) provider.Provider {
		return perplexity.New(perplexity.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"togetherai": func(o Options) provider.Provider {
		return togetherai.New(togetherai.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"deepinfra": func(o Options) provider.Provider {
		return deepinfra.New(deepinfra.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"baseten": func(o Options) provider.Provider { return baseten.New(baseten.Options{APIKey: o.APIKey}) }, // baseten.Options has no BaseURL — model deployments embed the URL
	"xai": func(o Options) provider.Provider {
		return xai.New(xai.Options{APIKey: o.APIKey, BaseURL: o.BaseURL, HTTPClient: o.HTTPClient})
	},
	"moonshotai": func(o Options) provider.Provider {
		baseURL := o.BaseURL
		if baseURL == "" {
			baseURL = "https://api.moonshot.ai/v1"
		}
		return newOpenAICompatProvider("moonshotai", baseURL, o.APIKey, nil, openaicompat.Options{
			HTTPClient:                o.HTTPClient,
			SupportsStructuredOutputs: true,
			MessageConverter: func(_ string, messages []message.Message) ([]any, error) {
				converted, err := openaicompat.ConvertMessages(messages)
				if err != nil {
					return nil, err
				}
				index := 0
				for _, msg := range messages {
					if msg.Role != message.RoleAssistant {
						continue
					}
					for index < len(converted) && converted[index].(map[string]any)["role"] != "assistant" {
						index++
					}
					var reasoning strings.Builder
					for _, part := range msg.Content.Parts {
						if p, ok := part.(message.ReasoningPart); ok {
							reasoning.WriteString(p.Text)
						}
					}
					if reasoning.Len() > 0 {
						converted[index].(map[string]any)["reasoning_content"] = reasoning.String()
					}
					index++
				}
				return converted, nil
			},
			ProviderToolConverter: func(t tool.Tool) (json.RawMessage, error) {
				if t.ProviderID != "moonshotai.web_search" || t.Name != "$web_search" || len(t.Args) != 0 {
					return nil, fmt.Errorf("moonshotai: unsupported builtin tool %q", t.ProviderID)
				}
				return json.RawMessage(`{"type":"builtin_function","function":{"name":"$web_search"}}`), nil
			},
		})
	},
	"huggingface": func(o Options) provider.Provider {
		return huggingface.New(huggingface.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	// OpenRouter is an OpenAI-compatible gateway with no dedicated goai
	// package; route it through openaicompat (/chat/completions), defaulting
	// to its API root so it never falls through to api.openai.com.
	"openrouter": func(o Options) provider.Provider {
		baseURL := o.BaseURL
		if baseURL == "" {
			baseURL = OpenRouterBaseURL
		}
		// Chat routes through openaicompat; image/speech/transcription use the
		// dedicated goai openrouter provider, whose wire shapes (POST /images,
		// JSON-base64 transcription) differ from OpenAI's.
		return newOpenAICompatProvider("openrouter", baseURL, o.APIKey,
			goaiopenrouter.New(provider.Options{APIKey: o.APIKey, BaseURL: baseURL}),
			openaicompat.Options{SupportsStructuredOutputs: true, FileValidator: openRouterFileValidator(baseURL)})
	},
	"openai-compatible": func(o Options) provider.Provider {
		baseURL := strings.TrimSpace(o.BaseURL)
		if baseURL == "" {
			panic("provider openai-compatible requires BaseURL")
		}
		baseURL = strings.TrimRight(baseURL, "/")
		includeUsage := false
		if o.IncludeUsage != nil {
			includeUsage = *o.IncludeUsage
		}
		supportsStructuredOutputs := false
		if o.SupportsStructuredOutputs != nil {
			supportsStructuredOutputs = *o.SupportsStructuredOutputs
		}
		return newOpenAICompatProvider("openai-compatible", baseURL, o.APIKey, nil,
			openaicompat.Options{
				SupportsStructuredOutputs: supportsStructuredOutputs,
				IncludeUsage:              &includeUsage,
				HTTPClient:                o.HTTPClient,
			})
	},

	// Speech / audio / image providers.
	"elevenlabs": func(o Options) provider.Provider {
		return elevenlabs.New(elevenlabs.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"deepgram": func(o Options) provider.Provider {
		return deepgram.New(deepgram.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"assemblyai": func(o Options) provider.Provider {
		return assemblyai.New(assemblyai.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"revai": func(o Options) provider.Provider {
		return revai.New(revai.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
	"lmnt": func(o Options) provider.Provider { return lmnt.New(lmnt.Options{APIKey: o.APIKey, BaseURL: o.BaseURL}) },
	"hume": func(o Options) provider.Provider { return hume.New(hume.Options{APIKey: o.APIKey, BaseURL: o.BaseURL}) },
	"fal":  func(o Options) provider.Provider { return fal.New(fal.Options{APIKey: o.APIKey, BaseURL: o.BaseURL}) },
	"luma": func(o Options) provider.Provider { return luma.New(luma.Options{APIKey: o.APIKey, BaseURL: o.BaseURL}) },
	"replicate": func(o Options) provider.Provider {
		return replicate.New(replicate.Options{APIKey: o.APIKey, BaseURL: o.BaseURL})
	},
}

// createProvider instantiates a goai provider by ID. A provider with no
// dedicated factory above is treated as OpenAI-compatible (the common case for
// gateways): it routes through openaicompat's /chat/completions wire format at
// the configured base URL, falling back to the catalog provider's API root.
// It must NOT fall through to the openai package — that speaks the Responses
// API at api.openai.com and would send a foreign API key to OpenAI.
func createProvider(providerID string, opts Options) provider.Provider {
	if f, ok := providerFactories[providerID]; ok {
		return f(opts)
	}
	baseURL := strings.TrimSpace(opts.BaseURL)
	if baseURL == "" {
		if info, ok := GetProviderInfo(providerID); ok {
			baseURL = info.API
		}
	}
	return newOpenAICompatProvider(providerID, baseURL, opts.APIKey, nil,
		openaicompat.Options{SupportsStructuredOutputs: true})
}

// CreateImageModel creates an image generation model from provider and model IDs.
func CreateImageModel(providerID, modelID string, opts Options) model.ImageModel {
	opts, _, ok := modelEndpointOptions(providerID, modelID, KindImage, opts)
	if !ok {
		return nil
	}
	return createProvider(providerID, opts).ImageModel(modelID)
}

// CreateEmbeddingModel creates an embedding model from provider and model IDs.
func CreateEmbeddingModel(providerID, modelID string, opts Options) model.EmbeddingModel {
	opts, _, ok := modelEndpointOptions(providerID, modelID, KindEmbedding, opts)
	if !ok {
		return nil
	}
	return createProvider(providerID, opts).EmbeddingModel(modelID)
}

// CreateSpeechModel creates a text-to-speech model from provider and model IDs.
func CreateSpeechModel(providerID, modelID string, opts Options) model.SpeechModel {
	opts, _, ok := modelEndpointOptions(providerID, modelID, KindSpeech, opts)
	if !ok {
		return nil
	}
	return createProvider(providerID, opts).SpeechModel(modelID)
}

// CreateTranscriptionModel creates a speech-to-text model from provider and model IDs.
func CreateTranscriptionModel(providerID, modelID string, opts Options) model.TranscriptionModel {
	opts, _, ok := modelEndpointOptions(providerID, modelID, KindTranscription, opts)
	if !ok {
		return nil
	}
	return createProvider(providerID, opts).TranscriptionModel(modelID)
}

// GetEnvVarName returns the primary environment variable name for a provider's API key.
// Uses the active model catalog when available.
func GetEnvVarName(providerID string) string {
	if info, ok := GetProviderInfo(providerID); ok && len(info.Env) > 0 {
		return info.Env[0]
	}
	// Default to OpenAI-style naming
	return strings.ToUpper(providerID) + "_API_KEY"
}

// GetDisplayName returns the display name for a provider.
// Uses the active model catalog when available.
func GetDisplayName(providerID string) string {
	if info, ok := GetProviderInfo(providerID); ok {
		return info.Name
	}
	return providerID
}
