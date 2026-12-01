package eino

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/adminhttp"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/ai/peergenx"
)

func TestGenXModelContextSendsUserAudioPartsAsBlobs(t *testing.T) {
	t.Parallel()
	context, err := genXModelContext([]*schema.Message{
		schema.SystemMessage("be brief"),
		schema.UserMessage("earlier"),
		schema.AssistantMessage("reply", nil),
		schema.UserMessage("unanswered"),
		{Role: schema.User, Content: "current transcript", UserInputMultiContent: testAudioParts("audio/opus", []byte{1}, []byte{2, 3})},
		schema.UserMessage("next turn"),
	})
	if err != nil {
		t.Fatalf("genXModelContext() error = %v", err)
	}
	var messages []*genx.Message
	for message := range context.Messages() {
		messages = append(messages, message)
	}
	if len(messages) != 5 {
		t.Fatalf("messages = %d, want 5 separate turns", len(messages))
	}
	contents, ok := messages[3].Payload.(genx.Contents)
	if !ok || messages[3].Role != genx.RoleUser || len(contents) != 3 || contents[0] != genx.Text("current transcript") {
		t.Fatalf("audio user message = %#v", messages[3])
	}
	for index, want := range [][]byte{{1}, {2, 3}} {
		blob, ok := contents[index+1].(*genx.Blob)
		if !ok || blob.MIMEType != "audio/opus" || !bytes.Equal(blob.Data, want) {
			t.Fatalf("audio part %d = %#v", index, contents[index])
		}
	}
}

func TestUserAudioBlobsRejectsUnusableParts(t *testing.T) {
	t.Parallel()
	for _, parts := range [][]schema.MessageInputPart{
		{{Type: schema.ChatMessagePartTypeImageURL}},
		{{Type: schema.ChatMessagePartTypeAudioURL, Audio: &schema.MessageInputAudio{}}},
	} {
		if _, err := userAudioBlobs(parts); err == nil {
			t.Fatalf("userAudioBlobs(%#v) accepted unusable audio", parts)
		}
	}
}

type einoStreamGenerator struct {
	chunks []*genx.MessageChunk
}

func (g einoStreamGenerator) GenerateStream(_ context.Context, _ string, mctx genx.ModelContext) (genx.Stream, error) {
	builder := genx.NewGrowableStreamBuilder(mctx, 4)
	if err := builder.Add(g.chunks...); err != nil {
		return nil, err
	}
	if err := builder.Done(genx.Usage{}); err != nil {
		return nil, err
	}
	return builder.Stream(), nil
}

func (einoStreamGenerator) Invoke(context.Context, string, genx.ModelContext, *genx.FuncTool) (genx.Usage, *genx.FuncCall, error) {
	return genx.Usage{}, nil, errors.New("not used")
}

