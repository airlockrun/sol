package sol

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airlockrun/goai"
	goaierrors "github.com/airlockrun/goai/errors"
	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/provider/anthropic"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/testutil"
	"github.com/airlockrun/goai/tool"
	"github.com/airlockrun/sol/agent"
	"github.com/airlockrun/sol/bus"
	"github.com/airlockrun/sol/provider"
	"github.com/airlockrun/sol/session"
	"github.com/airlockrun/sol/tools"
)

// Runner budget tests use test-owned model capacities through real catalog
// resolution. The production inventory supplies the catalog validation floors.
//
//go:embed provider/catalogdata/catalog.json
var runnerCatalogSource []byte

const (
	runnerSmallWindowModel  = "sol-fixture-small-window"
	runnerNormalWindowModel = "sol-fixture-normal-window"
)

var runnerCatalogFixture []byte

type runnerCatalogTransport struct {
	base http.RoundTripper
}

func (t runnerCatalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != provider.CatalogURL {
		return t.base.RoundTrip(req)
	}
	if req.Method != http.MethodGet {
		return nil, fmt.Errorf("runner catalog fixture: unexpected method %s", req.Method)
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(runnerCatalogFixture)),
		ContentLength: int64(len(runnerCatalogFixture)),
		Request:       req,
	}, nil
}

func TestMain(m *testing.M) {
	if err := initializeRunnerCatalogFixture(); err != nil {
		fmt.Fprintln(os.Stderr, "invalid runner catalog fixture:", err)
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func initializeRunnerCatalogFixture() error {
	var catalog map[string]*provider.ModelsDevProvider
	if err := json.Unmarshal(runnerCatalogSource, &catalog); err != nil {
		return err
	}
	openai := catalog["openai"]
	if openai == nil || openai.Models == nil {
		return errors.New("OpenAI catalog inventory is required")
	}
	for name, limits := range map[string]provider.ModelLimit{
		runnerSmallWindowModel:  {Context: 8192, Output: 8192},
		runnerNormalWindowModel: {Context: 128000, Output: 16384},
	} {
		openai.Models[name] = provider.ModelInfo{ID: name, Name: name, Kind: provider.KindLanguage, Limit: &limits}
	}
	var err error
	runnerCatalogFixture, err = json.Marshal(catalog)
	if err != nil {
		return err
	}
	if err := provider.ValidateCatalogJSON(runnerCatalogFixture); err != nil {
		return err
	}
	// Install once before tests start: no test or background refresh races with
	// a transport replacement. Non-catalog requests retain their real transport.
	http.DefaultTransport = runnerCatalogTransport{base: http.DefaultTransport}
	// The active state must contain both test records before any runner starts.
	// Lookups initiate the real asynchronous refresh through the fixture transport.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		small, smallOK := provider.GetModelInfo("openai", runnerSmallWindowModel)
		normal, normalOK := provider.GetModelInfo("openai", runnerNormalWindowModel)
		if smallOK && normalOK && small.Limit != nil && normal.Limit != nil &&
			*small.Limit == (provider.ModelLimit{Context: 8192, Output: 8192}) &&
			*normal.Limit == (provider.ModelLimit{Context: 128000, Output: 16384}) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("test model capacities did not become active: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestRunnerCatalogFixture(t *testing.T) {
	catalogResponse, err := http.Get(provider.CatalogURL)
	if err != nil {
		t.Fatal(err)
	}
	catalogBody, err := io.ReadAll(catalogResponse.Body)
	catalogResponse.Body.Close()
	if err != nil || catalogResponse.StatusCode != http.StatusOK || !bytes.Equal(catalogBody, runnerCatalogFixture) {
		t.Fatalf("catalog fixture response changed: status=%d error=%v", catalogResponse.StatusCode, err)
	}
	var fixture map[string]provider.ModelsDevProvider
	if err := json.Unmarshal(catalogBody, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		model  string
		limits session.ModelLimits
	}{
		{runnerSmallWindowModel, session.ModelLimits{Context: 8192, Output: 8192}},
		{runnerNormalWindowModel, session.ModelLimits{Context: 128000, Output: 16384}},
	} {
		t.Run(tt.model, func(t *testing.T) {
			info := fixture["openai"].Models[tt.model]
			if info.Limit == nil {
				t.Fatalf("fixture missing model limits for %s", tt.model)
			}
			got := session.ModelLimits{Context: info.Limit.Context, Input: info.Limit.Input, Output: info.Limit.Output}
			if got != tt.limits {
				t.Fatalf("fixture limits=%+v want=%+v", got, tt.limits)
			}
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("non-catalog response"))
	}))
	defer server.Close()
	response, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusAccepted || string(body) != "non-catalog response" {
		t.Fatalf("non-catalog transport changed: status=%d body=%q error=%v", response.StatusCode, body, err)
	}
}

func newMockModel(t testing.TB, config testutil.MockConfig) *testutil.MockModel {
	t.Helper()
	m, err := testutil.NewMockModel(config)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRunner_UnavailableToolCorrection(t *testing.T) {
	for _, budget := range []int{1, 3} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			var effects int
			tools := tool.Set{"run_js": tool.New("run_js").Schema(json.RawMessage(`{"type":"object"}`)).Execute(func(_ context.Context, _ json.RawMessage, _ tool.CallOptions) (tool.Result, error) {
				effects++
				return tool.Result{Output: "corrected result"}, nil
			}).Build()}
			model := newMockModel(t, testutil.MockConfig{ID: "correction", Responses: []testutil.MockResponse{
				{Events: []stream.Event{
					{Type: stream.EventToolCall, Data: stream.ToolCallEvent{ToolCallID: "unknown", ToolName: "platform.inspectApp", Input: json.RawMessage(`{"invalid":`)}},
					{Type: stream.EventFinish, Data: stream.FinishEvent{FinishReason: stream.FinishReasonToolCalls}},
				}},
				{ToolCalls: []stream.ToolCall{{ID: "corrected", Name: "run_js", Input: json.RawMessage(`{"code":"return 1","description":"Read value"}`)}}},
				{Text: "done"},
			}})
			a := testAgent(tools)
			a.MaxSteps = budget
			store := &testStore{}
			runner := NewRunner(RunnerOptions{Agent: a, Model: model, SessionStore: store, Quiet: true})
			result, err := runner.Run(t.Context(), "inspect")
			if err != nil {
				t.Fatal(err)
			}
			wantStatus, wantEffects := RunStepLimitReached, 0
			if budget == 3 {
				wantStatus, wantEffects = RunCompleted, 1
			}
			if result.Status != wantStatus || len(model.Requests()) != budget || effects != wantEffects {
				t.Fatalf("status=%s requests=%d effects=%d", result.Status, len(model.Requests()), effects)
			}
			var paired bool
			for _, msg := range session.MessagesToGoAI(store.messages) {
				if _, err := json.Marshal(msg); err != nil {
					t.Fatalf("persisted invalid JSON: %v", err)
				}
				for _, part := range msg.Content.Parts {
					if p, ok := part.(message.ToolResultPart); ok && p.ToolCallID == "unknown" {
						paired = p.ToolName == "platform.inspectApp" && message.ToolOutcome(p.Output) == "error" && strings.Contains(message.ToolOutputText(p.Output), "run_js")
					}
				}
			}
			if !paired {
				t.Fatal("unavailable call has no durable matching error result")
			}
		})
	}
}

// testStore is a simple in-memory session store that records appended messages.
type testStore struct {
	messages    []session.Message
	tokensFreed int
	compactErr  error
	appendCalls int
	appendErrAt int
}

func (s *testStore) Load(context.Context) ([]session.Message, error) {
	return s.messages, nil
}

func (s *testStore) Append(_ context.Context, msgs []session.Message) error {
	s.appendCalls++
	if s.appendCalls == s.appendErrAt {
		return errors.New("database unavailable")
	}
	s.messages = append(s.messages, msgs...)
	return nil
}

func (s *testStore) Compact(_ context.Context, summary []session.Message, tokensFreed int) error {
	if s.compactErr != nil {
		return s.compactErr
	}
	s.messages = make([]session.Message, len(summary))
	copy(s.messages, summary)
	s.tokensFreed = tokensFreed
	return nil
}

// testAgent returns a minimal build agent for testing with the given tools.
func testAgent(ts tool.Set) *agent.Agent {
	return &agent.Agent{
		Name:     "build",
		Model:    "openai/gpt-4o",
		MaxSteps: 10,
		Tools:    ts,
	}
}

func TestRunnerSafeBoundaryAdmitsPersistedInputBeforeCompletion(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		t.Run(entry, func(t *testing.T) {
			runner, model, store := safeBoundaryTestRunner(t, entry, []testutil.MockResponse{
				{Text: "first", Usage: testutil.MockUsage(1, 1)},
				{Text: "second", Usage: testutil.MockUsage(1, 1)},
			})
			var boundaries []SafeBoundary
			admitted := false
			runner.boundaryHook = func(ctx context.Context, boundary SafeBoundary) ([]session.Message, error) {
				boundaries = append(boundaries, boundary)
				if boundary != BoundaryAfterStep || admitted {
					return nil, nil
				}
				// The host commits input before returning it to the runner.
				msgs := []session.Message{{Role: "user", Content: "queued"}}
				if err := store.Append(ctx, msgs); err != nil {
					return nil, err
				}
				admitted = true
				return msgs, nil
			}
			invoke := runner.Run
			if entry == "Continue" {
				invoke = runner.Continue
			}
			result, err := invoke(t.Context(), "start")
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != RunCompleted || len(model.Requests()) != 2 {
				t.Fatalf("status = %s, model calls = %d", result.Status, len(model.Requests()))
			}
			if store.appendCalls != 4 {
				t.Fatalf("store append calls = %d, want user, two assistant steps and one host input", store.appendCalls)
			}
			queued := 0
			for _, msg := range store.messages {
				if msg.Content == "queued" {
					queued++
				}
			}
			if queued != 1 {
				t.Fatalf("persisted queued messages = %d, want 1", queued)
			}
			request := model.Requests()[1]
			if got := request.Messages[len(request.Messages)-1].Content.Text; got != "queued" {
				t.Fatalf("second model call last message = %q", got)
			}
			want := []SafeBoundary{BoundaryBeforeModel, BoundaryAfterStep, BoundaryBeforeModel, BoundaryAfterStep}
			if fmt.Sprint(boundaries) != fmt.Sprint(want) {
				t.Fatalf("boundaries = %v, want %v", boundaries, want)
			}
		})
	}
}

func safeBoundaryTestRunner(t *testing.T, entry string, responses []testutil.MockResponse) (*Runner, *testutil.MockModel, *testStore) {
	t.Helper()
	if entry == "Continue" {
		responses = append([]testutil.MockResponse{{Text: "warm", Usage: testutil.MockUsage(1, 1)}}, responses...)
	}
	model := newMockModel(t, testutil.MockConfig{ID: "boundary", Responses: responses})
	store := &testStore{}
	gate := tool.New("gate").Description("Requires permission").
		Execute(func(ctx context.Context, _ json.RawMessage, call tool.CallOptions) (tool.Result, error) {
			return tool.Result{}, bus.PermissionManagerFromContext(ctx).Ask(ctx, bus.PermissionRequest{
				SessionID: "boundary", Permission: "gate", Patterns: []string{"*"}, ToolCallID: call.ToolCallID,
			})
		}).Build()
	runner := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{"gate": gate}), Model: model, SessionStore: store, Quiet: true, ExitState: &tools.ExitState{}})
	if entry == "Continue" {
		if _, err := runner.Run(t.Context(), "warm"); err != nil {
			t.Fatal(err)
		}
		model.ResetRequests()
		store.appendCalls = 0
	}
	return runner, model, store
}

func TestRunnerSafeBoundaryBeforeModelAdmission(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		t.Run(entry, func(t *testing.T) {
			runner, model, store := safeBoundaryTestRunner(t, entry, []testutil.MockResponse{{Text: "done"}})
			preparedSteering := false
			runner.prepareModelMessages = func(_ context.Context, messages []goai.Message) ([]goai.Message, error) {
				preparedSteering = strings.Contains(messages[len(messages)-1].Content.Text, "before model")
				return modelExample(messages, 0), nil
			}
			runner.boundaryHook = func(ctx context.Context, boundary SafeBoundary) ([]session.Message, error) {
				if boundary != BoundaryBeforeModel {
					return nil, nil
				}
				msgs := []session.Message{{Role: "user", Content: "before model"}}
				return msgs, store.Append(ctx, msgs)
			}
			invoke := runner.Run
			if entry == "Continue" {
				invoke = runner.Continue
			}
			result, err := invoke(t.Context(), "start")
			if err != nil || result.Status != RunCompleted || len(model.Requests()) != 1 || !preparedSteering {
				t.Fatalf("result = %+v, error = %v, calls = %d", result, err, len(model.Requests()))
			}
			request := model.Requests()[0]
			if !strings.HasSuffix(request.Messages[len(request.Messages)-1].Content.Text, "before model") || store.appendCalls != 3 {
				t.Fatalf("last request message = %+v, store append calls = %d", request.Messages[len(request.Messages)-1], store.appendCalls)
			}
		})
	}
}

func TestRunnerSafeBoundaryFailureAndCancellation(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		for _, boundary := range []SafeBoundary{BoundaryBeforeModel, BoundaryAfterStep, BoundarySuspended} {
			for _, mode := range []string{"failure", "cancel", "committed input then cancel"} {
				t.Run(entry+"/"+string(boundary)+"/"+mode, func(t *testing.T) {
					response := testutil.MockResponse{Text: "first", Usage: testutil.MockUsage(1, 1)}
					if boundary == BoundarySuspended {
						response = testutil.MockResponse{Events: testutil.MockToolCallResponse("gate-call", "gate", map[string]any{}, testutil.MockUsage(1, 1))}
					}
					runner, model, store := safeBoundaryTestRunner(t, entry, []testutil.MockResponse{response})
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					sentinel := errors.New("host checkpoint failed")
					runner.boundaryHook = func(ctx context.Context, got SafeBoundary) ([]session.Message, error) {
						if got != boundary {
							return nil, nil
						}
						if mode == "failure" {
							return []session.Message{{Role: "user", Content: "uncommitted"}}, sentinel
						}
						if mode == "committed input then cancel" {
							msgs := []session.Message{{Role: "user", Content: "committed"}}
							if err := store.Append(ctx, msgs); err != nil {
								return nil, err
							}
							cancel()
							return msgs, nil
						}
						cancel()
						return nil, ctx.Err()
					}
					invoke := runner.Run
					if entry == "Continue" {
						invoke = runner.Continue
					}
					result, err := invoke(ctx, "start")
					wantStatus, wantErr := RunFailed, sentinel
					if mode != "failure" {
						wantStatus, wantErr = RunCancelled, context.Canceled
					}
					if !errors.Is(err, wantErr) || !errors.Is(result.Error, wantErr) || result.Status != wantStatus {
						t.Fatalf("result = %+v, error = %v", result, err)
					}
					wantCalls := 1
					if boundary == BoundaryBeforeModel {
						wantCalls = 0
					}
					if len(model.Requests()) != wantCalls || len(result.Steps) != wantCalls {
						t.Fatalf("calls = %d, steps = %d, want %d", len(model.Requests()), len(result.Steps), wantCalls)
					}
					encoded, _ := json.Marshal(result.Messages)
					if !strings.Contains(string(encoded), "start") || strings.Contains(string(encoded), "uncommitted") {
						t.Fatalf("invalid failure transcript: %s", encoded)
					}
					if boundary == BoundaryAfterStep && (result.TotalText != "first" || len(result.NewMessages) == 0) {
						t.Fatal("hook failure lost the completed step")
					}
					if mode == "committed input then cancel" && result.Messages[len(result.Messages)-1].Content.Text != "committed" {
						t.Fatal("cancellation lost host-persisted input")
					}
					if boundary == BoundarySuspended && result.SuspensionContext == nil {
						t.Fatal("hook failure lost the pending permission checkpoint")
					}
					if _, err := runner.Continue(t.Context(), "retry"); err == nil {
						t.Fatal("failed hook allowed continuation without reloading durable history")
					}
				})
			}
		}
	}
}

func TestRunnerSafeBoundaryAdmissionHonorsTerminalLimits(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		for _, exit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/exit=%t", entry, exit), func(t *testing.T) {
				response := testutil.MockResponse{Text: "first"}
				wantStatus := RunStepLimitReached
				if exit {
					response = testutil.MockResponse{Events: testutil.MockToolCallResponse("exit-call", "exit", map[string]string{"status": "success", "message": "done"}, testutil.MockUsage(1, 1))}
					wantStatus = RunExited
				}
				runner, model, store := safeBoundaryTestRunner(t, entry, []testutil.MockResponse{response})
				runner.agent.MaxSteps = 1
				runner.boundaryHook = func(ctx context.Context, boundary SafeBoundary) ([]session.Message, error) {
					if boundary != BoundaryAfterStep {
						return nil, nil
					}
					msgs := []session.Message{{Role: "user", Content: "queued"}}
					return msgs, store.Append(ctx, msgs)
				}
				invoke := runner.Run
				if entry == "Continue" {
					invoke = runner.Continue
				}
				result, err := invoke(t.Context(), "start")
				if err != nil || result.Status != wantStatus || len(model.Requests()) != 1 {
					t.Fatalf("result = %+v, error = %v, calls = %d", result, err, len(model.Requests()))
				}
				if result.Messages[len(result.Messages)-1].Content.Text != "queued" {
					t.Fatal("terminal limit lost admitted input")
				}
			})
		}
	}
}

func TestRunnerSafeBoundarySuspensionSnapshot(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		t.Run(entry, func(t *testing.T) {
			response := testutil.MockResponse{Events: testutil.MockToolCallResponse("gate-call", "gate", map[string]any{}, testutil.MockUsage(1, 1))}
			runner, model, store := safeBoundaryTestRunner(t, entry, []testutil.MockResponse{response})
			var boundaries []SafeBoundary
			runner.boundaryHook = func(ctx context.Context, boundary SafeBoundary) ([]session.Message, error) {
				boundaries = append(boundaries, boundary)
				if boundary != BoundarySuspended {
					return nil, nil
				}
				msgs := []session.Message{{Role: "user", Content: "host checkpoint notice"}}
				return msgs, store.Append(ctx, msgs)
			}
			invoke := runner.Run
			if entry == "Continue" {
				invoke = runner.Continue
			}
			result, err := invoke(t.Context(), "start")
			if err != nil || result.Status != RunSuspended || result.SuspensionContext == nil || len(model.Requests()) != 1 {
				t.Fatalf("result = %+v, error = %v", result, err)
			}
			if result.Messages[len(result.Messages)-1].Content.Text != "host checkpoint notice" || result.NewMessages[len(result.NewMessages)-1].Content.Text != "host checkpoint notice" {
				t.Fatal("suspension snapshot lost host-persisted input")
			}
			if fmt.Sprint(boundaries) != fmt.Sprint([]SafeBoundary{BoundaryBeforeModel, BoundarySuspended}) {
				t.Fatalf("suspension boundaries = %v", boundaries)
			}
		})
	}
}

