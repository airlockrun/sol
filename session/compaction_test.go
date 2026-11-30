package session

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/airlockrun/goai"
	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/prompt"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/testutil"
)

func newMockModel(t testing.TB, config testutil.MockConfig) *testutil.MockModel {
	t.Helper()
	m, err := testutil.NewMockModel(config)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestIsOverflow_UnknownBudget(t *testing.T) {
	s := New("test", "agent", "model", ModelLimits{})
	s.Tokens.Input = 100_000
	if !s.CompactionConfig.Auto {
		t.Fatal("automatic compaction must remain enabled")
	}
	if s.IsOverflow() {
		t.Fatal("unknown budget must not imply overflow")
	}
	if err := s.ModelLimits.Validate(true); err == nil {
		t.Fatal("explicit validation must reject an unknown automatic budget")
	}
}

func TestIsOverflow_ContextLimit(t *testing.T) {
	for _, tt := range []struct {
		name        string
		limit, used int
		model       ModelLimits
		want        bool
	}{
		{"below custom", 400000, 399999, ModelLimits{Context: 1000000, Output: 32000}, false},
		{"custom equality", 400000, 400000, ModelLimits{Context: 1000000, Output: 32000}, true},
		{"above custom", 400000, 400001, ModelLimits{Context: 1000000, Output: 32000}, true},
		{"reserve not subtracted from custom", 400000, 380000, ModelLimits{Context: 1000000, Output: 32000}, false},
		{"model budget equality preserved", 400000, 68000, ModelLimits{Context: 100000, Output: 32000}, false},
		{"model budget wins", 400000, 68001, ModelLimits{Context: 100000, Output: 32000}, true},
		{"zero custom disabled", 0, 400000, ModelLimits{Input: 900000}, false},
		{"zero model still applies", 0, 900001, ModelLimits{Input: 900000}, true},
		{"equal budgets custom equality", 400000, 400000, ModelLimits{Input: 400000}, true},
		{"unknown model custom applies", 400000, 400000, ModelLimits{}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultCompactionConfig()
			config.ContextLimit = tt.limit
			s := NewWithOptions(SessionOptions{Limits: tt.model, CompactionConfig: &config})
			t.Cleanup(s.Cancel)
			s.Tokens = Tokens{Input: tt.used - 2, Output: 1}
			s.Tokens.Cache.Read = 1
			if got := s.IsOverflow(); got != tt.want {
				t.Fatalf("overflow = %v, want %v", got, tt.want)
			}
			if s.ModelLimits != tt.model {
				t.Fatal("custom threshold changed model capacities")
			}
			s.CompactionConfig.Auto = false
			if s.IsOverflow() {
				t.Fatal("disabled auto compaction triggered")
			}
		})
	}
}

func TestPruneClearsCustomContextOverflow(t *testing.T) {
	config := DefaultCompactionConfig()
	config.ContextLimit = 400000
	s := NewWithOptions(SessionOptions{Limits: ModelLimits{Input: 900000}, CompactionConfig: &config})
	t.Cleanup(s.Cancel)
	oldParts := make([]Part, 50)
	for i := range oldParts {
		oldParts[i] = Part{Type: "file", File: &FilePart{MimeType: "image/png", Source: "immutable-object"}}
	}
	latest := Message{Role: "user", Content: "latest request", Parts: []Part{{Type: "file", File: &FilePart{MimeType: "image/png", Source: "latest-object"}}}}
	s.Messages = []Message{{Role: "user", Content: "old"}, {Role: "tool", Parts: oldParts}, {Role: "user", Content: "recent"}, {Role: "assistant", Content: "recent answer"}, latest}
	s.Tokens = Tokens{Input: 399999, Output: 1}
	if !s.IsOverflow() {
		t.Fatal("custom equality did not trigger")
	}
	if !s.AutomaticCompactionNeeded() {
		t.Fatal("eligible older context did not request compaction")
	}
	if s.Prune() == 0 {
		t.Fatal("old context was not pruned")
	}
	if s.IsOverflow() {
		t.Fatal("pruning did not clear custom overflow")
	}
	if s.AutomaticCompactionNeeded() {
		t.Fatal("automatic compaction ignored pruned token state")
	}
	if !reflect.DeepEqual(s.Messages[len(s.Messages)-1], latest) {
		t.Fatal("pruning changed latest turn")
	}
}