func TestFactoryAudioInputPath(t *testing.T) {
	t.Parallel()
	asr, model := apitypes.AudioInputPathAsr, apitypes.AudioInputPathModel
	for _, test := range []struct {
		name                                       string
		requested                                  apitypes.EinoWorkflowSpecAudioInput
		legacyASR                                  bool
		asrModel                                   string
		textModel, realtime, textLogic, extraModel bool
		gemini, paddedText                         bool
		want                                       apitypes.AudioInputPath
		wantErr                                    string
	}{
		{name: "audio input requires Profile ASR"},
		{name: "legacy Workflow ASR slot is ignored", legacyASR: true},
		{name: "PTT audio input with sideband ASR", asrModel: "asr", want: model},
		{name: "explicit native functions retain original audio", requested: apitypes.EinoWorkflowSpecAudioInputModel, textLogic: true, asrModel: "asr", want: model},
		{name: "explicit native multiple models", requested: apitypes.EinoWorkflowSpecAudioInputModel, textLogic: true, extraModel: true, asrModel: "asr", want: model},
		{name: "explicit recognition path", requested: apitypes.EinoWorkflowSpecAudioInputAsr, asrModel: "asr", want: asr},
		{name: "native rejects text only model", requested: apitypes.EinoWorkflowSpecAudioInputModel, textModel: true, asrModel: "asr", wantErr: "audio-capable"},
		{name: "native requires Profile ASR", requested: apitypes.EinoWorkflowSpecAudioInputModel, wantErr: "Profile ASR"},
		{name: "native rejects realtime", requested: apitypes.EinoWorkflowSpecAudioInputModel, realtime: true, asrModel: "asr", wantErr: "PTT"},
		{name: "legacy slot does not change input", asrModel: "asr", legacyASR: true, want: model},
		{name: "control scripts consume ASR text", textLogic: true, asrModel: "asr", want: asr},
		{name: "text Graph with distinct audio Models", textLogic: true, extraModel: true, asrModel: "asr", want: asr},
		{name: "text Model with Profile ASR", textModel: true, asrModel: "asr", want: asr},
		{name: "Gemini packet audio uses ASR text", gemini: true, asrModel: "asr", want: asr},
		{name: "padded text dependency uses ASR text", paddedText: true, asrModel: "asr", want: asr},
		{name: "invalid Profile ASR never falls back", asrModel: "audio-llm", wantErr: "is not a transformer"},
		{name: "realtime requires Profile ASR", realtime: true},
		{name: "Profile realtime ASR", asrModel: "asr", realtime: true, want: asr},
		{name: "text only without ASR", textModel: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			spec := einoFactorySpec(t)
			spec.Workflow.Spec.Eino = audioTranscriptSpec(t)
			if test.paddedText {
				var prompt apitypes.EinoNode
				if err := json.Unmarshal([]byte(`{"id":"prompt","type":"prompt","inputs":{"question":{"from":" input.text "},"audio":{"from":" input.messages "}},"outputs":{"messages":"messages"},"messages":[{"role":"user","template":"{question}"},{"placeholder":"audio"}],"format":"f_string"}`), &prompt); err != nil {
					t.Fatal(err)
				}
				public := spec.Workflow.Spec.Eino
				public.Graph.State.Fields = append(public.Graph.State.Fields, apitypes.EinoStateField{Name: "messages", Type: apitypes.EinoStateFieldTypeMessages, Merge: apitypes.EinoStateFieldMergeReplace})
				public.Graph.Nodes = append([]apitypes.EinoNode{prompt}, public.Graph.Nodes...)
				var chat apitypes.EinoChatModelNode
				chat, err := public.Graph.Nodes[1].AsEinoChatModelNode()
				if err != nil {
					t.Fatal(err)
				}
				(*chat.Inputs)["messages"] = apitypes.EinoBinding{From: "messages"}
				if err := public.Graph.Nodes[1].FromEinoChatModelNode(chat); err != nil {
					t.Fatal(err)
				}
				public.Graph.Edges = []apitypes.EinoEdge{{From: "start", To: "prompt"}, {From: "prompt", To: "answer"}, {From: "answer", To: "end"}}
			}
			if test.textLogic {
				spec.Workflow.Spec.Eino = audioInputControlSpec(t)
				if test.requested == apitypes.EinoWorkflowSpecAudioInputModel {
					// Scripts have a text-only message projection. Keep original audio
					// on the typed input.messages path rather than round-tripping it.
					public := spec.Workflow.Spec.Eino
					control, err := public.Graph.Nodes[0].AsEinoScriptNode()
					if err != nil {
						t.Fatal(err)
					}
					control.Outputs = &map[string]string{"text": "control-text"}
					control.Source = "def run(input):\n  if input[\"text\"] != \"asr heard\":\n    fail(\"wrong transcription\")\n  return {\"text\": input[\"text\"]}\n"
					delete(*control.Inputs, "messages")
					if err := public.Graph.Nodes[0].FromEinoScriptNode(control); err != nil {
						t.Fatal(err)
					}
					public.Graph.State.Fields = append(public.Graph.State.Fields, apitypes.EinoStateField{Name: "control-text", Type: apitypes.EinoStateFieldTypeString, Merge: apitypes.EinoStateFieldMergeReplace})
					answer, err := public.Graph.Nodes[1].AsEinoChatModelNode()
					if err != nil {
						t.Fatal(err)
					}
					(*answer.Inputs)["messages"] = apitypes.EinoBinding{From: "input.messages"}
					if err := public.Graph.Nodes[1].FromEinoChatModelNode(answer); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.extraModel {
				public := spec.Workflow.Spec.Eino
				node, err := public.Graph.Nodes[1].AsEinoChatModelNode()
				if err != nil {
					t.Fatal(err)
				}
				node.Id, node.Model = "other", "other-model"
				var raw apitypes.EinoNode
				if err := raw.FromEinoChatModelNode(node); err != nil {
					t.Fatal(err)
				}
				public.Graph.Nodes = append(public.Graph.Nodes, raw)
				public.Graph.Edges = []apitypes.EinoEdge{{From: "start", To: "control"}, {From: "control", To: "answer"}, {From: "answer", To: "other"}, {From: "other", To: "end"}}
				public.Graph.Outputs[0].Node = "other"
			}
			if test.legacyASR {
				alias := "ignored-legacy-slot"
				spec.Workflow.Spec.Eino.VoiceAdapter = &apitypes.VoiceAdapter{AsrModel: &alias}
			}
			if test.requested != "" {
				spec.Workflow.Spec.Eino.AudioInput = new(test.requested)
			}
			spec.ASRModel = test.asrModel
			if test.realtime {
				spec.Workspace.Parameters = einoWorkspaceParameters(t, apitypes.WorkspaceInputModeRealtime)
			}
			builder := &audioPathBuilder{}
			service := peergenx.New(peergenx.Service{
				Models:          audioPathModels{textModel: test.textModel, gemini: test.gemini},
				Credentials:     einoTTSResources{},
				ProviderTenants: audioPathResources{},
				Builder:         builder,
			})
			agent, err := (Factory{GenX: service}).NewAgent(t.Context(), spec)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("NewAgent() error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewAgent() error = %v", err)
			}
			if closer, ok := agent.(io.Closer); ok {
				defer closer.Close()
			}
			state, err := agent.Status(t.Context())
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if test.want == "" {
				if state.AudioInput != nil {
					t.Fatalf("Status().AudioInput = %q, want absent", *state.AudioInput)
				}
				return
			}
			if state.AudioInput == nil || *state.AudioInput != test.want {
				t.Fatalf("Status().AudioInput = %v, want %q", state.AudioInput, test.want)
			}

			chunks := runAudioTurn(t, agent)
			var transcript, reply strings.Builder
			for _, chunk := range chunks {
				text, ok := chunk.Part.(genx.Text)
				if !ok || chunk.Ctrl == nil {
					continue
				}
				switch chunk.Ctrl.Label {
				case "transcript":
					transcript.WriteString(string(text))
				case "assistant":
					reply.WriteString(string(text))
				}
			}
			heard, asrBuilds := builder.snapshot()
			if test.want == model {
				wantHeard := "audio"

				if heard != wantHeard || asrBuilds != 1 || transcript.String() != "asr heard" || reply.String() != "reply" {
					t.Fatalf("model path: heard %q, ASR builds %d, transcript %q, reply %q", heard, asrBuilds, transcript.String(), reply.String())
				}
				return
			}
			if heard != "asr heard" || asrBuilds != 1 || transcript.String() != "asr heard" || reply.String() != "reply" {
				t.Fatalf("asr path: heard %q, ASR builds %d, transcript %q, reply %q", heard, asrBuilds, transcript.String(), reply.String())
			}
		})
	}
}