func TestRunnerSafeBoundaryAlreadyCancelled(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		t.Run(entry, func(t *testing.T) {
			runner, model, _ := safeBoundaryTestRunner(t, entry, []testutil.MockResponse{{Text: "unexpected"}})
			runner.boundaryHook = func(context.Context, SafeBoundary) ([]session.Message, error) {
				t.Error("cancelled run invoked host hook")
				return nil, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			invoke := runner.Run
			if entry == "Continue" {
				invoke = runner.Continue
			}
			result, err := invoke(ctx, "start")
			if !errors.Is(err, context.Canceled) || result.Status != RunCancelled || len(model.Requests()) != 0 {
				t.Fatalf("result = %+v, error = %v, model calls = %d", result, err, len(model.Requests()))
			}
		})
	}
}

func TestRunner_ModelLimits(t *testing.T) {
	for _, tt := range []struct {
		name    string
		model   string
		limits  session.ModelLimits
		config  *session.CompactionConfig
		wantErr bool
	}{
		{"catalog", "openai/" + runnerNormalWindowModel, session.ModelLimits{}, nil, false},
		{"explicit unknown", "openai-compatible/private", session.ModelLimits{Context: 20000, Input: 15000, Output: 500}, nil, false},
		{"unknown auto", "openai-compatible/private", session.ModelLimits{}, nil, false},
		{"proxy auto", "", session.ModelLimits{}, nil, false},
		{"unknown disabled", "openai-compatible/private", session.ModelLimits{}, &session.CompactionConfig{Auto: false}, false},
		{"negative context", "openai/gpt-4o", session.ModelLimits{Context: -1}, nil, true},
		{"negative input", "openai/gpt-4o", session.ModelLimits{Input: -1}, nil, true},
		{"negative output", "openai/gpt-4o", session.ModelLimits{Context: 8192, Output: -1}, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, entry := range []string{"Run", "Compact", "child"} {
				t.Run(entry, func(t *testing.T) {
					a := testAgent(tool.Set{})
					a.Model = tt.model
					model := newMockModel(t, testutil.MockConfig{ID: "fixture",
						Default: &testutil.MockResponse{Events: testutil.MockTextResponse("ok", testutil.MockUsage(1, 1))}})
					r := NewRunner(RunnerOptions{Agent: a, Model: model, ModelLimits: tt.limits, CompactionConfig: tt.config, SessionStore: &testStore{messages: []session.Message{{Role: "user", Content: "older"}, {Role: "user", Content: "latest"}}}, Quiet: true})
					var err error
					switch entry {
					case "Run":
						_, err = r.Run(context.Background(), "hi")
					case "Compact":
						_, err = r.Compact(context.Background())
					case "child":
						_, err = r.SpawnSubagent(context.Background(), "general", "hi")
					}
					if (err != nil) != tt.wantErr {
						t.Fatalf("error = %v", err)
					}
					if tt.wantErr {
						if !strings.Contains(err.Error(), "ModelLimits") || len(model.Requests()) != 0 {
							t.Fatalf("validation was not before model call: %v", err)
						}
					} else if entry != "child" {
						want := tt.limits
						if tt.name == "catalog" {
							info, _ := provider.GetModelInfo("openai", runnerNormalWindowModel)
							want = session.ModelLimits{Context: info.Limit.Context, Input: info.Limit.Input, Output: info.Limit.Output}
						}
						if r.session.ModelLimits != want {
							t.Fatalf("limits = %+v, want %+v", r.session.ModelLimits, want)
						}
					}
				})
			}
		})
	}
}

func TestRunner_CompactionOutputLimit(t *testing.T) {
	for _, tt := range []struct {
		name   string
		model  string
		limits session.ModelLimits
		want   int
	}{
		{"explicit", "openai/gpt-4o", session.ModelLimits{Input: 10000, Output: 2048}, 2048},
		{"explicit unknown", "openai-compatible/private", session.ModelLimits{Input: 10000, Output: 2048}, 2048},
		{"compaction cap", "openai-compatible/private", session.ModelLimits{Input: 10000, Output: 100_000}, session.OutputTokenMax},
		{"unknown output", "openai-compatible/private", session.ModelLimits{Input: 10000}, session.OutputTokenMax},
		{"catalog", "openai/" + runnerNormalWindowModel, session.ModelLimits{}, 16384},
		{"small-window catalog", "openai/" + runnerSmallWindowModel, session.ModelLimits{}, 8192},
		{"small context", "openai-compatible/private", session.ModelLimits{Context: 8192, Output: 8192}, 8192},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, entry := range []string{"Compact", "Run", "Continue", "child"} {
				t.Run(entry, func(t *testing.T) {
					a := testAgent(tool.Set{"noop": tool.New("noop").Build()})
					a.Model = tt.model
					responses := []testutil.MockResponse{{Events: testutil.MockTextResponse("summary", testutil.MockUsage(10, 2))}}
					idx := 0
					if entry != "Compact" {
						name := "noop"
						if entry == "child" {
							name = "read"
						}
						responses = append([]testutil.MockResponse{{Events: testutil.MockToolCallResponse("overflow", name, map[string]any{}, testutil.MockUsage(200_000, 1))}}, responses...)
						responses = append(responses, testutil.MockResponse{Events: testutil.MockTextResponse("done", testutil.MockUsage(10, 2))})
						idx++
					}
					if entry == "Continue" {
						responses = append([]testutil.MockResponse{{Events: testutil.MockTextResponse("first", testutil.MockUsage(10, 2))}}, responses...)
						idx++
					}
					model := newMockModel(t, testutil.MockConfig{ID: "fixture",
						Responses: responses})
					r := NewRunner(RunnerOptions{Agent: a, Model: model, ModelLimits: tt.limits, SessionStore: &testStore{messages: []session.Message{{Role: "user", Content: "older completed history to summarize"}, {Role: "user", Content: "latest"}}}, Quiet: true})
					var err error
					switch entry {
					case "Compact":
						_, err = r.Compact(context.Background())
					case "Run":
						_, err = r.Run(context.Background(), "go")
					case "Continue":
						if _, err := r.Run(context.Background(), "go"); err != nil {
							t.Fatal(err)
						}
						_, err = r.Continue(context.Background(), "again")
					case "child":
						_, err = r.SpawnSubagent(context.Background(), "general", "go")
					}
					if err != nil {
						t.Fatal(err)
					}
					if len(model.Requests()) <= idx {
						t.Fatalf("model calls = %d, want compaction at %d", len(model.Requests()), idx)
					}
					got := model.Requests()[idx].MaxOutputTokens
					if got == nil {
						t.Fatal("missing compaction output limit")
					}
					if *got != tt.want {
						t.Fatalf("MaxOutputTokens = %d, want %d", *got, tt.want)
					}
				})
			}
		})
	}
}

func TestRunner_CompletedAnswerNeedsNoCompaction(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		t.Run(entry, func(t *testing.T) {
			config := testutil.MockConfig{ID: "completed", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("done", testutil.MockUsage(12000, 2))}}
			if entry == "Continue" {
				config.Responses = []testutil.MockResponse{
					{Events: testutil.MockTextResponse("first answer", testutil.MockUsage(10, 2))},
					{Events: testutil.MockTextResponse("done", testutil.MockUsage(12000, 2))},
				}
			}
			model := newMockModel(t, config)
			store := &testStore{compactErr: errors.New("unnecessary checkpoint")}
			r := NewRunner(RunnerOptions{Agent: testAgent(nil), Model: model, ModelLimits: session.ModelLimits{Input: 10000}, SessionStore: store, Quiet: true})
			result, err := r.Run(t.Context(), "current request")
			if entry == "Continue" && err == nil {
				result, err = r.Continue(t.Context(), "next request")
			}
			want := 1
			if entry == "Continue" {
				want = 2
			}
			if err != nil || result.Status != RunCompleted || result.TotalText != "done" || len(model.Requests()) != want || result.CompactionState != nil {
				t.Fatalf("completed answer: status=%s text=%q error=%v calls=%d", result.Status, result.TotalText, err, len(model.Requests()))
			}
		})
	}
}

func TestRunner_PreDispatchCompactionFailureIsTerminal(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		for _, maxSteps := range []int{1, 4} {
			t.Run(fmt.Sprintf("%s/steps=%d", entry, maxSteps), func(t *testing.T) {
				history := []goai.Message{
					goai.NewUserMessage("original task"),
					goai.NewAssistantMessage(strings.Repeat("completed progress ", 1200)),
					goai.NewAssistantMessage(strings.Repeat("recent progress ", 1200)),
				}
				summaryErr := goaierrors.NewAPICallError(goaierrors.APICallErrorOptions{
					Message: "retryable summary failure", IsRetryable: true, IsRetryableSet: true,
				})
				model := newMockModel(t, testutil.MockConfig{ID: "summary-failure", Responses: []testutil.MockResponse{
					{Events: []stream.Event{
						{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "incomplete summary"}},
						{Type: stream.EventError, Data: stream.ErrorEvent{Error: summaryErr}},
					}},
					{Events: testutil.MockTextResponse("saved progress summary", testutil.MockUsage(100, 3))},
					{Events: testutil.MockTextResponse("must not dispatch", testutil.MockUsage(500, 2))},
				}})
				a := testAgent(nil)
				a.MaxSteps = maxSteps
				r := NewRunner(RunnerOptions{Agent: a, Model: model, InitialMessages: history, ModelLimits: session.ModelLimits{Input: 9000}, MaxStreamErrorContinuations: 2, Quiet: true})
				backoffs := 0
				r.streamErrorBackoff = func(int) time.Duration { backoffs++; return 0 }
				if entry == "Continue" {
					r.initialMessages = nil
					r.model = newMockModel(t, testutil.MockConfig{ID: "prime", Responses: []testutil.MockResponse{
						{Events: testutil.MockTextResponse(history[1].Content.Text, testutil.MockUsage(1, 1))},
						{Events: testutil.MockTextResponse(history[2].Content.Text, testutil.MockUsage(1, 1))},
					}})
					if _, err := r.Run(t.Context(), "original task"); err != nil {
						t.Fatal(err)
					}
					if _, err := r.Continue(t.Context(), ""); err != nil {
						t.Fatal(err)
					}
					r.model = model
				}
				inputTokensUsed := r.inputTokensUsed
				var result *RunResult
				var err error
				if entry == "Run" {
					result, err = r.Run(t.Context(), "")
				} else {
					result, err = r.Continue(t.Context(), "")
				}
				if !errors.Is(err, summaryErr) || !errors.Is(result.Error, summaryErr) || result.Status != RunFailed {
					t.Errorf("pre-dispatch failure: status=%s error=%v result.Error=%v", result.Status, err, result.Error)
				}
				if len(model.Requests()) != 1 {
					t.Errorf("model requests = %d, want only one failed summary and no main-model dispatch", len(model.Requests()))
				}
				if len(result.Steps) != 0 || result.TotalText != "" || result.Usage.GrandTotal() != 0 {
					t.Errorf("preflight consumed main-model steps/usage: steps=%d text=%q usage=%+v", len(result.Steps), result.TotalText, result.Usage)
				}
				if r.streamErrorContinuations != 0 || backoffs != 0 || r.inputTokensUsed != inputTokensUsed {
					t.Errorf("preflight consumed recovery/input budget: continuations=%d backoffs=%d input=%d want=%d", r.streamErrorContinuations, backoffs, r.inputTokensUsed, inputTokensUsed)
				}
				for _, msg := range result.Messages {
					if strings.Contains(msg.Content.Text, "model response was interrupted") {
						t.Error("summary failure injected a fake interrupted main-model response")
					}
				}
				if result.CompactionState != nil || len(result.NewMessages) != 0 || r.canContinue {
					t.Errorf("failed compaction accepted new state: checkpoint=%v new=%d canContinue=%t", result.CompactionState, len(result.NewMessages), r.canContinue)
				}
				calls := len(model.Requests())
				if later, laterErr := r.Continue(t.Context(), "do not reopen failed transcript"); laterErr == nil || later != nil || len(model.Requests()) != calls {
					t.Errorf("Continue after terminal compaction failure: result=%v error=%v calls=%d", later, laterErr, len(model.Requests()))
				}
			})
		}
	}
}

func TestRunner_LoadedProgressCompactsBeforeDispatch(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		for _, failCommit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/commitFailure=%t", entry, failCommit), func(t *testing.T) {
				history := []session.Message{{Role: "user", Content: "original task"}, {Role: "assistant", Content: strings.Repeat("completed progress ", 1200)}, {Role: "assistant", Content: strings.Repeat("recent progress ", 1200)}}
				store := &testStore{messages: history}
				r := NewRunner(RunnerOptions{Agent: testAgent(nil), Model: newMockModel(t, testutil.MockConfig{ID: "prime", Default: &testutil.MockResponse{Events: testutil.MockTextResponse(history[1].Content, testutil.MockUsage(1, 1))}}), ModelLimits: session.ModelLimits{Input: 9000}, SessionStore: store, Quiet: true})
				if entry == "Continue" {
					store.messages = nil
					if _, err := r.Run(t.Context(), "original task"); err != nil {
						t.Fatal(err)
					}
					if _, err := r.Continue(t.Context(), ""); err != nil {
						t.Fatal(err)
					}
				}
				commitErr := errors.New("checkpoint failed")
				if failCommit {
					store.compactErr = commitErr
				}
				model := newMockModel(t, testutil.MockConfig{ID: "loaded", Responses: []testutil.MockResponse{
					{Events: testutil.MockTextResponse("saved progress summary", testutil.MockUsage(100, 3))},
					{Events: testutil.MockTextResponse("done", testutil.MockUsage(500, 2))},
				}})
				r.model = model
				var result *RunResult
				var err error
				if entry == "Run" {
					result, err = r.Run(t.Context(), "")
				} else {
					result, err = r.Continue(t.Context(), "")
				}
				if failCommit {
					if !errors.Is(err, commitErr) || result.Status != RunFailed || len(model.Requests()) != 1 || result.CompactionState != nil {
						t.Fatalf("failed checkpoint dispatched: result=%s error=%v calls=%d", result.Status, err, len(model.Requests()))
					}
					encoded, _ := json.Marshal(r.messages)
					if !strings.Contains(string(encoded), "completed progress") || strings.Contains(string(encoded), "saved progress summary") || store.messages[0].Summary {
						t.Fatal("failed checkpoint replaced accepted history")
					}
					return
				}
				if err != nil || result.Status != RunCompleted || len(model.Requests()) != 2 || !store.messages[0].Summary {
					t.Fatalf("loaded history: status=%s error=%v calls=%d", result.Status, err, len(model.Requests()))
				}
				encoded, _ := json.Marshal(model.Requests()[1].Messages)
				if !strings.Contains(string(encoded), "original task") || !strings.Contains(string(encoded), "saved progress summary") || session.EstimateMessagesTokens(session.FromGoAIMessages(model.Requests()[1].Messages)) >= 9000 {
					t.Fatal("dispatch did not use committed summary and protected request within budget")
				}
			})
		}
	}
}

func TestRunner_SmallContextCompactsOnce(t *testing.T) {
	for _, tt := range []struct {
		name   string
		model  string
		limits session.ModelLimits
	}{
		{"small-window catalog", "openai/" + runnerSmallWindowModel, session.ModelLimits{}},
		{"equal maxima", "openai-compatible/private", session.ModelLimits{Context: 8192, Output: 8192}},
		{"larger output", "openai-compatible/private", session.ModelLimits{Context: 8192, Output: 32768}},
		{"unknown output", "openai-compatible/private", session.ModelLimits{Context: 8192}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := testAgent(tool.Set{"noop": tool.New("noop").Build()})
			a.Model = tt.model
			model := newMockModel(t, testutil.MockConfig{ID: "fixture",
				Responses: []testutil.MockResponse{
					{Events: testutil.MockTextResponse("first", testutil.MockUsage(3000, 1))},
					{Events: testutil.MockToolCallResponse("overflow", "noop", map[string]any{}, testutil.MockUsage(5000, 1))},
					{Events: testutil.MockTextResponse("summary", testutil.MockUsage(5000, 100))},
					{Events: testutil.MockTextResponse("done", testutil.MockUsage(3000, 1))},
				}})
			r := NewRunner(RunnerOptions{Agent: a, Model: model, ModelLimits: tt.limits, Quiet: true})
			result, err := r.Run(context.Background(), "go")
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != RunCompleted || result.CompactionState != nil || len(model.Requests()) != 1 {
				t.Fatalf("premature compaction: status %s, calls %d", result.Status, len(model.Requests()))
			}
			want := tt.limits
			if tt.name == "small-window catalog" {
				want = session.ModelLimits{Context: 8192, Output: 8192}
			}
			if r.session.ModelLimits != want {
				t.Fatalf("model maxima = %+v, want %+v", r.session.ModelLimits, want)
			}
			result, err = r.Continue(context.Background(), "continue")
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != RunCompleted || result.CompactionState == nil || len(model.Requests()) != 4 {
				t.Fatalf("expected one compaction then completion: status %s, calls %d", result.Status, len(model.Requests()))
			}
			if r.session.IsOverflow() || r.session.ModelLimits != want {
				t.Fatalf("continuation budget = %+v, tokens = %+v", r.session.ModelLimits, r.session.Tokens)
			}
		})
	}
}

