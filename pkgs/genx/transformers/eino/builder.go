package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/internal/toolrun"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/prompt"
	"github.com/cloudwego/eino/components/retriever"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/google/jsonschema-go/jsonschema"
)

type runStateContextKey struct{}

type compiledGraph struct {
	definition GraphDefinition
	runnable   compose.Runnable[map[string]any, map[string]any]
	fields     map[string]StateField
	primary    OutputDefinition
}

type compiledNode struct {
	node NodeDefinition
	run  func(context.Context, *runState) (map[string]any, map[string]bool, error)
}

func buildGraph(ctx context.Context, config *normalizedConfig, definition GraphDefinition, path string) (*compiledGraph, error) {
	fields := make(map[string]StateField, len(definition.State.Fields))
	for _, field := range definition.State.Fields {
		if field.Merge == "" {
			field.Merge = MergeReplace
		}
		fields[field.Name] = field
	}
	outputs := make(map[string][]OutputDefinition)
	var primary OutputDefinition
	for _, output := range definition.Outputs {
		outputs[output.Node] = append(outputs[output.Node], output)
		if output.Primary {
			primary = output
		}
	}
	graph := compose.NewGraph[map[string]any, map[string]any](
		compose.WithGenLocalState(func(ctx context.Context) *runState {
			state, _ := ctx.Value(runStateContextKey{}).(*runState)
			return state
		}),
	)
	for _, node := range definition.Nodes {
		native, err := addNativeComponentNode(ctx, config, node, outputs[node.ID])
		if err != nil {
			return nil, err
		}
		if native != nil {
			if err := graph.AddGraphNode(
				node.ID,
				native,
				compose.WithGraphCompileOptions(compose.WithGraphName(path+"."+node.ID)),
			); err != nil {
				return nil, fmt.Errorf("eino: add native component node %q: %w", node.ID, err)
			}
			continue
		}
		if node.Lambda != nil {
			resolved, err := config.Lambdas.ResolveLambda(ctx, node.Lambda.Lambda)
			if err != nil {
				return nil, fmt.Errorf("eino: resolve Lambda %q: %w", node.Lambda.Lambda, err)
			}
			if err := validateResolvedLambda(node, resolved, fields); err != nil {
				return nil, err
			}
			component := compose.NewGraph[map[string]any, map[string]any](compose.WithGenLocalState(func(ctx context.Context) *runState {
				state, _ := ctx.Value(runStateContextKey{}).(*runState)
				return state
			}))
			prepare := compose.InvokableLambda(func(ctx context.Context, _ map[string]any) (map[string]any, error) {
				state, err := graphState(ctx)
				if err != nil {
					return nil, err
				}
				return state.nodeInputs(ctx, node.Inputs)
			})
			finish := compose.InvokableLambda(func(ctx context.Context, output map[string]any) (map[string]any, error) {
				state, err := graphState(ctx)
				if err != nil {
					return nil, err
				}
				if err := state.writeNodeOutputs(node, output, outputs[node.ID], nil); err != nil {
					return nil, err
				}
				return map[string]any{node.ID: true}, nil
			})
			if err := component.AddLambdaNode("prepare", prepare); err != nil {
				return nil, err
			}
			if err := component.AddLambdaNode("component", resolved.Lambda); err != nil {
				return nil, err
			}
			if err := component.AddLambdaNode("finish", finish); err != nil {
				return nil, err
			}
			if err := addNativeEdges(component); err != nil {
				return nil, err
			}
			if err := graph.AddGraphNode(node.ID, component, compose.WithGraphCompileOptions(compose.WithGraphName(path+"."+node.ID))); err != nil {
				return nil, fmt.Errorf("eino: add Lambda node %q: %w", node.ID, err)
			}
			continue
		}
		compiled, err := compileNode(ctx, config, node, fields, path)
		if err != nil {
			return nil, err
		}
		lambda := compose.InvokableLambda(func(ctx context.Context, _ map[string]any) (map[string]any, error) {
			var state *runState
			if err := compose.ProcessState(ctx, func(_ context.Context, current *runState) error {
				state = current
				return nil
			}); err != nil {
				return nil, fmt.Errorf("eino: access Graph state for node %q: %w", node.ID, err)
			}
			if state == nil {
				return nil, fmt.Errorf("eino: Graph state for node %q is nil", node.ID)
			}
			values, streamed, err := compiled.run(ctx, state)
			if err != nil {
				return nil, fmt.Errorf("eino: node %q: %w", node.ID, err)
			}
			if err := state.writeNodeOutputs(node, values, outputs[node.ID], streamed); err != nil {
				return nil, err
			}
			return map[string]any{node.ID: true}, nil
		})
		if err := graph.AddLambdaNode(node.ID, lambda); err != nil {
			return nil, fmt.Errorf("eino: add node %q: %w", node.ID, err)
		}
	}
	for _, edge := range definition.Edges {
		if err := graph.AddEdge(edge.From, edge.To); err != nil {
			return nil, fmt.Errorf("eino: add edge %s -> %s: %w", edge.From, edge.To, err)
		}
	}
	for _, branch := range definition.Branches {
		destinations := map[string]bool{branch.Default: true}
		for _, route := range branch.Routes {
			destinations[route.To] = true
		}
		if branch.Mode == BranchFirstMatch {
			einoBranch := compose.NewGraphBranch(func(ctx context.Context, _ map[string]any) (string, error) {
				state, err := graphState(ctx)
				if err != nil {
					return "", err
				}
				snapshot, err := state.snapshot()
				if err != nil {
					return "", err
				}
				for _, route := range branch.Routes {
					matched, err := evaluatePredicate(route.When, snapshot)
					if err != nil {
						return "", err
					}
					if matched {
						return route.To, nil
					}
				}
				return branch.Default, nil
			}, destinations)
			if err := graph.AddBranch(branch.From, einoBranch); err != nil {
				return nil, fmt.Errorf("eino: add branch from %q: %w", branch.From, err)
			}
		} else {
			einoBranch := compose.NewGraphMultiBranch(func(ctx context.Context, _ map[string]any) (map[string]bool, error) {
				state, err := graphState(ctx)
				if err != nil {
					return nil, err
				}
				snapshot, err := state.snapshot()
				if err != nil {
					return nil, err
				}
				selected := make(map[string]bool)
				for _, route := range branch.Routes {
					matched, err := evaluatePredicate(route.When, snapshot)
					if err != nil {
						return nil, err
					}
					if matched {
						selected[route.To] = true
					}
				}
				if len(selected) == 0 {
					selected[branch.Default] = true
				}
				return selected, nil
			}, destinations)
			if err := graph.AddBranch(branch.From, einoBranch); err != nil {
				return nil, fmt.Errorf("eino: add multi-branch from %q: %w", branch.From, err)
			}
		}
	}
	options := []compose.GraphCompileOption{compose.WithGraphName(definition.Name)}
	if definition.Compile.MaxRunSteps > 0 {
		options = append(options, compose.WithMaxRunSteps(definition.Compile.MaxRunSteps))
	}
	if definition.Compile.NodeTriggerMode == NodeTriggerAllPredecessor {
		options = append(options, compose.WithNodeTriggerMode(compose.AllPredecessor))
	} else {
		options = append(options, compose.WithNodeTriggerMode(compose.AnyPredecessor))
	}
	if len(definition.Compile.FanIn) > 0 {
		fanIn := make(map[string]compose.FanInMergeConfig, len(definition.Compile.FanIn))
		for node, value := range definition.Compile.FanIn {
			fanIn[node] = compose.FanInMergeConfig{StreamMergeWithSourceEOF: value.StreamMergeWithSourceEOF}
		}
		options = append(options, compose.WithFanInMergeConfig(fanIn))
	}
	runnable, err := graph.Compile(ctx, options...)
	if err != nil {
		return nil, fmt.Errorf("eino: compile %s: %w", path, err)
	}
	return &compiledGraph{
		definition: definition, runnable: runnable, fields: fields, primary: primary,
	}, nil
}