func TestAutomaticCompactionEligibility(t *testing.T) {
	for _, tt := range []struct {
		name    string
		history []Message
		want    bool
	}{
		{"single turn", []Message{{Role: "user", Content: "latest"}, {Role: "assistant", Content: "answer"}}, true},
		{"summary only prefix", []Message{{Role: "assistant", Summary: true, Content: "summary"}, {Role: "user", Content: "latest"}}, false},
		{"human input context", []Message{{Role: "user", ParentID: "human", Content: "attached context"}, {ID: "human", Role: "user", Content: "latest"}}, false},
		{"generated user does not open turn", []Message{{Role: "assistant", Summary: true, Content: "summary"}, {Role: "user", Content: "latest"}, {Role: "assistant", Content: "answer"}, {Role: "user", Generated: true, Content: "host event"}}, true},
		{"new human opens eligible prefix", []Message{{Role: "assistant", Summary: true, Content: "summary"}, {Role: "user", Content: "previous latest"}, {Role: "assistant", Content: "answer"}, {Role: "user", Content: "fresh human input"}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultCompactionConfig()
			config.ContextLimit = 400000
			s := NewWithOptions(SessionOptions{Limits: ModelLimits{Input: 900000}, CompactionConfig: &config})
			t.Cleanup(s.Cancel)
			s.Messages = tt.history
			s.Tokens = Tokens{Input: 399999, Output: 1}
			if !s.IsOverflow() {
				t.Fatal("raw equality trigger lost")
			}
			if got := s.AutomaticCompactionNeeded(); got != tt.want {
				t.Fatalf("automatic compaction = %v, want %v", got, tt.want)
			}
			s.Tokens.Input = 900000
			if !s.AutomaticCompactionNeeded() {
				t.Fatal("hard model pressure suppressed by eligibility")
			}
			s.CompactionConfig.Auto = false
			if s.AutomaticCompactionNeeded() {
				t.Fatal("disabled automatic compaction requested")
			}
		})
	}
}

func TestIsOverflow_BoundedOutputReserve(t *testing.T) {
	for _, tt := range []struct {
		name   string
		limits ModelLimits
		budget int
	}{
		{"equal maxima", ModelLimits{Context: 8192, Output: 8192}, 4096},
		{"larger output", ModelLimits{Context: 8192, Output: 32768}, 4096},
		{"unknown output", ModelLimits{Context: 8192}, 4096},
		{"smaller output", ModelLimits{Context: 8192, Output: 2048}, 6144},
		{"default cap", ModelLimits{Context: 100000, Output: 50000}, 68000},
		{"default reserve", ModelLimits{Context: 100000}, 68000},
		{"stricter input", ModelLimits{Context: 8192, Input: 3000, Output: 8192}, 3000},
		{"input equals context", ModelLimits{Context: 8192, Input: 8192, Output: 8192}, 4096},
		{"input only", ModelLimits{Input: 8192, Output: 8192}, 8192},
		{"minimal context", ModelLimits{Context: 1, Output: 1}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.limits.Validate(true); err != nil {
				t.Fatal(err)
			}
			s := New("test", "agent", "model", tt.limits)
			t.Cleanup(s.Cancel)
			for _, used := range []int{0, tt.budget, tt.budget + 1} {
				s.Tokens = Tokens{Input: used}
				if got := s.IsOverflow(); got != (used > tt.budget) {
					t.Errorf("IsOverflow at %d tokens = %v, budget %d", used, got, tt.budget)
				}
			}
			s.Tokens = Tokens{Input: tt.budget - 1, Output: 1}
			s.Tokens.Cache.Read = 1
			if !s.IsOverflow() {
				t.Error("overflow must include output and cached input")
			}
			if s.ModelLimits != tt.limits {
				t.Fatalf("model maxima changed: %+v", s.ModelLimits)
			}
		})
	}
}

func TestSessionCompact_StreamErrorDoesNotMutateMessages(t *testing.T) {
	streamErr := errors.New("stream failed")
	tests := []struct {
		name   string
		events []stream.Event
	}{
		{
			name:   "immediate error",
			events: testutil.MockErrorResponse(streamErr),
		},
		{
			name: "error after partial delta",
			events: []stream.Event{
				{Type: stream.EventTextStart, Data: stream.TextStartEvent{}},
				{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "partial summary"}},
				{Type: stream.EventError, Data: stream.ErrorEvent{Error: streamErr}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New("test", "agent", "model", ModelLimits{})
			s.Messages = []Message{{Role: "user", Content: "keep this message"}}
			before := s.GetMessages()
			model := newMockModel(t, testutil.MockConfig{ID: "fixture",
				Default: &testutil.MockResponse{Events: tt.events}})

			summary, err := s.Compact(context.Background(), model, []goai.Message{
				goai.NewUserMessage("summarize this"),
			}, nil)
			if !errors.Is(err, streamErr) {
				t.Fatalf("Compact error = %v, want %v", err, streamErr)
			}
			if summary != "" {
				t.Errorf("summary = %q, want empty", summary)
			}
			if got := s.GetMessages(); !reflect.DeepEqual(got, before) {
				t.Errorf("messages = %#v, want unchanged %#v", got, before)
			}
		})
	}
}