// runAudioTurn sends one push-to-talk audio route and returns every output
// chunk of the session.
func runAudioTurn(t testing.TB, agent genx.Transformer) []*genx.MessageChunk {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	input := einoAudioGuardInput()
	output, err := agent.Transform(ctx, input.Stream())
	if err != nil {
		t.Fatalf("Transform() error = %v", err)
	}
	defer output.Close()
	if err := input.Add(
		&genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: "audio/opus", Data: []byte{1, 2}}, Ctrl: &genx.StreamCtrl{StreamID: "speech", BeginOfStream: true}},
		&genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{StreamID: "speech", EndOfStream: true}},
	); err != nil {
		t.Fatal(err)
	}
	if err := input.Done(genx.Usage{}); err != nil {
		t.Fatal(err)
	}
	return einoCollectChunks(t, output)
}

// audioPathModels serves the chat Model of the audio_transcript node and the
// streaming ASR Model.
type audioPathModels struct {
	textModel   bool
	gemini      bool
	textModels  map[string]bool
	resourceIDs map[string]string
}

func (m audioPathModels) GetModel(_ context.Context, request adminhttp.GetModelRequestObject) (adminhttp.GetModelResponseObject, error) {
	model := apitypes.Model{
		Id: request.Id, Kind: apitypes.ModelKindLlm,
		Provider: apitypes.ModelProvider{Kind: apitypes.ModelProviderKindVolcTenant, Id: "volc-main"},
	}
	data := apitypes.VolcTenantModelProviderData{
		ApiMode: apitypes.VolcTenantModelProviderDataApiModeChatCompletions, SupportTextOnly: &m.textModel,
	}
	if value, ok := m.textModels[request.Id]; ok {
		data.SupportTextOnly = &value
	}
	if id := m.resourceIDs[request.Id]; id != "" {
		model.Id = id
	}
	if request.Id == "asr" {
		model.Kind = apitypes.ModelKindAsr
		data = apitypes.VolcTenantModelProviderData{ApiMode: apitypes.VolcTenantModelProviderDataApiModeAsr}
	}
	if err := model.ProviderData.FromVolcTenantModelProviderData(data); err != nil {
		return nil, err
	}
	if m.gemini && request.Id != "asr" {
		model.Provider = apitypes.ModelProvider{Kind: apitypes.ModelProviderKindGeminiTenant, Id: "gemini-main"}
		if err := model.ProviderData.FromGeminiTenantModelProviderData(apitypes.GeminiTenantModelProviderData{SupportTextOnly: new(false)}); err != nil {
			return nil, err
		}
	}
	return adminhttp.GetModel200JSONResponse(model), nil
}