func addNativeComponentNode(
	ctx context.Context,
	config *normalizedConfig,
	node NodeDefinition,
	published []OutputDefinition,
) (compose.AnyGraph, error) {
	stateOption := compose.WithGenLocalState(func(ctx context.Context) *runState {
		state, _ := ctx.Value(runStateContextKey{}).(*runState)
		return state
	})
	switch {
	case node.Prompt != nil:
		template, err := buildPrompt(*node.Prompt)
		if err != nil {
			return nil, fmt.Errorf("eino: build Prompt node %q: %w", node.ID, err)
		}
		graph := compose.NewGraph[map[string]any, map[string]any](stateOption)
		prepare := compose.InvokableLambda(func(ctx context.Context, _ map[string]any) (map[string]any, error) {
			state, err := graphState(ctx)
			if err != nil {
				return nil, err
			}
			return state.nodeInputs(ctx, node.Inputs)
		})
		if err := graph.AddLambdaNode("prepare", prepare); err != nil {
			return nil, err
		}
		post := compose.WithStatePostHandler(func(
			_ context.Context,
			messages []*schema.Message,
			state *runState,
		) ([]*schema.Message, error) {
			if err := state.writeNodeOutputs(
				node,
				map[string]any{"messages": messages},
				published,
				nil,
			); err != nil {
				return nil, err
			}
			return messages, nil
		})
		if err := graph.AddChatTemplateNode("component", template, post); err != nil {
			return nil, err
		}
		finish := compose.InvokableLambda(func(_ context.Context, _ []*schema.Message) (map[string]any, error) {
			return map[string]any{node.ID: true}, nil
		})
		if err := graph.AddLambdaNode("finish", finish); err != nil {
			return nil, err
		}
		if err := addNativeEdges(graph); err != nil {
			return nil, err
		}
		return graph, nil
	case node.ChatModel != nil:
		component, err := config.Components.ResolveChatModel(ctx, node.ChatModel.Model)
		if err != nil {
			return nil, fmt.Errorf("eino: resolve ChatModel %q: %w", node.ChatModel.Model, err)
		}
		if component == nil {
			return nil, fmt.Errorf("eino: ChatModel %q resolved nil", node.ChatModel.Model)
		}
		options := make([]model.Option, 0, 2)
		if node.ChatModel.Temperature != nil {
			options = append(options, model.WithTemperature(*node.ChatModel.Temperature))
		}
		if node.ChatModel.MaxTokens != nil {
			options = append(options, model.WithMaxTokens(*node.ChatModel.MaxTokens))
		}
		graph := compose.NewGraph[map[string]any, map[string]any](stateOption)
		prepare := compose.InvokableLambda(func(ctx context.Context, _ map[string]any) ([]*schema.Message, error) {
			state, err := graphState(ctx)
			if err != nil {
				return nil, err
			}
			inputs, err := state.nodeInputs(ctx, node.Inputs)
			if err != nil {
				return nil, err
			}
			messages, ok := inputs["messages"].([]*schema.Message)
			if !ok {
				return nil, fmt.Errorf("eino: ChatModel requires messages input")
			}
			// An agent-initiated turn has no user text. A Prompt may still
			// render an empty user placeholder; omit content-free messages
			// instead of sending an invalid user message to the model.
			messages = slices.DeleteFunc(messages, func(message *schema.Message) bool {
				return message != nil && message.Role == schema.User && message.Content == "" &&
					len(message.MultiContent) == 0 && len(message.UserInputMultiContent) == 0 &&
					len(message.AssistantGenMultiContent) == 0 && len(message.ToolCalls) == 0 && message.ToolCallID == ""
			})
			return messages, nil
		})
		if err := graph.AddLambdaNode("prepare", prepare); err != nil {
			return nil, err
		}
		if node.ChatModel.DiscardResponse {
			// The raw component never sees tool definitions or an invoker. Each
			// chunk is consumed privately, including unsolicited provider calls.
			schedule := compose.InvokableLambda(func(ctx context.Context, messages []*schema.Message) (map[string]any, error) {
				config.discardModel(ctx, func(task context.Context) error {
					return drainModelResponse(task, component, messages, options...)
				})
				return map[string]any{node.ID: true}, nil
			})
			if err := graph.AddLambdaNode("discard", schedule); err != nil {
				return nil, err
			}
			for _, edge := range [][2]string{{compose.START, "prepare"}, {"prepare", "discard"}, {"discard", compose.END}} {
				if err := graph.AddEdge(edge[0], edge[1]); err != nil {
					return nil, err
				}
			}
			return graph, nil
		}
		adapted := &streamingChatModel{
			component: component, options: options, node: node, published: published,
			toolInvoker: config.ToolInvoker, verifyToolResponse: config.VerifyToolResponse,
			maxReplyBytes:     config.Limits.MaxOutputBytes,
			recoverToolErrors: config.RecoverToolErrors,
		}
		if output := node.ChatModel.StructuredOutput; output != nil {
			if _, ok := component.(StructuredChatModel); !ok {
				return nil, fmt.Errorf("eino: ChatModel %q does not support structured output", node.ChatModel.Model)
			}
			adapted.structuredSchema, err = output.resolve()
			if err != nil {
				return nil, fmt.Errorf("eino: structured output: %w", err)
			}
		}
		post := compose.WithStatePostHandler(func(
			_ context.Context,
			message *schema.Message,
			state *runState,
		) (*schema.Message, error) {
			outputs := make(map[string]any, len(node.Outputs))
			streamed := make(map[string]bool)
			if _, requested := node.Outputs["text"]; requested {
				if message == nil || message.Content == "" {
					return nil, fmt.Errorf("eino: ChatModel returned no text")
				}
				outputs["text"] = message.Content
				streamed[node.Outputs["text"]] = true
			}
			if _, requested := node.Outputs["messages"]; requested {
				if message == nil {
					return nil, fmt.Errorf("eino: ChatModel returned no message")
				}
				outputs["messages"] = []*schema.Message{message}
			}
			if err := state.writeNodeOutputs(node, outputs, published, streamed); err != nil {
				return nil, err
			}
			return message, nil
		})
		if err := graph.AddChatModelNode("component", adapted, post); err != nil {
			return nil, err
		}
		finish := compose.InvokableLambda(func(_ context.Context, _ *schema.Message) (map[string]any, error) {
			return map[string]any{node.ID: true}, nil
		})
		if err := graph.AddLambdaNode("finish", finish); err != nil {
			return nil, err
		}
		if err := addNativeEdges(graph); err != nil {
			return nil, err
		}
		return graph, nil
	case node.Retriever != nil:
		component, err := config.Components.ResolveRetriever(ctx, node.Retriever.Retriever)
		if err != nil {
			return nil, fmt.Errorf("eino: resolve Retriever %q: %w", node.Retriever.Retriever, err)
		}
		if component == nil {
			return nil, fmt.Errorf("eino: Retriever %q resolved nil", node.Retriever.Retriever)
		}
		graph := compose.NewGraph[map[string]any, map[string]any](stateOption)
		prepare := compose.InvokableLambda(func(ctx context.Context, _ map[string]any) (string, error) {
			state, err := graphState(ctx)
			if err != nil {
				return "", err
			}
			value, err := state.binding(ctx, node.Retriever.Query)
			if err != nil {
				return "", err
			}
			query, ok := value.(string)
			if !ok {
				return "", fmt.Errorf("eino: Retriever query is not text")
			}
			return query, nil
		})
		if err := graph.AddLambdaNode("prepare", prepare); err != nil {
			return nil, err
		}
		post := compose.WithStatePostHandler(func(
			_ context.Context,
			documents []*schema.Document,
			state *runState,
		) ([]*schema.Document, error) {
			if err := state.writeNodeOutputs(
				node,
				map[string]any{"documents": documents},
				published,
				nil,
			); err != nil {
				return nil, err
			}
			return documents, nil
		})
		adapted := &configuredRetriever{component: component, topK: node.Retriever.TopK}
		if err := graph.AddRetrieverNode("component", adapted, post); err != nil {
			return nil, err
		}
		finish := compose.InvokableLambda(func(_ context.Context, _ []*schema.Document) (map[string]any, error) {
			return map[string]any{node.ID: true}, nil
		})
		if err := graph.AddLambdaNode("finish", finish); err != nil {
			return nil, err
		}
		if err := addNativeEdges(graph); err != nil {
			return nil, err
		}
		return graph, nil
	default:
		return nil, nil
	}
}