func TestSessionCompactAndContinue_MessageOrder(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("internal summary", testutil.MockUsage(10, 3))}})
	s := New("test", "agent", "model", ModelLimits{})
	s.Messages = []Message{
		{ID: "system", Role: "system", Content: "system prompt"},
		{ID: "old", Role: "user", Content: "initial request"},
		{Role: "assistant", Content: "work in progress"},
		{ID: "context", ParentID: "human", Role: "user", Content: "immutable workspace A"},
		{ID: "human", Role: "user", Parts: []Part{{ID: "text", Type: "text", Text: "latest request"}, {ID: "file", Type: "file", File: &FilePart{MimeType: "text/plain", Data: "contents", Source: "source"}}}},
		{ID: "call", ParentID: "human", Role: "assistant", Parts: []Part{{Type: "tool", Tool: &ToolPart{CallID: "effect", Name: "write", Input: "{}", Status: "pending"}}}},
		{ID: "result", ParentID: "human", Role: "tool", Parts: []Part{{Type: "tool", Tool: &ToolPart{CallID: "effect", Name: "write", Output: "already executed", Status: "completed"}}}},
		{ID: "event", Role: "user", Generated: true, Content: "host task completed"},
	}
	before := s.GetMessages()
	err := s.CompactAndContinue(context.Background(), model, nil)
	if err != nil {
		t.Fatalf("CompactAndContinue failed: %v", err)
	}

	want := append([]Message{before[0], {ID: s.Messages[1].ID, Role: "assistant", Content: "internal summary", Summary: true}}, before[3:5]...)
	if got := s.GetMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("messages = %#v, want %#v", got, want)
	}
	request := MessagesToGoAI(before)
	if got := model.Requests()[0].Messages[1 : len(model.Requests()[0].Messages)-2]; !reflect.DeepEqual(got, request[1:]) {
		t.Fatal("summarizer did not receive all completed history")
	}
	if err := s.CompactAndContinue(context.Background(), model, nil); err == nil {
		t.Fatal("repeated compaction must reject a summary-only prefix")
	}
	if len(model.Requests()) != 1 || !reflect.DeepEqual(s.Messages, want) {
		t.Fatal("repeated compaction changed history or called the model")
	}
	s.AddMessage(Message{ID: "next", Role: "user", Content: "new human input"})
	if err := s.CompactAndContinue(context.Background(), model, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.Messages) != 3 || s.Messages[2].ID != "next" || !s.Messages[1].Summary {
		t.Fatalf("next turn compaction: %+v", s.Messages)
	}
}

func TestPrune_ImagePartsStripped(t *testing.T) {
	// PruneProtect = 40_000, PruneMinimum = 20_000.
	// Images use a fixed ImageTokenEstimate=1500 per part, so we need
	// bulky tool outputs alongside the images to cross the thresholds.
	// Parts are iterated in reverse within each message — put image first so
	// the large tool output pushes total past PruneProtect before the image
	// is evaluated.
	largeOutput := strings.Repeat("A", 200_000) // ~50K tokens

	s := New("test", "agent", "model", ModelLimits{Context: 100000, Output: 4000})

	// Turn 1 (old): tool result with large tool output + image ref
	s.Messages = []Message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Parts: []Part{
			{Type: "tool", Tool: &ToolPart{CallID: "c1", Name: "run_js", Input: `{"code":"attachToContext()"}`, Status: "completed"}},
		}},
		{Role: "tool", Parts: []Part{
			{Type: "file", File: &FilePart{Data: "s3ref:tmp/img1.jpg", MimeType: "image/jpeg"}},
			{Type: "tool", Tool: &ToolPart{CallID: "c1", Name: "run_js", Output: largeOutput, Status: "completed"}},
		}},
		// Turn 2 (old): another tool result with image
		{Role: "user", Content: "second"},
		{Role: "assistant", Parts: []Part{
			{Type: "tool", Tool: &ToolPart{CallID: "c2", Name: "run_js", Input: `{}`, Status: "completed"}},
		}},
		{Role: "tool", Parts: []Part{
			{Type: "file", File: &FilePart{Data: "s3ref:tmp/img2.png", MimeType: "image/png"}},
			{Type: "tool", Tool: &ToolPart{CallID: "c2", Name: "run_js", Output: largeOutput, Status: "completed"}},
		}},
		// Turn 3 (recent — protected)
		{Role: "user", Content: "third"},
		{Role: "assistant", Content: "response"},
		// Turn 4 (recent — protected)
		{Role: "user", Content: "fourth"},
		{Role: "assistant", Content: "response2"},
	}

	pruned := s.Prune()
	if pruned == 0 {
		t.Fatal("expected pruning to happen")
	}

	// Check that old image parts were compacted.
	for _, msg := range s.Messages[:6] { // first 2 turns
		for _, p := range msg.Parts {
			if p.Type == "image" && !p.Compacted {
				t.Error("old image part should be compacted")
			}
		}
	}
}