func TestRunner_CustomContextCompaction(t *testing.T) {
	for _, tt := range []struct {
		name         string
		limit, input int
		wantCompact  bool
	}{
		{"below boundary", 400000, 399998, false},
		{"exact boundary", 400000, 399999, true},
		{"zero model only", 0, 399999, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := testAgent(tool.Set{"noop": tool.New("noop").Execute(func(context.Context, json.RawMessage, tool.CallOptions) (tool.Result, error) {
				return tool.Result{Output: "second answer"}, nil
			}).Build()})
			limits := session.ModelLimits{Input: 900000, Output: 1000}
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Responses: []testutil.MockResponse{
				{Events: testutil.MockTextResponse("first answer", testutil.MockUsage(10, 1))},
				{Events: testutil.MockToolCallResponse("second", "noop", map[string]any{}, testutil.MockUsage(tt.input, 1))},
				{Events: testutil.MockTextResponse("short summary", testutil.MockUsage(20, 2))},
				{Events: testutil.MockTextResponse("done", testutil.MockUsage(30, 1))},
			}})
			config := session.DefaultCompactionConfig()
			config.ContextLimit = tt.limit
			r := NewRunner(RunnerOptions{Agent: a, Model: model, ModelLimits: limits, CompactionConfig: &config, Quiet: true})
			if _, err := r.Run(t.Context(), "first question"); err != nil {
				t.Fatal(err)
			}
			result, err := r.Continue(t.Context(), "latest question")
			if err != nil {
				t.Fatal(err)
			}
			if (result.CompactionState != nil) != tt.wantCompact {
				t.Fatalf("compaction state = %+v", result.CompactionState)
			}
			wantCalls := 3
			if tt.wantCompact {
				wantCalls = 4
			}
			if len(model.Requests()) != wantCalls {
				t.Fatalf("model calls = %d", len(model.Requests()))
			}
			if r.session.ModelLimits != limits {
				t.Fatal("model capacities changed")
			}
			if tt.wantCompact {
				latest := false
				for _, msg := range r.session.GetMessages() {
					if msg.Content == "latest question" {
						latest = true
					}
				}
				if !latest {
					t.Fatal("latest turn lost")
				}
				encoded, _ := json.Marshal(model.Requests()[2].Messages)
				if !strings.Contains(string(encoded), "second answer") {
					t.Fatal("summarizer did not receive completed latest-turn work")
				}
			}
		})
	}
}

func TestRunner_ExplicitCompactIgnoresCustomTrigger(t *testing.T) {
	for _, limit := range []int{0, 1, 400000} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			store := &testStore{messages: []session.Message{{Role: "user", Content: "old question"}, {Role: "assistant", Content: "old answer"}, {Role: "user", Content: "intact latest question"}}}
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("summary", testutil.MockUsage(10, 2))}})
			config := session.DefaultCompactionConfig()
			config.ContextLimit = limit
			r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, ModelLimits: session.ModelLimits{Input: 1000000}, SessionStore: store, CompactionConfig: &config, Quiet: true})
			result, err := r.Compact(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if result.Summary != "summary" || len(model.Requests()) != 1 {
				t.Fatalf("compact = %+v", result)
			}
			if store.messages[len(store.messages)-1].Content != "intact latest question" {
				t.Fatal("latest turn changed")
			}
		})
	}
}

func TestRunner_SoftContextSingleTurn(t *testing.T) {
	for _, limit := range []int{0, 400000} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Responses: []testutil.MockResponse{
				{Events: testutil.MockTextResponse("completed answer", testutil.MockUsage(399999, 1))},
				{Events: testutil.MockTextResponse("Done.", testutil.MockUsage(10, 1))},
				{Events: testutil.MockTextResponse("Final answer.", testutil.MockUsage(10, 1))},
			}})
			config := session.DefaultCompactionConfig()
			config.ContextLimit = limit
			r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, ModelLimits: session.ModelLimits{Input: 900000}, CompactionConfig: &config, Quiet: true})
			result, err := r.Run(t.Context(), "single human turn")
			wantCalls := 1
			if err != nil || result.Status != RunCompleted || len(model.Requests()) != wantCalls {
				t.Fatalf("result=%+v error=%v calls=%d", result, err, len(model.Requests()))
			}
			if result.CompactionState != nil {
				t.Fatal("completed answer requested compaction")
			}
		})
	}
}

func TestRunner_SoftContextHistoryProgress(t *testing.T) {
	for _, entry := range []string{"Run", "Continue"} {
		t.Run(entry, func(t *testing.T) {
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Responses: []testutil.MockResponse{
				{Events: testutil.MockToolCallResponse("c1", "noop", map[string]any{"step": 1}, testutil.MockUsage(399999, 1))},
				{Events: testutil.MockTextResponse("first summary", testutil.MockUsage(10, 1))},
				{Events: testutil.MockToolCallResponse("c2", "noop", map[string]any{"step": 2}, testutil.MockUsage(100, 1))},
				{Events: testutil.MockToolCallResponse("c3", "noop", map[string]any{"step": 3}, testutil.MockUsage(100, 1))},
				{Events: testutil.MockTextResponse("completed answer", testutil.MockUsage(100, 1))},
				{Events: testutil.MockToolCallResponse("c4", "noop", map[string]any{"step": 4}, testutil.MockUsage(399999, 1))},
				{Events: testutil.MockTextResponse("second summary", testutil.MockUsage(10, 1))},
				{Events: testutil.MockTextResponse("fresh turn answer", testutil.MockUsage(100, 1))},
			}})
			config := session.DefaultCompactionConfig()
			config.ContextLimit = 400000
			r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{"noop": tool.New("noop").Build()}), Model: model, ModelLimits: session.ModelLimits{Input: 900000}, CompactionConfig: &config, Quiet: true})
			var result *RunResult
			var err error
			if entry == "Run" {
				r.store = &testStore{messages: []session.Message{{Role: "user", Content: "older question"}, {Role: "assistant", Content: "older answer"}}}
				result, err = r.Run(t.Context(), "intact latest question")
			} else {
				r.model = newMockModel(t, testutil.MockConfig{ID: "prime", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("older answer", testutil.MockUsage(1, 1))}})
				if _, err := r.Run(t.Context(), "older question"); err != nil {
					t.Fatal(err)
				}
				r.model = model
				result, err = r.Continue(t.Context(), "intact latest question")
			}
			if err != nil || result.Status != RunCompleted || len(model.Requests()) != 5 {
				t.Fatalf("first turn status=%s error=%v calls=%d", result.Status, err, len(model.Requests()))
			}
			calls := map[string]bool{}
			latest := false
			for _, msg := range r.session.GetMessages() {
				if msg.Content == "intact latest question" {
					latest = true
				}
				for _, part := range msg.Parts {
					if part.Tool != nil {
						calls[part.Tool.CallID] = true
					}
				}
			}
			if !latest || calls["c1"] || !calls["c2"] || !calls["c3"] {
				t.Fatalf("completed history was not summarized or post-summary progress lost: %+v", r.session.GetMessages())
			}
			if r.session.IsOverflow() || r.session.AutomaticCompactionNeeded() {
				t.Fatal("post-summary work below the trigger must not compact repeatedly")
			}
			if r.session.Tokens.Input+r.session.Tokens.Output+r.session.Tokens.Cache.Read != 101 {
				t.Fatalf("usage was rewritten to suppress compaction: %+v", r.session.Tokens)
			}
			result, err = r.Continue(t.Context(), "fresh human turn")
			if err != nil || result.Status != RunCompleted || len(model.Requests()) != 8 {
				t.Fatalf("fresh turn status=%s error=%v calls=%d", result.Status, err, len(model.Requests()))
			}
			summaries := 0
			for _, request := range model.Requests() {
				if len(request.Tools) == 0 {
					summaries++
				}
			}
			if summaries != 2 {
				t.Fatalf("summary calls = %d, want one per eligible human prefix", summaries)
			}
		})
	}
}

func TestRunner_LongSingleTurnCompletedProgress(t *testing.T) {
	const request = "Preserve each workspace's latest page; inspect completed effects before continuing."
	var responses []testutil.MockResponse
	for i := range 77 {
		usage := testutil.MockUsage(100+i*10, 10)
		if i == 76 {
			usage = testutil.MockUsage(110985, 14577)
		}
		responses = append(responses, testutil.MockResponse{Events: testutil.MockToolCallResponse(fmt.Sprintf("effect-%d", i), "record", map[string]any{"step": i}, usage)})
	}
	responses = append(responses,
		testutil.MockResponse{Events: testutil.MockTextResponse("Completed effects 0 through 76; preserve the page restoration changes. Do not replay them.", testutil.MockUsage(1000, 30))},
		testutil.MockResponse{Events: testutil.MockToolCallResponse("verify-after-summary", "verify", map[string]any{}, testutil.MockUsage(1000, 10))},
		testutil.MockResponse{Events: testutil.MockTextResponse("Page restoration complete.", testutil.MockUsage(1000, 10))},
	)
	model := newMockModel(t, testutil.MockConfig{ID: "single-turn-fixture", Responses: responses})
	var effects atomic.Int32
	var verified atomic.Int32
	record := tool.New("record").Execute(func(context.Context, json.RawMessage, tool.CallOptions) (tool.Result, error) {
		effects.Add(1)
		return tool.Result{Output: strings.Repeat("completed effect evidence ", 80)}, nil
	}).Build()
	verify := tool.New("verify").Execute(func(context.Context, json.RawMessage, tool.CallOptions) (tool.Result, error) {
		verified.Add(1)
		return tool.Result{Output: "New verification effect after compaction."}, nil
	}).Build()
	a := testAgent(tool.Set{"record": record, "verify": verify})
	a.MaxSteps = 80
	r := NewRunner(RunnerOptions{Agent: a, Model: model, ModelLimits: session.ModelLimits{Context: 128000, Output: 8192}, Quiet: true})
	result, err := r.Run(t.Context(), request)
	if err != nil {
		t.Fatalf("completed single-turn progress must compact without replay: effects=%d model_calls=%d error=%v", effects.Load(), len(model.Requests()), err)
	}
	if result.Status != RunCompleted || effects.Load() != 77 || verified.Load() != 1 || len(model.Requests()) != 80 {
		t.Fatalf("status=%s effects=%d verified=%d model_calls=%d", result.Status, effects.Load(), verified.Load(), len(model.Requests()))
	}
	final := model.Requests()[78]
	encoded, err := json.Marshal(final.Messages)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), request) || !strings.Contains(string(encoded), "Completed effects 0 through 76") || !strings.Contains(string(encoded), "Do not replay") {
		t.Fatal("continuation lost the original request or completed progress summary")
	}
}

func TestRunner_IrreducibleHardContextStillFails(t *testing.T) {
	for _, limit := range []int{0, 400000} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("over budget", testutil.MockUsage(900000, 1))}})
			config := session.DefaultCompactionConfig()
			config.ContextLimit = limit
			r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, ModelLimits: session.ModelLimits{Input: 10000}, CompactionConfig: &config, Quiet: true})
			result, err := r.Run(t.Context(), strings.Repeat("human constraint ", 5000))
			if !errors.Is(err, session.ErrContextUncompactable) || result.Status != RunFailed || len(model.Requests()) != 0 {
				t.Fatalf("result=%+v error=%v calls=%d", result, err, len(model.Requests()))
			}
		})
	}
}

func TestRunner_RepeatedPressureRequiresFreshCompletedProgress(t *testing.T) {
	var responses []testutil.MockResponse
	for i := range 3 {
		responses = append(responses,
			testutil.MockResponse{Events: testutil.MockToolCallResponse(fmt.Sprint(i), "record", map[string]any{"step": i}, testutil.MockUsage(20000, 10))},
			testutil.MockResponse{Events: testutil.MockTextResponse(fmt.Sprintf("Completed %d effects.", i+1), testutil.MockUsage(100, 10))},
		)
	}
	responses = append(responses, testutil.MockResponse{Events: testutil.MockTextResponse("All work done.", testutil.MockUsage(100, 10))})
	model := newMockModel(t, testutil.MockConfig{ID: "repeated-pressure", Responses: responses})
	var effects atomic.Int32
	record := tool.New("record").Execute(func(context.Context, json.RawMessage, tool.CallOptions) (tool.Result, error) {
		effects.Add(1)
		return tool.Result{Output: strings.Repeat("completed effect evidence ", 100)}, nil
	}).Build()
	r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{"record": record}), Model: model, ModelLimits: session.ModelLimits{Input: 10000}, Quiet: true})
	result, err := r.Run(t.Context(), "Complete three independent effects without replay.")
	if err != nil || result.Status != RunCompleted || effects.Load() != 3 || len(model.Requests()) != 7 {
		t.Fatalf("bounded repeated pressure: error=%v status=%s effects=%d calls=%d", err, result.Status, effects.Load(), len(model.Requests()))
	}
	for _, summaryIndex := range []int{3, 5} {
		encoded, err := json.Marshal(model.Requests()[summaryIndex].Messages)
		if err != nil || !strings.Contains(string(encoded), "Completed ") {
			t.Fatal("fresh compaction lost the previous summary")
		}
	}
}

func TestRunner_SoftContextSummaryFailureStillFails(t *testing.T) {
	summaryErr := errors.New("summary provider failed")
	model := newMockModel(t, testutil.MockConfig{ID: "fixture", Responses: []testutil.MockResponse{
		{Events: testutil.MockToolCallResponse("answer", "noop", map[string]any{}, testutil.MockUsage(399999, 1))},
		{Events: testutil.MockErrorResponse(summaryErr)},
	}})
	config := session.DefaultCompactionConfig()
	config.ContextLimit = 400000
	r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{"noop": tool.New("noop").Build()}), Model: model, ModelLimits: session.ModelLimits{Input: 900000}, CompactionConfig: &config, SessionStore: &testStore{messages: []session.Message{{Role: "user", Content: "old question"}, {Role: "assistant", Content: "old answer"}}}, Quiet: true})
	result, err := r.Run(t.Context(), "latest question")
	if !errors.Is(err, summaryErr) || result.Status != RunFailed || len(model.Requests()) != 2 {
		t.Fatalf("result=%+v error=%v calls=%d", result, err, len(model.Requests()))
	}
}

func TestRunner_StepLimit(t *testing.T) {
	for _, entry := range []string{"Run", "Continue", "RunUntilExit"} {
		t.Run(entry, func(t *testing.T) {
			a := testAgent(tool.Set{"noop": tool.New("noop").Build()})
			a.MaxSteps = 1
			model := newMockModel(t, testutil.MockConfig{ID: "fixture",
				Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("c", "noop", map[string]any{}, testutil.MockUsage(10, 2))}})
			r := NewRunner(RunnerOptions{Agent: a, Model: model, Quiet: true, ExitState: &tools.ExitState{}})
			var result *RunResult
			var err error
			switch entry {
			case "Run":
				result, err = r.Run(context.Background(), "go")
			case "Continue":
				if _, err := r.Run(context.Background(), "go"); err != nil {
					t.Fatal(err)
				}
				result, err = r.Continue(context.Background(), "again")
			case "RunUntilExit":
				out, runErr := r.RunUntilExit(context.Background(), "go", RunUntilExitOptions{})
				result, err = out.RunResult, runErr
				if out.Nudges != 0 {
					t.Fatalf("budget exhaustion triggered %d nudges", out.Nudges)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != RunStepLimitReached || len(result.Steps) != 1 || result.Usage.InputTotal() != 10 {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestRunner_InputTokenLimit(t *testing.T) {
	a := testAgent(tool.Set{"noop": tool.New("noop").Build()})
	a.MaxSteps = 10
	a.MaxInputTokens = 15
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("c", "noop", map[string]any{}, testutil.MockUsage(10, 2))}})
	r := NewRunner(RunnerOptions{Agent: a, Model: model, Quiet: true})

	result, err := r.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != RunInputTokenLimitReached || len(result.Steps) != 2 || result.Usage.InputTotal() != 20 {
		t.Fatalf("result = %+v", result)
	}
	if result.Error == nil || result.Error.Error() != "input token limit reached: 20 of 15" {
		t.Fatalf("error = %v", result.Error)
	}
	if len(model.Requests()) != 2 {
		t.Fatalf("model calls = %d, want 2", len(model.Requests()))
	}
}

func TestRunner_AnthropicCachedInputTokenLimit(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(testutil.AnthropicCachedMessageSSE))
	}))
	defer server.Close()
	a := testAgent(tool.Set{"noop": tool.New("noop").Build()})
	a.MaxSteps = 10
	a.MaxInputTokens = 150
	model := anthropic.New(anthropic.Options{APIKey: "fixture", BaseURL: server.URL}).Model("claude-test")
	r := NewRunner(RunnerOptions{Agent: a, Model: model, Quiet: true})
	result, err := r.Run(t.Context(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != RunInputTokenLimitReached || len(result.Steps) != 1 || result.Usage.InputTotal() != 200 || result.Usage.GrandTotal() != 242 {
		t.Fatalf("result = %+v", result)
	}
	if result.Error == nil || result.Error.Error() != "input token limit reached: 200 of 150" || calls.Load() != 1 {
		t.Fatalf("error = %v, calls = %d", result.Error, calls.Load())
	}
}

func TestRunner_PrunesLiveTranscript(t *testing.T) {
	for _, persisted := range []bool{false, true} {
		t.Run(map[bool]string{false: "initial", true: "store"}[persisted], func(t *testing.T) {
			history := []goai.Message{
				goai.NewUserMessage("old"),
				goai.NewAssistantMessageWithParts(goai.ToolCallPart{ID: "old", Name: "noop", Input: json.RawMessage(`{}`)}),
				goai.NewToolResultText("old", "noop", strings.Repeat("old-output", 40_000)),
				goai.NewUserMessage("recent"), goai.NewAssistantMessage("recent answer"),
			}
			model := newMockModel(t, testutil.MockConfig{ID: "fixture",
				Responses: []testutil.MockResponse{
					{Events: testutil.MockToolCallResponse("new", "noop", map[string]any{}, testutil.MockUsage(1000, 1))},
					{Events: testutil.MockTextResponse("done", testutil.MockUsage(10, 2))},
				}})
			opts := RunnerOptions{Agent: testAgent(tool.Set{"noop": tool.New("noop").Build()}), Model: model, InitialMessages: history, ModelLimits: session.ModelLimits{Input: 80_000}, Quiet: true,
				PrepareModelMessages: func(_ context.Context, messages []goai.Message) ([]goai.Message, error) {
					return modelExample(messages, 0), nil
				},
			}
			if persisted {
				opts.SessionStore = &testStore{messages: session.FromGoAIMessages(history)}
			}
			r := NewRunner(opts)
			result, err := r.Run(context.Background(), "latest")
			if err != nil {
				t.Fatal(err)
			}
			if len(model.Requests()) != 2 || result.CompactionState != nil {
				t.Fatal("prune should avoid summarization")
			}
			encoded, err := json.Marshal(model.Requests()[1])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "old-output") || !strings.Contains(string(encoded), "Old tool result content cleared") {
				t.Fatal("next model call did not use pruned transcript")
			}
			if result.Status != RunCompleted {
				t.Fatalf("status = %s", result.Status)
			}
		})
	}
}