func addNativeEdges(graph *compose.Graph[map[string]any, map[string]any]) error {
	for _, edge := range [][2]string{
		{compose.START, "prepare"},
		{"prepare", "component"},
		{"component", "finish"},
		{"finish", compose.END},
	} {
		if err := graph.AddEdge(edge[0], edge[1]); err != nil {
			return err
		}
	}
	return nil
}

type streamingChatModel struct {
	component          model.BaseChatModel
	options            []model.Option
	node               NodeDefinition
	published          []OutputDefinition
	toolInvoker        genx.ToolInvoker
	verifyToolResponse func(context.Context, genx.ToolConversation, string) (string, error)
	recoverToolErrors  bool
	maxReplyBytes      int
	structuredSchema   *jsonschema.Resolved
}

func (chatModel *streamingChatModel) Generate(
	ctx context.Context,
	input []*schema.Message,
	options ...model.Option,
) (*schema.Message, error) {
	state, err := graphState(ctx)
	if err != nil {
		return nil, err
	}
	if chatModel.structuredSchema != nil {
		return chatModel.generateStructured(ctx, state, input, options...)
	}
	callState := toolrun.FromContext(ctx)
	if callState == nil {
		callState = toolrun.New(chatModel.toolInvoker, 0)
	}
	messages := cloneMessages(input)
	inputMessageCount := len(messages)
	corrections := 0
	exhaustedRetries := 0
	var availabilityMessage *schema.Message
	var content strings.Builder
	textField := chatModel.node.Outputs["text"]
	var noticeAlias, startAlias string
	startNotice := chatModel.node.ChatModel.ToolStartNotice
	if startNotice != nil {
		startAlias = startNotice.ToolAlias
	}
	notice := chatModel.node.ChatModel.ToolWaitNotice
	if notice != nil {
		noticeAlias = notice.ToolAlias
	}
	noticeScheduled := false
	startNoticeSent := false
	// A turn-scoped notice keeps timing across later model rounds and tools
	// until reply text is published, so it covers the whole silent tool chain.
	var turnNotice *turnWaitNotice
	if notice != nil && notice.Scope == ToolWaitNoticeScopeTurn {
		turnNotice = &turnWaitNotice{}
		defer func() { _ = turnNotice.finish() }()
	}
	for {
		invoker := chatModel.toolInvoker
		exhausted := chatModel.recoverToolErrors && callState != nil && callState.Exhausted()
		if exhausted {
			invoker = nil
		}
		tools, noticeTool, startTool, toolErr := einoToolCatalog(ctx, invoker, noticeAlias, startAlias)
		if toolErr != nil {
			return nil, toolErr
		}
		if chatModel.toolInvoker != nil {
			messages = slices.DeleteFunc(messages, func(entry *schema.Message) bool {
				return availabilityMessage != nil && entry == availabilityMessage
			})
			if len(tools) == 0 {
				availabilityMessage = &schema.Message{Role: schema.System, Name: "tool_availability", Content: "No Tools are currently available for this turn. You cannot execute an operation through a missing or unavailable Tool. Explain that the requested operation was not completed; do not claim success, promise an upcoming invocation, invent function names, or output tool-call markup. Ordinary conversation and knowledge answers remain possible."}
				if exhausted {
					availabilityMessage.Content = "The tool call limit for this turn has been reached. Do not call any more tools. Answer using only confirmed results and explain any incomplete operation."
				}
				messages = append(messages, availabilityMessage)
			}
		}
		callOptions := append(slices.Clone(chatModel.options), options...)
		if chatModel.toolInvoker != nil {
			callOptions = append(callOptions, model.WithTools(tools))
		}
		reader, streamErr := chatModel.component.Stream(ctx, messages, callOptions...)
		if streamErr != nil {
			return nil, streamErr
		}
		before := content.Len()
		chunks, streamErr := chatModel.receiveRound(reader, state, textField, &content, chatModel.verifyToolResponse == nil, turnNotice)
		reader.Close()
		if errors.Is(streamErr, genx.ErrInvalidToolArguments) && ctx.Err() == nil {
			// A malformed proposal has no valid call/result pair. Feed the error
			// back without inventing a ToolCall or sending the invalid payload.
			// Never replay a round whose reply has already reached the user.
			retry := chatModel.verifyToolResponse != nil && corrections < 2
			if chatModel.recoverToolErrors {
				retry = len(tools) != 0 && corrections == 0 && content.Len() == before
			}
			if retry {
				corrections++
				messages = append(messages, &schema.Message{Role: schema.System, Name: "tool_argument_feedback",
					Content: `{"error":{"code":"invalid_arguments","message":"The previous Tool proposal contained invalid JSON and was not executed. Retry with one valid JSON object under the selected Tool schema. Preserve successful results. Do not repeat completed operations, guess missing values or claim success without a successful Tool result."}}`})
				continue
			}
		}
		if streamErr != nil {
			return nil, streamErr
		}
		message, concatErr := schema.ConcatMessages(chunks)
		if concatErr != nil {
			return nil, concatErr
		}
		if message == nil {
			return nil, fmt.Errorf("eino: ChatModel returned no message")
		}
		// Streaming adapters can omit the role on text-only deltas. This is a
		// ChatModel response, so its assembled continuation is an assistant.
		if message.Role == "" {
			message.Role = schema.Assistant
		}
		if len(message.ToolCalls) == 0 {
			if chatModel.verifyToolResponse != nil {
				user, err := state.inputText(ctx)
				if err != nil {
					return nil, err
				}
				conversation := toolConversation(messages, inputMessageCount, user)
				feedback, err := chatModel.verifyToolResponse(ctx, conversation, message.Content)
				if err != nil {
					return nil, fmt.Errorf("eino: verify Tool response: %w", err)
				}
				if feedback != "" {
					if corrections >= 2 {
						return nil, fmt.Errorf("eino: Tool response verification corrections exhausted")
					}
					corrections++
					// GenX keeps system instructions in its prompt section. Appending
					// the rejected assistant draft would therefore leave a model
					// message last on the wire, inviting empty assistant continuation
					// instead of regeneration of the current user/Tool-result turn.
					messages = append(messages, &schema.Message{Role: schema.System, Name: "tool_response_feedback", Content: "The previous assistant draft was rejected and was not shown to the user. " + feedback + " Re-evaluate the actual user request using current Tool results. Do not repeat completed operations, invent authorization, or substitute another target."})
					continue
				}
				if err := turnNotice.finish(); err != nil {
					return nil, err
				}
				if err := chatModel.publishText(state, textField, &content, message.Content); err != nil {
					return nil, err
				}
			}
			if err := turnNotice.finish(); err != nil {
				return nil, err
			}
			message.Content = content.String()
			return message, nil
		}
		if callState == nil {
			return nil, fmt.Errorf("eino: ChatModel returned ToolCalls but ToolInvoker is not configured")
		}
		if exhausted {
			if content.Len() > before {
				if err := turnNotice.finish(); err != nil {
					return nil, err
				}
				message.Content = content.String()
				message.ToolCalls = nil
				return message, nil
			}
			if exhaustedRetries < 2 && canRejectToolCalls(message.ToolCalls, messages) {
				exhaustedRetries++
				messages = append(messages, message)
				for _, call := range message.ToolCalls {
					messages = append(messages, &schema.Message{
						Role:       schema.Tool,
						Content:    toolLimitReachedResult,
						ToolCallID: call.ID,
						ToolName:   call.Function.Name,
					})
				}
				continue
			}
		}
		priorCount := len(messages)
		messages = append(messages, message)
		for idx, call := range message.ToolCalls {
			user, err := state.inputText(ctx)
			if err != nil {
				return nil, err
			}
			conversation := toolConversation(messages, inputMessageCount, user)
			invokeCtx := genx.WithToolConversation(ctx, conversation)
			toolCall := genx.ToolCall{
				ID: call.ID,
				FuncCall: &genx.FuncCall{
					Name: call.Function.Name, Arguments: call.Function.Arguments,
				},
			}
			var stopNotice func() (bool, error)
			if turnNotice != nil && noticeTool != "" && call.Function.Name == noticeTool {
				turnNotice.start(ctx, notice.Delay, func() error {
					return chatModel.publishToolNotice(state, textField, notice.Messages)
				})
			} else if turnNotice == nil && !noticeScheduled && noticeTool != "" && call.Function.Name == noticeTool {
				noticeScheduled = true
				stopNotice = scheduleToolWaitNotice(ctx, notice.Delay, func() error {
					return chatModel.publishToolNotice(state, textField, notice.Messages)
				})
			}
			var onStart func() func() error
			if !startNoticeSent && startTool != "" && call.Function.Name == startTool {
				onStart = func() func() error {
					// The invoker calls this synchronously after admitting the tool call.
					startNoticeSent = true
					published := make(chan error, 1)
					go func() {
						if err := turnNotice.finish(); err != nil {
							published <- err
							return
						}
						if err := ctx.Err(); err != nil {
							published <- err
							return
						}
						published <- chatModel.publishToolNotice(state, textField, startNotice.Messages)
					}()
					return func() error { return <-published }
				}
			}
			result, callErr := callState.InvokeWithStart(invokeCtx, toolCall, onStart)
			var noticeErr error
			if stopNotice != nil {
				_, noticeErr = stopNotice()
			}
			if noticeErr != nil {
				return nil, errors.Join(callErr, noticeErr)
			}
			if !exhausted && chatModel.recoverToolErrors && errors.Is(callErr, toolrun.ErrCallLimit) && canRejectToolCalls(message.ToolCalls[idx:], messages[:priorCount], messages[priorCount+1:]) {
				for _, remaining := range message.ToolCalls[idx:] {
					messages = append(messages, &schema.Message{
						Role:       schema.Tool,
						Content:    toolLimitReachedResult,
						ToolCallID: remaining.ID,
						ToolName:   remaining.Function.Name,
					})
				}
				break
			}
			if callErr != nil {
				return nil, callErr
			}
			messages = append(messages, &schema.Message{
				Role: schema.Tool, Content: result.Result,
				ToolCallID: result.ID, ToolName: call.Function.Name,
			})
		}
	}
}

