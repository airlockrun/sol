package sol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/airlockrun/goai"
	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/testutil"
	"github.com/airlockrun/goai/tool"
	"github.com/airlockrun/sol/agent"
	"github.com/airlockrun/sol/session"
)

func modelExample(messages []goai.Message, padding int) []goai.Message {
	out := append([]goai.Message(nil), messages[:1]...)
	out = append(out,
		goai.NewUserMessage("model-only example"),
		goai.NewAssistantMessageWithParts(goai.ToolCallPart{ID: "example", Name: "noop", Input: json.RawMessage(`{}`)}),
		goai.NewToolMessage("example", "noop", message.TextOutput{Value: "model-only result" + strings.Repeat("x", padding)}),
	)
	return append(out, messages[1:]...)
}

func TestPrepareModelMessagesOwnsNestedContext(t *testing.T) {
	type handle struct{ Values []int }
	makeHistory := func() []goai.Message {
		m := message.NewUserMessageWithParts(message.FilePart{Data: message.FileDataReference{Reference: map[string]any{"id": []string{"opaque"}}}, ProviderOptions: map[string]any{"file": []int{1}}})
		m.ProviderOptions = map[string]any{
			"number": json.Number("9007199254740993"), "typed": map[string][]int{"values": {1}},
			"raw": json.RawMessage(`{"value":1}`), "handle": &handle{Values: []int{1}},
		}
		return []goai.Message{goai.NewSystemMessage("instructions"), m,
			goai.NewAssistantMessageWithParts(message.ToolCallPart{ID: "real", Name: "noop", Input: json.RawMessage(`{}`)}),
			goai.NewToolMessage("real", "noop", message.ContentOutput{Value: []message.ToolContentItem{{Type: "custom", FileID: map[string]string{"id": "opaque"}, ProviderReference: map[string]string{"key": "value"}}}}),
		}
	}
	history := makeHistory()
	a := testAgent(nil)
	runner := NewRunner(RunnerOptions{Agent: a, Quiet: true, PrepareModelMessages: func(_ context.Context, owned []goai.Message) ([]goai.Message, error) {
		if _, ok := owned[1].ProviderOptions["number"].(json.Number); !ok {
			t.Fatal("numeric representation changed")
		}
		owned[1].ProviderOptions["typed"].(map[string][]int)["values"][0] = 2
		owned[1].ProviderOptions["raw"].(json.RawMessage)[0] = '['
		owned[1].ProviderOptions["handle"].(*handle).Values[0] = 2
		file := owned[1].Content.Parts[0].(message.FilePart)
		file.Data.(message.FileDataReference).Reference["id"].([]string)[0] = "changed"
		file.ProviderOptions["file"].([]int)[0] = 2
		output := owned[3].Content.Parts[0].(message.ToolResultPart).Output.(message.ContentOutput)
		output.Value[0].FileID.(map[string]string)["id"] = "changed"
		output.Value[0].ProviderReference["key"] = "changed"
		return owned, nil
	}})
	if _, err := runner.prepareMessages(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(history, makeHistory()) {
		t.Fatal("hook mutated canonical nested maps, slices, file references or opaque metadata")
	}
}

func TestPreparedToolIdentity(t *testing.T) {
	call := goai.NewAssistantMessageWithParts(message.ToolCallPart{ID: "real", Name: "noop", Input: json.RawMessage(`{}`)})
	result := goai.NewToolMessage("real", "noop", message.TextOutput{Value: "receipt"})
	canonical := []goai.Message{goai.NewSystemMessage("instructions"), call, result}
	for _, tt := range []struct {
		name           string
		source, output []goai.Message
		wantError      bool
	}{
		{"complete example", canonical, modelExample(canonical, 0), false},
		{"retained pending group", []goai.Message{canonical[0], call}, modelExample([]goai.Message{canonical[0], call}, 0), false},
		{"historical recurring ID", append(append([]goai.Message(nil), canonical...), call, result), append(append([]goai.Message(nil), canonical...), call, result), false},
		{"canonical collision", canonical, append(append([]goai.Message(nil), canonical...), call, result), true},
		{"new unpaired call", canonical, append(modelExample(canonical, 0), goai.NewAssistantMessageWithParts(message.ToolCallPart{ID: "new", Name: "noop", Input: json.RawMessage(`{}`)})), true},
		{"removed receipt", canonical, []goai.Message{canonical[0], call}, true},
		{"orphan result", canonical, []goai.Message{canonical[0], result}, true},
		{"missing ID", canonical, []goai.Message{canonical[0], goai.NewAssistantMessageWithParts(message.ToolCallPart{Name: "noop"})}, true},
		{"empty context", canonical, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePreparedMessages(tt.source, tt.output)
			if (err != nil) != tt.wantError {
				t.Fatalf("error=%v wantError=%v", err, tt.wantError)
			}
		})
	}
}