func TestRunner_PrunePreservesFileSource(t *testing.T) {
	config := session.DefaultCompactionConfig()
	var files []session.PrunedInfo
	config.PrunedMessage = func(info session.PrunedInfo) string {
		if info.Type == "file" {
			files = append(files, info)
			return "Reload " + info.Source
		}
		return session.DefaultPrunedMessage(info)
	}
	r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{}}}), CompactionConfig: &config, Quiet: true})
	if err := r.initSession(); err != nil {
		t.Fatal(err)
	}
	stored := []session.Message{{Role: "user", Parts: []session.Part{{Type: "file", File: &session.FilePart{
		DataType: "data", Data: "s3ref:tmp/id-report.pdf", Source: "tmp/id-report.pdf", MimeType: "application/pdf", Filename: "report.pdf",
	}}}}}
	r.messages = append([]goai.Message{goai.NewSystemMessage("system")}, session.MessagesToGoAI(stored)...)
	r.messages = append(r.messages,
		goai.NewToolResultText("c", "read", strings.Repeat("x", 240_000)),
		goai.NewUserMessage("recent"), goai.NewUserMessage("latest"),
	)
	r.session.Messages = append(stored, session.FromGoAIMessages(r.messages[2:])...)
	if got := r.prune(); got != 2 {
		t.Fatalf("pruned = %d, want 2", got)
	}
	if len(files) != 1 || files[0].Source != "tmp/id-report.pdf" || files[0].Filename != "report.pdf" {
		t.Fatalf("pruned files = %+v", files)
	}
	if got := r.messages[1].Content.Text; got != "Reload tmp/id-report.pdf" {
		t.Fatalf("reload instruction = %q", got)
	}
}

func TestRunner_PruneNoOpPreservesCanonicalInput(t *testing.T) {
	r := NewRunner(RunnerOptions{Agent: testAgent(nil), Quiet: true})
	if err := r.initSession(); err != nil {
		t.Fatal(err)
	}
	history := []session.Message{
		{ID: "context", ParentID: "human", Role: "user", Content: "workspace A"},
		{ID: "human", Role: "user", Parts: []session.Part{{ID: "part", Type: "text", Text: "request"}}},
	}
	r.session.Messages = history
	r.messages = append([]goai.Message{goai.NewSystemMessage("instructions")}, session.MessagesToGoAI(history)...)
	if n := r.prune(); n != 0 {
		t.Fatalf("pruned = %d", n)
	}
	if !reflect.DeepEqual(r.session.Messages, history) {
		t.Fatal("no-op prune replaced canonical history")
	}
}

func TestRunner_CompactionSummarizesExecutedCurrentTurn(t *testing.T) {
	for _, overlarge := range []bool{false, true} {
		t.Run(map[bool]string{false: "older prefix", true: "latest turn alone"}[overlarge], func(t *testing.T) {
			effects := 0
			write := tool.New("write").Execute(func(context.Context, json.RawMessage, tool.CallOptions) (tool.Result, error) {
				effects++
				return tool.Result{Output: "executed exactly once"}, nil
			}).Build()
			store := &testStore{}
			if !overlarge {
				store.messages = []session.Message{{ID: "old", Role: "user", Content: "older request"}}
			}
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Responses: []testutil.MockResponse{
				{Events: testutil.MockToolCallResponse("effect", "write", map[string]any{}, testutil.MockUsage(20000, 1))},
				{Events: testutil.MockTextResponse("Write done.", testutil.MockUsage(10, 2))},
				{Events: testutil.MockTextResponse("done", testutil.MockUsage(10, 2))},
			}})
			r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{"write": write}), Model: model, ModelLimits: session.ModelLimits{Input: 10000}, SessionStore: store, Quiet: true})
			result, err := r.Run(t.Context(), "current request")
			if effects != 1 {
				t.Fatalf("side effects = %d", effects)
			}
			if result.Usage.InputTotal() != 20010 {
				t.Fatalf("reasoning usage: %+v", result.Usage)
			}
			if err != nil || result.Status != RunCompleted || len(model.Requests()) != 3 {
				t.Fatalf("result %+v, error %v", result, err)
			}
			request, _ := json.Marshal(model.Requests()[2].Messages)
			if !strings.Contains(string(request), "Write done.") || !strings.Contains(string(request), "current request") {
				t.Fatalf("current actions lost: %s", request)
			}
			if len(store.messages) != 3 || !store.messages[0].Summary || store.messages[1].Content != "current request" {
				t.Fatalf("checkpoint order: %+v", store.messages)
			}
		})
	}
}

func TestRunner_CompactionRejectsOversizedActiveTurn(t *testing.T) {
	history := []session.Message{
		{ID: "old", Role: "user", Content: "older history"},
		{ID: "human", Role: "user", Content: "current request"},
		{ID: "call", ParentID: "human", Role: "assistant", Parts: []session.Part{{Type: "tool", Tool: &session.ToolPart{CallID: "effect", Name: "write", Input: "{}", Status: "pending"}}}},
		{ID: "result", ParentID: "human", Role: "tool", Parts: []session.Part{{Type: "tool", Tool: &session.ToolPart{CallID: "effect", Name: "write", Output: strings.Repeat("executed", 10000), Status: "completed"}}}},
	}
	store := &testStore{messages: history}
	model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("summary", testutil.MockUsage(10, 2))}})
	r := NewRunner(RunnerOptions{Agent: testAgent(nil), Model: model, ModelLimits: session.ModelLimits{Input: 10000}, SessionStore: store, Quiet: true})
	if _, err := r.Compact(t.Context()); !errors.Is(err, session.ErrContextUncompactable) {
		t.Fatalf("oversized active turn: %v", err)
	}
	if len(model.Requests()) != 1 || !reflect.DeepEqual(store.messages, history) {
		t.Fatal("oversized active turn was discarded or model execution resumed")
	}
	if !reflect.DeepEqual(r.session.GetMessages(), history) || r.compactionState != nil {
		t.Fatal("rejected candidate replaced accepted runner history")
	}
}

func TestStripFilesFromMessage_ContentSource(t *testing.T) {
	for _, tt := range []struct {
		name   string
		item   message.ToolContentItem
		source string
	}{
		{"s3 data", message.ToolContentItem{Type: "file-data", Data: "s3ref:tmp/id-report.pdf"}, "tmp/id-report.pdf"},
		{"s3 url", message.ToolContentItem{Type: "file-url", URL: "s3ref:tmp/id-report.pdf"}, "tmp/id-report.pdf"},
		{"inline", message.ToolContentItem{Type: "file-data", Data: "cGRm"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.item.Filename, tt.item.MediaType = "report.pdf", "application/pdf"
			msg := session.FromGoAIMessage(goai.NewToolMessage("c", "read", message.ContentOutput{Value: []message.ToolContentItem{tt.item}}))
			var files []session.PrunedInfo
			stripped := stripFilesFromMessage(msg, func(info session.PrunedInfo) string {
				files = append(files, info)
				return "Reload " + info.Source
			})
			if len(files) != 1 || files[0].Source != tt.source || files[0].Filename != "report.pdf" {
				t.Fatalf("pruned files = %+v, want source %q", files, tt.source)
			}
			output := session.MessageToGoAI(stripped)[0].Content.Parts[0].(message.ToolResultPart).Output.(message.ContentOutput)
			if output.Value[0].Text != "Reload "+tt.source {
				t.Fatalf("reload instruction = %+v", output)
			}
		})
	}
}

func TestRunner_CompactionRedactsCompleteRequest(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "automatic"}[automatic], func(t *testing.T) {
			a := testAgent(tool.Set{"noop": tool.New("noop").Build()})
			a.Redactor = func(s string) string { return strings.ReplaceAll(s, "secret", "[REDACTED]") }
			config := session.DefaultCompactionConfig()
			config.Agent = session.NewCompactionAgent("summarize secret", "")
			store := &testStore{messages: session.FromGoAIMessages([]goai.Message{
				goai.NewUserMessage("request secret"),
				goai.NewToolMessage("c", "noop", message.JSONOutput{Value: map[string]any{"key": "secret"}}),
				goai.NewUserMessage("latest request"),
			})}
			responses := []testutil.MockResponse{{Events: testutil.MockTextResponse("summary", testutil.MockUsage(10, 2))}}
			if automatic {
				responses = []testutil.MockResponse{
					{Events: testutil.MockToolCallResponse("new", "noop", map[string]any{}, testutil.MockUsage(20000, 1))},
					responses[0], {Events: testutil.MockTextResponse("done", testutil.MockUsage(10, 2))},
				}
			}
			model := newMockModel(t, testutil.MockConfig{ID: "fixture",
				Responses: responses})
			r := NewRunner(RunnerOptions{Agent: a, Model: model, SessionStore: store, CompactionConfig: &config, ModelLimits: session.ModelLimits{Input: 10000}, Quiet: true})
			var err error
			if automatic {
				_, err = r.Run(context.Background(), "continue")
			} else {
				_, err = r.Compact(context.Background())
			}
			if err != nil {
				t.Fatal(err)
			}
			idx := 0
			if automatic {
				idx = 1
			}
			encoded, err := json.Marshal(model.Requests()[idx])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "secret") || !strings.Contains(string(encoded), "summarize [REDACTED]") {
				t.Fatalf("compaction request = %s", encoded)
			}
		})
	}
}

func TestRunner_ContinuePersistsPromptAndScopesNewMessages(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Responses: []testutil.MockResponse{
			{Events: testutil.MockTextResponse("first answer", testutil.MockUsage(10, 2))},
			{Events: testutil.MockTextResponse("second answer", testutil.MockUsage(20, 3))},
		}})
	store := &testStore{}
	r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, SessionStore: store, Quiet: true})
	if _, err := r.Run(context.Background(), "first"); err != nil {
		t.Fatal(err)
	}
	result, err := r.Continue(context.Background(), "second")
	if err != nil {
		t.Fatal(err)
	}
	if len(store.messages) != 4 || store.messages[2].Content != "second" {
		t.Fatalf("store = %+v", store.messages)
	}
	if len(result.NewMessages) != 1 || result.NewMessages[0].Content.Text != "second answer" || result.Usage.InputTotal() != 20 {
		t.Fatalf("result = %+v", result)
	}
}

func TestRunner_ProviderToolReplayOrder(t *testing.T) {
	metadata := map[string]any{"itemId": "remote"}
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{
			{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "before", ProviderMetadata: metadata}},
			{Type: stream.EventReasoningStart, Data: stream.ReasoningStartEvent{ID: "r", ProviderMetadata: metadata}},
			{Type: stream.EventReasoningDelta, Data: stream.ReasoningDeltaEvent{ID: "r", Text: "thinking"}},
			{Type: stream.EventReasoningEnd, Data: stream.ReasoningEndEvent{ID: "r"}},
			{Type: stream.EventToolCall, Data: stream.ToolCallEvent{ToolCallID: "c", ToolName: "search", Input: json.RawMessage(`{}`), ProviderExecuted: true, ProviderMetadata: metadata}},
			{Type: stream.EventToolResult, Data: stream.ToolResultEvent{ToolCallID: "c", ToolName: "search", Output: message.JSONOutput{Value: map[string]any{"ok": true}}, ProviderExecuted: true, ProviderMetadata: metadata}},
			{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "after"}},
			{Type: stream.EventFinish, Data: stream.FinishEvent{FinishReason: stream.FinishReasonStop, Usage: testutil.MockUsage(10, 2)}},
		}}})
	store := &testStore{}
	r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, SessionStore: store, Quiet: true})
	result, err := r.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.NewMessages) != 1 {
		t.Fatalf("messages = %+v", result.NewMessages)
	}
	parts := result.NewMessages[0].Content.Parts
	if len(parts) != 5 {
		t.Fatalf("parts = %+v", parts)
	}
	if parts[0].(goai.TextPart).Text != "before" || parts[1].(goai.ReasoningPart).Text != "thinking" || parts[4].(goai.TextPart).Text != "after" {
		t.Fatal("part order lost")
	}
	call := parts[2].(goai.ToolCallPart)
	output := parts[3].(message.ToolResultPart)
	if !call.ProviderExecuted || !output.ProviderExecuted || call.ProviderOptions["itemId"] != "remote" || output.ProviderOptions["itemId"] != "remote" {
		t.Fatal("provider execution metadata lost")
	}
	live, _ := json.Marshal(result.NewMessages[0])
	replay, _ := json.Marshal(session.MessageToGoAI(store.messages[1])[0])
	if string(live) != string(replay) {
		t.Fatalf("replay = %s, want %s", replay, live)
	}
}

func TestRunner_ExitIsTerminalAtContextAndStepLimits(t *testing.T) {
	a := testAgent(tool.Set{})
	a.MaxSteps = 1
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("exit", "exit", map[string]string{"status": "success", "message": "done"}, testutil.MockUsage(20000, 1))}})
	r := NewRunner(RunnerOptions{Agent: a, Model: model, ModelLimits: session.ModelLimits{Input: 10000}, ExitState: &tools.ExitState{}, Quiet: true})
	result, err := r.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != RunExited || len(model.Requests()) != 1 {
		t.Fatalf("result = %+v, calls = %d", result, len(model.Requests()))
	}
}

func TestRunner_ProviderCallWithoutResultIsNotSynthesized(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{
			{Type: stream.EventToolCall, Data: stream.ToolCallEvent{ToolCallID: "c", ToolName: "search", Input: json.RawMessage(`{}`), ProviderExecuted: true}},
			{Type: stream.EventFinish, Data: stream.FinishEvent{FinishReason: stream.FinishReasonStop, Usage: testutil.MockUsage(1, 1)}},
		}}})
	r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, Quiet: true})
	result, err := r.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.NewMessages) != 1 || len(result.NewMessages[0].Content.Parts) != 1 {
		t.Fatalf("synthesized provider result: %+v", result.NewMessages)
	}
	if pending := pendingToolCalls(result.Steps[0].ToolCalls, nil); len(pending) != 0 {
		t.Fatalf("provider calls pending locally: %+v", pending)
	}
}

func TestRunner_FilesRetainTurnsPreservesStoreAndStructuredResults(t *testing.T) {
	output := message.ContentOutput{Value: []message.ToolContentItem{
		{Type: "text", Text: "before"},
		{Type: "image-data", Data: "old image payload", MediaType: "image/png"},
		{Type: "text", Text: "after"},
	}}
	history := session.FromGoAIMessages([]goai.Message{
		message.NewUserMessageWithParts(message.TextPart{Text: "old"}, message.FilePart{Data: message.FileDataText{Text: "old file payload"}, MimeType: "text/plain"}),
		goai.NewToolMessage("c", "read", output),
		goai.NewUserMessage("latest"),
		goai.NewToolMessage("d", "read", message.JSONOutput{Value: map[string]any{"ok": true}}),
	})
	before, _ := json.Marshal(history)
	store := &testStore{messages: history}
	a := testAgent(tool.Set{})
	a.HistoryPolicy.FilesRetainTurns = 1
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("ok", testutil.MockUsage(1, 1))}})
	r := NewRunner(RunnerOptions{Agent: a, Model: model, SessionStore: store, Quiet: true})
	if _, err := r.Run(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(history)
	if string(after) != string(before) {
		t.Fatal("retention mutated loaded store history")
	}
	request, _ := json.Marshal(model.Requests()[0])
	if strings.Contains(string(request), "old image payload") || strings.Contains(string(request), "old file payload") {
		t.Fatalf("retained old attachment: %s", request)
	}
	if !strings.Contains(string(request), "Image removed from context") || !strings.Contains(string(request), "after") {
		t.Fatalf("lost detach note or trailing text: %s", request)
	}
	if p := r.messages[4].Content.Parts[0].(message.ToolResultPart); p.Output.(message.JSONOutput).Value == nil {
		t.Fatal("lost JSON result")
	}
}

func TestFilterMessageParts_ExcludesNestedContentFiles(t *testing.T) {
	m := goai.NewToolMessage("c", "read", message.ContentOutput{Value: []message.ToolContentItem{
		{Type: "text", Text: "visible"},
		{Type: "file-reference", ProviderReference: map[string]string{"openai": "private-file"}},
	}})
	filtered := filterMessageParts(m, agent.HistoryPolicy{ExcludeFiles: true})
	encoded, err := json.Marshal(filtered)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "private-file") || !strings.Contains(string(encoded), "visible") {
		t.Fatalf("filtered = %s", encoded)
	}
	if original := m.Content.Parts[0].(message.ToolResultPart).Output.(message.ContentOutput); original.Value[1].Type != "file-reference" {
		t.Fatal("mutated original output")
	}
}

func TestRunner_FailedAppendRequiresFreshRun(t *testing.T) {
	store := &testStore{appendErrAt: 2}
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("answer", testutil.MockUsage(1, 1))}})
	r := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, SessionStore: store, Quiet: true})
	if _, err := r.Run(context.Background(), "first"); err == nil {
		t.Fatal("expected append error")
	}
	if _, err := r.Continue(context.Background(), "unsafe"); err == nil {
		t.Fatal("Continue accepted unpersisted history")
	}
	result, err := r.Run(context.Background(), "second")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.NewMessages) != 1 || result.TotalText != "answer" || len(result.Steps) != 1 {
		t.Fatalf("fresh result = %+v", result)
	}
	if len(result.Messages) != 4 {
		t.Fatalf("fresh Run reused unpersisted history: %+v", result.Messages)
	}
}

func TestRunner_AgentToolSets(t *testing.T) {
	// Explore agent should only have specific tools
	exploreAgent := agent.NewExploreAgent("gpt-4o")

	for _, name := range []string{"read", "glob", "grep", "bash"} {
		if _, ok := exploreAgent.Tools[name]; !ok {
			t.Errorf("explore agent should have %s tool", name)
		}
	}
	for _, name := range []string{"write", "edit", "task"} {
		if _, ok := exploreAgent.Tools[name]; ok {
			t.Errorf("explore agent should not have %s tool", name)
		}
	}
}

func TestRunner_AgentToolSets_BuildAgent(t *testing.T) {
	buildAgent := agent.NewBuildAgent("gpt-4o")

	expectedTools := []string{"read", "glob", "grep", "write", "edit", "bash", "task"}
	for _, toolName := range expectedTools {
		if _, ok := buildAgent.Tools[toolName]; !ok {
			t.Errorf("build agent should have %s tool", toolName)
		}
	}
}

func TestRunner_AgentToolSets_GeneralAgent(t *testing.T) {
	generalAgent := agent.NewGeneralAgent("gpt-4o")

	for _, name := range []string{"read", "write", "edit", "bash"} {
		if _, ok := generalAgent.Tools[name]; !ok {
			t.Errorf("general agent should have %s tool", name)
		}
	}
	for _, name := range []string{"todoread", "todowrite", "task"} {
		if _, ok := generalAgent.Tools[name]; ok {
			t.Errorf("general agent should not have %s tool (denied)", name)
		}
	}
}