func TestPrune_RecentImagesPreserved(t *testing.T) {
	largeOutput := strings.Repeat("A", 200_000)

	s := New("test", "agent", "model", ModelLimits{Context: 100000, Output: 4000})

	// Only 1 turn — should be protected (skip first 2 turns).
	s.Messages = []Message{
		{Role: "user", Content: "only turn"},
		{Role: "tool", Parts: []Part{
			{Type: "file", File: &FilePart{Data: "s3ref:tmp/img.jpg", MimeType: "image/jpeg"}},
			{Type: "tool", Tool: &ToolPart{CallID: "c1", Name: "run_js", Output: largeOutput, Status: "completed"}},
		}},
	}

	pruned := s.Prune()
	if pruned != 0 {
		t.Errorf("expected 0 pruned (recent turn protected), got %d", pruned)
	}

	// Image should NOT be compacted.
	for _, msg := range s.Messages {
		for _, p := range msg.Parts {
			if p.Type == "image" && p.Compacted {
				t.Error("recent image should not be compacted")
			}
		}
	}
}

func TestPrune_Disabled(t *testing.T) {
	s := New("test", "agent", "model", ModelLimits{Context: 100000, Output: 4000})
	s.CompactionConfig.Prune = false

	s.Messages = []Message{
		{Role: "user", Content: "old"},
		{Role: "user", Content: "old2"},
		{Role: "user", Content: "recent"},
		{Role: "tool", Parts: []Part{
			{Type: "tool", Tool: &ToolPart{CallID: "c1", Name: "run_js", Output: strings.Repeat("x", 300_000), Status: "completed"}},
		}},
	}

	pruned := s.Prune()
	if pruned != 0 {
		t.Errorf("pruning should be disabled, got %d", pruned)
	}
}

func TestPrune_UpdatesEstimateAndReplacement(t *testing.T) {
	s := New("test", "agent", "model", ModelLimits{Input: 80_000})
	s.CompactionConfig.PrunedMessage = func(info PrunedInfo) string { return "removed " + info.Type }
	s.Messages = FromGoAIMessages([]goai.Message{
		goai.NewUserMessage("old"),
		goai.NewToolMessage("c", "read", message.ContentOutput{Value: []message.ToolContentItem{
			{Type: "text", Text: strings.Repeat("x", 400_000)},
			{Type: "image-data", Data: "secret image", MediaType: "image/png"},
		}}),
		goai.NewUserMessage("recent"), goai.NewUserMessage("latest"),
	})
	s.Tokens.Input = EstimateMessagesTokens(s.Messages) + 100
	if !s.IsOverflow() {
		t.Fatal("expected overflow")
	}
	if got := s.Prune(); got != 1 {
		t.Fatalf("Prune = %d", got)
	}
	if s.IsOverflow() {
		t.Fatalf("still overflowing: %+v", s.Tokens)
	}
	if s.Tokens.Input != EstimateMessagesTokens(s.Messages)+100 {
		t.Fatalf("token estimate = %d, want transcript estimate plus original overhead", s.Tokens.Input)
	}
	output := s.ToGoAIMessages()[1].Content.Parts[0].(message.ToolResultPart).Output
	if message.ToolOutputText(output) != "removed tool_output" {
		t.Fatalf("output = %#v", output)
	}
	if strings.Contains(s.Messages[1].Parts[0].Tool.Output, "secret") {
		t.Fatal("pruned payload retained")
	}
}

