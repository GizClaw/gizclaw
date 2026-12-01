package eino

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/store/memory"
	"github.com/cloudwego/eino/schema"
)

func TestToolHistoryDoesNotContinueUnansweredOrInterruptedTurns(t *testing.T) {
	user := func(text string) memory.HistoryEntry {
		return memory.HistoryEntry{ConversationID: "fixture", Role: memory.RoleUser, Text: text}
	}
	assistant := func(text string) memory.HistoryEntry {
		return memory.HistoryEntry{ConversationID: "fixture", Role: memory.RoleAssistant, Text: text}
	}
	const song, brightness = "play the white heron song", "set the screen brightness to 40%"
	selection := []memory.HistoryEntry{user("play a song"), assistant("which song?")}
	interrupted := assistant("the player")
	interrupted.Interrupted = true
	for _, test := range []struct {
		name      string
		history   []memory.HistoryEntry
		current   string
		want      []string
		tools     bool
		localFail bool
	}{
		{name: "unanswered playback", history: []memory.HistoryEntry{user(song)}, current: brightness, want: []string{brightness}, tools: true},
		{name: "interrupted reply", history: []memory.HistoryEntry{user(song), interrupted}, current: brightness, want: []string{brightness}, tools: true},
		{name: "failed local turn", current: brightness, want: []string{brightness}, tools: true, localFail: true},
		{name: "explicit replay", history: []memory.HistoryEntry{user(song)}, current: "play that again", want: []string{"play that again"}, tools: true},
		{name: "answered selection", history: selection, current: "the second one", want: []string{"play a song", "which song?", "the second one"}, tools: true},
		{name: "failed cancellation clears selection", history: append(slices.Clone(selection), user("cancel song selection")), current: "the second one", want: []string{"the second one"}, tools: true},
		{name: "untranscribed user turn clears selection", history: append(slices.Clone(selection), user("")), current: "the second one", want: []string{"the second one"}, tools: true},
		{name: "new selection following an orphan", history: append([]memory.HistoryEntry{user(song)}, selection...), current: "the second one", want: []string{"play a song", "which song?", "the second one"}, tools: true},
		{name: "tool-free conversation retains history", history: []memory.HistoryEntry{user(song)}, current: brightness, want: []string{song, brightness}},
	} {
		t.Run(test.name, func(t *testing.T) {
			chat := &scriptedChatModel{rounds: [][]*schema.Message{{schema.AssistantMessage("reply", nil)}}}
			config := chatConfig(&componentMapResolver{chat: chat})
			config.Graph.Nodes[0].Inputs = map[string]Binding{"conversation": {From: "input.messages"}}
			config.Graph.Nodes[0].Prompt.Messages = []PromptMessage{{Role: PromptSystem, Template: "system"}, {Placeholder: "conversation"}}
			if !test.localFail {
				history := slices.Clone(test.history)
				slices.Reverse(history)
				config.History = &HistoryConfig{Store: &recordingHistoryStore{events: &eventRecorder{}, entries: history}, Scope: "fixture", Limit: 20}
			}
			var invocations, replies int
			if test.tools {
				checkContext := func(conversation genx.ToolConversation) error {
					if conversation.CurrentUser != test.current {
						return fmt.Errorf("current user = %q, want %q", conversation.CurrentUser, test.current)
					}
					var history []string
					for _, entry := range conversation.Messages[:conversation.ContinuationStart] {
						if entry.Role == "user" || entry.Role == "assistant" {
							history = append(history, entry.Content)
						}
					}
					if !slices.Equal(history, test.want) {
						return fmt.Errorf("verification input = %q, want %q", history, test.want)
					}
					return nil
				}
				proposal := schema.AssistantMessage("", []schema.ToolCall{{
					ID: "fixture-call", Type: "function", Function: schema.FunctionCall{Name: "lookup", Arguments: "{}"},
				}})
				chat.rounds = slices.Insert(chat.rounds, 0, []*schema.Message{proposal})
				lookup := genx.MustNewFuncTool[struct{}]("lookup", "looks up a value", genx.InvokeFunc[struct{}](
					func(ctx context.Context, _ *genx.FuncCall, _ struct{}) (any, error) {
						invocations++
						conversation, ok := genx.ToolConversationFromContext(ctx)
						if !ok {
							return nil, errors.New("tool invocation has no conversation")
						}
						return struct{}{}, checkContext(conversation)
					},
				))
				toolkit, err := genx.NewToolkit(lookup)
				if err != nil {
					t.Fatal(err)
				}
				config.ToolInvoker = toolkit
				config.VerifyToolResponse = func(_ context.Context, conversation genx.ToolConversation, _ string) (string, error) {
					replies++
					return "", checkContext(conversation)
				}
			}
			transformer, err := New(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			defer transformer.Close()
			if test.localFail {
				if err := transformer.history.append(t.Context(), historyMessages(song, "the player"), true); err != nil {
					t.Fatal(err)
				}
			}
			output, err := transformer.Transform(t.Context(), textInput(test.current))
			if err != nil {
				t.Fatal(err)
			}
			if got := joinedText(drain(t, output)); got != "reply" {
				t.Fatalf("reply = %q", got)
			}
			var sent []string
			for _, message := range chat.inputs[0] {
				if message.Role == schema.User || message.Role == schema.Assistant {
					sent = append(sent, message.Content)
				}
			}
			if !slices.Equal(sent, test.want) {
				t.Fatalf("model history = %q, want %q", sent, test.want)
			}
			if test.tools && (invocations != 1 || replies != 1) {
				t.Fatalf("tool invocations = %d, reply checks = %d, want one each", invocations, replies)
			}
		})
	}
}

func TestHistoryAndMemoryUseStableScopesAndDeliveryOrder(t *testing.T) {
	t.Parallel()
	events := &eventRecorder{}
	history := &recordingHistoryStore{events: events}
	memories := &recordingMemoryStore{events: events}
	config := textConfig()
	config.Agent.ContextID = "conversation-7"
	config.History = &HistoryConfig{Store: history, Scope: "history-scope", Limit: 20}
	memoryScope := memory.Scope{AppID: "app", UserID: "memory-scope", AgentID: "assistant"}
	config.Memory = &MemoryConfig{
		Store: memories, Scope: memoryScope,
		Recall: []RecallDefinition{{
			QueryFrom: "input.text", Output: "recalled", TopK: 2,
		}},
		Observe: ObservePolicy{
			Enabled: true,
			Facts: []ObserveDefinition{{
				TextFrom: "fact", Attributes: map[string]string{"category": "category"},
			}},
		},
	}
	config.Graph.State.Fields = []StateField{
		{Name: "recalled", Type: StateString, Merge: MergeReplace},
		{Name: "fact", Type: StateString, Merge: MergeReplace},
		{Name: "category", Type: StateString, Merge: MergeReplace},
		{Name: "answer", Type: StateString, Merge: MergeReplace},
	}
	config.Graph.Nodes = []NodeDefinition{{
		ID: "answer",
		Inputs: map[string]Binding{
			"user": {From: "input.text"}, "memory": {From: "recalled"},
		},
		Outputs: map[string]string{
			"text": "answer", "fact": "fact", "category": "category",
		},
		Script: &ScriptNode{
			Language: ScriptStarlark,
			Source: "def run(input):\n" +
				"  return {\"text\": input[\"user\"] + \"|\" + input[\"memory\"], " +
				"\"fact\": \"likes tea\", \"category\": \"preference\"}\n",
			Limits: ScriptLimits{
				MaxExecutionSteps: 1_000, Timeout: time.Second,
				MaxInputBytes: 1 << 10, MaxOutputBytes: 1 << 10,
			},
		},
	}}
	config.Graph.Edges = []EdgeDefinition{{From: "start", To: "answer"}, {From: "answer", To: "end"}}
	config.Graph.Outputs[0].Node = "answer"

	transformer, err := New(t.Context(), config)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	output, err := transformer.Transform(t.Context(), textInput("hello"))
	if err != nil {
		t.Fatalf("Transform() error = %v", err)
	}
	if got := joinedText(drain(t, output)); got != "hello|- remembered" {
		t.Fatalf("output = %q", got)
	}
	if got := events.snapshot(); !slices.Equal(got, []string{
		"history.query", "memory.recall", "memory.observe",
	}) {
		t.Fatalf("event order = %v", got)
	}

	history.mu.Lock()
	if history.query.ConversationID != "history-scope" || history.query.ExcludeTurnID == "" {
		t.Fatalf("history query=%+v", history.query)
	}
	history.mu.Unlock()

	memories.mu.Lock()
	defer memories.mu.Unlock()
	if len(memories.queries) != 1 {
		t.Fatalf("Memory queries = %#v", memories.queries)
	}
	query := memories.queries[0]
	if query.Scope != memoryScope || query.Text != "hello" || query.Limit != 2 {
		t.Fatalf("Memory query = %#v", query)
	}
	if len(memories.observations) != 1 {
		t.Fatalf("Memory observations = %#v", memories.observations)
	}
	observation := memories.observations[0]
	if observation.Scope != memoryScope || observation.ID == "" || len(observation.Turns) != 2 {
		t.Fatalf("Memory observation = %#v", observation)
	}
	if observation.Turns[0].Text != "hello" || observation.Turns[1].Text != "hello|- remembered" {
		t.Fatalf("Memory turns = %#v", observation.Turns)
	}
	if len(observation.Facts) != 1 ||
		observation.Facts[0].Text != "likes tea" ||
		observation.Facts[0].Attributes["category"] != "preference" {
		t.Fatalf("Memory facts = %#v", observation.Facts)
	}
}

func TestMemoryWaitRequiresTerminalSuccess(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		result  memory.ObserveResult
		wantErr string
	}{
		{name: "success", result: memory.ObserveResult{
			Operation: &memory.Operation{ID: "operation-1", Status: memory.OperationSucceeded},
		}},
		{name: "missing operation", wantErr: "returned no operation"},
		{name: "pending", result: memory.ObserveResult{
			Operation: &memory.Operation{ID: "operation-1", Status: memory.OperationPending},
		}, wantErr: "remained pending"},
		{name: "failed", result: memory.ObserveResult{
			Operation: &memory.Operation{ID: "operation-1", Status: memory.OperationFailed, Error: "failed"},
		}, wantErr: "failed"},
		{name: "unsupported", result: memory.ObserveResult{
			Operation: &memory.Operation{ID: "operation-1", Status: "unknown"},
		}, wantErr: "unsupported status"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &waitingMemoryStore{waitResult: test.result}
			state, err := newRunState(nil, graphInput{}, nil, nil)
			if err != nil {
				t.Fatalf("newRunState() error = %v", err)
			}
			err = observeMemory(t.Context(), &MemoryConfig{
				Store: store, Scope: memory.Scope{AppID: "app"},
				Observe: ObservePolicy{Enabled: true, WaitForCompletion: true},
			}, state, "stream-1", "user", "assistant", false)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("observeMemory() error = %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("observeMemory() error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}

type eventRecorder struct {
	mu     sync.Mutex
	events []string
}

func (recorder *eventRecorder) add(event string) {
	recorder.mu.Lock()
	recorder.events = append(recorder.events, event)
	recorder.mu.Unlock()
}

func (recorder *eventRecorder) snapshot() []string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return slices.Clone(recorder.events)
}

type recordingHistoryStore struct {
	mu      sync.Mutex
	events  *eventRecorder
	query   memory.HistoryQuery
	entries []memory.HistoryEntry
}

func (store *recordingHistoryStore) Query(_ context.Context, query memory.HistoryQuery) (memory.HistoryPage, error) {
	store.events.add("history.query")
	store.mu.Lock()
	defer store.mu.Unlock()
	store.query = query
	return memory.HistoryPage{Entries: store.entries}, nil
}

type recordingMemoryStore struct {
	mu           sync.Mutex
	events       *eventRecorder
	queries      []memory.Query
	observations []memory.Observation
}

type waitingMemoryStore struct {
	recordingMemoryStore
	waitResult memory.ObserveResult
}

func (*recordingMemoryStore) SupportsDirectFactObservation() bool { return true }

func (*waitingMemoryStore) Observe(
	context.Context,
	memory.Observation,
) (memory.ObserveResult, error) {
	return memory.ObserveResult{
		Operation: &memory.Operation{ID: "operation-1", Status: memory.OperationPending},
	}, nil
}

func (store *waitingMemoryStore) Wait(
	context.Context,
	memory.OperationRequest,
) (memory.ObserveResult, error) {
	return store.waitResult, nil
}

func (store *recordingMemoryStore) Recall(
	_ context.Context,
	query memory.Query,
) (memory.RecallResult, error) {
	store.events.add("memory.recall")
	store.mu.Lock()
	store.queries = append(store.queries, query)
	store.mu.Unlock()
	return memory.RecallResult{Matches: []memory.Match{{
		Fact: memory.Fact{ID: "fact-1", Text: "remembered"}, Score: 1,
	}}}, nil
}

func (store *recordingMemoryStore) Observe(
	_ context.Context,
	observation memory.Observation,
) (memory.ObserveResult, error) {
	store.events.add("memory.observe")
	store.mu.Lock()
	store.observations = append(store.observations, observation)
	store.mu.Unlock()
	return memory.ObserveResult{
		Operation: &memory.Operation{ID: fmt.Sprintf("operation-%s", observation.ID), Status: memory.OperationSucceeded},
	}, nil
}

func (*recordingMemoryStore) Update(context.Context, memory.UpdateRequest) (memory.Fact, error) {
	return memory.Fact{}, errors.New("not supported")
}

func (*recordingMemoryStore) Delete(context.Context, memory.DeleteRequest) error {
	return errors.New("not supported")
}