func TestPreparedSnapshotAdmissionBoundaries(t *testing.T) {
	canonical := []goai.Message{goai.NewSystemMessage("instructions"), goai.NewUserMessage("latest request")}
	preparedTokens := session.EstimateMessagesTokens(session.FromGoAIMessages(modelExample(canonical, 0)))
	for _, budgetDelta := range []int{0, -1} {
		for _, shape := range []string{"input", "context", "input tighter", "context tighter", "output reserve"} {
			for _, auto := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/auto=%t", shape, budgetDelta, auto), func(t *testing.T) {
					budget := preparedTokens + budgetDelta
					limits := session.ModelLimits{Input: budget}
					switch shape {
					case "context":
						limits = session.ModelLimits{Context: budget * 2}
					case "input tighter":
						limits = session.ModelLimits{Context: budget * 4, Input: budget}
					case "context tighter":
						limits = session.ModelLimits{Context: budget * 2, Input: budget * 2}
					case "output reserve":
						limits = session.ModelLimits{Context: budget + 2, Output: 2}
					}
					var preparations int
					model := newMockModel(t, testutil.MockConfig{ID: "prepared", Default: &testutil.MockResponse{Text: "done", Usage: testutil.MockUsage(7, 2)}})
					config := session.DefaultCompactionConfig()
					config.Auto = auto
					config.Prune = false
					runner := NewRunner(RunnerOptions{Agent: &agent.Agent{Name: "fixture", SystemPrompt: "instructions", Tools: tool.Set{"noop": tool.New("noop").Build()}}, Model: model, ModelLimits: limits, CompactionConfig: &config, Quiet: true,
						PrepareModelMessages: func(_ context.Context, messages []goai.Message) ([]goai.Message, error) {
							preparations++
							return modelExample(messages, 0), nil
						},
					})
					result, err := runner.Run(t.Context(), "latest request")
					if budgetDelta < 0 {
						if !errors.Is(err, session.ErrContextUncompactable) || len(model.Requests()) != 0 {
							t.Fatalf("over-budget prepared request dispatched: error=%v requests=%d", err, len(model.Requests()))
						}
						return
					}
					if err != nil || len(model.Requests()) != 1 || preparations != 1 || result.Usage.InputTotal() != 7 {
						t.Fatalf("error=%v requests=%d preparations=%d result=%+v", err, len(model.Requests()), preparations, result)
					}
					captured := model.Requests()[0].Messages
					if !reflect.DeepEqual(captured, modelExample(canonical, 0)) || limits.ExceedsInputBudget(session.EstimateMessagesTokens(session.FromGoAIMessages(captured))) {
						t.Fatal("dispatched snapshot differs from the admitted snapshot")
					}
				})
			}
		}
	}
}