func TestCompactAndContinue_PreservesMultipartUser(t *testing.T) {
	model := newMockModel(t, testutil.MockConfig{ID: "fixture",
		Default: &testutil.MockResponse{Events: testutil.MockTextResponse("summary", testutil.MockUsage(10, 2))}})
	s := New("test", "agent", "model", ModelLimits{})
	user := message.NewUserMessageWithParts(goai.TextPart{Text: "look"}, message.FilePart{Data: message.FileDataText{Text: "file text"}, MimeType: "text/plain"})
	s.Messages = []Message{{Role: "user", Content: "older request"}, FromGoAIMessage(user)}
	if err := s.CompactAndContinue(context.Background(), model, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.ToGoAIMessages()[1]; !reflect.DeepEqual(got, user) {
		t.Fatalf("user = %#v", got)
	}
	if s.Tokens.Input != EstimateMessagesTokens(s.Messages) {
		t.Fatal("summary tokens not reset")
	}
}

func TestCompact_RejectsIncompleteSummary(t *testing.T) {
	for _, finish := range []stream.FinishReason{stream.FinishReasonLength, stream.FinishReasonError, stream.FinishReasonToolCalls} {
		t.Run(string(finish), func(t *testing.T) {
			model := newMockModel(t, testutil.MockConfig{ID: "fixture",
				Default: &testutil.MockResponse{Events: []stream.Event{
					{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: "partial"}},
					{Type: stream.EventFinish, Data: stream.FinishEvent{FinishReason: finish}},
				}}})
			s := New("test", "agent", "model", ModelLimits{})
			s.Messages = []Message{{Role: "user", Content: "old"}, {Role: "user", Content: "keep"}}
			if err := s.CompactAndContinue(context.Background(), model, nil); err == nil {
				t.Fatal("expected error")
			}
			if len(s.Messages) != 2 || s.Messages[1].Content != "keep" {
				t.Fatal("history mutated")
			}
		})
	}
}

func TestCompactionCompletedHistoryAndPendingGroups(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "all completed including newest", true: "parallel group unfinished"}[pending], func(t *testing.T) {
			s := New("fixture", "developer", "fixture", ModelLimits{Input: 20000})
			t.Cleanup(s.Cancel)
			history := []Message{
				{ID: "system", Role: "system", Content: "instructions"},
				{ID: "old", Role: "user", Content: strings.Repeat("older history ", 100)},
				{ID: "context", ParentID: "human", Role: "user", Content: "workspace snapshot"},
				{ID: "human", Role: "user", Parts: []Part{{Type: "text", Text: "Implement and verify"}, {Type: "file", File: &FilePart{DataType: "text", Data: "verbatim attachment", MimeType: "text/plain", Source: "immutable-source"}}}},
				{ID: "done-call", Role: "assistant", Parts: []Part{{Type: "tool", Tool: &ToolPart{CallID: "done", Name: "write", Input: `{}`, Status: "pending"}}}},
				{ID: "done-result", Role: "tool", Parts: []Part{{Type: "tool", Tool: &ToolPart{CallID: "done", Name: "write", Output: strings.Repeat("latest completed evidence ", 900), Status: "completed"}}}},
			}
			if pending {
				history = append(history,
					Message{ID: "pending-call", Role: "assistant", Parts: []Part{
						{Type: "tool", Tool: &ToolPart{CallID: "sibling-done", Name: "read", Input: `{}`, Status: "pending"}},
						{Type: "tool", Tool: &ToolPart{CallID: "unfinished", Name: "write", Input: `{"pending-secret":true}`, Status: "running"}},
					}},
					Message{ID: "sibling-result", Role: "tool", Parts: []Part{{Type: "tool", Tool: &ToolPart{CallID: "sibling-done", Name: "read", Output: "sibling result", Status: "completed"}}}},
					Message{ID: "event", Role: "user", Generated: true, Content: "host observation, not fresh intent"},
				)
			}
			s.Messages = history
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Write done; verification remains. No replay.", testutil.MockUsage(100, 10))}})
			if err := s.CompactAndContinue(t.Context(), model, nil); err != nil {
				t.Fatal(err)
			}
			want := append([]Message{history[0], s.Messages[1]}, history[2:4]...)
			if pending {
				want = append(want, history[6:]...)
			}
			if !s.Messages[1].Summary || !reflect.DeepEqual(s.Messages, want) {
				t.Fatal("compaction changed raw input/context or unfinished tool group")
			}
			request := model.Requests()[0]
			encoded, err := json.Marshal(request.Messages)
			if err != nil {
				t.Fatal(err)
			}
			for _, required := range []string{"older history", "latest completed evidence", "Implement and verify", "verbatim attachment"} {
				if !strings.Contains(string(encoded), required) {
					t.Fatalf("summarizer missing completed history/context %q", required)
				}
			}
			if strings.Contains(string(encoded), "pending-secret") || strings.Contains(string(encoded), "sibling result") {
				t.Fatal("unfinished parallel group was split into the summary")
			}
			if err := s.CompactAndContinue(t.Context(), model, nil); !errors.Is(err, ErrContextUncompactable) || len(model.Requests()) != 1 {
				t.Fatalf("no-progress compaction loop: requests=%d error=%v", len(model.Requests()), err)
			}
		})
	}
}