const toolLimitReachedResult = `{"error":{"code":"tool_limit_reached","message":"The tool call limit for this turn has been reached. Do not call any more tools. Answer the user directly in plain text using only confirmed results."}}`

func canRejectToolCalls(calls []schema.ToolCall, priorGroups ...[]*schema.Message) bool {
	if len(calls) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(calls))
	for _, group := range priorGroups {
		for _, entry := range group {
			if entry == nil {
				continue
			}
			if id := strings.TrimSpace(entry.ToolCallID); id != "" {
				seen[id] = struct{}{}
			}
			for _, call := range entry.ToolCalls {
				if id := strings.TrimSpace(call.ID); id != "" {
					seen[id] = struct{}{}
				}
			}
		}
	}
	for _, call := range calls {
		id := strings.TrimSpace(call.ID)
		if id == "" || strings.TrimSpace(call.Function.Name) == "" {
			return false
		}
		if _, exists := seen[id]; exists {
			return false
		}
		seen[id] = struct{}{}
	}
	return true
}

func (chatModel *streamingChatModel) receiveRound(
	reader *schema.StreamReader[*schema.Message],
	state *runState,
	textField string,
	content *strings.Builder,
	publish bool,
	notice *turnWaitNotice,
) ([]*schema.Message, error) {
	var chunks []*schema.Message
	textBytes := 0
	for {
		chunk, err := reader.Recv()
		if err != nil && isStreamEnd(err) {
			return chunks, nil
		}
		if err != nil {
			return nil, err
		}
		if chunk == nil {
			continue
		}
		if !publish {
			textBytes += len(chunk.Content)
			if chatModel.maxReplyBytes > 0 && textBytes > chatModel.maxReplyBytes {
				return nil, fmt.Errorf("eino: buffered model reply exceeds MaxOutputBytes")
			}
		}
		chunks = append(chunks, chunk)
		if publish {
			if chunk.Content != "" {
				// Reply text ends the silent period; wait for an in-flight notice first.
				if err := notice.finish(); err != nil {
					return nil, err
				}
			}
			if err := chatModel.publishText(state, textField, content, chunk.Content); err != nil {
				return nil, err
			}
		}
	}
}