func TestRunner_TaskUsesActiveRunner(t *testing.T) {
	taskTool := tools.Task()
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Responses: []testutil.MockResponse{
			{Events: testutil.MockToolCallResponse("task-1", "task", map[string]string{
				"description":   "inspect code",
				"prompt":        "Inspect the code and report back.",
				"subagent_type": "general",
			}, testutil.MockUsage(1, 1))},
			{Events: testutil.MockTextResponse("child result", testutil.MockUsage(1, 1))},
			{Events: testutil.MockTextResponse("parent final", testutil.MockUsage(1, 1))},
		}})
	runner := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{"task": taskTool}),
		Model: model,
		Quiet: true,
	})

	result, err := runner.Run(context.Background(), "delegate this")
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalText != "parent final" {
		t.Fatalf("TotalText = %q, want parent final", result.TotalText)
	}
	if len(model.Requests()) != 3 {
		t.Fatalf("model calls = %d, want parent, child, parent", len(model.Requests()))
	}
}

type concurrentSubagentModel struct {
	mu          sync.Mutex
	parentCalls int
	started     chan struct{}
	release     chan struct{}
}

func (*concurrentSubagentModel) ID() string       { return "test-model" }
func (*concurrentSubagentModel) Provider() string { return "test-provider" }

func (m *concurrentSubagentModel) Stream(ctx context.Context, options *stream.CallOptions) (<-chan stream.Event, error) {
	hasTask := false
	for _, availableTool := range options.Tools {
		if availableTool.Name == "task" {
			hasTask = true
			break
		}
	}
	if hasTask {
		m.mu.Lock()
		m.parentCalls++
		parentCall := m.parentCalls
		m.mu.Unlock()
		if parentCall == 1 {
			return testEventStream(ctx, []stream.Event{
				{Type: stream.EventToolCall, Data: stream.ToolCallEvent{
					ToolCallID: "task-1",
					ToolName:   "task",
					Input:      json.RawMessage(`{"description":"first task","prompt":"first","subagent_type":"general"}`),
				}},
				{Type: stream.EventToolCall, Data: stream.ToolCallEvent{
					ToolCallID: "task-2",
					ToolName:   "task",
					Input:      json.RawMessage(`{"description":"second task","prompt":"second","subagent_type":"explore"}`),
				}},
				{Type: stream.EventFinish, Data: stream.FinishEvent{
					FinishReason: stream.FinishReasonToolCalls,
					Usage:        testutil.MockUsage(1, 1),
				}},
			}), nil
		}
		return testEventStream(ctx, testutil.MockTextResponse("parent final", testutil.MockUsage(1, 1))), nil
	}

	select {
	case m.started <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-m.release:
		return testEventStream(ctx, testutil.MockTextResponse("child result", testutil.MockUsage(1, 1))), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func testEventStream(ctx context.Context, events []stream.Event) <-chan stream.Event {
	result := make(chan stream.Event, len(events))
	for _, event := range events {
		select {
		case result <- event:
		case <-ctx.Done():
			close(result)
			return result
		}
	}
	close(result)
	return result
}

func TestRunner_RunsSubagentsConcurrentlyByDefault(t *testing.T) {
	model := &concurrentSubagentModel{
		started: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	go func() {
		<-model.started
		<-model.started
		close(model.release)
	}()
	runner := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{"task": tools.Task()}),
		Model: model,
		Quiet: true,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result, err := runner.Run(ctx, "delegate both tasks")
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalText != "parent final" {
		t.Fatalf("TotalText = %q, want parent final", result.TotalText)
	}
}

type recordingExecutor struct {
	calls []tool.Request
}

func (e *recordingExecutor) Execute(_ context.Context, req tool.Request) (tool.Response, error) {
	e.calls = append(e.calls, req)
	return tool.Response{Output: "remote result"}, nil
}

func (*recordingExecutor) Tools() []tool.Info { return nil }

func TestRunner_SubagentInheritsExecutor(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Responses: []testutil.MockResponse{
			{Events: testutil.MockToolCallResponse("read-1", "read", map[string]string{
				"filePath": "/workspace/main.go",
			}, testutil.MockUsage(1, 1))},
			{Events: testutil.MockTextResponse("inspection complete", testutil.MockUsage(1, 1))},
		}})
	executor := &recordingExecutor{}
	runner := NewRunner(RunnerOptions{
		Agent:    testAgent(tool.Set{}),
		Model:    model,
		Executor: executor,
		WorkDir:  "/workspace",
		Quiet:    true,
	})

	result, err := runner.SpawnSubagent(context.Background(), agent.AgentGeneral, "inspect")
	if err != nil {
		t.Fatal(err)
	}
	if result.GetTotalText() != "inspection complete" {
		t.Fatalf("TotalText = %q, want inspection complete", result.GetTotalText())
	}
	if len(executor.calls) != 1 || executor.calls[0].ToolName != "read" {
		t.Fatalf("executor calls = %#v, want one read call", executor.calls)
	}
}

func TestRunner_SubagentStepLimitPropagatesThroughTask(t *testing.T) {
	maxSteps := agent.NewGeneralAgent("gpt-4o").MaxSteps
	responses := make([]testutil.MockResponse, maxSteps)
	for i := range responses {
		responses[i].Events = testutil.MockToolCallResponse(fmt.Sprintf("read-%d", i), "read", map[string]string{
			"filePath": fmt.Sprintf("/workspace/file-%d.go", i),
		}, testutil.MockUsage(1, 1))
	}
	executor := &recordingExecutor{}
	runner := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{}),
		Model: newMockModel(t, testutil.MockConfig{ID: "fixture",
			Responses: responses}),
		Executor: executor,
		Quiet:    true,
	})
	ctx := context.WithValue(context.Background(), tools.RunnerKey, runner)
	result, err := tools.Task().Execute(ctx, json.RawMessage(`{"description":"inspect files","prompt":"inspect","subagent_type":"general"}`), tool.CallOptions{})
	if err == nil || !strings.Contains(err.Error(), "step limit reached") || result.Output != "" {
		t.Fatalf("exhausted child task returned result=%+v err=%v", result, err)
	}
	if len(executor.calls) != maxSteps {
		t.Fatalf("executed %d calls, want %d", len(executor.calls), maxSteps)
	}
}

func TestRunner_AgentToolSets_PlanAgent(t *testing.T) {
	planAgent := agent.NewPlanAgent("gpt-4o")

	if _, ok := planAgent.Tools["read"]; !ok {
		t.Error("plan agent should have read tool")
	}
	if _, ok := planAgent.Tools["glob"]; !ok {
		t.Error("plan agent should have glob tool")
	}
	if _, ok := planAgent.Tools["grep"]; !ok {
		t.Error("plan agent should have grep tool")
	}
	if _, ok := planAgent.Tools["write"]; ok {
		t.Error("plan agent should not have write tool")
	}
	if _, ok := planAgent.Tools["bash"]; ok {
		t.Error("plan agent should not have bash tool")
	}
}

func TestNewRunner_Options(t *testing.T) {
	a := testAgent(tools.CreateToolSetForModel(""))
	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("hi", testutil.MockUsage(1, 1))}})
	supportsStructuredOutputs := true
	includeUsage := true
	httpClient := &http.Client{}

	runner := NewRunner(RunnerOptions{
		Agent:                     a,
		Model:                     mockModel,
		SupportsStructuredOutputs: &supportsStructuredOutputs,
		IncludeUsage:              &includeUsage,
		HTTPClient:                httpClient,
	})

	if runner.agent.Name != "build" {
		t.Errorf("expected agent name 'build', got %s", runner.agent.Name)
	}
	if runner.supportsStructuredOutputs == nil || !*runner.supportsStructuredOutputs {
		t.Error("SupportsStructuredOutputs was not retained")
	}
	if runner.includeUsage == nil || !*runner.includeUsage {
		t.Error("IncludeUsage was not retained")
	}
	if runner.httpClient != httpClient {
		t.Error("HTTPClient was not retained")
	}
	if runner.toolCallExecutionMode != stream.ToolCallExecutionAsync {
		t.Errorf("ToolCallExecutionMode = %q, want async default", runner.toolCallExecutionMode)
	}

	syncRunner := NewRunner(RunnerOptions{
		Agent:                 a,
		Model:                 mockModel,
		ToolCallExecutionMode: stream.ToolCallExecutionSync,
	})
	if syncRunner.toolCallExecutionMode != stream.ToolCallExecutionSync {
		t.Errorf("ToolCallExecutionMode = %q, want sync", syncRunner.toolCallExecutionMode)
	}
}

func TestNewRunner_InvalidToolCallExecutionModePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewRunner did not panic")
		}
	}()
	NewRunner(RunnerOptions{
		Agent:                 testAgent(tool.Set{}),
		ToolCallExecutionMode: "parallel",
	})
}

func TestRunner_Run_CompletedStatus(t *testing.T) {
	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Hello!", testutil.MockUsage(10, 5))}})

	runner := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{}),
		Model: mockModel,
		Quiet: true,
	})

	result, err := runner.Run(context.Background(), "hi")
	if err != nil {
		t.Fatal(err)
	}

	if result.Status != RunCompleted {
		t.Errorf("expected RunCompleted, got %s", result.Status)
	}
	if result.TotalText != "Hello!" {
		t.Errorf("expected 'Hello!', got %q", result.TotalText)
	}
	if len(result.Messages) == 0 {
		t.Fatal("Messages should always be populated")
	}
	if result.SuspensionContext != nil {
		t.Error("SuspensionContext should be nil on completion")
	}

	// Messages should contain: system, user("hi"), assistant("Hello!")
	if len(result.Messages) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(result.Messages))
	}
	if result.Messages[0].Role != "system" {
		t.Errorf("msg[0] role = %s, want system", result.Messages[0].Role)
	}
	if result.Messages[1].Role != "user" {
		t.Errorf("msg[1] role = %s, want user", result.Messages[1].Role)
	}
	if result.Messages[2].Role != "assistant" {
		t.Errorf("msg[2] role = %s, want assistant", result.Messages[2].Role)
	}
}

func TestRunner_DoesNotForceMaxOutputTokens(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Stream: func(ctx context.Context, options *stream.CallOptions) (<-chan stream.Event, error) {
			if options.MaxOutputTokens != nil {
				t.Errorf("MaxOutputTokens = %d, want provider default", *options.MaxOutputTokens)
			}
			events := make(chan stream.Event, 4)
			for _, event := range testutil.MockTextResponse("ok", testutil.MockUsage(1, 1)) {
				events <- event
			}
			close(events)
			return events, nil
		}})
	runner := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, Quiet: true})
	if _, err := runner.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
}

func TestRunner_LengthFinishIsIncomplete(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{
			{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "partial"}},
			{
				Type: stream.EventFinish,
				Data: stream.FinishEvent{FinishReason: stream.FinishReasonLength, Usage: testutil.MockUsage(10, 16_385)},
			},
		}}})
	runner := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, Quiet: true})
	result, err := runner.Run(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "maximum output token limit") {
		t.Fatalf("error = %v, want output-limit error", err)
	}
	if result.Status != RunFailed {
		t.Fatalf("status = %s, want %s", result.Status, RunFailed)
	}
	if len(result.Steps) != 1 || result.TotalText != "partial" {
		t.Fatalf("partial result: steps = %d, text = %q", len(result.Steps), result.TotalText)
	}
	if result.Usage.OutputTokens.Total == nil || *result.Usage.OutputTokens.Total != 16_385 {
		t.Fatalf("output token usage = %#v, want 16385", result.Usage.OutputTokens.Total)
	}
}

func TestRunner_ErrorFinishFailsWithPartialResult(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{
			{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "partial"}},
			{
				Type: stream.EventFinish,
				Data: stream.FinishEvent{FinishReason: stream.FinishReasonError, Usage: testutil.MockUsage(10, 4)},
			},
		}}})
	runner := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, Quiet: true})
	result, err := runner.Run(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "model response failed") {
		t.Fatalf("error = %v, want model response failure", err)
	}
	if result.Status != RunFailed || len(result.Steps) != 1 || result.TotalText != "partial" {
		t.Fatalf("partial failure result: status=%s steps=%d text=%q", result.Status, len(result.Steps), result.TotalText)
	}
	if result.Usage.OutputTokens.Total == nil || *result.Usage.OutputTokens.Total != 4 {
		t.Fatalf("output token usage = %#v, want 4", result.Usage.OutputTokens.Total)
	}
}

func TestRunner_AssistantStoreAppendFailureFailsRun(t *testing.T) {
	store := &testStore{appendErrAt: 2}
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("partial", testutil.MockUsage(2, 1))}})
	runner := NewRunner(RunnerOptions{
		Agent:        testAgent(tool.Set{}),
		Model:        model,
		SessionStore: store,
		Quiet:        true,
	})
	result, err := runner.Run(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "store append: database unavailable") {
		t.Fatalf("error = %v, want store append error", err)
	}
	if result.Status != RunFailed || len(result.Steps) != 1 || result.TotalText != "partial" {
		t.Fatalf("partial failure result: status=%s steps=%d text=%q", result.Status, len(result.Steps), result.TotalText)
	}
}

func TestRunner_ContinueStoreAppendFailureWinsOverCancellation(t *testing.T) {
	store := &testStore{}
	runBus := bus.New()
	var cancelContinue context.CancelFunc
	runBus.Subscribe(bus.StreamTextDelta, func(bus.Event) {
		if cancelContinue != nil {
			cancelContinue()
			cancelContinue = nil
		}
	})
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("partial", testutil.MockUsage(2, 1))}})
	runner := NewRunner(RunnerOptions{
		Agent:        testAgent(tool.Set{}),
		Model:        model,
		Bus:          runBus,
		SessionStore: store,
		Quiet:        true,
	})
	if _, err := runner.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	store.appendErrAt = 4
	ctx, cancel := context.WithCancel(context.Background())
	cancelContinue = cancel
	result, err := runner.Continue(ctx, "continue")
	if err == nil || !strings.Contains(err.Error(), "store append: database unavailable") {
		t.Fatalf("error = %v, want store append error", err)
	}
	if result.Status != RunFailed {
		t.Fatalf("status = %s, want %s", result.Status, RunFailed)
	}
}

func TestRunner_StreamErrorRetainsPartialText(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{
			{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "partial"}},
			{Type: stream.EventError, Data: stream.ErrorEvent{Error: errors.New("connection reset")}},
		}}})
	runner := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, Quiet: true})
	result, err := runner.Run(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("error = %v, want stream error", err)
	}
	if result.Status != RunFailed || len(result.Steps) != 1 || result.TotalText != "partial" {
		t.Fatalf("partial failure result: status=%s steps=%d text=%q", result.Status, len(result.Steps), result.TotalText)
	}
	if len(result.NewMessages) != 1 || result.NewMessages[0].Role != message.RoleAssistant {
		t.Fatalf("partial failure messages = %#v, want one assistant message", result.NewMessages)
	}
}

func TestRunner_ContinuesRetryableStreamErrorWithPartialContext(t *testing.T) {
	attempts := 0
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Stream: func(ctx context.Context, options *stream.CallOptions) (<-chan stream.Event, error) {
			attempts++
			if attempts == 1 {
				return testEventStream(ctx, []stream.Event{
					{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "partial"}},
					{Type: stream.EventError, Data: stream.ErrorEvent{Error: goaierrors.NewAPICallError(goaierrors.APICallErrorOptions{
						Message: "connection reset", IsRetryable: true, IsRetryableSet: true,
					})}},
				}), nil
			}

			sawPartial := false
			sawRecovery := false
			for _, msg := range options.Messages {
				if msg.Role == message.RoleAssistant && msg.Content.Text == "partial" {
					sawPartial = true
				}
				if msg.Role == message.RoleUser && strings.Contains(msg.Content.Text, "connection reset") {
					sawRecovery = true
				}
			}
			if !sawPartial || !sawRecovery {
				t.Errorf("continuation context missing partial=%v recovery=%v", sawPartial, sawRecovery)
			}
			return testEventStream(ctx, testutil.MockTextResponse("finished", testutil.MockUsage(1, 1))), nil
		}})
	runner := NewRunner(RunnerOptions{
		Agent:                       testAgent(tool.Set{}),
		Model:                       model,
		Quiet:                       true,
		MaxStreamErrorContinuations: 1,
	})
	runner.streamErrorBackoff = func(int) time.Duration { return 0 }

	result, err := runner.Run(context.Background(), "complete the task")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != RunCompleted {
		t.Fatalf("status = %s, want %s", result.Status, RunCompleted)
	}
	if result.TotalText != "partialfinished" {
		t.Fatalf("TotalText = %q, want partialfinished", result.TotalText)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestRunner_DoesNotExecuteToolCallFromInterruptedStream(t *testing.T) {
	executions := 0
	attempts := 0
	testTool := tool.New("change").
		Description("change state").
		Execute(func(context.Context, json.RawMessage, tool.CallOptions) (tool.Result, error) {
			executions++
			return tool.Result{Output: "changed"}, nil
		}).
		Build()
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Stream: func(ctx context.Context, options *stream.CallOptions) (<-chan stream.Event, error) {
			attempts++
			if attempts == 1 {
				return testEventStream(ctx, []stream.Event{
					{Type: stream.EventToolCall, Data: stream.ToolCallEvent{
						ToolCallID: "change-1", ToolName: "change", Input: json.RawMessage(`{}`),
					}},
					{Type: stream.EventError, Data: stream.ErrorEvent{Error: goaierrors.NewAPICallError(goaierrors.APICallErrorOptions{
						Message: "broken pipe", IsRetryable: true, IsRetryableSet: true,
					})}},
				}), nil
			}
			sawSyntheticResult := false
			for _, msg := range options.Messages {
				if msg.Role == message.RoleTool {
					sawSyntheticResult = true
				}
			}
			if !sawSyntheticResult {
				t.Error("continuation context has an unanswered interrupted tool call")
			}
			return testEventStream(ctx, testutil.MockTextResponse("recovered", testutil.MockUsage(1, 1))), nil
		}})
	runner := NewRunner(RunnerOptions{
		Agent:                       testAgent(tool.Set{"change": testTool}),
		Model:                       model,
		Quiet:                       true,
		MaxStreamErrorContinuations: 1,
	})
	runner.streamErrorBackoff = func(int) time.Duration { return 0 }

	if _, err := runner.Run(context.Background(), "make the change"); err != nil {
		t.Fatal(err)
	}
	if executions != 0 {
		t.Fatalf("tool executions = %d, want 0", executions)
	}
}