func TestCompactionProgressFailurePreservesHistory(t *testing.T) {
	providerErr := errors.New("summary unavailable")
	for _, tt := range []struct {
		name   string
		events []stream.Event
		want   error
	}{
		{"provider", testutil.MockErrorResponse(providerErr), providerErr},
		{"oversized summary", testutil.MockTextResponse(strings.Repeat("oversized ", 3000), testutil.MockUsage(100, 5000)), ErrContextUncompactable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := New("fixture", "developer", "fixture", ModelLimits{Input: 20000})
			t.Cleanup(s.Cancel)
			s.Messages = []Message{{ID: "human", Role: "user", Content: "Do the work"}, {Role: "assistant", Content: strings.Repeat("completed progress ", 100)}}
			before := s.GetMessages()
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: tt.events}})
			if err := s.CompactAndContinue(t.Context(), model, nil); !errors.Is(err, tt.want) {
				t.Fatalf("error=%v want=%v", err, tt.want)
			}
			if !reflect.DeepEqual(before, s.Messages) || len(model.Requests()) != 1 {
				t.Fatal("failed summary replaced context or retried model work")
			}
		})
	}
}

func TestCompactionHistoryFence(t *testing.T) {
	s := New("fixture", "developer", "fixture", ModelLimits{Input: 20000})
	t.Cleanup(s.Cancel)
	s.Messages = []Message{{ID: "human", Role: "user", Content: "Implement the change"}, {Role: "assistant", Content: strings.Repeat("completed progress ", 100)}}
	model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Work done.", testutil.MockUsage(100, 10))}})
	added := false
	opts := &CompactOptions{TransformMessages: func(messages []goai.Message) []goai.Message {
		if !added {
			added = true
			s.AddMessage(Message{ID: "fresh", Role: "user", Content: "Do not lose this newly accepted input"})
		}
		return messages
	}}
	if err := s.CompactAndContinue(t.Context(), model, opts); err == nil || errors.Is(err, ErrContextUncompactable) {
		t.Fatalf("concurrent history mutation must fail as an integrity conflict: %v", err)
	}
	if len(s.Messages) != 3 || s.Messages[2].ID != "fresh" || s.Messages[0].Summary {
		t.Fatal("compaction replaced concurrently changed history")
	}
}

func TestCompactionPendingGroupPrecedesLatestHuman(t *testing.T) {
	s := New("fixture", "developer", "fixture", ModelLimits{Input: 20000})
	t.Cleanup(s.Cancel)
	s.Messages = []Message{
		{Role: "user", Content: strings.Repeat("completed older work ", 100)},
		{Role: "assistant", Parts: []Part{{Type: "tool", Tool: &ToolPart{CallID: "pending", Name: "write", Input: `{}`, Status: "pending"}}}},
		{ID: "context", ParentID: "human", Role: "user", Content: "attached current state"},
		{ID: "human", Role: "user", Content: "Wait for the outstanding operation"},
	}
	before := s.GetMessages()
	model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Older work done.", testutil.MockUsage(100, 10))}})
	if err := s.CompactAndContinue(t.Context(), model, nil); err != nil {
		t.Fatal(err)
	}
	if !s.Messages[0].Summary || !reflect.DeepEqual(s.Messages[1:], before[1:]) {
		t.Fatal("compaction reordered pending interaction or latest human/context")
	}
}