type audioPathResources struct{ einoTTSResources }

func (audioPathResources) GetGeminiTenant(_ context.Context, request adminhttp.GetGeminiTenantRequestObject) (adminhttp.GetGeminiTenantResponseObject, error) {
	return adminhttp.GetGeminiTenant200JSONResponse(apitypes.GeminiTenant{Id: request.Id, CredentialId: "gemini-key"}), nil
}

// audioPathBuilder records what the chat Model received and how often the
// ASR stage was built.
type audioPathBuilder struct {
	mu        sync.Mutex
	heard     string
	asrBuilds int
}

func (b *audioPathBuilder) snapshot() (string, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.heard, b.asrBuilds
}

func (b *audioPathBuilder) BuildGenerator(context.Context, peergenx.GeneratorConfig) (genx.Generator, error) {
	return audioPathGenerator{builder: b}, nil
}

func (b *audioPathBuilder) BuildTransformer(_ context.Context, config peergenx.TransformerConfig) (genx.Transformer, error) {
	if config.Model == nil || config.Model.Kind != apitypes.ModelKindAsr {
		return nil, errors.New("unexpected transformer build")
	}
	b.mu.Lock()
	b.asrBuilds++
	b.mu.Unlock()
	return einoTestTransformer(func(_ context.Context, input genx.Stream) (genx.Stream, error) {
		output := genx.NewGrowableStreamBuilder((&genx.ModelContextBuilder{}).Build(), 4)
		go func() {
			defer input.Close()
			for {
				chunk, err := input.Next()
				if err != nil {
					_ = output.Done(genx.Usage{})
					return
				}
				if !chunk.IsEndOfStream() {
					continue
				}
				streamID := einoChunkStreamID(chunk)
				_ = output.Add(
					&genx.MessageChunk{Role: genx.RoleUser, Name: "transcript", Part: genx.Text("asr heard"), Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "transcript", BeginOfStream: true}},
					&genx.MessageChunk{Role: genx.RoleUser, Name: "transcript", Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "transcript", EndOfStream: true}},
				)
			}
		}()
		return output.Stream(), nil
	}), nil
}

// audioPathGenerator records whether the latest user message carries audio
// or the independent ASR's text, then emits an ordinary reply.
type audioPathGenerator struct {
	builder *audioPathBuilder
}