func toolConversation(messages []*schema.Message, inputMessageCount int, currentUser string) genx.ToolConversation {
	conversation := genx.ToolConversation{CurrentUser: currentUser}
	proposals := map[string]schema.FunctionCall{}
	for index, entry := range messages {
		if index == inputMessageCount {
			conversation.ContinuationStart = len(conversation.Messages)
		}
		if entry == nil {
			continue
		}
		observation := genx.ToolConversationMessage{Role: string(entry.Role), Content: entry.Content, Name: entry.ToolName}
		if proposal, ok := proposals[entry.ToolCallID]; entry.Role == schema.Tool && ok && proposal.Name == entry.ToolName {
			// Correlate using the native ID before dropping provider metadata.
			// Names alone cannot distinguish multiple calls of the same Tool.
			observation.Arguments = json.RawMessage(proposal.Arguments)
		}
		conversation.Messages = append(conversation.Messages, observation)
		for _, proposal := range entry.ToolCalls {
			if entry.Role == schema.Assistant && proposal.ID != "" {
				proposals[proposal.ID] = proposal.Function
			}
			conversation.Messages = append(conversation.Messages, genx.ToolConversationMessage{Role: "assistant_tool_proposal", Name: proposal.Function.Name, Arguments: json.RawMessage(proposal.Function.Arguments)})
		}
	}
	if inputMessageCount == len(messages) {
		conversation.ContinuationStart = len(conversation.Messages)
	}
	return conversation
}