func TestCompactionSettledToolOutcomesAndApprovals(t *testing.T) {
	for _, outcome := range []struct {
		name        string
		output      message.ToolResultOutput
		wantOutcome string
	}{
		{"success", message.TextOutput{Value: strings.Repeat("completed effect ", 100)}, "success"},
		{"error", message.ErrorTextOutput{Value: strings.Repeat("tool failed with diagnostic ", 100)}, "error"},
		{"error JSON", message.ErrorJSONOutput{Value: map[string]any{"diagnostic": strings.Repeat("tool error ", 100)}}, "error"},
		{"denied", message.ExecutionDeniedOutput{Reason: strings.Repeat("execution not authorized ", 100)}, "denied"},
		{"cancelled observation", message.ErrorTextOutput{Value: strings.Repeat("Unknown outcome: tool step deadline exceeded. Cancellation does not undo effects; inspect before retrying. ", 30)}, "error"},
	} {
		for _, requestFirst := range []bool{false, true} {
			t.Run(outcome.name+map[bool]string{false: "/call before approval", true: "/approval before call"}[requestFirst], func(t *testing.T) {
				call := message.ToolCallPart{ID: "effect", Name: "write", Input: json.RawMessage(`{}`)}
				approval := message.ToolApprovalRequestPart{ApprovalID: "decision", ToolCallID: "effect", ToolName: "write"}
				parts := []message.Part{call, approval}
				if requestFirst {
					parts = []message.Part{approval, call}
				}
				wire := []goai.Message{
					goai.NewUserMessage("Inspect completed effects before continuing"),
					{Role: message.RoleAssistant, Content: message.Content{Parts: parts}},
					{Role: message.RoleTool, Content: message.Content{Parts: []message.Part{
						message.ToolApprovalResponsePart{ApprovalID: "decision", Approved: outcome.wantOutcome != "denied"},
						message.ToolResultPart{ToolCallID: "effect", ToolName: "write", Output: outcome.output},
					}}},
				}
				if _, err := prompt.ConvertToLanguageModelPrompt(t.Context(), prompt.ConvertOptions{Prompt: prompt.StandardizedPrompt{Messages: wire}}); err != nil {
					t.Fatalf("fixture is not a valid actual goai approval/result representation: %v", err)
				}
				s := New("fixture", "developer", "fixture", ModelLimits{Input: 20000})
				t.Cleanup(s.Cancel)
				s.Messages = FromGoAIMessages(wire)
				tool := s.Messages[2].Parts[1].Tool
				if tool.Status != "completed" || tool.Outcome != outcome.wantOutcome {
					t.Fatalf("actual terminal result representation: status=%s outcome=%s", tool.Status, tool.Outcome)
				}
				input := s.Messages[0]
				model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Tool interaction ended; outcomes may be unknown. Inspect without replay.", testutil.MockUsage(100, 10))}})
				if err := s.CompactAndContinue(t.Context(), model, nil); err != nil {
					t.Fatal(err)
				}
				if len(s.Messages) != 2 || !s.Messages[0].Summary || !reflect.DeepEqual(s.Messages[1], input) || len(model.Requests()) != 1 {
					t.Fatal("settled tool/approval group was retained as permanently unfinished")
				}
			})
		}
	}
}

func TestCompactionBudgetBackoffPreservesAssociatedInput(t *testing.T) {
	s := New("fixture", "developer", "fixture", ModelLimits{Input: 20000})
	t.Cleanup(s.Cancel)
	history := []Message{
		{ID: "system", Role: "system", Content: "source-policy: retain system authority"},
		{Role: "user", Content: strings.Repeat("completed older decisions ", 50)},
		{ID: "context", ParentID: "human", Role: "user", Generated: true, Content: `<airlock_context>{"workspace":{"path":"/safe"}}</airlock_context>`},
		{ID: "human", Role: "user", Content: strings.Repeat("verbatim latest human constraint ", 100)},
	}
	s.Messages = history
	fullRequest := s.compactionMessages(MessagesToGoAI(history), nil)
	s.ModelLimits.Input = EstimateMessagesTokens(FromGoAIMessages(fullRequest)) - 1
	if s.compactionFits(history, nil) || !s.compactionFits(history[:3], nil) {
		t.Fatal("fixture does not force budget backoff between associated context and human input")
	}
	model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Older decisions retained.", testutil.MockUsage(100, 10))}})
	if err := s.CompactAndContinue(t.Context(), model, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.Messages) != 4 || !reflect.DeepEqual(s.Messages[0], history[0]) || !s.Messages[1].Summary || !reflect.DeepEqual(s.Messages[2:], history[2:]) {
		t.Fatal("budget backoff split, duplicated or reordered raw associated input/system instructions")
	}
	request := model.Requests()[0].Messages
	if s.ModelLimits.ExceedsInputBudget(EstimateMessagesTokens(FromGoAIMessages(request))) {
		t.Fatal("summary request exceeds its normalized budget")
	}
	for _, msg := range request {
		if strings.Contains(msg.Content.Text, "source-policy:") {
			t.Fatal("source system instructions were repurposed as summarizer history")
		}
		if strings.Contains(msg.Content.Text, "<airlock_context>") && msg.Role != message.RoleUser {
			t.Fatal("associated context was promoted out of its data role")
		}
	}
}