func TestRunner_StopsAfterStreamErrorContinuationLimit(t *testing.T) {
	attempts := 0
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Stream: func(ctx context.Context, _ *stream.CallOptions) (<-chan stream.Event, error) {
			attempts++
			return testEventStream(ctx, []stream.Event{
				{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "partial"}},
				{Type: stream.EventError, Data: stream.ErrorEvent{Error: goaierrors.NewAPICallError(goaierrors.APICallErrorOptions{
					Message: "connection reset", IsRetryable: true, IsRetryableSet: true,
				})}},
			}), nil
		}})
	runner := NewRunner(RunnerOptions{
		Agent:                       testAgent(tool.Set{}),
		Model:                       model,
		Quiet:                       true,
		MaxStreamErrorContinuations: 1,
	})
	runner.streamErrorBackoff = func(int) time.Duration { return 0 }

	result, err := runner.Run(context.Background(), "complete the task")
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("error = %v, want connection reset", err)
	}
	if result.Status != RunFailed {
		t.Fatalf("status = %s, want %s", result.Status, RunFailed)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestRunner_SuccessResetsStreamErrorContinuationLimit(t *testing.T) {
	attempts := 0
	echoTool := tool.New("echo").
		Description("echo").
		Execute(func(context.Context, json.RawMessage, tool.CallOptions) (tool.Result, error) {
			return tool.Result{Output: "ok"}, nil
		}).
		Build()
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Stream: func(ctx context.Context, _ *stream.CallOptions) (<-chan stream.Event, error) {
			attempts++
			switch attempts {
			case 1, 3:
				return testEventStream(ctx, []stream.Event{
					{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "partial"}},
					{Type: stream.EventError, Data: stream.ErrorEvent{Error: goaierrors.NewAPICallError(goaierrors.APICallErrorOptions{
						Message: "connection reset", IsRetryable: true, IsRetryableSet: true,
					})}},
				}), nil
			case 2:
				return testEventStream(ctx, testutil.MockToolCallResponse(
					"echo-1", "echo", map[string]string{"text": "ok"}, testutil.MockUsage(1, 1),
				)), nil
			default:
				return testEventStream(ctx, testutil.MockTextResponse("finished", testutil.MockUsage(1, 1))), nil
			}
		}})
	runner := NewRunner(RunnerOptions{
		Agent:                       testAgent(tool.Set{"echo": echoTool}),
		Model:                       model,
		Quiet:                       true,
		MaxStreamErrorContinuations: 1,
	})
	runner.streamErrorBackoff = func(int) time.Duration { return 0 }

	result, err := runner.Run(context.Background(), "complete the task")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != RunCompleted {
		t.Fatalf("status = %s, want %s", result.Status, RunCompleted)
	}
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4", attempts)
	}
	if runner.streamErrorContinuations != 0 {
		t.Fatalf("stream error continuations = %d, want 0", runner.streamErrorContinuations)
	}
}

func TestNewRunner_StreamErrorContinuationsRejectSessionStore(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewRunner did not panic")
		}
	}()
	NewRunner(RunnerOptions{
		Agent:                       testAgent(tool.Set{}),
		SessionStore:                &testStore{},
		MaxStreamErrorContinuations: 1,
	})
}

func TestRunner_PreservesReasoningContent(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{
			{Type: stream.EventReasoningStart, Data: stream.ReasoningStartEvent{ID: "reasoning-0"}},
			{Type: stream.EventReasoningDelta, Data: stream.ReasoningDeltaEvent{ID: "reasoning-0", Text: "considering"}},
			{Type: stream.EventReasoningEnd, Data: stream.ReasoningEndEvent{ID: "reasoning-0"}},
			{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "answer"}},
			{Type: stream.EventFinish, Data: stream.FinishEvent{FinishReason: stream.FinishReasonStop, Usage: testutil.MockUsage(1, 2)}},
		}}})
	runner := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, Quiet: true})
	result, err := runner.Run(context.Background(), "hi")
	if err != nil {
		t.Fatal(err)
	}
	last := result.Messages[len(result.Messages)-1]
	var reasoning string
	for _, part := range last.Content.Parts {
		if rp, ok := part.(goai.ReasoningPart); ok {
			reasoning += rp.Text
		}
	}
	if reasoning != "considering" {
		t.Fatalf("reasoning = %q, want considering", reasoning)
	}
}

func TestRunner_PreservesReasoningWithEmptyID(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{
			{Type: stream.EventReasoningDelta, Data: stream.ReasoningDeltaEvent{Text: "considering"}},
			{Type: stream.EventReasoningEnd, Data: stream.ReasoningEndEvent{}},
			{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "answer"}},
			{Type: stream.EventFinish, Data: stream.FinishEvent{FinishReason: stream.FinishReasonStop, Usage: testutil.MockUsage(1, 2)}},
		}}})
	runner := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, Quiet: true})
	result, err := runner.Run(context.Background(), "hi")
	if err != nil {
		t.Fatal(err)
	}
	last := result.Messages[len(result.Messages)-1]
	var reasoning string
	for _, part := range last.Content.Parts {
		if reasoningPart, ok := part.(goai.ReasoningPart); ok {
			reasoning += reasoningPart.Text
		}
	}
	if reasoning != "considering" {
		t.Fatalf("reasoning = %q, want considering", reasoning)
	}
}

func TestRunner_PreservesDistinctReasoningBlocksWithEmptyIDs(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: []stream.Event{
			{Type: stream.EventReasoningStart, Data: stream.ReasoningStartEvent{ProviderMetadata: map[string]any{"phase": "first"}}},
			{Type: stream.EventReasoningDelta, Data: stream.ReasoningDeltaEvent{Text: "one"}},
			{Type: stream.EventReasoningEnd, Data: stream.ReasoningEndEvent{}},
			{Type: stream.EventReasoningStart, Data: stream.ReasoningStartEvent{ProviderMetadata: map[string]any{"phase": "second"}}},
			{Type: stream.EventReasoningDelta, Data: stream.ReasoningDeltaEvent{Text: "two"}},
			{Type: stream.EventReasoningEnd, Data: stream.ReasoningEndEvent{}},
			{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "answer"}},
			{Type: stream.EventFinish, Data: stream.FinishEvent{FinishReason: stream.FinishReasonStop, Usage: testutil.MockUsage(1, 2)}},
		}}})
	runner := NewRunner(RunnerOptions{Agent: testAgent(tool.Set{}), Model: model, Quiet: true})
	result, err := runner.Run(context.Background(), "hi")
	if err != nil {
		t.Fatal(err)
	}
	last := result.Messages[len(result.Messages)-1]
	var reasoning []goai.ReasoningPart
	for _, part := range last.Content.Parts {
		if reasoningPart, ok := part.(goai.ReasoningPart); ok {
			reasoning = append(reasoning, reasoningPart)
		}
	}
	if len(reasoning) != 2 || reasoning[0].Text != "one" || reasoning[1].Text != "two" {
		t.Fatalf("reasoning blocks = %#v", reasoning)
	}
	if reasoning[0].ProviderOptions["phase"] != "first" || reasoning[1].ProviderOptions["phase"] != "second" {
		t.Fatalf("reasoning metadata = %#v", reasoning)
	}
}

func TestRunner_RunWithInitialMessages_ThenContinue(t *testing.T) {
	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Responses: []testutil.MockResponse{
			{Events: testutil.MockTextResponse("response 1", testutil.MockUsage(10, 5))},
			{Events: testutil.MockTextResponse("response 2", testutil.MockUsage(15, 8))},
		}})

	// initialMessages should not include system prompt — runner always prepends its own
	initialMessages := []goai.Message{
		goai.NewUserMessage("what is 2+2?"),
		goai.NewAssistantMessage("4"),
	}

	runner := NewRunner(RunnerOptions{
		Agent:           testAgent(tool.Set{}),
		Model:           mockModel,
		InitialMessages: initialMessages,
		Quiet:           true,
	})

	result1, err := runner.Run(context.Background(), "and 3+3?")
	if err != nil {
		t.Fatal(err)
	}

	if result1.Status != RunCompleted {
		t.Errorf("expected RunCompleted, got %s", result1.Status)
	}

	// Messages: system(prepended) + initial(2) + user("and 3+3?") + assistant("response 1") = 5
	if len(result1.Messages) != 5 {
		t.Fatalf("expected 5 messages after Run, got %d", len(result1.Messages))
	}
	if result1.Messages[0].Role != "system" {
		t.Errorf("msg[0] should be system, got %s", result1.Messages[0].Role)
	}
	if result1.Messages[3].Role != "user" {
		t.Errorf("msg[3] should be user, got %s", result1.Messages[3].Role)
	}
	if result1.Messages[3].Content.Text != "and 3+3?" {
		t.Errorf("msg[3] content = %q", result1.Messages[3].Content.Text)
	}
	if result1.Messages[4].Content.Text != "response 1" {
		t.Errorf("msg[4] content = %q", result1.Messages[4].Content.Text)
	}

	// Continue the conversation
	result2, err := runner.Continue(context.Background(), "and 4+4?")
	if err != nil {
		t.Fatal(err)
	}

	if result2.Status != RunCompleted {
		t.Errorf("expected RunCompleted, got %s", result2.Status)
	}

	// Messages: system + initial(2) + user + assistant + user("and 4+4?") + assistant("response 2") = 7
	if len(result2.Messages) != 7 {
		t.Fatalf("expected 7 messages after Continue, got %d", len(result2.Messages))
	}
	if result2.Messages[5].Role != "user" {
		t.Errorf("msg[5] should be user, got %s", result2.Messages[5].Role)
	}
	if result2.Messages[5].Content.Text != "and 4+4?" {
		t.Errorf("msg[5] content = %q", result2.Messages[5].Content.Text)
	}
	if result2.Messages[6].Content.Text != "response 2" {
		t.Errorf("msg[6] content = %q", result2.Messages[6].Content.Text)
	}
}

// TestRunUntilExit_AccumulatesUsageAcrossNudges guards against the ledger
// undercount: when the model stops without calling exit, RunUntilExit nudges
// (a fresh Continue), and the returned result must reflect the WHOLE
// interaction's usage — not just the final nudge segment.
func TestRunUntilExit_AccumulatesUsageAcrossNudges(t *testing.T) {
	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Responses: []testutil.MockResponse{
			// First run: model produces text but doesn't call exit → nudge.
			{Events: testutil.MockTextResponse("draft done", testutil.MockUsage(10, 5))},
			// Nudge: model calls exit.
			{Events: testutil.MockToolCallResponse("call_exit", "exit",
				map[string]string{"status": "success", "message": "done"}, testutil.MockUsage(7, 3))},
		}})

	exitState := &tools.ExitState{}
	runner := NewRunner(RunnerOptions{
		Agent:     testAgent(tool.Set{}),
		Model:     mockModel,
		Quiet:     true,
		ExitState: exitState,
	})
	runner.PermissionManager().SetRules([]bus.PermissionRule{{Permission: "*", Pattern: "*", Action: "allow"}})

	out, err := runner.RunUntilExit(context.Background(), "build it", RunUntilExitOptions{MaxNudges: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !exitState.Called() {
		t.Fatal("exit should have been called after the nudge")
	}
	if out.Nudges != 1 {
		t.Fatalf("Nudges = %d, want 1 (a nudge must have happened to exercise the bug)", out.Nudges)
	}

	in, outTok := out.RunResult.Usage.InputTokens.Total, out.RunResult.Usage.OutputTokens.Total
	if in == nil || outTok == nil {
		t.Fatalf("usage totals missing: %+v", out.RunResult.Usage)
	}
	// 10+7 input, 5+3 output across the run and the nudge. The pre-fix bug
	// reported only the nudge segment (7 in / 3 out).
	if *in != 17 || *outTok != 8 {
		t.Errorf("aggregated usage = in:%d out:%d, want in:17 out:8", *in, *outTok)
	}
}

func TestRunner_RunWithInitialMessages_EmptyPrompt(t *testing.T) {
	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("resumed!", testutil.MockUsage(10, 5))}})

	// initialMessages should not include system prompt — runner always prepends its own
	initialMessages := []goai.Message{
		goai.NewUserMessage("do something"),
		goai.NewAssistantMessage("ok let me help"),
	}

	runner := NewRunner(RunnerOptions{
		Agent:           testAgent(tool.Set{}),
		Model:           mockModel,
		InitialMessages: initialMessages,
		Quiet:           true,
	})

	// Run with empty prompt (resume from checkpoint)
	result, err := runner.Run(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}

	// Should NOT have an extra empty user message
	// Messages: system(prepended) + initial(2) + assistant("resumed!") = 4
	if len(result.Messages) != 4 {
		t.Fatalf("expected 4 messages (no empty user msg appended), got %d", len(result.Messages))
	}
}

func TestRunner_SuspensionOnPermissionNeeded(t *testing.T) {
	permTool := tool.New("perm_tool").
		Description("Tool that asks permission").
		Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
			pmFromCtx := bus.PermissionManagerFromContext(ctx)
			err := pmFromCtx.Ask(ctx, bus.PermissionRequest{
				SessionID:  "test-session",
				Permission: "dangerous",
				Patterns:   []string{"*"},
				ToolCallID: opts.ToolCallID,
			})
			if err != nil {
				return tool.Result{}, err
			}
			return tool.Result{Output: "done"}, nil
		}).Build()

	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("call_1", "perm_tool", map[string]string{}, testutil.MockUsage(10, 5))}})

	runner := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{"perm_tool": permTool}),
		Model: mockModel,
		Quiet: true,
	})

	result, err := runner.Run(context.Background(), "do something dangerous")
	if err != nil {
		t.Fatalf("suspension should not return error, got: %v", err)
	}

	if result.Status != RunSuspended {
		t.Errorf("expected RunSuspended, got %s", result.Status)
	}
	if result.SuspensionContext == nil {
		t.Fatal("SuspensionContext should be non-nil")
	}
	if result.SuspensionContext.Reason != "permission" {
		t.Errorf("expected reason 'permission', got %q", result.SuspensionContext.Reason)
	}
	if result.SuspensionContext.ToolCallID != "call_1" {
		t.Errorf("expected current tool call ID 'call_1', got %q", result.SuspensionContext.ToolCallID)
	}
	if len(result.SuspensionContext.PendingToolCalls) != 1 {
		t.Errorf("expected 1 pending tool call, got %d", len(result.SuspensionContext.PendingToolCalls))
	}
	if len(result.Messages) == 0 {
		t.Error("Messages should be populated on suspension")
	}
	if len(result.Steps) != 1 || result.Usage.OutputTokens.Total == nil || *result.Usage.OutputTokens.Total != 5 {
		t.Fatalf("suspended usage = %#v across %d steps, want 5 output tokens", result.Usage.OutputTokens.Total, len(result.Steps))
	}
}

// TestRunner_CancelMidTool_PersistsInterruptedStep verifies that cancelling a
// run while a tool is executing still persists the in-flight step — the
// assistant's tool-call plus a paired tool-result — so the next turn's model
// sees both the call it issued and that the user interrupted it, rather than
// the whole step vanishing from history.
func TestRunner_CancelMidTool_PersistsInterruptedStep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	// Stand in for the user hitting cancel mid-tool: the tool cancels the run
	// from under itself, then blocks on the cancellation like a real
	// long-running call would.
	slowTool := tool.New("slow").
		Description("Blocks until the run is cancelled").
		Execute(func(toolCtx context.Context, _ json.RawMessage, _ tool.CallOptions) (tool.Result, error) {
			cancel()
			<-toolCtx.Done()
			return tool.Result{}, toolCtx.Err()
		}).Build()

	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("call_1", "slow", map[string]string{}, testutil.MockUsage(10, 5))}})

	store := &testStore{}
	runner := NewRunner(RunnerOptions{
		Agent:        testAgent(tool.Set{"slow": slowTool}),
		Model:        mockModel,
		SessionStore: store,
		Quiet:        true,
	})

	result, _ := runner.Run(ctx, "run the slow tool")

	if result.Status != RunCancelled {
		t.Fatalf("status = %s, want %s", result.Status, RunCancelled)
	}
	if len(result.Steps) != 1 || result.Usage.OutputTokens.Total == nil || *result.Usage.OutputTokens.Total != 5 {
		t.Fatalf("cancelled usage = %#v across %d steps, want 5 output tokens", result.Usage.OutputTokens.Total, len(result.Steps))
	}

	// The interrupted step must be durably recorded: the assistant tool-call
	// and a paired tool-result for the same call id.
	var sawCall, sawResult bool
	for _, m := range store.messages {
		for _, p := range m.Parts {
			if p.Type != "tool" || p.Tool == nil || p.Tool.CallID != "call_1" {
				continue
			}
			switch m.Role {
			case "assistant":
				sawCall = true
			case "tool":
				sawResult = true
			}
		}
	}
	if !sawCall {
		t.Error("store missing the assistant tool-call for the interrupted step")
	}
	if !sawResult {
		t.Error("store missing a paired tool-result for the cancelled call")
	}
}

func TestRunner_CompletedStep_PairsOrphanToolCall(t *testing.T) {
	// A tool with no execute function is a NoExecute: goai skips it and emits
	// no result event, so the completed step would otherwise persist an
	// assistant tool-call with no answering tool message — an orphan that 400s
	// the next turn on OpenAI-compatible providers. appendMessages must
	// synthesize a result so the persisted step is a valid assistant→tool pair.
	noExec := tool.New("noexec").Description("a tool with no execute function").Build()
	if noExec.Execute != nil {
		t.Fatal("test precondition: noexec tool must have a nil Execute")
	}

	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Responses: []testutil.MockResponse{
			{Events: testutil.MockToolCallResponse("call_1", "noexec", map[string]string{}, testutil.MockUsage(10, 5))},
			{Events: testutil.MockTextResponse("all done", testutil.MockUsage(5, 3))},
		}})

	store := &testStore{}
	runner := NewRunner(RunnerOptions{
		Agent:        testAgent(tool.Set{"noexec": noExec}),
		Model:        mockModel,
		SessionStore: store,
		Quiet:        true,
	})

	result, err := runner.Run(context.Background(), "call the noexec tool")
	if err != nil {
		t.Fatalf("run error: %v", err)
	}
	if result.Status != RunCompleted {
		t.Fatalf("status = %s, want %s", result.Status, RunCompleted)
	}

	var sawCall, sawResult bool
	for _, m := range store.messages {
		for _, p := range m.Parts {
			if p.Type != "tool" || p.Tool == nil || p.Tool.CallID != "call_1" {
				continue
			}
			switch m.Role {
			case "assistant":
				sawCall = true
			case "tool":
				sawResult = true
			}
		}
	}
	if !sawCall {
		t.Error("store missing the assistant tool-call for the orphaned call")
	}
	if !sawResult {
		t.Error("store missing the synthesized tool-result pairing the orphaned call")
	}
}

