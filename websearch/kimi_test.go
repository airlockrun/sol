package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/tool"
	"github.com/airlockrun/sol/provider"
)

const kimiToolsFixture = `{"tools":[{"type":"function","function":{"name":"web_search","description":"Official search","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}}]}`
const kimiArgsFixture = `{ "query" : "Go release official site" }`

type kimiChatRequest struct {
	Model           string            `json:"model"`
	Tools           []json.RawMessage `json:"tools"`
	ToolChoice      string            `json:"tool_choice"`
	MaxTokens       int               `json:"max_tokens"`
	ReasoningEffort string            `json:"reasoning_effort"`
	Messages        []struct {
		Role       string `json:"role"`
		Content    string `json:"content"`
		ToolCallID string `json:"tool_call_id"`
		Reasoning  string `json:"reasoning_content"`
		ToolCalls  []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"messages"`
}

type kimiAccountedModel struct {
	stream.Model
	turns int
}

func (m *kimiAccountedModel) Stream(ctx context.Context, options *stream.CallOptions) (<-chan stream.Event, error) {
	m.turns++
	return m.Model.Stream(ctx, options)
}

type kimiScopedTools struct {
	KimiOfficialTools
	denyTools, denyFiber bool
	declarations, fibers int
}

func (s *kimiScopedTools) Tools(ctx context.Context) (tool.Set, error) {
	s.declarations++
	if s.denyTools {
		return nil, errors.New("fixture authority denied declarations")
	}
	return s.KimiOfficialTools.Tools(ctx)
}
func (s *kimiScopedTools) Execute(ctx context.Context, name, args string) (string, error) {
	s.fibers++
	if s.denyFiber {
		return "", errors.New("fixture authority denied fiber")
	}
	return s.KimiOfficialTools.Execute(ctx, name, args)
}

func TestKimiExplicitOfficialToolsPreserveModelWrapper(t *testing.T) {
	for _, stage := range []string{"allowed", "deny declarations", "deny fiber"} {
		t.Run(stage, func(t *testing.T) {
			var chats, fibers atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/tools"):
					fmt.Fprint(w, kimiToolsFixture)
				case strings.HasSuffix(r.URL.Path, "/fibers"):
					fibers.Add(1)
					fmt.Fprint(w, `{"status":"succeeded","context":{"encrypted_output":"opaque unchanged"}}`)
				default:
					if chats.Add(1) == 1 {
						kimiChunk(w, map[string]any{"tool_calls": []any{kimiCall("one", "web_search", `{"query":"q"}`, 0)}}, "tool_calls", nil)
					} else {
						kimiChunk(w, map[string]any{"content": "grounded answer"}, "stop", nil)
					}
				}
			}))
			defer srv.Close()
			native := provider.CreateModel("moonshotai", "kimi-k3.1-pro", provider.Options{APIKey: "key", BaseURL: srv.URL, HTTPClient: srv.Client()})
			formula, err := provider.KimiFormulaForModel(native)
			if err != nil {
				t.Fatal(err)
			}
			model := &kimiAccountedModel{Model: native}
			official := &kimiScopedTools{KimiOfficialTools: formula, denyTools: stage == "deny declarations", denyFiber: stage == "deny fiber"}
			resp, err := NewKimiModelClient(model, official).Search(t.Context(), Request{Query: "q"})
			if stage == "allowed" {
				if err != nil || model.turns != 2 || chats.Load() != 2 || fibers.Load() != 1 || official.declarations != 1 || official.fibers != 1 || resp.Synthesis != "grounded answer" {
					t.Fatalf("turns=%d chats=%d fibers=%d response=%+v err=%v", model.turns, chats.Load(), fibers.Load(), resp, err)
				}
			} else {
				if err == nil || fibers.Load() != 0 {
					t.Fatalf("authority bypass: fibers=%d err=%v", fibers.Load(), err)
				}
				want := 0
				if stage == "deny fiber" {
					want = 1
				}
				if model.turns != want {
					t.Fatalf("model wrapper turns=%d want=%d", model.turns, want)
				}
			}
		})
	}
}

func kimiCall(id, name, args string, index int) map[string]any {
	return map[string]any{"index": index, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args}}
}

func kimiChunk(w http.ResponseWriter, delta map[string]any, finish string, sources []map[string]string) {
	w.Header().Set("Content-Type", "text/event-stream")
	b, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": finish}}, "search_results": sources})
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}

func kimiFixtureClient(srv *httptest.Server) Client {
	return NewModelClient("kimi", provider.CreateModel("moonshotai", "kimi-k3.1-pro", provider.Options{APIKey: "key", BaseURL: srv.URL + "/v1", HTTPClient: srv.Client()}))
}

func TestKimiOfficialSearchProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		calls        int
		sources      bool
		wantResults  int
	}{
		{"encrypted", "----MOONSHOT ENCRYPTED BEGIN----\nopaque+/=\n----MOONSHOT ENCRYPTED END----\n", 1, false, 0},
		{"structured plaintext", `{"search_results":[{"title":"source","url":"https://go.dev/doc/devel/release","content":"official"},{"url":"javascript:bad"},{"url":"https://go.dev/doc/devel/release"}]}`, 1, false, 1},
		{"provider sources", "opaque", 1, true, 1},
		{"multiple functions", "opaque", 2, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var chats, fibers, declarations atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer key" {
					t.Error("credential missing")
				}
				switch r.URL.Path {
				case "/v1/formulas/moonshot/web-search:latest/tools":
					declarations.Add(1)
					if r.Method != "GET" {
						t.Error("tools not GET")
					}
					fmt.Fprint(w, kimiToolsFixture)
				case "/v1/formulas/moonshot/web-search:latest/fibers":
					fibers.Add(1)
					if r.Method != "POST" {
						t.Error("fiber not POST")
					}
					var function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					}
					if json.NewDecoder(r.Body).Decode(&function) != nil || function.Name != "web_search" || function.Arguments != kimiArgsFixture {
						t.Errorf("function not preserved: %+v", function)
					}
					if err := json.NewEncoder(w).Encode(map[string]any{"status": "succeeded", "context": map[string]any{"encrypted_output": tc.output}}); err != nil {
						t.Error(err)
					}
				case "/v1/chat/completions":
					n := chats.Add(1)
					var body kimiChatRequest
					if json.NewDecoder(r.Body).Decode(&body) != nil {
						t.Error("bad chat body")
					}
					if body.Model != "kimi-k3.1-pro" || body.MaxTokens != kimiMaxOutputTokens || body.ReasoningEffort != "low" || len(body.Tools) != 1 {
						t.Errorf("chat options: %+v", body)
					}
					if len(body.Tools) == 1 {
						var declaration struct {
							Type     string `json:"type"`
							Function struct {
								Name        string          `json:"name"`
								Description string          `json:"description"`
								Parameters  json.RawMessage `json:"parameters"`
							} `json:"function"`
						}
						if json.Unmarshal(body.Tools[0], &declaration) != nil || declaration.Type != "function" || declaration.Function.Name != "web_search" || declaration.Function.Description != "Official search" || !strings.Contains(string(declaration.Function.Parameters), `"required":["query"]`) {
							t.Errorf("not official function: %s", body.Tools[0])
						}
					}
					if n == 1 {
						if body.ToolChoice != "required" || len(body.Messages) != 1 {
							t.Error("initial search not required")
						}
						calls := []any{kimiCall("search-0", "web_search", kimiArgsFixture, 0)}
						if tc.calls == 2 {
							calls = append(calls, kimiCall("search-1", "web_search", kimiArgsFixture, 1))
						}
						kimiChunk(w, map[string]any{"reasoning_content": "search plan", "content": "searching", "tool_calls": calls}, "tool_calls", nil)
					} else {
						if fibers.Load() != int32(tc.calls) || len(body.Messages) != 2+tc.calls {
							t.Errorf("incomplete continuation: %+v", body.Messages)
						}
						if len(body.Messages) > 1 {
							assistant := body.Messages[1]
							if assistant.Reasoning != "search plan" || assistant.Content != "searching" || len(assistant.ToolCalls) != tc.calls {
								t.Errorf("assistant changed: %+v", assistant)
							}
							for i, call := range assistant.ToolCalls {
								if call.Function.Arguments != kimiArgsFixture || call.Type != "function" || call.ID != fmt.Sprintf("search-%d", i) {
									t.Error("tool call changed")
								}
							}
						}
						for i, msg := range body.Messages[2:] {
							if msg.Role != "tool" || msg.ToolCallID != fmt.Sprintf("search-%d", i) || msg.Content != tc.output {
								t.Error("official output not echoed verbatim")
							}
						}
						var sources []map[string]string
						if tc.sources {
							sources = []map[string]string{{"url": "https://go.dev/doc/devel/release", "title": "official"}, {"url": "https://go.dev/doc/devel/release", "title": "duplicate"}, {"url": "javascript:bad"}}
						}
						kimiChunk(w, map[string]any{"content": "answer with unverified https://hallucinated.invalid"}, "stop", sources)
					}
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			resp, err := kimiFixtureClient(srv).Search(t.Context(), Request{Query: "Go release official site"})
			if err != nil {
				t.Fatal(err)
			}
			if declarations.Load() != 1 || chats.Load() != 2 || fibers.Load() != int32(tc.calls) || len(resp.Results) != tc.wantResults || resp.Provider != "kimi" || !strings.HasPrefix(resp.Synthesis, "answer") {
				t.Fatalf("declarations=%d chats=%d fibers=%d response=%+v", declarations.Load(), chats.Load(), fibers.Load(), resp)
			}
			for _, result := range resp.Results {
				if strings.Contains(result.URL, "hallucinated") {
					t.Fatal("generated URL promoted to citation")
				}
			}
		})
	}
}

func TestKimiSearchRejectsInvalidCallsBeforeBilling(t *testing.T) {
	for _, tc := range []struct {
		name   string
		calls  []any
		finish string
	}{
		{"unknown", []any{kimiCall("one", "fetch", `{}`, 0)}, "tool_calls"},
		{"mixed unknown", []any{kimiCall("one", "web_search", `{}`, 0), kimiCall("two", "fetch", `{}`, 1)}, "tool_calls"},
		{"invalid arguments", []any{kimiCall("one", "web_search", `[]`, 0)}, "tool_calls"},
		{"oversized arguments", []any{kimiCall("one", "web_search", `{"query":"`+strings.Repeat("q", 16<<10)+`"}`, 0)}, "tool_calls"},
		{"too many calls", []any{kimiCall("one", "web_search", `{}`, 0), kimiCall("two", "web_search", `{}`, 1), kimiCall("three", "web_search", `{}`, 2)}, "tool_calls"},
		{"no search", nil, "stop"},
		{"truncated", nil, "length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var chats, fibers atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/tools"):
					fmt.Fprint(w, kimiToolsFixture)
				case strings.HasSuffix(r.URL.Path, "/fibers"):
					fibers.Add(1)
					t.Error("invalid batch billed")
					w.WriteHeader(500)
				default:
					chats.Add(1)
					kimiChunk(w, map[string]any{"tool_calls": tc.calls}, tc.finish, nil)
				}
			}))
			defer srv.Close()
			if _, err := kimiFixtureClient(srv).Search(t.Context(), Request{Query: "q"}); err == nil {
				t.Fatal("invalid completion accepted")
			}
			if chats.Load() != 1 || fibers.Load() != 0 {
				t.Fatalf("chats=%d fibers=%d", chats.Load(), fibers.Load())
			}
		})
	}
}

func TestKimiSearchCallAndRoundBudgets(t *testing.T) {
	var chats, fibers atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/tools"):
			fmt.Fprint(w, kimiToolsFixture)
		case strings.HasSuffix(r.URL.Path, "/fibers"):
			fibers.Add(1)
			fmt.Fprint(w, `{"status":"succeeded","context":{"encrypted_output":"opaque"}}`)
		default:
			n := chats.Add(1)
			var body kimiChatRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			if n == 3 && body.ToolChoice != "none" {
				t.Error("last round permits additional search")
			}
			kimiChunk(w, map[string]any{"tool_calls": []any{kimiCall(fmt.Sprint(n), "web_search", `{}`, 0)}}, "tool_calls", nil)
		}
	}))
	defer srv.Close()
	if _, err := kimiFixtureClient(srv).Search(t.Context(), Request{Query: "q"}); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("%v", err)
	}
	if chats.Load() != 3 || fibers.Load() != 2 {
		t.Fatalf("chats=%d fibers=%d", chats.Load(), fibers.Load())
	}
}

func TestKimiSearchHTTPFailuresDoNotRetry(t *testing.T) {
	for _, stage := range []string{"tools", "chat/completions", "fibers"} {
		t.Run(stage, func(t *testing.T) {
			var failures, fibers atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, stage) {
					failures.Add(1)
					w.WriteHeader(429)
					fmt.Fprint(w, `{"error":{"message":"rate limited"}}`)
					return
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/tools"):
					fmt.Fprint(w, kimiToolsFixture)
				case strings.HasSuffix(r.URL.Path, "/fibers"):
					fibers.Add(1)
					t.Error("fiber after failure")
				default:
					kimiChunk(w, map[string]any{"tool_calls": []any{kimiCall("one", "web_search", `{}`, 0)}}, "tool_calls", nil)
				}
			}))
			defer srv.Close()
			if _, err := kimiFixtureClient(srv).Search(t.Context(), Request{Query: "q"}); err == nil || failures.Load() != 1 || fibers.Load() != 0 {
				t.Fatalf("failures=%d fibers=%d err=%v", failures.Load(), fibers.Load(), err)
			}
		})
	}
}

func TestKimiSearchAdmission(t *testing.T) {
	for _, id := range []string{"kimi-k2.6", "kimi-k3", "kimi-k3.2-pro", ""} {
		t.Run(id, func(t *testing.T) {
			model := provider.CreateModel("moonshotai", id, provider.Options{APIKey: "key", HTTPClient: &http.Client{Transport: searchTransport(func(r *http.Request) (*http.Response, error) {
				t.Fatal("unsupported model sent request")
				return nil, errors.New("unexpected request")
			})}})
			if _, err := NewModelClient("kimi", model).Search(t.Context(), Request{Query: "q"}); err == nil {
				t.Fatal("unsupported model admitted")
			}
		})
	}
	if _, err := NewModelClient("kimi", &searchModel{}).Search(t.Context(), Request{Query: "q"}); err == nil {
		t.Fatal("unrelated model admitted")
	}
}

func TestKimiSearchCancellationAndWall(t *testing.T) {
	for _, stage := range []string{"chat", "fiber"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &http.Client{Transport: searchTransport(func(r *http.Request) (*http.Response, error) {
					response := func(body string) *http.Response {
						return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
					}
					if strings.HasSuffix(r.URL.Path, "/tools") {
						return response(kimiToolsFixture), nil
					}
					if stage == "fiber" && strings.HasSuffix(r.URL.Path, "/chat/completions") {
						body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{kimiCall("one", "web_search", `{}`, 0)}}, "finish_reason": "tool_calls"}}})
						return response("data: " + string(body) + "\n\ndata: [DONE]\n\n"), nil
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				})}
				model := provider.CreateModel("moonshotai", "kimi-k3.1-pro", provider.Options{APIKey: "key", HTTPClient: client})
				start := time.Now()
				_, err := NewModelClient("kimi", model).Search(t.Context(), Request{Query: "q"})
				want := kimiSearchTimeout
				if stage == "fiber" {
					want = 30 * time.Second
				}
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != want {
					t.Fatalf("elapsed=%s err=%v", time.Since(start), err)
				}
			})
		})
	}
}