// publishText appends reply text to the node content and streams it to the
// outputs published from the node's text field.
func (chatModel *streamingChatModel) publishText(state *runState, textField string, content *strings.Builder, text string) error {
	if text == "" {
		return nil
	}
	content.WriteString(text)
	for _, output := range chatModel.published {
		if output.Field == textField {
			if err := state.emit(output, text); err != nil {
				return err
			}
		}
	}
	return nil
}

func (chatModel *streamingChatModel) Stream(
	ctx context.Context,
	input []*schema.Message,
	options ...model.Option,
) (*schema.StreamReader[*schema.Message], error) {
	if chatModel.toolInvoker == nil && chatModel.structuredSchema == nil {
		return chatModel.component.Stream(
			ctx,
			input,
			append(slices.Clone(chatModel.options), options...)...,
		)
	}
	message, err := chatModel.Generate(ctx, input, options...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{message}), nil
}

type configuredRetriever struct {
	component retriever.Retriever
	topK      int
}

func (configured *configuredRetriever) Retrieve(
	ctx context.Context,
	query string,
	options ...retriever.Option,
) ([]*schema.Document, error) {
	options = append([]retriever.Option{retriever.WithTopK(configured.topK)}, options...)
	return configured.component.Retrieve(ctx, query, options...)
}