func TestRunner_CheckpointResumeRoundTrip(t *testing.T) {
	permTool := tool.New("perm_tool").
		Description("Tool that asks permission").
		Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
			pmFromCtx := bus.PermissionManagerFromContext(ctx)
			err := pmFromCtx.Ask(ctx, bus.PermissionRequest{
				SessionID:  "test-session",
				Permission: "dangerous",
				Patterns:   []string{"*"},
				ToolCallID: opts.ToolCallID,
			})
			if err != nil {
				return tool.Result{}, err
			}
			return tool.Result{Output: "done"}, nil
		}).Build()

	mockModel1 := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("call_1", "perm_tool", map[string]string{}, testutil.MockUsage(10, 5))}})

	runner1 := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{"perm_tool": permTool}),
		Model: mockModel1,
		Quiet: true,
	})

	result1, err := runner1.Run(context.Background(), "do something dangerous")
	if err != nil {
		t.Fatalf("suspension should not return error: %v", err)
	}
	if result1.Status != RunSuspended {
		t.Fatalf("expected RunSuspended, got %s", result1.Status)
	}

	// Serialize the checkpoint to JSON (simulating DB persist)
	checkpointJSON, err := json.Marshal(result1)
	if err != nil {
		t.Fatalf("failed to serialize RunResult: %v", err)
	}

	// Deserialize (simulating DB load)
	var checkpoint RunResult
	if err := json.Unmarshal(checkpointJSON, &checkpoint); err != nil {
		t.Fatalf("failed to deserialize RunResult: %v", err)
	}

	if checkpoint.Status != RunSuspended {
		t.Errorf("deserialized status = %s, want suspended", checkpoint.Status)
	}
	if checkpoint.SuspensionContext == nil || checkpoint.SuspensionContext.Reason != "permission" {
		t.Error("deserialized SuspensionContext mismatch")
	}
	if len(checkpoint.Messages) == 0 {
		t.Fatal("deserialized Messages should be populated")
	}

	// Resume with a new runner using the checkpointed messages
	mockModel2 := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("resumed and done!", testutil.MockUsage(15, 10))}})

	runner2 := NewRunner(RunnerOptions{
		Agent:           testAgent(tool.Set{}),
		Model:           mockModel2,
		InitialMessages: checkpoint.Messages,
		Quiet:           true,
	})

	result2, err := runner2.Run(context.Background(), "")
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	if result2.Status != RunCompleted {
		t.Errorf("expected RunCompleted after resume, got %s", result2.Status)
	}
	if result2.TotalText != "resumed and done!" {
		t.Errorf("expected 'resumed and done!', got %q", result2.TotalText)
	}

	if len(result2.Messages) <= len(checkpoint.Messages) {
		t.Errorf("resumed messages (%d) should be longer than checkpoint (%d)",
			len(result2.Messages), len(checkpoint.Messages))
	}
}

func TestRunner_AllowAllRules_NoSuspension(t *testing.T) {
	permTool := tool.New("perm_tool").
		Description("Tool that asks permission").
		Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
			pmFromCtx := bus.PermissionManagerFromContext(ctx)
			err := pmFromCtx.Ask(ctx, bus.PermissionRequest{
				SessionID:  "test-session",
				Permission: "dangerous",
				Patterns:   []string{"*"},
			})
			if err != nil {
				return tool.Result{}, err
			}
			return tool.Result{Output: "done"}, nil
		}).Build()

	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Responses: []testutil.MockResponse{
			{Events: testutil.MockToolCallResponse("call_1", "perm_tool", map[string]string{}, testutil.MockUsage(10, 5))},
			{Events: testutil.MockTextResponse("completed!", testutil.MockUsage(5, 3))},
		}})

	runner := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{"perm_tool": permTool}),
		Model: mockModel,
		Quiet: true,
	})
	runner.PermissionManager().SetRules([]bus.PermissionRule{
		{Permission: "*", Pattern: "*", Action: "allow"},
	})

	result, err := runner.Run(context.Background(), "do something dangerous")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != RunCompleted {
		t.Errorf("expected RunCompleted, got %s", result.Status)
	}
	if result.SuspensionContext != nil {
		t.Error("SuspensionContext should be nil when completed")
	}
}

func TestRunner_StreamEventsOnBus(t *testing.T) {
	echoTool := tool.New("echo").
		Description("Echo tool").
		Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
			return tool.Result{Output: "echoed"}, nil
		}).Build()

	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Responses: []testutil.MockResponse{
			{Events: testutil.MockToolCallResponse("call_1", "echo", map[string]string{}, testutil.MockUsage(10, 5))},
			{Events: testutil.MockTextResponse("done!", testutil.MockUsage(5, 3))},
		}})

	runner := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{"echo": echoTool}),
		Model: mockModel,
		Quiet: true,
	})
	runner.PermissionManager().SetRules([]bus.PermissionRule{
		{Permission: "*", Pattern: "*", Action: "allow"},
	})

	var textDeltas, toolCalls, toolResults, stepCompletes int
	runner.Bus().Subscribe(bus.StreamTextDelta, func(e bus.Event) { textDeltas++ })
	runner.Bus().Subscribe(bus.StreamToolCall, func(e bus.Event) { toolCalls++ })
	runner.Bus().Subscribe(bus.StreamToolResult, func(e bus.Event) { toolResults++ })
	runner.Bus().Subscribe(bus.StreamStepComplete, func(e bus.Event) { stepCompletes++ })

	result, err := runner.Run(context.Background(), "echo something")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != RunCompleted {
		t.Fatalf("expected RunCompleted, got %s", result.Status)
	}

	if toolCalls < 1 {
		t.Errorf("expected at least 1 StreamToolCall event, got %d", toolCalls)
	}
	if toolResults < 1 {
		t.Errorf("expected at least 1 StreamToolResult event, got %d", toolResults)
	}
	if textDeltas < 1 {
		t.Errorf("expected at least 1 StreamTextDelta event, got %d", textDeltas)
	}
	if stepCompletes < 2 {
		t.Errorf("expected at least 2 StreamStepComplete events, got %d", stepCompletes)
	}
}

func TestRunResult_JSONRoundTrip(t *testing.T) {
	result := &RunResult{
		AgentName: "build",
		TotalText: "I'll help you",
		Status:    RunCompleted,
		Messages: []goai.Message{
			goai.NewSystemMessage("you are helpful"),
			goai.NewUserMessage("hello"),
			goai.NewAssistantMessage("I'll help you"),
		},
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}

	var got RunResult
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}

	if got.AgentName != "build" {
		t.Errorf("agentName = %q", got.AgentName)
	}
	if got.Status != RunCompleted {
		t.Errorf("status = %s", got.Status)
	}
	if len(got.Messages) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(got.Messages))
	}
	if got.Messages[2].Content.Text != "I'll help you" {
		t.Errorf("messages[2] = %q", got.Messages[2].Content.Text)
	}
}

func TestRunResult_SuspendedJSON(t *testing.T) {
	result := &RunResult{
		AgentName: "build",
		Status:    RunSuspended,
		Messages: []goai.Message{
			goai.NewSystemMessage("sys"),
			goai.NewUserMessage("do something"),
		},
		SuspensionContext: &SuspensionContext{
			Reason: "permission",
		},
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}

	var got RunResult
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}

	if got.Status != RunSuspended {
		t.Errorf("status = %s", got.Status)
	}
	if got.SuspensionContext == nil {
		t.Fatal("SuspensionContext should be non-nil")
	}
	if got.SuspensionContext.Reason != "permission" {
		t.Errorf("reason = %q", got.SuspensionContext.Reason)
	}
}

func TestRunner_InterruptResumeEquivalence(t *testing.T) {
	allowAll := []bus.PermissionRule{{Permission: "*", Pattern: "*", Action: "allow"}}

	t.Run("permission", func(t *testing.T) {
		greetTool := tool.New("greet").
			Description("Greets someone").
			Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
				pm := bus.PermissionManagerFromContext(ctx)
				if err := pm.Ask(ctx, bus.PermissionRequest{
					Permission: "greet",
					Patterns:   []string{"*"},
					ToolCallID: opts.ToolCallID,
				}); err != nil {
					return tool.Result{}, err
				}
				return tool.Result{Output: "Hello, world!"}, nil
			}).Build()
		toolSet := tool.Set{"greet": greetTool}

		// === Path A: auto-approve, uninterrupted ===
		mockA := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Responses: []testutil.MockResponse{
				{Events: testutil.MockToolCallResponse("call_1", "greet", map[string]string{}, testutil.MockUsage(10, 5))},
				{Events: testutil.MockTextResponse("Greeting done!", testutil.MockUsage(15, 8))},
			}})
		runnerA := NewRunner(RunnerOptions{Agent: testAgent(toolSet), Model: mockA, Quiet: true})
		runnerA.PermissionManager().SetRules(allowAll)

		resultA, err := runnerA.Run(context.Background(), "greet the world")
		if err != nil {
			t.Fatalf("Path A: unexpected error: %v", err)
		}
		if resultA.Status != RunCompleted {
			t.Fatalf("Path A: expected RunCompleted, got %s", resultA.Status)
		}

		// === Path B: interrupt → serialize → resume ===

		// Phase 1: Run with no rules → suspension
		mock2a := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("call_1", "greet", map[string]string{}, testutil.MockUsage(10, 5))}})
		runner2a := NewRunner(RunnerOptions{Agent: testAgent(toolSet), Model: mock2a, Quiet: true})

		result2a, err := runner2a.Run(context.Background(), "greet the world")
		if err != nil {
			t.Fatalf("Path B phase 1: unexpected error: %v", err)
		}
		if result2a.Status != RunSuspended {
			t.Fatalf("Path B phase 1: expected RunSuspended, got %s", result2a.Status)
		}
		if result2a.SuspensionContext == nil || result2a.SuspensionContext.Reason != "permission" {
			t.Fatal("Path B phase 1: expected permission suspension")
		}
		if len(result2a.SuspensionContext.PendingToolCalls) != 1 {
			t.Fatalf("Path B phase 1: expected 1 pending tool call, got %d", len(result2a.SuspensionContext.PendingToolCalls))
		}

		// Phase 2: Serialize → deserialize
		data, err := json.Marshal(result2a)
		if err != nil {
			t.Fatalf("Path B phase 2: marshal error: %v", err)
		}
		var checkpoint RunResult
		if err := json.Unmarshal(data, &checkpoint); err != nil {
			t.Fatalf("Path B phase 2: unmarshal error: %v", err)
		}

		// Phase 3: Resume with allow-all rules
		mock2b := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Responses: []testutil.MockResponse{
				{Events: testutil.MockToolCallResponse("call_1", "greet", map[string]string{}, testutil.MockUsage(10, 5))},
				{Events: testutil.MockTextResponse("Greeting done!", testutil.MockUsage(15, 8))},
			}})
		runner2b := NewRunner(RunnerOptions{
			Agent:           testAgent(toolSet),
			Model:           mock2b,
			InitialMessages: checkpoint.Messages,
			Quiet:           true,
		})
		runner2b.PermissionManager().SetRules(allowAll)

		resultB, err := runner2b.Run(context.Background(), "")
		if err != nil {
			t.Fatalf("Path B phase 3: unexpected error: %v", err)
		}
		if resultB.Status != RunCompleted {
			t.Fatalf("Path B phase 3: expected RunCompleted, got %s", resultB.Status)
		}

		// === Compare ===
		if resultA.TotalText != resultB.TotalText {
			t.Errorf("TotalText mismatch: Path A=%q, Path B=%q", resultA.TotalText, resultB.TotalText)
		}
		if resultA.TotalText != "Greeting done!" {
			t.Errorf("expected TotalText 'Greeting done!', got %q", resultA.TotalText)
		}

		foundToolResultA := false
		for _, step := range resultA.Steps {
			for _, tr := range step.ToolResults {
				if tr.ToolName == "greet" && message.ToolOutputText(tr.Output) == "Hello, world!" {
					foundToolResultA = true
				}
			}
		}
		foundToolResultB := false
		for _, step := range resultB.Steps {
			for _, tr := range step.ToolResults {
				if tr.ToolName == "greet" && message.ToolOutputText(tr.Output) == "Hello, world!" {
					foundToolResultB = true
				}
			}
		}
		if !foundToolResultA {
			t.Error("Path A: missing tool result 'Hello, world!' from greet")
		}
		if !foundToolResultB {
			t.Error("Path B: missing tool result 'Hello, world!' from greet")
		}

		if len(resultB.Messages) <= len(checkpoint.Messages) {
			t.Errorf("resumed messages (%d) should be longer than checkpoint (%d)",
				len(resultB.Messages), len(checkpoint.Messages))
		}
	})

	t.Run("question", func(t *testing.T) {
		askTool := tool.New("ask_color").
			Description("Asks favorite color").
			Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
				qm := bus.QuestionManagerFromContext(ctx)
				answers, err := qm.Ask(ctx, bus.AskInput{
					SessionID: "test",
					Questions: []bus.QuestionInfo{
						{Question: "Favorite color?", Header: "Color", Options: []bus.QuestionOption{
							{Label: "Red"}, {Label: "Blue"}, {Label: "Green"},
						}},
					},
					Tool: &bus.ToolContext{CallID: opts.ToolCallID},
				})
				if err != nil {
					return tool.Result{}, err
				}
				answer := "unknown"
				if len(answers) > 0 && len(answers[0]) > 0 {
					answer = answers[0][0]
				}
				return tool.Result{Output: "Color: " + answer}, nil
			}).Build()
		toolSet := tool.Set{"ask_color": askTool}

		// === Path A: pre-loaded answer, uninterrupted ===
		mockA := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Responses: []testutil.MockResponse{
				{Events: testutil.MockToolCallResponse("call_1", "ask_color", map[string]string{}, testutil.MockUsage(10, 5))},
				{Events: testutil.MockTextResponse("Your color is noted!", testutil.MockUsage(15, 8))},
			}})
		runnerA := NewRunner(RunnerOptions{Agent: testAgent(toolSet), Model: mockA, Quiet: true})
		runnerA.PermissionManager().SetRules(allowAll)
		runnerA.QuestionManager().PushAnswers([][]string{{"Blue"}})

		resultA, err := runnerA.Run(context.Background(), "ask about colors")
		if err != nil {
			t.Fatalf("Path A: unexpected error: %v", err)
		}
		if resultA.Status != RunCompleted {
			t.Fatalf("Path A: expected RunCompleted, got %s", resultA.Status)
		}

		// === Path B: no answer → suspension → resume with answer ===

		mock2a := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("call_1", "ask_color", map[string]string{}, testutil.MockUsage(10, 5))}})
		runner2a := NewRunner(RunnerOptions{Agent: testAgent(toolSet), Model: mock2a, Quiet: true})
		runner2a.PermissionManager().SetRules(allowAll)

		result2a, err := runner2a.Run(context.Background(), "ask about colors")
		if err != nil {
			t.Fatalf("Path B phase 1: unexpected error: %v", err)
		}
		if result2a.Status != RunSuspended {
			t.Fatalf("Path B phase 1: expected RunSuspended, got %s", result2a.Status)
		}
		if result2a.SuspensionContext == nil || result2a.SuspensionContext.Reason != "question" {
			t.Fatal("Path B phase 1: expected question suspension")
		}
		if result2a.SuspensionContext.ToolCallID != "call_1" {
			t.Errorf("Path B phase 1: tool call ID = %q, want call_1", result2a.SuspensionContext.ToolCallID)
		}

		data, err := json.Marshal(result2a)
		if err != nil {
			t.Fatalf("Path B phase 2: marshal error: %v", err)
		}
		var checkpoint RunResult
		if err := json.Unmarshal(data, &checkpoint); err != nil {
			t.Fatalf("Path B phase 2: unmarshal error: %v", err)
		}

		mock2b := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Responses: []testutil.MockResponse{
				{Events: testutil.MockToolCallResponse("call_1", "ask_color", map[string]string{}, testutil.MockUsage(10, 5))},
				{Events: testutil.MockTextResponse("Your color is noted!", testutil.MockUsage(15, 8))},
			}})
		runner2b := NewRunner(RunnerOptions{
			Agent:           testAgent(toolSet),
			Model:           mock2b,
			InitialMessages: checkpoint.Messages,
			Quiet:           true,
		})
		runner2b.PermissionManager().SetRules(allowAll)
		runner2b.QuestionManager().PushAnswers([][]string{{"Blue"}})

		resultB, err := runner2b.Run(context.Background(), "")
		if err != nil {
			t.Fatalf("Path B phase 3: unexpected error: %v", err)
		}
		if resultB.Status != RunCompleted {
			t.Fatalf("Path B phase 3: expected RunCompleted, got %s", resultB.Status)
		}

		// === Compare ===
		if resultA.TotalText != resultB.TotalText {
			t.Errorf("TotalText mismatch: Path A=%q, Path B=%q", resultA.TotalText, resultB.TotalText)
		}
		if resultA.TotalText != "Your color is noted!" {
			t.Errorf("expected TotalText 'Your color is noted!', got %q", resultA.TotalText)
		}

		foundA := false
		for _, step := range resultA.Steps {
			for _, tr := range step.ToolResults {
				if tr.ToolName == "ask_color" && message.ToolOutputText(tr.Output) == "Color: Blue" {
					foundA = true
				}
			}
		}
		foundB := false
		for _, step := range resultB.Steps {
			for _, tr := range step.ToolResults {
				if tr.ToolName == "ask_color" && message.ToolOutputText(tr.Output) == "Color: Blue" {
					foundB = true
				}
			}
		}
		if !foundA {
			t.Error("Path A: missing tool result 'Color: Blue'")
		}
		if !foundB {
			t.Error("Path B: missing tool result 'Color: Blue'")
		}
	})

	t.Run("partial_tools", func(t *testing.T) {
		safeEcho := tool.New("safe_echo").
			Description("Echo without permission").
			Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
				return tool.Result{Output: "echoed!"}, nil
			}).Build()

		permGreet := tool.New("perm_greet").
			Description("Greet with permission").
			Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
				pm := bus.PermissionManagerFromContext(ctx)
				if err := pm.Ask(ctx, bus.PermissionRequest{
					Permission: "greet",
					Patterns:   []string{"*"},
					ToolCallID: opts.ToolCallID,
				}); err != nil {
					return tool.Result{}, err
				}
				return tool.Result{Output: "Hello!"}, nil
			}).Build()
		toolSet := tool.Set{"safe_echo": safeEcho, "perm_greet": permGreet}

		multiToolCall := func() []stream.Event {
			echoInput, _ := json.Marshal(map[string]string{})
			greetInput, _ := json.Marshal(map[string]string{})
			return []stream.Event{
				{Type: stream.EventToolCall, Data: stream.ToolCallEvent{
					ToolCallID: "call_echo", ToolName: "safe_echo", Input: echoInput,
				}},
				{Type: stream.EventToolCall, Data: stream.ToolCallEvent{
					ToolCallID: "call_greet", ToolName: "perm_greet", Input: greetInput,
				}},
				{Type: stream.EventFinish, Data: stream.FinishEvent{
					FinishReason: stream.FinishReasonToolCalls,
					Usage:        testutil.MockUsage(10, 5),
				}},
			}
		}

		// === Path A: auto-approve, both tools succeed ===
		mockA := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Responses: []testutil.MockResponse{
				{Events: multiToolCall()},
				{Events: testutil.MockTextResponse("Both done!", testutil.MockUsage(15, 8))},
			}})
		runnerA := NewRunner(RunnerOptions{Agent: testAgent(toolSet), Model: mockA, Quiet: true})
		runnerA.PermissionManager().SetRules(allowAll)

		resultA, err := runnerA.Run(context.Background(), "echo and greet")
		if err != nil {
			t.Fatalf("Path A: unexpected error: %v", err)
		}
		if resultA.Status != RunCompleted {
			t.Fatalf("Path A: expected RunCompleted, got %s", resultA.Status)
		}

		// === Path B: safe_echo succeeds, perm_greet suspends ===

		mock2a := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Default: &testutil.MockResponse{Events: multiToolCall()}})
		runner2a := NewRunner(RunnerOptions{Agent: testAgent(toolSet), Model: mock2a, Quiet: true})

		result2a, err := runner2a.Run(context.Background(), "echo and greet")
		if err != nil {
			t.Fatalf("Path B phase 1: unexpected error: %v", err)
		}
		if result2a.Status != RunSuspended {
			t.Fatalf("Path B phase 1: expected RunSuspended, got %s", result2a.Status)
		}

		sc := result2a.SuspensionContext
		if sc == nil {
			t.Fatal("Path B phase 1: SuspensionContext should be non-nil")
		}
		if sc.Reason != "permission" {
			t.Errorf("expected reason 'permission', got %q", sc.Reason)
		}
		if len(sc.CompletedResults) != 1 {
			t.Errorf("expected 1 completed result (safe_echo), got %d", len(sc.CompletedResults))
		} else if sc.CompletedResults[0].ToolName != "safe_echo" {
			t.Errorf("expected completed tool 'safe_echo', got %q", sc.CompletedResults[0].ToolName)
		}
		if len(sc.PendingToolCalls) != 1 {
			t.Errorf("expected 1 pending tool call (perm_greet), got %d", len(sc.PendingToolCalls))
		} else if sc.PendingToolCalls[0].Name != "perm_greet" {
			t.Errorf("expected pending tool 'perm_greet', got %q", sc.PendingToolCalls[0].Name)
		}

		data, err := json.Marshal(result2a)
		if err != nil {
			t.Fatalf("Path B phase 2: marshal error: %v", err)
		}
		var checkpoint RunResult
		if err := json.Unmarshal(data, &checkpoint); err != nil {
			t.Fatalf("Path B phase 2: unmarshal error: %v", err)
		}

		mock2b := newMockModel(t, testutil.MockConfig{ID: "fixture",
			Responses: []testutil.MockResponse{
				{Events: testutil.MockToolCallResponse("call_greet_2", "perm_greet", map[string]string{}, testutil.MockUsage(10, 5))},
				{Events: testutil.MockTextResponse("Both done!", testutil.MockUsage(15, 8))},
			}})
		runner2b := NewRunner(RunnerOptions{
			Agent:           testAgent(toolSet),
			Model:           mock2b,
			InitialMessages: checkpoint.Messages,
			Quiet:           true,
		})
		runner2b.PermissionManager().SetRules(allowAll)

		resultB, err := runner2b.Run(context.Background(), "")
		if err != nil {
			t.Fatalf("Path B phase 3: unexpected error: %v", err)
		}
		if resultB.Status != RunCompleted {
			t.Fatalf("Path B phase 3: expected RunCompleted, got %s", resultB.Status)
		}

		// === Compare ===
		if resultA.TotalText != resultB.TotalText {
			t.Errorf("TotalText mismatch: Path A=%q, Path B=%q", resultA.TotalText, resultB.TotalText)
		}
		if resultA.TotalText != "Both done!" {
			t.Errorf("expected TotalText 'Both done!', got %q", resultA.TotalText)
		}
	})
}

