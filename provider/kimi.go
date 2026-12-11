package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/model"
	"github.com/airlockrun/goai/provider/openaicompat"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/tool"
)

const kimiFormulaPath = "/formulas/moonshot/web-search:latest"
const kimiFormulaMaxBytes = 1 << 20
const kimiFormulaTimeout = 30 * time.Second

type kimiProvider struct {
	*openAICompatProvider
	search *KimiFormula
}

type kimiModel struct {
	*openaicompat.CompatModel
	search *KimiFormula
}

func newKimiProvider(o Options) *kimiProvider {
	base := strings.TrimRight(strings.TrimSpace(o.BaseURL), "/")
	if base == "" {
		base = "https://api.moonshot.ai/v1"
	}
	client := http.DefaultClient
	if o.HTTPClient != nil {
		client = o.HTTPClient
	}
	owned := *client
	owned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &kimiProvider{
		openAICompatProvider: newOpenAICompatProvider("moonshotai", base, o.APIKey, nil, openaicompat.Options{
			HTTPClient: &owned, SupportsStructuredOutputs: true, MessageConverter: kimiMessages,
		}),
		search: &KimiFormula{base: base, key: o.APIKey, http: &owned},
	}
}

func (p *kimiProvider) Model(id string) stream.Model {
	return &kimiModel{CompatModel: p.compat.Model(id).(*openaicompat.CompatModel), search: p.search}
}

func (p *kimiProvider) LanguageModel(id string) model.LanguageModel {
	return &kimiModel{CompatModel: p.compat.Model(id).(*openaicompat.CompatModel), search: p.search}
}

// KimiFormula uses the selected native model's credential, API root and HTTP
// transport for Moonshot's official web-search tool. Requests are not retried.
type KimiFormula struct {
	base string
	key  string
	http *http.Client
}

// KimiFormulaForModel requires a normally constructed native Moonshot model.
// Proxy and unrelated models cannot supply its credentialed Formula transport.
func KimiFormulaForModel(m stream.Model) (*KimiFormula, error) {
	if input, ok := m.(*inputModel); ok {
		m = input.Model
	}
	kimi, ok := m.(*kimiModel)
	if !ok || kimi.search == nil {
		return nil, errors.New("Kimi search requires a native Moonshot model with Formula transport")
	}
	return kimi.search, nil
}

func (c *KimiFormula) request(ctx context.Context, method, path string, body any, dst any) error {
	if c.key == "" {
		return errors.New("moonshotai: Formula API requires an API key")
	}
	u, err := url.Parse(c.base)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("moonshotai: invalid Formula API root")
	}
	var data []byte
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil || len(data) > kimiFormulaMaxBytes {
			return errors.New("moonshotai: invalid or oversized Formula request")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, kimiFormulaTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+kimiFormulaPath+path, bytes.NewReader(data))
	if err != nil {
		return errors.New("moonshotai: invalid Formula request")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("moonshotai: Formula transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Provider bodies can contain request data; keep errors credential-free.
		return fmt.Errorf("moonshotai: Formula API HTTP %d", resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, kimiFormulaMaxBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("moonshotai: reading Formula response failed")
	}
	if len(data) > kimiFormulaMaxBytes {
		return errors.New("moonshotai: Formula response exceeds byte limit")
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return errors.New("moonshotai: invalid Formula response JSON")
	}
	return nil
}

// Tools fetches the official declaration. Unknown declaration fields fail closed
// because the Chat Completions adapter must represent the declaration faithfully.
func (c *KimiFormula) Tools(ctx context.Context) (tool.Set, error) {
	var response struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := c.request(ctx, http.MethodGet, "/tools", nil, &response); err != nil {
		return nil, err
	}
	if len(response.Tools) != 1 {
		return nil, errors.New("moonshotai: expected one official web-search function")
	}
	var declaration struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	decoder := json.NewDecoder(bytes.NewReader(response.Tools[0]))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&declaration); err != nil || declaration.Type != "function" || declaration.Function.Name != "web_search" {
		return nil, errors.New("moonshotai: unsupported official web-search declaration")
	}
	var parameters struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(declaration.Function.Parameters, &parameters) != nil || parameters.Type != "object" {
		return nil, errors.New("moonshotai: invalid official web-search parameters")
	}
	return tool.Set{"web_search": {Name: "web_search", Description: declaration.Function.Description, InputSchema: declaration.Function.Parameters}}, nil
}

// Execute sends function arguments unchanged and returns the official output.
// Encrypted search output is opaque and must be echoed verbatim to the model.
func (c *KimiFormula) Execute(ctx context.Context, name, arguments string) (string, error) {
	var args map[string]json.RawMessage
	if name != "web_search" || len(arguments) > 16<<10 || json.Unmarshal([]byte(arguments), &args) != nil || args == nil {
		return "", errors.New("moonshotai: invalid official web-search call")
	}
	var response struct {
		Status  string `json:"status"`
		Context struct {
			Output          string `json:"output"`
			EncryptedOutput string `json:"encrypted_output"`
		} `json:"context"`
	}
	if err := c.request(ctx, http.MethodPost, "/fibers", struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{name, arguments}, &response); err != nil {
		return "", err
	}
	if response.Status != "succeeded" {
		return "", errors.New("moonshotai: official web-search fiber did not succeed")
	}
	if response.Context.Output != "" {
		return response.Context.Output, nil
	}
	if response.Context.EncryptedOutput != "" {
		return response.Context.EncryptedOutput, nil
	}
	return "", errors.New("moonshotai: official web-search fiber returned no output")
}

func kimiMessages(_ string, messages []message.Message) ([]any, error) {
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
}