func graphState(ctx context.Context) (*runState, error) {
	var state *runState
	if err := compose.ProcessState(ctx, func(_ context.Context, current *runState) error {
		state = current
		return nil
	}); err != nil {
		return nil, err
	}
	if state == nil {
		return nil, fmt.Errorf("eino: Graph state is nil")
	}
	return state, nil
}

func (graph *compiledGraph) execute(ctx context.Context, state *runState) error {
	if state == nil {
		return fmt.Errorf("eino: run State is required")
	}
	ctx = context.WithValue(ctx, runStateContextKey{}, state)
	_, err := graph.runnable.Invoke(ctx, map[string]any{"start": true})
	if err != nil {
		return err
	}
	return state.required()
}

func validateResolvedLambda(node NodeDefinition, resolved ResolvedLambda, fields map[string]StateField) error {
	if resolved.Lambda == nil {
		return fmt.Errorf("eino: Lambda %q resolved nil", node.Lambda.Lambda)
	}
	if len(resolved.Inputs) == 0 || len(resolved.Outputs) == 0 {
		return fmt.Errorf("eino: Lambda %q requires input and output schemas", node.Lambda.Lambda)
	}
	if len(resolved.Inputs) != len(node.Inputs) || len(resolved.Outputs) != len(node.Outputs) {
		return fmt.Errorf("eino: Lambda %q port schema does not match node %q", node.Lambda.Lambda, node.ID)
	}
	fieldTypes := make(map[string]StateType, len(fields))
	for name, field := range fields {
		fieldTypes[name] = field.Type
	}
	for port, binding := range node.Inputs {
		expected, ok := resolved.Inputs[port]
		if !ok {
			return fmt.Errorf("eino: Lambda %q missing input %q", node.Lambda.Lambda, port)
		}
		if !validStateType(expected) {
			return fmt.Errorf("eino: Lambda %q input %q has unsupported type %q", node.Lambda.Lambda, port, expected)
		}
		actual, err := bindingStateType(binding, fieldTypes)
		if err != nil {
			return err
		}
		if actual != expected {
			return fmt.Errorf("eino: Lambda %q input %q requires %s, got %s", node.Lambda.Lambda, port, expected, actual)
		}
	}
	for port, field := range node.Outputs {
		expected, ok := resolved.Outputs[port]
		if !ok {
			return fmt.Errorf("eino: Lambda %q missing output %q", node.Lambda.Lambda, port)
		}
		if !validStateType(expected) {
			return fmt.Errorf("eino: Lambda %q output %q has unsupported type %q", node.Lambda.Lambda, port, expected)
		}
		if actual := fields[field].Type; actual != expected {
			return fmt.Errorf("eino: Lambda %q output %q requires %s, got %s", node.Lambda.Lambda, port, expected, actual)
		}
	}
	return nil
}