func TestPreparationErrorAndCancellationDoNotDispatch(t *testing.T) {
	failure := errors.New("preparation failed")
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprint(cancel), func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			model := newMockModel(t, testutil.MockConfig{ID: "error", Default: &testutil.MockResponse{Text: "must not run"}})
			runner := NewRunner(RunnerOptions{Agent: testAgent(nil), Model: model, Quiet: true, PrepareModelMessages: func(_ context.Context, messages []goai.Message) ([]goai.Message, error) {
				if cancel {
					stop()
					return messages, nil
				}
				return nil, failure
			}})
			result, err := runner.Run(ctx, "question")
			want := failure
			if cancel {
				want = context.Canceled
			}
			if !errors.Is(err, want) || len(model.Requests()) != 0 {
				t.Fatalf("error=%v requests=%d", err, len(model.Requests()))
			}
			if cancel && result.Status != RunCancelled {
				t.Fatalf("cancellation status=%s", result.Status)
			}
		})
	}
}

func TestPreparationCompactionAndContinuation(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprint(manual), func(t *testing.T) {
			history := []goai.Message{goai.NewUserMessage("older question"), goai.NewAssistantMessage(strings.Repeat("completed receipt ", 80)), goai.NewUserMessage("latest request")}
			store := &testStore{messages: session.FromGoAIMessages(history)}
			model := newMockModel(t, testutil.MockConfig{ID: "compact", Rules: []testutil.MockRule{{Match: func(o *stream.CallOptions) bool { return len(o.Tools) == 0 }, Response: testutil.MockResponse{Text: "Completed work; do not replay."}}}, Default: &testutil.MockResponse{Text: "done", Usage: testutil.MockUsage(7, 2)}})
			canonical := append([]goai.Message{goai.NewSystemMessage("instructions")}, history...)
			limit := session.EstimateMessagesTokens(session.FromGoAIMessages(canonical)) + 900
			var preparations int
			runner := NewRunner(RunnerOptions{Agent: &agent.Agent{Name: "fixture", SystemPrompt: "instructions", Tools: tool.Set{"noop": tool.New("noop").Build()}}, Model: model, ModelLimits: session.ModelLimits{Input: limit}, SessionStore: store, Quiet: true,
				PrepareModelMessages: func(_ context.Context, messages []goai.Message) ([]goai.Message, error) {
					preparations++
					return modelExample(messages, 4000), nil
				},
			})
			if manual {
				if _, err := runner.Compact(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			result, err := runner.Run(t.Context(), "")
			if err != nil || result.Status != RunCompleted {
				t.Fatalf("result=%+v error=%v", result, err)
			}
			if _, err := runner.Continue(t.Context(), "next request"); err != nil {
				t.Fatal(err)
			}
			var main, maintenance int
			for _, request := range model.Requests() {
				encoded, _ := json.Marshal(request.Messages)
				if runner.modelLimits.ExceedsInputBudget(session.EstimateMessagesTokens(session.FromGoAIMessages(request.Messages))) {
					t.Fatal("dispatched over-budget request")
				}
				if len(request.Tools) == 0 {
					maintenance++
					if strings.Contains(string(encoded), "model-only") {
						t.Fatal("maintenance contains main-only context")
					}
				} else {
					main++
					if strings.Count(string(encoded), `"toolCallId":"example"`) != 2 || !strings.Contains(string(encoded), "latest request") {
						t.Fatalf("bad prepared main request: %s", encoded)
					}
				}
			}
			if main != 2 || maintenance == 0 || preparations < 3 {
				t.Fatalf("main=%d maintenance=%d preparations=%d", main, maintenance, preparations)
			}
			for _, value := range []any{store.messages, result.Messages, result.NewMessages, result.CompactionState} {
				encoded, _ := json.Marshal(value)
				if strings.Contains(string(encoded), "model-only") {
					t.Fatal("model-only context persisted")
				}
			}
		})
	}
}