func TestCompactionParallelTerminalAndPendingResults(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(map[bool]string{false: "error sibling with pending call", true: "error and denial both settled"}[settled], func(t *testing.T) {
			wire := []goai.Message{
				goai.NewUserMessage(strings.Repeat("older completed work ", 100)),
				goai.NewUserMessage("Inspect effects before continuing"),
				goai.NewAssistantMessageWithParts(
					message.ToolCallPart{ID: "error", Name: "write", Input: json.RawMessage(`{}`)},
					message.ToolCallPart{ID: "denied", Name: "write", Input: json.RawMessage(`{}`)},
				),
				goai.NewToolMessage("error", "write", message.ErrorTextOutput{Value: "unknown effects; inspect before retrying"}),
			}
			if settled {
				wire = append(wire, goai.NewToolMessage("denied", "write", message.ExecutionDeniedOutput{Reason: "not authorized"}))
			}
			s := New("fixture", "developer", "fixture", ModelLimits{Input: 20000})
			t.Cleanup(s.Cancel)
			s.Messages = FromGoAIMessages(wire)
			before := s.GetMessages()
			model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Work history retained; inspect effects without replay.", testutil.MockUsage(100, 10))}})
			if err := s.CompactAndContinue(t.Context(), model, nil); err != nil {
				t.Fatal(err)
			}
			if settled {
				if len(s.Messages) != 2 || !reflect.DeepEqual(s.Messages[1], before[1]) {
					t.Fatal("settled failed/denied parallel group was mistaken for unfinished work")
				}
			} else if len(s.Messages) != len(before) || !reflect.DeepEqual(s.Messages[1:], before[1:]) {
				t.Fatal("completed error sibling was split from its pending parallel group")
			}
			encoded, err := json.Marshal(model.Requests()[0].Messages)
			if err != nil || strings.Contains(string(encoded), "unknown effects;") != settled {
				t.Fatal("summary inclusion does not match complete parallel-group settlement")
			}
		})
	}
}

func TestCompactionApprovalDecisionDoesNotSettleToolExecution(t *testing.T) {
	wire := []goai.Message{
		goai.NewUserMessage(strings.Repeat("completed earlier work ", 100)),
		goai.NewUserMessage("Wait for the authorized operation to settle"),
		{Role: message.RoleAssistant, Content: message.Content{Parts: []message.Part{
			message.ToolApprovalRequestPart{ApprovalID: "decision", ToolCallID: "effect", ToolName: "write"},
			message.ToolCallPart{ID: "effect", Name: "write", Input: json.RawMessage(`{}`)},
		}}},
		{Role: message.RoleTool, Content: message.Content{Parts: []message.Part{message.ToolApprovalResponsePart{ApprovalID: "decision", Approved: true}}}},
	}
	s := New("fixture", "developer", "fixture", ModelLimits{Input: 20000})
	t.Cleanup(s.Cancel)
	s.Messages = FromGoAIMessages(wire)
	before := s.GetMessages()
	model := newMockModel(t, testutil.MockConfig{ID: "fixture", Default: &testutil.MockResponse{Events: testutil.MockTextResponse("Earlier work done.", testutil.MockUsage(100, 10))}})
	if err := s.CompactAndContinue(t.Context(), model, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.Messages) != len(before) || !s.Messages[0].Summary || !reflect.DeepEqual(s.Messages[1:], before[1:]) {
		t.Fatal("approval decision discarded an operation without a settled tool result")
	}
	if err := s.CompactAndContinue(t.Context(), model, nil); !errors.Is(err, ErrContextUncompactable) || len(model.Requests()) != 1 {
		t.Fatal("unfinished approved operation became fresh compactable progress")
	}
}