func TestNewRunner_ScopedBusIsolation(t *testing.T) {
	a := testAgent(tool.Set{})

	runner1 := NewRunner(RunnerOptions{Agent: a, Quiet: true})
	runner2 := NewRunner(RunnerOptions{Agent: a, Quiet: true})

	if runner1.Bus() == runner2.Bus() {
		t.Error("two runners should have different buses by default")
	}

	if runner1.PermissionManager() == runner2.PermissionManager() {
		t.Error("two runners should have different permission managers")
	}

	var bus1Events, bus2Events int
	runner1.Bus().SubscribeAll(func(e bus.Event) { bus1Events++ })
	runner2.Bus().SubscribeAll(func(e bus.Event) { bus2Events++ })

	runner1.Bus().Publish("test.event", nil)

	if bus1Events != 1 {
		t.Errorf("bus1 should have seen 1 event, got %d", bus1Events)
	}
	if bus2Events != 0 {
		t.Errorf("bus2 should have seen 0 events, got %d", bus2Events)
	}
}

func TestFilterMessageParts(t *testing.T) {
	// Build a rich assistant message with reasoning, text, tool call, and image.
	richMsg := goai.NewAssistantMessageWithParts(
		goai.ReasoningPart{Text: "thinking..."},
		goai.TextPart{Text: "hello"},
		goai.ToolCallPart{ID: "tc1", Name: "bash", Input: json.RawMessage(`{}`)},
		message.FilePart{Data: message.FileDataBytes{Data: "base64data"}, MimeType: "image/png"},
	)

	toolMsg := goai.NewToolResultText("tc1", "bash", "output")

	tests := []struct {
		name           string
		msg            goai.Message
		policy         agent.HistoryPolicy
		wantPartCount  int // -1 means text-only (no parts)
		wantTextOnly   bool
		wantSkipAsTool bool // for tool messages with ExcludeToolCalls
	}{
		{
			name:          "no filtering",
			msg:           richMsg,
			policy:        agent.HistoryPolicy{},
			wantPartCount: 4,
		},
		{
			name:          "exclude reasoning",
			msg:           richMsg,
			policy:        agent.HistoryPolicy{ExcludeReasoning: true},
			wantPartCount: 3,
		},
		{
			name:          "exclude tool calls",
			msg:           richMsg,
			policy:        agent.HistoryPolicy{ExcludeToolCalls: true},
			wantPartCount: 3,
		},
		{
			name:          "exclude files",
			msg:           richMsg,
			policy:        agent.HistoryPolicy{ExcludeFiles: true},
			wantPartCount: 3, // image silently removed
		},
		{
			name:          "exclude reasoning + tools + files leaves only text",
			msg:           richMsg,
			policy:        agent.HistoryPolicy{ExcludeReasoning: true, ExcludeToolCalls: true, ExcludeFiles: true},
			wantPartCount: -1,
			wantTextOnly:  true,
		},
		{
			name:          "text-only message unchanged",
			msg:           goai.NewAssistantMessage("just text"),
			policy:        agent.HistoryPolicy{ExcludeReasoning: true, ExcludeToolCalls: true, ExcludeFiles: true},
			wantPartCount: -1,
			wantTextOnly:  true,
		},
		{
			name:          "tool result message unchanged with no filtering",
			msg:           toolMsg,
			policy:        agent.HistoryPolicy{},
			wantPartCount: 1, // ToolResultPart
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := filterMessageParts(tt.msg, tt.policy)

			if tt.wantTextOnly {
				if result.Content.IsMultiPart() {
					t.Errorf("expected text-only, got %d parts", len(result.Content.Parts))
				}
				return
			}

			if !result.Content.IsMultiPart() {
				t.Fatalf("expected multi-part, got text-only: %q", result.Content.Text)
			}
			if len(result.Content.Parts) != tt.wantPartCount {
				t.Errorf("got %d parts, want %d", len(result.Content.Parts), tt.wantPartCount)
			}
		})
	}
}

// TestRunner_Compact verifies user-triggered Compact:
//  1. Loads history from the store.
//  2. Asks the model to summarize (the one LLM call in this path).
//  3. Persists the compacted state via store.Compact with a non-negative
//     tokensFreed value — proving the shared compactNow helper wired both
//     paths correctly.
func TestRunner_Compact(t *testing.T) {
	store := &testStore{
		messages: []session.Message{
			{Role: "user", Content: "First question about a long topic"},
			{Role: "assistant", Content: "Long detailed answer " + strings.Repeat("a", 500)},
			{Role: "user", Content: "Follow-up question " + strings.Repeat("b", 400)},
			{Role: "assistant", Content: "Another detailed answer " + strings.Repeat("c", 600)},
		},
	}

	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Conversation summary: user asked about topic X.", testutil.MockUsage(800, 40))}})

	eventBus := bus.New()
	var automaticEvents []bus.Event
	eventBus.SubscribeAll(func(event bus.Event) {
		if event.Type == bus.AutomaticCompactionStarted || event.Type == bus.AutomaticCompactionFinished {
			automaticEvents = append(automaticEvents, event)
		}
	})
	runner := NewRunner(RunnerOptions{
		Agent:        testAgent(tool.Set{}),
		Model:        mockModel,
		SessionStore: store,
		Bus:          eventBus,
		Quiet:        true,
	})

	result, err := runner.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	if result.Summary == "" {
		t.Error("expected non-empty summary")
	}
	if !strings.Contains(result.Summary, "Conversation summary") {
		t.Errorf("summary = %q, want it to contain the mocked summary text", result.Summary)
	}
	if result.TokensFreed <= 0 {
		t.Errorf("TokensFreed = %d, want > 0 (history was substantially longer than summary)", result.TokensFreed)
	}
	if store.tokensFreed != result.TokensFreed {
		t.Errorf("store.tokensFreed = %d, want %d (store.Compact should receive same value)", store.tokensFreed, result.TokensFreed)
	}

	// The checkpoint contains the summary followed by the verbatim latest input.
	if len(store.messages) == 0 {
		t.Fatal("store should have messages after Compact")
	}
	foundSummary := false
	for _, m := range store.messages {
		if m.Summary {
			foundSummary = true
		}
	}
	if !foundSummary {
		t.Error("store messages should include the summary message flagged Summary=true")
	}
	if len(automaticEvents) != 0 {
		t.Fatalf("explicit Compact emitted automatic lifecycle events: %+v", automaticEvents)
	}
}

func TestRunner_AutomaticCompactionLifecycle(t *testing.T) {
	tests := []struct {
		name        string
		model       stream.Model
		store       *testStore
		wantErr     bool
		wantErrText string
	}{
		{
			name: "success",
			model: newMockModel(t, testutil.MockConfig{ID: "fixture",
				Default: &testutil.MockResponse{Events: testutil.MockTextResponse("short summary", testutil.MockUsage(100, 10))}}),
			store: &testStore{messages: []session.Message{
				{Role: "user", Content: "question " + strings.Repeat("a", 500)},
				{Role: "assistant", Content: "answer " + strings.Repeat("b", 500)},
				{Role: "user", Content: "latest"},
			}},
		},
		{
			name: "failure",
			model: newMockModel(t, testutil.MockConfig{ID: "fixture",
				Default: &testutil.MockResponse{Events: testutil.MockErrorResponse(errors.New("summary failed"))}}),
			store:       &testStore{messages: []session.Message{{Role: "user", Content: "question"}, {Role: "user", Content: "latest"}}},
			wantErr:     true,
			wantErrText: "summary failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eventBus := bus.New()
			var events []bus.Event
			eventBus.SubscribeAll(func(event bus.Event) {
				if event.Type == bus.AutomaticCompactionStarted || event.Type == bus.AutomaticCompactionFinished {
					events = append(events, event)
				}
			})

			runner := NewRunner(RunnerOptions{
				Agent:        testAgent(tool.Set{}),
				Model:        tt.model,
				SessionStore: tt.store,
				Bus:          eventBus,
				Quiet:        true,
			})
			runner.session = session.NewWithOptions(session.SessionOptions{Bus: eventBus})
			runner.session.Messages = append([]session.Message(nil), tt.store.messages...)
			runner.session.Tokens.Input = session.EstimateMessagesTokens(tt.store.messages)
			runner.messages = append([]goai.Message{goai.NewSystemMessage("system")}, session.MessagesToGoAI(tt.store.messages)...)

			tokensFreed, err := runner.compactAutomatically(context.Background(), "system")
			if (err != nil) != tt.wantErr {
				t.Fatalf("compactAutomatically error = %v, wantErr %v", err, tt.wantErr)
			}
			if len(events) != 2 {
				t.Fatalf("events = %+v, want started then finished", events)
			}
			if events[0].Type != bus.AutomaticCompactionStarted || events[1].Type != bus.AutomaticCompactionFinished {
				t.Fatalf("event order = %q, %q", events[0].Type, events[1].Type)
			}
			finished, ok := events[1].Properties.(bus.AutomaticCompactionFinishedPayload)
			if !ok {
				t.Fatalf("finished payload type = %T", events[1].Properties)
			}
			if finished.TokensFreed != tokensFreed {
				t.Errorf("finished tokensFreed = %d, want %d", finished.TokensFreed, tokensFreed)
			}
			if !strings.Contains(finished.Error, tt.wantErrText) {
				t.Errorf("finished error = %q, want substring %q", finished.Error, tt.wantErrText)
			}
		})
	}
}

// TestRunner_Compact_NoStore verifies Compact rejects when no SessionStore
// is configured — there's nothing to persist to, so the call is incoherent.
func TestRunner_Compact_NoStore(t *testing.T) {
	mockModel := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("unused", testutil.MockUsage(1, 1))}})
	runner := NewRunner(RunnerOptions{
		Agent: testAgent(tool.Set{}),
		Model: mockModel,
		Quiet: true,
	})
	if _, err := runner.Compact(context.Background()); err == nil {
		t.Fatal("expected error when store is nil")
	}
}

func TestRunner_Compact_StoreError(t *testing.T) {
	compactErr := errors.New("compact store failed")
	store := &testStore{
		messages:   []session.Message{{Role: "user", Content: "completed older history to summarize"}, {Role: "user", Content: "request"}},
		compactErr: compactErr,
	}
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("summary", testutil.MockUsage(10, 3))}})
	runner := NewRunner(RunnerOptions{
		Agent:        testAgent(tool.Set{}),
		Model:        model,
		SessionStore: store,
		Quiet:        true,
	})

	result, err := runner.Compact(context.Background())
	if !errors.Is(err, compactErr) {
		t.Fatalf("Compact error = %v, want %v", err, compactErr)
	}
	if result != nil {
		t.Errorf("Compact result = %#v, want nil", result)
	}
	if !reflect.DeepEqual(runner.session.GetMessages(), store.messages) || runner.compactionState != nil || runner.canContinue {
		t.Fatal("failed durable commit replaced accepted runner history or allowed continuation")
	}
}

// TestRunner_SuspensionWithStore verifies that on suspension:
// 1. The store contains the assistant tool-call message (so the caller can append results)
// 2. PendingToolCalls captures the incomplete call
// 3. After appending a tool result to the store, a new runner can resume cleanly.
func TestRunner_SuspensionWithStore(t *testing.T) {
	permTool := tool.New("perm_tool").
		Description("Tool that asks permission").
		Execute(func(ctx context.Context, input json.RawMessage, opts tool.CallOptions) (tool.Result, error) {
			pm := bus.PermissionManagerFromContext(ctx)
			err := pm.Ask(ctx, bus.PermissionRequest{
				Permission: "dangerous",
				Patterns:   []string{"*"},
				ToolCallID: opts.ToolCallID,
			})
			if err != nil {
				return tool.Result{}, err
			}
			return tool.Result{Output: "executed"}, nil
		}).Build()

	store := &testStore{}

	// Step 1: Run with store — should suspend.
	mockModel1 := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockToolCallResponse("call_1", "perm_tool", map[string]string{"arg": "val"}, testutil.MockUsage(10, 5))}})

	runner1 := NewRunner(RunnerOptions{
		Agent:        testAgent(tool.Set{"perm_tool": permTool}),
		Model:        mockModel1,
		SessionStore: store,
		Quiet:        true,
	})

	result1, err := runner1.Run(context.Background(), "do it")
	if err != nil {
		t.Fatalf("suspension should not return error: %v", err)
	}
	if result1.Status != RunSuspended {
		t.Fatalf("expected RunSuspended, got %s", result1.Status)
	}

	// Verify pending tool calls captured.
	if len(result1.SuspensionContext.PendingToolCalls) != 1 {
		t.Fatalf("expected 1 pending tool call, got %d", len(result1.SuspensionContext.PendingToolCalls))
	}
	pending := result1.SuspensionContext.PendingToolCalls[0]
	if pending.ID != "call_1" || pending.Name != "perm_tool" {
		t.Errorf("pending tool call = %+v", pending)
	}

	// Verify store has the assistant tool-call message.
	hasToolCall := false
	for _, msg := range store.messages {
		if msg.Role == "assistant" {
			for _, p := range msg.Parts {
				if p.Type == "tool" && p.Tool != nil && p.Tool.CallID == "call_1" {
					hasToolCall = true
				}
			}
		}
	}
	if !hasToolCall {
		t.Fatal("store should contain assistant tool-call message after suspension")
	}

	// Step 2: Simulate agentsdk — append tool result to store.
	store.Append(context.Background(), []session.Message{{
		Role: "tool",
		Parts: []session.Part{{
			Type: "tool",
			Tool: &session.ToolPart{
				CallID: "call_1",
				Name:   "perm_tool",
				Output: "executed",
				Status: "completed",
			},
		}},
	}})

	// Step 3: Resume with a new runner using the same store.
	mockModel2 := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("all done!", testutil.MockUsage(15, 10))}})

	runner2 := NewRunner(RunnerOptions{
		Agent:        testAgent(tool.Set{"perm_tool": permTool}),
		Model:        mockModel2,
		SessionStore: store,
		Quiet:        true,
	})

	result2, err := runner2.Run(context.Background(), "")
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if result2.Status != RunCompleted {
		t.Errorf("expected RunCompleted, got %s", result2.Status)
	}
	if result2.TotalText != "all done!" {
		t.Errorf("expected 'all done!', got %q", result2.TotalText)
	}
}