func (g audioPathGenerator) GenerateStream(_ context.Context, _ string, mctx genx.ModelContext) (genx.Stream, error) {
	heard := ""
	for message := range mctx.Messages() {
		if message.Role != genx.RoleUser {
			continue
		}
		contents, _ := message.Payload.(genx.Contents)
		for _, part := range contents {
			switch value := part.(type) {
			case genx.Text:
				heard = string(value)
			case *genx.Blob:
				heard = "audio"
			}
		}
	}
	g.builder.mu.Lock()
	g.builder.heard = heard
	g.builder.mu.Unlock()
	output := genx.NewGrowableStreamBuilder(mctx, 4)
	var chunks []*genx.MessageChunk

	chunks = append(chunks, &genx.MessageChunk{Role: genx.RoleModel, Part: genx.Text("reply")})
	if err := output.Add(chunks...); err != nil {
		return nil, err
	}
	if err := output.Done(genx.Usage{}); err != nil {
		return nil, err
	}
	return output.Stream(), nil
}

func (audioPathGenerator) Invoke(context.Context, string, genx.ModelContext, *genx.FuncTool) (genx.Usage, *genx.FuncCall, error) {
	return genx.Usage{}, nil, errors.New("not used")
}

func audioTranscriptSpecWithout(t testing.TB) *apitypes.EinoWorkflowSpec {
	return audioTranscriptSpec(t)
}

func audioInputControlSpec(t testing.TB) *apitypes.EinoWorkflowSpec {
	t.Helper()
	var spec apitypes.EinoWorkflowSpec
	body := `{"graph":{"name":"control-input","state":{"fields":[{"name":"messages","type":"messages","merge":"replace"},{"name":"answer","type":"string","merge":"replace"}]},"nodes":[{"id":"control","type":"script","inputs":{"text":{"from":"input.text"},"messages":{"from":"input.messages"}},"outputs":{"messages":"messages"},"language":"starlark","entrypoint":"run","limits":{"max_execution_steps":10000,"timeout":"1s","max_input_bytes":65536,"max_output_bytes":65536},"source":"def run(input):\n  if input[\"text\"] != \"asr heard\":\n    fail(\"empty or wrong transcription\")\n  return {\"messages\": input[\"messages\"]}\n"},{"id":"answer","type":"chat_model","model":"audio-llm","inputs":{"messages":{"from":"messages"}},"outputs":{"text":"answer"}}],"edges":[{"from":"start","to":"control"},{"from":"control","to":"answer"},{"from":"answer","to":"end"}],"outputs":[{"node":"answer","field":"answer","name":"assistant","mime_type":"text/plain","primary":true}]}}`
	if err := json.Unmarshal([]byte(body), &spec); err != nil {
		t.Fatal(err)
	}
	return &spec
}

func audioTranscriptSpec(t testing.TB) *apitypes.EinoWorkflowSpec {
	t.Helper()
	var public apitypes.EinoWorkflowSpec
	if err := json.Unmarshal([]byte(`{
		"graph": {
			"name": "audio-transcript",
			"compile": {"node_trigger_mode": "any_predecessor"},
			"state": {"fields": [{"name": "answer", "type": "string", "merge": "replace"}]},
			"nodes": [{
				"id": "answer",
				"type": "chat_model",
				"inputs": {"messages": {"from": "input.messages"}},
				"outputs": {"text": "answer"},
				"model": "audio-llm"
			}],
			"edges": [{"from": "start", "to": "answer"}, {"from": "answer", "to": "end"}],
			"branches": [],
			"outputs": [{"node": "answer", "field": "answer", "name": "assistant", "mime_type": "text/plain", "primary": true}]
		}
	}`), &public); err != nil {
		t.Fatalf("decode audio_transcript fixture: %v", err)
	}
	return &public
}

func testAudioParts(mimeType string, payloads ...[]byte) []schema.MessageInputPart {
	parts := make([]schema.MessageInputPart, 0, len(payloads))
	for _, payload := range payloads {
		data := base64.StdEncoding.EncodeToString(payload)
		parts = append(parts, schema.MessageInputPart{
			Type: schema.ChatMessagePartTypeAudioURL,
			Audio: &schema.MessageInputAudio{MessagePartCommon: schema.MessagePartCommon{
				Base64Data: &data, MIMEType: mimeType,
			}},
		})
	}
	return parts
}
