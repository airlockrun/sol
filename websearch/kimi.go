package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/airlockrun/goai"
	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/sol/provider"
)

const kimiMaxRounds = 3
const kimiMaxSearchCalls = 2
const kimiMaxOutputTokens = 2048
const kimiSearchTimeout = 2 * time.Minute

func (c *modelClient) searchKimi(parent context.Context, model stream.Model, req Request) (*Response, error) {
	if !supportedKimiSearchModel(c.model.ID()) || c.model.Provider() != "moonshotai" {
		return nil, errors.New("websearch/kimi: requires a supported K3.1 official-tool model")
	}
	if len(req.Query) > 8192 {
		return nil, errors.New("websearch/kimi: query exceeds byte limit")
	}
	formula := c.kimiTools
	if formula == nil {
		var err error
		formula, err = provider.KimiFormulaForModel(c.model)
		if err != nil {
			return nil, fmt.Errorf("websearch/kimi: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(parent, kimiSearchTimeout)
	defer cancel()
	tools, err := formula.Tools(ctx)
	if err != nil {
		return nil, fmt.Errorf("websearch/kimi: %w", err)
	}
	messages := []message.Message{message.NewUserMessage(req.Query)}
	seen := map[string]bool{}
	var results []Result
	searchCalls := 0
	addSources := func(sources []Result) {
		for _, source := range sources {
			u, err := url.Parse(source.URL)
			if err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && !seen[source.URL] {
				seen[source.URL] = true
				results = append(results, source)
			}
		}
	}
	for round := 0; round < kimiMaxRounds; round++ {
		choice := "auto"
		if round == 0 {
			choice = "required"
		} else if searchCalls == kimiMaxSearchCalls || round == kimiMaxRounds-1 {
			choice = "none"
		}
		maxTokens := kimiMaxOutputTokens
		result, err := goai.GenerateText(ctx, stream.Input{
			Model: model, Messages: messages, Tools: tools, ToolChoice: choice,
			MaxOutputTokens: &maxTokens, ProviderOptions: map[string]any{"reasoningEffort": "low"},
			MaxRetries: 0, MaxRetriesSet: true,
		})
		if err != nil {
			return nil, fmt.Errorf("websearch/kimi: %w", err)
		}
		addSources(sourcesToResults(result.Sources))
		if result.FinishReason == stream.FinishReasonStop && len(result.ToolCalls) == 0 {
			if searchCalls == 0 {
				return nil, errors.New("websearch/kimi: model returned without executing official search")
			}
			if strings.TrimSpace(result.Text) == "" {
				return nil, errors.New("websearch/kimi: official search returned no synthesis")
			}
			return &Response{Results: results, Synthesis: result.Text, Provider: "kimi"}, nil
		}
		if result.FinishReason != stream.FinishReasonToolCalls || len(result.ToolCalls) == 0 {
			return nil, errors.New("websearch/kimi: incomplete official-search completion")
		}
		if round == kimiMaxRounds-1 || searchCalls+len(result.ToolCalls) > kimiMaxSearchCalls {
			return nil, errors.New("websearch/kimi: official search exceeded call budget")
		}
		ids := map[string]bool{}
		for _, tc := range result.ToolCalls {
			var args map[string]json.RawMessage
			if tc.Name != "web_search" || tc.ID == "" || ids[tc.ID] || len(tc.Input) > 16<<10 || json.Unmarshal(tc.Input, &args) != nil || args == nil {
				return nil, errors.New("websearch/kimi: invalid official web-search tool call")
			}
			ids[tc.ID] = true
		}
		parts := []message.Part{}
		for _, reasoning := range result.Steps[len(result.Steps)-1].Reasoning() {
			parts = append(parts, message.ReasoningPart{Text: reasoning.Text, ProviderOptions: reasoning.ProviderOptions})
		}
		if result.Text != "" {
			parts = append(parts, message.TextPart{Text: result.Text})
		}
		for _, tc := range result.ToolCalls {
			parts = append(parts, message.ToolCallPart{ID: tc.ID, Name: tc.Name, Input: tc.Input})
		}
		messages = append(messages, message.Message{Role: message.RoleAssistant, Content: message.Content{Parts: parts}})
		for _, tc := range result.ToolCalls {
			output, err := formula.Execute(ctx, tc.Name, string(tc.Input))
			if err != nil {
				return nil, fmt.Errorf("websearch/kimi: %w", err)
			}
			searchCalls++
			// Only structured provider evidence supplies sources. Encrypted output
			// and URLs in generated prose are not inspectable retrieval evidence.
			var evidence struct {
				SearchResults []struct {
					Title   string `json:"title"`
					URL     string `json:"url"`
					Content string `json:"content"`
				} `json:"search_results"`
			}
			if json.Unmarshal([]byte(output), &evidence) == nil {
				for _, source := range evidence.SearchResults {
					addSources([]Result{{Title: source.Title, URL: source.URL, Snippet: source.Content}})
				}
			}
			messages = append(messages, message.NewToolMessage(tc.ID, tc.Name, message.TextOutput{Value: output}))
		}
	}
	return nil, errors.New("websearch/kimi: official search exceeded round limit")
}