func compileNode(
	ctx context.Context,
	config *normalizedConfig,
	node NodeDefinition,
	fields map[string]StateField,
	path string,
) (*compiledNode, error) {
	result := &compiledNode{node: node}
	switch {
	case node.Transform != nil:
		result.run = func(ctx context.Context, state *runState) (map[string]any, map[string]bool, error) {
			inputs, err := state.nodeInputs(ctx, node.Inputs)
			if err != nil {
				return nil, nil, err
			}
			outputs, err := runTransform(*node.Transform, inputs)
			return outputs, nil, err
		}
	case node.Script != nil:
		script, err := compileScript(ctx, *node.Script)
		if err != nil {
			return nil, err
		}
		outputTypes := make(map[string]StateType, len(node.Outputs))
		for port, field := range node.Outputs {
			outputTypes[port] = fields[field].Type
		}
		result.run = func(ctx context.Context, state *runState) (map[string]any, map[string]bool, error) {
			inputs, err := state.nodeInputs(ctx, node.Inputs)
			if err != nil {
				return nil, nil, err
			}
			outputs, err := script.run(ctx, inputs, outputTypes)
			return outputs, nil, err
		}
	case node.Passthrough != nil:
		result.run = func(ctx context.Context, state *runState) (map[string]any, map[string]bool, error) {
			inputs, err := state.nodeInputs(ctx, node.Inputs)
			if err != nil {
				return nil, nil, err
			}
			for port, value := range inputs {
				return map[string]any{port: value}, nil, nil
			}
			return nil, nil, fmt.Errorf("Passthrough has no input")
		}
	case node.MemoryRecall != nil:
		result.run = func(ctx context.Context, state *runState) (map[string]any, map[string]bool, error) {
			memoryConfig := *config.Memory
			memoryConfig.Recall = []RecallDefinition{{
				QueryFrom: node.MemoryRecall.QueryFrom,
				Filters:   node.MemoryRecall.Filters,
				Output:    node.MemoryRecall.Output,
				TopK:      node.MemoryRecall.TopK,
			}}
			memoryConfig.Observe = ObservePolicy{}
			if err := recallMemory(ctx, &memoryConfig, state); err != nil {
				return nil, nil, err
			}
			return nil, nil, nil
		}
	case node.MemoryObserve != nil:
		result.run = func(ctx context.Context, state *runState) (map[string]any, map[string]bool, error) {
			memoryConfig := *config.Memory
			memoryConfig.Recall = nil
			memoryConfig.Observe = ObservePolicy{
				Enabled:           true,
				WaitForCompletion: node.MemoryObserve.WaitForCompletion,
				Facts:             node.MemoryObserve.Facts,
				TextFrom:          node.MemoryObserve.TextFrom,
				TurnsFrom:         node.MemoryObserve.TurnsFrom,
			}
			observationID := strings.Join([]string{state.input.ObservationID, path, node.ID}, ":")
			if err := observeMemory(ctx, &memoryConfig, state, observationID, "", "", false); err != nil {
				return nil, nil, err
			}
			return nil, nil, nil
		}
	case node.Match != nil:
		runner, err := compileMatchNode(ctx, config, node)
		if err != nil {
			return nil, err
		}
		result.run = runner
	case node.Subgraph != nil:
		child, err := buildGraph(ctx, config, node.Subgraph.Graph, path+"."+node.ID)
		if err != nil {
			return nil, err
		}
		result.run = childRunner(node, child)
	case node.Race != nil:
		runner, err := compileRace(ctx, config, node, path)
		if err != nil {
			return nil, err
		}
		result.run = runner
	case node.Batch != nil:
		runner, err := compileBatch(ctx, config, node, path)
		if err != nil {
			return nil, err
		}
		result.run = runner
	default:
		return nil, fmt.Errorf("eino: unsupported node %q", node.ID)
	}
	return result, nil
}

func buildPrompt(config PromptNode) (*prompt.DefaultChatTemplate, error) {
	var format schema.FormatType
	switch config.Format {
	case PromptFString:
		format = schema.FString
	case PromptGoTemplate:
		format = schema.GoTemplate
	case PromptJinja2:
		format = schema.Jinja2
	default:
		return nil, fmt.Errorf("unsupported format %q", config.Format)
	}
	templates := make([]schema.MessagesTemplate, 0, len(config.Messages))
	for _, message := range config.Messages {
		if message.Placeholder != "" {
			if message.Role != "" || message.Template != "" {
				return nil, fmt.Errorf("placeholder cannot also define Role or Template")
			}
			templates = append(templates, schema.MessagesPlaceholder(message.Placeholder, message.Optional))
			continue
		}
		template, err := messageForRole(message.Role, message.Template)
		if err != nil {
			return nil, err
		}
		templates = append(templates, template)
	}
	return prompt.FromMessages(format, templates...), nil
}

func childRunner(node NodeDefinition, child *compiledGraph) func(context.Context, *runState) (map[string]any, map[string]bool, error) {
	return func(ctx context.Context, parent *runState) (map[string]any, map[string]bool, error) {
		inputs, err := parent.nodeInputs(ctx, node.Inputs)
		if err != nil {
			return nil, nil, err
		}
		childState, err := newRunState(child.fields, graphInputFromNodeInputs(inputs, parent.input, parent.input.ObservationID), inputs, &captureEmitter{})
		if err != nil {
			return nil, nil, err
		}
		capture := &captureEmitter{values: make(map[string]any)}
		childState.emitter = capture
		if err := child.execute(ctx, childState); err != nil {
			return nil, nil, err
		}
		return maps.Clone(capture.values), nil, nil
	}
}

// graphInputFromNodeInputs builds a child Graph input. The safety fence is a
// run-wide host value rather than node data, so children inherit it.
func graphInputFromNodeInputs(inputs map[string]any, parent graphInput, observationID string) graphInput {
	result := graphInput{ObservationID: observationID, SafetyFence: parent.SafetyFence}
	if text, ok := inputs["text"].(string); ok {
		result.Text = text
	}
	if messages, ok := inputs["messages"].([]*schema.Message); ok {
		result.Messages = messages
	}
	if parts, ok := inputs["parts"].([]any); ok {
		result.Parts = parts
	}
	return result
}

type captureEmitter struct {
	values map[string]any
}

func (emitter *captureEmitter) Emit(output OutputDefinition, value any) error {
	if emitter.values == nil {
		emitter.values = make(map[string]any)
	}
	current, exists := emitter.values[output.Name]
	if text, ok := value.(string); ok && exists {
		emitter.values[output.Name] = current.(string) + text
	} else {
		emitter.values[output.Name] = value
	}
	return nil
}