func TestPreparedCandidateMustFitBeforeCheckpoint(t *testing.T) {
	history := []goai.Message{goai.NewUserMessage("old"), goai.NewAssistantMessage(strings.Repeat("completed receipt ", 80)), goai.NewUserMessage("latest")}
	store := &testStore{messages: session.FromGoAIMessages(history)}
	canonical := append([]goai.Message{goai.NewSystemMessage("instructions")}, history...)
	base := session.EstimateMessagesTokens(session.FromGoAIMessages(canonical))
	limit := base + 900
	// This summary reduces canonical history, and fits the original input limit,
	// but leaves insufficient space for the required prepared example.
	summary := strings.Repeat("s", (base-20)*session.CharsPerToken)
	model := newMockModel(t, testutil.MockConfig{ID: "candidate", Default: &testutil.MockResponse{Text: summary}})
	runner := NewRunner(RunnerOptions{Agent: &agent.Agent{Name: "fixture", SystemPrompt: "instructions", Tools: tool.Set{"noop": tool.New("noop").Build()}}, Model: model, ModelLimits: session.ModelLimits{Input: limit}, SessionStore: store, Quiet: true,
		PrepareModelMessages: func(_ context.Context, messages []goai.Message) ([]goai.Message, error) {
			return modelExample(messages, 4000), nil
		},
	})
	before := append([]session.Message(nil), store.messages...)
	_, err := runner.Run(t.Context(), "")
	if !errors.Is(err, session.ErrContextUncompactable) || !reflect.DeepEqual(before, store.messages) || len(model.Requests()) == 0 || len(model.Requests()) > 2 {
		t.Fatalf("error=%v requests=%d checkpoint changed=%t", err, len(model.Requests()), !reflect.DeepEqual(before, store.messages))
	}
	for _, request := range model.Requests() {
		if len(request.Tools) != 0 {
			t.Fatal("insufficient candidate reached main model")
		}
	}
}

func TestPreparedRequestRedactionAndUnknownLimits(t *testing.T) {
	var preparations int
	model := newMockModel(t, testutil.MockConfig{ID: "unknown", Default: &testutil.MockResponse{Text: "done"}})
	config := session.DefaultCompactionConfig()
	config.Auto = false
	a := &agent.Agent{Name: "fixture", Model: "fixture/unknown", SystemPrompt: "instructions", Redactor: func(s string) string { return strings.ReplaceAll(s, "secret", "redacted") }}
	runner := NewRunner(RunnerOptions{Agent: a, Model: model, CompactionConfig: &config, Quiet: true,
		PrepareModelMessages: func(_ context.Context, messages []goai.Message) ([]goai.Message, error) {
			preparations++
			return append(messages, goai.NewUserMessage("secret context")), nil
		},
	})
	if _, err := runner.Run(t.Context(), "question"); err != nil {
		t.Fatal(err)
	}
	requests := model.Requests()
	if preparations != 1 || len(requests) != 1 || requests[0].Messages[len(requests[0].Messages)-1].Content.Text != "question\n\nredacted context" || runner.session.ModelLimits != (session.ModelLimits{}) {
		t.Fatalf("preparations=%d requests=%+v limits=%+v", preparations, requests, runner.session.ModelLimits)
	}
}

func BenchmarkPrepareModelMessages(b *testing.B) {
	canonical := []goai.Message{goai.NewSystemMessage("instructions")}
	for range 20 {
		canonical = append(canonical, goai.NewUserMessage(strings.Repeat("context ", 128)), goai.NewAssistantMessage("completed answer"))
	}
	canonical = append(canonical, message.NewUserMessageWithParts(message.FilePart{MimeType: "image/png", Data: message.FileDataBytes{Data: strings.Repeat("A", 1<<20)}}))
	runner := NewRunner(RunnerOptions{Agent: testAgent(nil), Quiet: true, PrepareModelMessages: func(_ context.Context, messages []goai.Message) ([]goai.Message, error) {
		return modelExample(messages, 0), nil
	}})
	b.ReportAllocs()
	for b.Loop() {
		if _, err := runner.prepareMessages(b.Context(), canonical); err != nil {
			b.Fatal(err)
		}
	}
}
