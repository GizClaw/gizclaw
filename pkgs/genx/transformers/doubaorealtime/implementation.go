package doubaorealtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	doubaospeech "github.com/GizClaw/doubao-speech-go"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/codec/ogg"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/codecconv"
	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/internal/streamkit"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/streamlog"
)

// Transformer is a realtime transformer using Doubao realtime dialogue.
//
// Resource ID: volc.speech.dialog
//
// This is a bidirectional transformer:
// Input: genx.Stream with audio Blob chunks (user audio)
// Output: genx.Stream with assistant text and audio Blob chunks. With
// OutputText the provider synthesizes no audio and only the text route is
// published, so callers can attach their own TTS.
//
// Internally uses ASR → LLM → TTS pipeline.
type Transformer struct {
	client            *doubaospeech.Client
	realtime          doubaoRealtimeOpener
	speaker           string
	format            string
	sampleRate        int
	channels          int
	speechRate        *int
	loudnessRate      *int
	inputFormat       string
	inputSampleRate   int
	inputChannels     int
	inputTranscode    bool
	asrExtra          *doubaospeech.RealtimeASRExtra
	ttsExtra          *doubaospeech.RealtimeTTSExtra
	botName           string
	instructions      string
	systemRole        string
	vadWindowMs       int
	speakingStyle     string
	characterManifest string
	dialogID          string
	dialogExtra       *doubaospeech.RealtimeDialogExtra
	model             string // Model version: O, SC, 1.2.1.0 (O2.0), 2.2.0.0 (SC2.0)
	mode              Mode
	textOutput        bool
	retryInitial      time.Duration
	retryMax          time.Duration
	retryWait         func(context.Context, <-chan struct{}, time.Duration) bool
	responseDeadline  time.Duration
	initiative        InitiativePolicy
	initiativeQuery   string
}

var _ genx.Transformer = (*Transformer)(nil)

const (
	doubaoRealtimeTranscriptLabel = "transcript"
	doubaoRealtimeAssistantLabel  = "assistant"
	doubaoRealtimeInterrupted     = "interrupted"
	// doubaoRealtimeInitiativeStreamID is the synthetic input route of the
	// agent-initiative opening turn; the hidden query never enters output.
	doubaoRealtimeInitiativeStreamID = "initiative"

	doubaoRealtimeFixedInputFormat        = "speech_opus"
	doubaoRealtimeFixedInputSampleRate    = 16000
	doubaoRealtimeFixedInputChannels      = 1
	doubaoRealtimeDefaultOutputFormat     = "pcm_s16le"
	doubaoRealtimeDefaultOutputSampleRate = 16000
	doubaoRealtimeDefaultOutputChannels   = 1

	doubaoRealtimePTTOutputLimit    = 2 * time.Minute
	doubaoRealtimePTTOutputMaxBytes = 32 << 20
	doubaoRealtimeRetryInitial      = 100 * time.Millisecond
	doubaoRealtimeRetryMax          = 5 * time.Second
	doubaoRealtimeResponseDeadline  = time.Minute
)

var errDoubaoRealtimeInterruptHandoff = errors.New("replace provider session after realtime interruption")
var errDoubaoRealtimeEmptyPTTHandoff = errors.New("replace provider session after empty push-to-talk turn")
var errDoubaoRealtimeFailedPTTHandoff = errors.New("replace provider session after failed push-to-talk capture")

type doubaoRealtimeOpener interface {
	OpenSession(context.Context, *doubaospeech.RealtimeConfig) (doubaoRealtimeSession, error)
}

type doubaoRealtimeSession interface {
	SessionID() string
	SendAudio(context.Context, []byte) error
	SendText(context.Context, string) error
	EndASR(context.Context) error
	Interrupt(context.Context) error
	Recv() iter.Seq2[*doubaospeech.RealtimeEvent, error]
	Close() error
}

type doubaoRealtimeClient struct {
	client *doubaospeech.Client
}

func (c doubaoRealtimeClient) OpenSession(ctx context.Context, cfg *doubaospeech.RealtimeConfig) (doubaoRealtimeSession, error) {
	if c.client == nil {
		return nil, fmt.Errorf("doubao realtime client is required")
	}
	session, err := c.client.Realtime.Connect(ctx, cfg)
	if session == nil {
		// Avoid wrapping a nil *RealtimeSession in a non-nil interface.
		return nil, err
	}
	return session, err
}

// option is a functional option for Transformer.
type option func(*Transformer)

// withSpeaker sets the TTS speaker voice.
func withSpeaker(speaker string) option {
	return func(t *Transformer) {
		t.speaker = speaker
	}
}

// withFormat sets the TTS output audio format.
func withFormat(format string) option {
	return func(t *Transformer) {
		t.format = format
	}
}

// withSampleRate sets the sample rate.
func withSampleRate(sampleRate int) option {
	return func(t *Transformer) {
		t.sampleRate = sampleRate
	}
}

// withChannels sets the number of channels.
func withChannels(channels int) option {
	return func(t *Transformer) {
		t.channels = channels
	}
}

// withSpeechRate sets the realtime TTS speech rate.
func withSpeechRate(rate int) option {
	return func(t *Transformer) {
		t.speechRate = &rate
	}
}

// withLoudnessRate sets the realtime TTS loudness rate.
func withLoudnessRate(rate int) option {
	return func(t *Transformer) {
		t.loudnessRate = &rate
	}
}

// withInputFormat sets the audio format sent to Doubao.
func withInputFormat(format string) option {
	return func(t *Transformer) {
		t.inputFormat = format
	}
}

// withInputSampleRate sets the input audio sample rate sent to Doubao.
func withInputSampleRate(sampleRate int) option {
	return func(t *Transformer) {
		t.inputSampleRate = sampleRate
	}
}

// withInputChannels sets the input audio channel count sent to Doubao.
func withInputChannels(channels int) option {
	return func(t *Transformer) {
		t.inputChannels = channels
	}
}

// withInputTranscode forces input audio through the local codec
// before sending it to Doubao. This keeps network transport compressed while
// normalizing peer Opus packets to Doubao's expected speech_opus settings.
func withInputTranscode(enabled bool) option {
	return func(t *Transformer) {
		t.inputTranscode = enabled
	}
}

// withBotName sets the bot name.
func withBotName(botName string) option {
	return func(t *Transformer) {
		t.botName = botName
	}
}

// withInstructions sets the model-aware initial dialogue instruction.
func withInstructions(instructions string) option {
	return func(t *Transformer) {
		t.instructions = instructions
	}
}

// withSystemRole sets the system role/prompt.
func withSystemRole(systemRole string) option {
	return func(t *Transformer) {
		t.systemRole = systemRole
	}
}

// withVADWindow sets the VAD end detection window in milliseconds.
// Smaller values (100-200ms) give faster response but may cut off speech.
// Larger values (500-1000ms) are more tolerant of pauses but slower.
func withVADWindow(windowMs int) option {
	return func(t *Transformer) {
		t.vadWindowMs = windowMs
	}
}

// withASRExtra sets provider-specific typed ASR options.
func withASRExtra(extra doubaospeech.RealtimeASRExtra) option {
	return func(t *Transformer) {
		t.asrExtra = cloneDoubaoRealtimeASRExtra(&extra)
	}
}

// withTTSExtra sets provider-specific typed TTS options.
func withTTSExtra(extra doubaospeech.RealtimeTTSExtra) option {
	return func(t *Transformer) {
		t.ttsExtra = cloneDoubaoRealtimeTTSExtra(&extra)
	}
}

// withSpeakingStyle sets the speaking style.
func withSpeakingStyle(style string) option {
	return func(t *Transformer) {
		t.speakingStyle = style
	}
}

// withCharacterManifest sets the character manifest for role-playing.
func withCharacterManifest(manifest string) option {
	return func(t *Transformer) {
		t.characterManifest = manifest
	}
}

// withDialogID sets the stable dialog id used to continue
// provider-side conversation memory.
func withDialogID(dialogID string) option {
	return func(t *Transformer) {
		t.dialogID = dialogID
	}
}

// withDialogExtra sets provider-specific typed dialog options.
func withDialogExtra(extra doubaospeech.RealtimeDialogExtra) option {
	return func(t *Transformer) {
		t.dialogExtra = cloneDoubaoRealtimeDialogExtra(&extra)
	}
}

// withSearchAPIKey fills the credential-backed web search key on
// an already enabled dialog search extra.
func withSearchAPIKey(apiKey string) option {
	return func(t *Transformer) {
		if strings.TrimSpace(apiKey) == "" {
			return
		}
		if t.dialogExtra == nil {
			t.dialogExtra = &doubaospeech.RealtimeDialogExtra{}
		}
		t.dialogExtra.VolcWebsearchAPIKey = strings.TrimSpace(apiKey)
	}
}

// WithModel sets the model version.
// Valid values include "O", "SC", "1.2.1.1" (O2.0), and "2.2.0.0" (SC2.0).
func withModel(model string) option {
	return func(t *Transformer) {
		t.model = model
	}
}

// WithMode sets the client input mode.
func withMode(mode Mode) option {
	return func(t *Transformer) {
		switch mode {
		case ModePushToTalk, ModeRealtime, ModeText:
			t.mode = mode
		}
	}
}

// withOutput selects the reply modality requested from the dialogue model.
func withOutput(output Output) option {
	return func(t *Transformer) {
		t.textOutput = output == OutputText
	}
}

func withDoubaoRealtimeOpener(opener doubaoRealtimeOpener) option {
	return func(t *Transformer) {
		t.realtime = opener
	}
}

func withResponseDeadline(timeout time.Duration) option {
	return func(t *Transformer) {
		t.responseDeadline = timeout
	}
}

func withInitiative(policy InitiativePolicy, query string) option {
	return func(t *Transformer) {
		t.initiative = policy
		t.initiativeQuery = strings.TrimSpace(query)
		if t.initiativeQuery == "" {
			t.initiativeQuery = DefaultInitiativeQuery
		}
	}
}

// newTransformer creates a Transformer.
//
// Parameters:
//   - client: Doubao speech client
//   - opts: Optional configuration
func newTransformer(client *doubaospeech.Client, opts ...option) *Transformer {
	t := &Transformer{
		client:           client,
		speaker:          "zh_female_vv_jupiter_bigtts", // O version default voice
		format:           doubaoRealtimeDefaultOutputFormat,
		sampleRate:       doubaoRealtimeDefaultOutputSampleRate,
		channels:         doubaoRealtimeDefaultOutputChannels,
		inputFormat:      doubaoRealtimeFixedInputFormat,
		inputSampleRate:  doubaoRealtimeFixedInputSampleRate,
		inputChannels:    doubaoRealtimeFixedInputChannels,
		inputTranscode:   true,
		mode:             ModePushToTalk,
		retryInitial:     doubaoRealtimeRetryInitial,
		retryMax:         doubaoRealtimeRetryMax,
		responseDeadline: doubaoRealtimeResponseDeadline,
	}
	for _, opt := range opts {
		opt(t)
	}
	if t.realtime == nil {
		t.realtime = doubaoRealtimeClient{client: client}
	}
	return t
}

// Transform converts audio input to audio output via realtime dialogue.
// It returns the output stream immediately and reports connection errors on it.
func (t *Transformer) Transform(ctx context.Context, input genx.Stream) (genx.Stream, error) {
	source, err := t.transform(ctx, input)
	if err != nil {
		return nil, err
	}
	return streamkit.NewResponseStream(source)
}

func (t *Transformer) transform(ctx context.Context, input genx.Stream) (genx.Stream, error) {
	if t == nil || t.client == nil && t.realtime == nil {
		return nil, fmt.Errorf("doubao realtime: transformer is not initialized")
	}
	if input == nil {
		return nil, fmt.Errorf("doubao realtime: input stream is required")
	}
	ctx = streamlog.StartStage(ctx, "doubaorealtime", streamlog.Model{Provider: "volc", Model: t.model, Kind: "realtime"})
	config := t.realtimeConfig()
	slog.InfoContext(ctx,
		"doubao: realtime session config",
		"inputFormat", doubaoRealtimeAudioFormat(t.inputFormat),
		"inputSampleRate", doubaoRealtimeAudioSampleRate(t.inputSampleRate),
		"inputChannels", doubaoRealtimeAudioChannels(t.inputChannels),
		"inputTranscode", t.inputTranscode,
		"inputMode", config.InputMode,
		"dialogID", t.dialogID,
		"outputFormat", t.format,
		"outputSampleRate", t.sampleRate,
		"outputChannels", t.channels,
		"textOutput", t.textOutput,
	)

	output := newBufferStream(16, ctx)
	go t.sessionLoop(ctx, input, output)

	return output, nil
}

func (t *Transformer) realtimeConfig() *doubaospeech.RealtimeConfig {
	asrExtra := cloneDoubaoRealtimeASRExtra(t.asrExtra)
	if t.vadWindowMs > 0 {
		if asrExtra == nil {
			asrExtra = &doubaospeech.RealtimeASRExtra{}
		}
		asrExtra.EndSmoothWindowMS = t.vadWindowMs
	}
	config := &doubaospeech.RealtimeConfig{
		Instructions: t.instructions,
		ASR: doubaospeech.RealtimeASRConfig{
			AudioInfo: &doubaospeech.RealtimeASRAudioInfo{
				Format:     doubaospeech.AudioFormat(doubaoRealtimeAudioFormat(t.inputFormat)),
				SampleRate: doubaospeech.SampleRate(doubaoRealtimeAudioSampleRate(t.inputSampleRate)),
				Channel:    doubaoRealtimeAudioChannels(t.inputChannels),
			},
			Extra: asrExtra,
		},
		TTS: doubaospeech.RealtimeTTSConfig{
			Speaker: t.speaker,
			AudioConfig: doubaospeech.RealtimeAudioConfig{
				Format:     doubaospeech.AudioFormat(t.format),
				SampleRate: doubaospeech.SampleRate(t.sampleRate),
				Channel:    t.channels,
			},
			Extra: cloneDoubaoRealtimeTTSExtra(t.ttsExtra),
		},
		Dialog: doubaospeech.RealtimeDialogConfig{
			DialogID:          t.dialogID,
			BotName:           t.botName,
			SystemRole:        t.systemRole,
			SpeakingStyle:     t.speakingStyle,
			CharacterManifest: t.characterManifest,
			Extra:             cloneDoubaoRealtimeDialogExtra(t.dialogExtra),
		},
		InputMode: t.realtimeInputMode(),
		Model:     doubaospeech.RealtimeModelVersion(t.model),
	}
	if t.textOutput {
		if config.Dialog.Extra == nil {
			config.Dialog.Extra = &doubaospeech.RealtimeDialogExtra{}
		}
		config.Dialog.Extra.OutputModalities = []doubaospeech.RealtimeOutputModality{doubaospeech.RealtimeOutputModalityText}
	}
	if t.speechRate != nil {
		config.TTS.AudioConfig.SpeechRate = *t.speechRate
	}
	if t.loudnessRate != nil {
		config.TTS.AudioConfig.LoudnessRate = *t.loudnessRate
	}
	return config
}

func cloneDoubaoRealtimeASRExtra(extra *doubaospeech.RealtimeASRExtra) *doubaospeech.RealtimeASRExtra {
	if extra == nil {
		return nil
	}
	copied := *extra
	if extra.EnableCustomVAD != nil {
		value := *extra.EnableCustomVAD
		copied.EnableCustomVAD = &value
	}
	if extra.EnableASRTwopass != nil {
		value := *extra.EnableASRTwopass
		copied.EnableASRTwopass = &value
	}
	if extra.Context != nil {
		copied.Context = &doubaospeech.RealtimeASRContext{}
		if len(extra.Context.Hotwords) > 0 {
			copied.Context.Hotwords = append([]doubaospeech.RealtimeHotword(nil), extra.Context.Hotwords...)
		}
		if len(extra.Context.CorrectWords) > 0 {
			copied.Context.CorrectWords = make(map[string]string, len(extra.Context.CorrectWords))
			maps.Copy(copied.Context.CorrectWords, extra.Context.CorrectWords)
		}
	}
	return &copied
}

func cloneDoubaoRealtimeTTSExtra(extra *doubaospeech.RealtimeTTSExtra) *doubaospeech.RealtimeTTSExtra {
	if extra == nil {
		return nil
	}
	copied := *extra
	if extra.AIGCMetadata != nil {
		copied.AIGCMetadata = &doubaospeech.RealtimeAIGCMetadata{
			ContentProducer:   extra.AIGCMetadata.ContentProducer,
			ProduceID:         extra.AIGCMetadata.ProduceID,
			ContentPropagator: extra.AIGCMetadata.ContentPropagator,
			PropagateID:       extra.AIGCMetadata.PropagateID,
		}
		if extra.AIGCMetadata.Enable != nil {
			value := *extra.AIGCMetadata.Enable
			copied.AIGCMetadata.Enable = &value
		}
	}
	return &copied
}

func cloneDoubaoRealtimeDialogExtra(extra *doubaospeech.RealtimeDialogExtra) *doubaospeech.RealtimeDialogExtra {
	if extra == nil {
		return nil
	}
	copied := *extra
	if extra.StrictAudit != nil {
		value := *extra.StrictAudit
		copied.StrictAudit = &value
	}
	if extra.EnableVolcWebsearch != nil {
		value := *extra.EnableVolcWebsearch
		copied.EnableVolcWebsearch = &value
	}
	if extra.EnableMusic != nil {
		value := *extra.EnableMusic
		copied.EnableMusic = &value
	}
	if extra.EnableLoudnessNorm != nil {
		value := *extra.EnableLoudnessNorm
		copied.EnableLoudnessNorm = &value
	}
	if extra.EnableConversationTruncate != nil {
		value := *extra.EnableConversationTruncate
		copied.EnableConversationTruncate = &value
	}
	if extra.EnableUserQueryExit != nil {
		value := *extra.EnableUserQueryExit
		copied.EnableUserQueryExit = &value
	}
	copied.OutputModalities = slices.Clone(extra.OutputModalities)
	return &copied
}

func (t *Transformer) realtimeInputMode() doubaospeech.RealtimeInputMode {
	switch t.mode {
	case ModePushToTalk:
		return doubaospeech.RealtimeInputModePushToTalk
	case ModeText:
		return doubaospeech.RealtimeInputModeText
	case ModeRealtime:
		return doubaospeech.RealtimeInputModeKeepAlive
	default:
		return doubaospeech.RealtimeInputModeDefault
	}
}

type doubaoRealtimeRecoverableError struct {
	op    string
	cause error
}

func (e *doubaoRealtimeRecoverableError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.op) == "" {
		return e.cause.Error()
	}
	return fmt.Sprintf("doubao realtime %s: %v", e.op, e.cause)
}

func (e *doubaoRealtimeRecoverableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func doubaoRealtimeRecoverable(op string, err error) error {
	if err == nil {
		err = io.EOF
	}
	return &doubaoRealtimeRecoverableError{op: op, cause: err}
}

func isDoubaoRealtimeRecoverable(err error) bool {
	var recoverable *doubaoRealtimeRecoverableError
	return errors.As(err, &recoverable)
}

type doubaoRealtimeRuntime struct {
	assistant              *realtimeAssistantLifecycle
	pushToTalk             *doubaoPushToTalkState
	pttTurn                *doubaoRealtimePTTTurn
	streamIDs              *doubaoRealtimeStreamIDs
	audioInputs            *doubaoRealtimeAudioInputs
	history                *doubaoRealtimeHistoryRoutes
	emptyPTTTrailingRoute  string
	failedPTTTrailingRoute string
	emptyPTTTrailingRouteM sync.Mutex
	// initiativeClaimed guards the agent-initiative opening query. It belongs
	// to one Transform invocation so every Workspace served by the same
	// configured Transformer opens its own conversation; the provider session
	// replacements of that invocation share it.
	initiativeMu      sync.Mutex
	initiativeClaimed bool
}

func newDoubaoRealtimeRuntime(t *Transformer) *doubaoRealtimeRuntime {
	assistant := newRealtimeAssistantLifecycle()
	assistant.textOnly = t.textOutput
	return &doubaoRealtimeRuntime{
		assistant:   assistant,
		pushToTalk:  &doubaoPushToTalkState{textOnly: t.textOutput},
		pttTurn:     &doubaoRealtimePTTTurn{},
		streamIDs:   newDoubaoRealtimeStreamIDs(t.mode),
		audioInputs: newDoubaoRealtimeAudioInputs(t.inputFormat, t.inputSampleRate, t.inputChannels, t.inputTranscode),
		history:     newDoubaoRealtimeHistoryRoutes(),
	}
}

func (r *doubaoRealtimeRuntime) markEmptyPTTTrailingRoute(streamID string) {
	if r == nil {
		return
	}
	r.emptyPTTTrailingRouteM.Lock()
	r.emptyPTTTrailingRoute = strings.TrimSpace(streamID)
	r.emptyPTTTrailingRouteM.Unlock()
}

func (r *doubaoRealtimeRuntime) markFailedPTTTrailingRoute(streamID string) {
	r.emptyPTTTrailingRouteM.Lock()
	r.failedPTTTrailingRoute = strings.TrimSpace(streamID)
	r.emptyPTTTrailingRouteM.Unlock()
}

// claimInitiative reports whether this session must send the opening query.
// The claim is released again when the query cannot be submitted or the
// provider session is lost before the opening response starts, so the
// replacement session opens the conversation instead.
func (r *doubaoRealtimeRuntime) claimInitiative(policy InitiativePolicy) bool {
	if r == nil || policy == InitiativeDisabled {
		return false
	}
	r.initiativeMu.Lock()
	defer r.initiativeMu.Unlock()
	if r.initiativeClaimed {
		return false
	}
	r.initiativeClaimed = true
	return true
}

func (r *doubaoRealtimeRuntime) releaseInitiative() {
	if r == nil {
		return
	}
	r.initiativeMu.Lock()
	r.initiativeClaimed = false
	r.initiativeMu.Unlock()
}

func (r *doubaoRealtimeRuntime) consumeEmptyPTTTrailingEOS(chunk *genx.MessageChunk) bool {
	if r == nil || chunk == nil || chunk.Ctrl == nil {
		return false
	}
	streamID := strings.TrimSpace(chunk.Ctrl.StreamID)
	r.emptyPTTTrailingRouteM.Lock()
	defer r.emptyPTTTrailingRouteM.Unlock()
	if chunk.IsBeginOfStream() && streamID != "" {
		r.failedPTTTrailingRoute = ""
	} else if r.failedPTTTrailingRoute != "" && streamID == r.failedPTTTrailingRoute {
		// The failed turn already consumed its audio boundary. Its containing
		// route may still publish control EOS, including duplicate boundaries.
		return true
	}
	if r.emptyPTTTrailingRoute == "" {
		return false
	}
	// ASREnded can race ahead of the caller's control-only route EOS. The
	// provider handoff must not let that already-completed boundary enter the
	// replacement session as an EOS-before-BOS error.
	if chunk.Part == nil && chunk.IsEndOfStream() && streamID == r.emptyPTTTrailingRoute {
		r.emptyPTTTrailingRoute = ""
		return true
	}
	if chunk.IsBeginOfStream() && streamID != "" {
		r.emptyPTTTrailingRoute = ""
	}
	return false
}

func (r *doubaoRealtimeRuntime) close() {
	if r != nil && r.audioInputs != nil {
		r.audioInputs.close()
	}
}

func (r *doubaoRealtimeRuntime) providerLost(t *Transformer, output realtimeChunkOutput, cause error) {
	if r == nil {
		return
	}
	if cause == nil {
		cause = errors.New("doubao realtime provider session lost")
	}
	terminal := func(streamID, label string) *genx.StreamCtrl {
		ctrl := &genx.StreamCtrl{StreamID: streamID, Label: label, EndOfStream: true}
		genx.SetStreamError(ctrl, cause)
		return ctrl
	}
	pttStreamID, pttActive, pttCommitted := r.pttTurn.discard()
	stateStreamID, stateCapturing, stateActive := r.pushToTalk.abort()
	if pttStreamID == "" {
		pttStreamID = stateStreamID
	}
	if t.mode == ModePushToTalk && stateActive && !stateCapturing {
		// The audio EOS may have been consumed before failure while its
		// containing control EOS is still unread. It belongs to the failed
		// route and must not become EOS-before-BOS on the replacement.
		r.markFailedPTTTrailingRoute(pttStreamID)
	}
	if (pttActive && !pttCommitted) || (!pttActive && stateActive) {
		_ = output.Push(&genx.MessageChunk{
			Role: genx.RoleUser,
			Part: genx.Text(""),
			Ctrl: &genx.StreamCtrl{
				StreamID:      pttStreamID,
				Label:         doubaoRealtimeTranscriptLabel,
				BeginOfStream: true,
			},
		})
		_ = output.Push(&genx.MessageChunk{
			Role: genx.RoleUser,
			Part: genx.Text(""),
			Ctrl: terminal(pttStreamID, doubaoRealtimeTranscriptLabel),
		})
	}

	interruption := r.assistant.interruptRoutes(pttStreamID, false)
	if pttActive && !pttCommitted {
		if _, timedOut := errors.AsType[*pttASRTimeout](cause); timedOut && !interruption.interrupted {
			interruption = realtimeAssistantInterruption{streamID: pttStreamID, interrupted: true, textOpen: true, audioOpen: !t.textOutput}
		}
		interruption.textStarted = false
		interruption.audioStarted = false
	}
	if interruption.textOpen && !interruption.textStarted {
		_ = output.Push(&genx.MessageChunk{
			Role: genx.RoleModel,
			Part: genx.Text(""),
			Ctrl: &genx.StreamCtrl{StreamID: interruption.streamID, Label: doubaoRealtimeAssistantLabel, BeginOfStream: true},
		})
	}
	if interruption.audioOpen && !interruption.audioStarted {
		_ = output.Push(&genx.MessageChunk{
			Role: genx.RoleModel,
			Part: &genx.Blob{MIMEType: t.outputMIMEType()},
			Ctrl: &genx.StreamCtrl{StreamID: interruption.streamID, Label: doubaoRealtimeAssistantLabel, BeginOfStream: true},
		})
	}
	if interruption.textOpen {
		_ = output.Push(&genx.MessageChunk{
			Role: genx.RoleModel,
			Part: genx.Text(""),
			Ctrl: terminal(interruption.streamID, doubaoRealtimeAssistantLabel),
		})
	}
	if interruption.audioOpen {
		_ = output.Push(&genx.MessageChunk{
			Role: genx.RoleModel,
			Part: &genx.Blob{MIMEType: t.outputMIMEType()},
			Ctrl: terminal(interruption.streamID, doubaoRealtimeAssistantLabel),
		})
	}
}

type doubaoRealtimeInputResult struct {
	chunk *genx.MessageChunk
	err   error
}

type doubaoRealtimeInputReader struct {
	source      genx.Stream
	results     chan doubaoRealtimeInputResult
	done        chan struct{}
	terminal    chan struct{}
	terminalErr error
	pending     *doubaoRealtimeInputResult
	closeOnce   sync.Once
}

func newDoubaoRealtimeInputReader(source genx.Stream) *doubaoRealtimeInputReader {
	reader := &doubaoRealtimeInputReader{
		source:   source,
		results:  make(chan doubaoRealtimeInputResult, 1),
		done:     make(chan struct{}),
		terminal: make(chan struct{}),
	}
	go reader.read()
	return reader
}

func (r *doubaoRealtimeInputReader) read() {
	defer close(r.results)
	for {
		chunk, err := r.source.Next()
		result := doubaoRealtimeInputResult{chunk: chunk, err: err}
		if err != nil {
			r.terminalErr = err
			close(r.terminal)
		}
		select {
		case r.results <- result:
		case <-r.done:
			return
		}
		if err != nil {
			return
		}
	}
}

func (r *doubaoRealtimeInputReader) terminalError() (error, bool) {
	if r == nil {
		return nil, false
	}
	if r.pending != nil {
		if r.pending.err == nil {
			return nil, false
		}
		err := r.pending.err
		r.pending = nil
		return err, true
	}
	select {
	case <-r.terminal:
		select {
		case result, ok := <-r.results:
			if !ok {
				return r.terminalErr, true
			}
			if result.err == nil {
				r.pending = &result
				return nil, false
			}
			return result.err, true
		default:
			return r.terminalErr, true
		}
	default:
		return nil, false
	}
}

func (r *doubaoRealtimeInputReader) terminalErrorDiscarding(discard func(*genx.MessageChunk) bool) (error, bool) {
	for {
		err, ended := r.terminalError()
		if ended || r == nil || r.pending == nil || discard == nil || !discard(r.pending.chunk) {
			return err, ended
		}
		r.pending = nil
	}
}

func (r *doubaoRealtimeInputReader) terminalDone() <-chan struct{} {
	if r == nil || r.pending != nil {
		return nil
	}
	return r.terminal
}

func (r *doubaoRealtimeInputReader) Next() (*genx.MessageChunk, error) {
	if r.pending != nil {
		result := *r.pending
		r.pending = nil
		return result.chunk, result.err
	}
	result, ok := <-r.results
	if !ok {
		return nil, io.EOF
	}
	return result.chunk, result.err
}

func (r *doubaoRealtimeInputReader) NextOrDone(done <-chan struct{}) (*genx.MessageChunk, error, bool) {
	if r.pending != nil {
		select {
		case <-done:
			return nil, nil, true
		default:
		}
		result := *r.pending
		r.pending = nil
		return result.chunk, result.err, false
	}
	select {
	case <-done:
		return nil, nil, true
	default:
	}
	select {
	case result, ok := <-r.results:
		if !ok {
			return nil, io.EOF, false
		}
		select {
		case <-done:
			r.pending = &result
			return nil, nil, true
		default:
		}
		return result.chunk, result.err, false
	default:
	}
	select {
	case <-done:
		return nil, nil, true
	case result, ok := <-r.results:
		if !ok {
			return nil, io.EOF, false
		}
		select {
		case <-done:
			r.pending = &result
			return nil, nil, true
		default:
		}
		return result.chunk, result.err, false
	}
}

func (r *doubaoRealtimeInputReader) Close() error {
	return r.CloseWithError(io.EOF)
}

func (r *doubaoRealtimeInputReader) CloseWithError(err error) error {
	r.closeOnce.Do(func() {
		close(r.done)
		if err == nil || genx.IsStreamDone(err) {
			_ = r.source.Close()
			return
		}
		_ = r.source.CloseWithError(err)
	})
	return nil
}

type doubaoRealtimeDoneAwareStream interface {
	genx.Stream
	NextOrDone(<-chan struct{}) (*genx.MessageChunk, error, bool)
}

func doubaoRealtimeNextOrDone(input genx.Stream, done <-chan struct{}) (*genx.MessageChunk, error, bool) {
	if stream, ok := input.(doubaoRealtimeDoneAwareStream); ok {
		return stream.NextOrDone(done)
	}
	select {
	case <-done:
		return nil, nil, true
	default:
	}
	chunk, err := input.Next()
	return chunk, err, false
}

func (t *Transformer) sessionLoop(ctx context.Context, input genx.Stream, output *bufferStream) {
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-workerCtx.Done():
		case <-output.Done():
			cancel()
		}
	}()

	reader := newDoubaoRealtimeInputReader(input)
	defer reader.Close()
	runtime := newDoubaoRealtimeRuntime(t)
	defer runtime.close()
	output.setOutputObserver(func(chunk *genx.MessageChunk) {
		observeRealtimeAssistantOutput(runtime.assistant, doubaoRealtimeAssistantLabel, chunk)
		runtime.pushToTalk.observeAssistantOutput(doubaoRealtimeAssistantLabel, chunk)
	})
	defer output.setOutputObserver(nil)
	defer output.Close()

	stopForTerminalInput := func() bool {
		err, ended := reader.terminalErrorDiscarding(runtime.consumeEmptyPTTTrailingEOS)
		if !ended {
			return false
		}
		if err != nil && !genx.IsStreamDone(err) {
			_ = reader.CloseWithError(err)
			_ = output.CloseWithError(err)
		}
		return true
	}
	retryInitial := t.retryInitial
	if retryInitial <= 0 {
		retryInitial = doubaoRealtimeRetryInitial
	}
	retryDelay := retryInitial
	retryMax := max(t.retryMax, retryDelay)
	for {
		if err := workerCtx.Err(); err != nil {
			if ctx.Err() != nil {
				_ = reader.CloseWithError(ctx.Err())
				_ = output.CloseWithError(ctx.Err())
			}
			return
		}
		if stopForTerminalInput() {
			return
		}
		config := t.realtimeConfig()
		session, err := t.realtime.OpenSession(workerCtx, config)
		if err != nil {
			if stopForTerminalInput() {
				return
			}
			slog.WarnContext(ctx, "doubao: realtime provider connection failed; retrying", "error", err, "retryDelay", retryDelay)
			if !t.waitRetry(workerCtx, output.Done(), reader.terminalDone(), retryDelay) {
				continue
			}
			retryDelay = min(retryDelay*2, retryMax)
			continue
		}
		retryDelay = retryInitial
		err = t.processSession(workerCtx, reader, output, session, runtime)
		if err == nil {
			return
		}
		if errors.Is(err, errDoubaoRealtimeInterruptHandoff) {
			slog.InfoContext(ctx, "doubao: realtime interruption handed off to replacement provider session")
			retryDelay = retryInitial
			continue
		}
		if errors.Is(err, errDoubaoRealtimeEmptyPTTHandoff) {
			slog.InfoContext(ctx, "doubao: empty push-to-talk turn handed off to replacement provider session")
			retryDelay = retryInitial
			continue
		}
		if errors.Is(err, errDoubaoRealtimeFailedPTTHandoff) {
			slog.InfoContext(ctx, "doubao: failed push-to-talk capture handed off to replacement provider session")
			retryDelay = retryInitial
			continue
		}
		if isDoubaoRealtimeRecoverable(err) {
			runtime.providerLost(t, output, err)
			if stopForTerminalInput() {
				return
			}
			slog.WarnContext(ctx, "doubao: realtime provider session lost; reconnecting", "error", err, "retryDelay", retryDelay, "upstream_session_id", session.SessionID())
			if !t.waitRetry(workerCtx, output.Done(), reader.terminalDone(), retryDelay) {
				continue
			}
			retryDelay = min(retryDelay*2, retryMax)
			continue
		}
		if workerCtx.Err() != nil {
			if ctx.Err() != nil {
				_ = reader.CloseWithError(ctx.Err())
				_ = output.CloseWithError(ctx.Err())
			}
			return
		}
		_ = reader.CloseWithError(err)
		_ = output.CloseWithError(err)
		return
	}
}

func (t *Transformer) waitRetry(ctx context.Context, outputDone, inputDone <-chan struct{}, delay time.Duration) bool {
	if t != nil && t.retryWait != nil {
		return t.retryWait(ctx, outputDone, delay)
	}
	return waitDoubaoRealtimeRetry(ctx, outputDone, inputDone, delay)
}

func (t *Transformer) processLoop(ctx context.Context, input genx.Stream, output *bufferStream, session doubaoRealtimeSession) (*genx.MessageChunk, error) {
	reader := newDoubaoRealtimeInputReader(input)
	defer reader.Close()
	runtime := newDoubaoRealtimeRuntime(t)
	defer runtime.close()
	err := t.processSession(ctx, reader, output, session, runtime)
	if isDoubaoRealtimeRecoverable(err) {
		return nil, nil
	}
	return nil, err
}

func waitDoubaoRealtimeRetry(ctx context.Context, outputDone, inputDone <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-outputDone:
		return false
	case <-inputDone:
		return false
	case <-timer.C:
		return true
	}
}

func (t *Transformer) processSession(
	ctx context.Context,
	input *doubaoRealtimeInputReader,
	output *bufferStream,
	session doubaoRealtimeSession,
	runtime *doubaoRealtimeRuntime,
) (result error) {
	var closeSessionOnce sync.Once
	closeSession := func() {
		closeSessionOnce.Do(func() {
			_ = session.Close()
		})
	}
	responseDeadlineTimeout := t.responseDeadline
	if responseDeadlineTimeout <= 0 {
		responseDeadlineTimeout = doubaoRealtimeResponseDeadline
	}
	responseDeadline := newRealtimeResponseDeadline(responseDeadlineTimeout, closeSession)
	responseDeadlineError := func() error {
		if !responseDeadline.didExpire() {
			return nil
		}
		return doubaoRealtimeRecoverable(
			"response deadline exceeded",
			fmt.Errorf("response did not complete within %s", responseDeadlineTimeout),
		)
	}

	assistant := runtime.assistant
	pushToTalk := runtime.pushToTalk
	pttTurn := runtime.pttTurn
	var pttASR pttASRWait
	pttResponses := &doubaoRealtimePTTResponses{}
	var pttControl sync.Mutex
	// Order completion interrupts with PTT route replacement without holding a
	// state mutex during provider I/O. A successor cancels its predecessor's
	// pending completion call before accepting the new route.
	var pttSessionControl sync.Mutex
	type completionInterrupt struct {
		ctx    context.Context
		cancel context.CancelFunc
		done   chan struct{}
	}
	var pendingCompletionInterrupt *completionInterrupt
	textResponses := &doubaoRealtimeTextResponses{}
	var realtimeSpoken *doubaoRealtimeSpokenResponse
	var realtimeSpokenEpoch uint64
	var realtimeVAD realtimeVADResponses
	var realtimeInputGeneration atomic.Uint64
	streamIDs := runtime.streamIDs
	audioInputs := runtime.audioInputs
	// A provider VAD segment, rather than the long-lived input route, owns
	// realtime user audio. Publish it before that segment's transcript EOS.
	historyAudio := &realtimeHistoryAudio{}
	// initiativeActive is set while the hidden opening query owns the
	// assistant route. Push-to-talk event routing is bypassed for that
	// response because no push-to-talk turn produced it.
	var initiativeActive atomic.Bool
	pttEvents := func() bool {
		return t.mode == ModePushToTalk && !initiativeActive.Load()
	}

	markAssistantPending := func(streamID string, epoch uint64) {
		assistant.markPending(streamID, epoch)
	}
	markAssistantStarted := func(streamID string) uint64 {
		return assistant.markStarted(streamID)
	}
	interruptAssistantState := func(streamID string, force bool) bool {
		epoch := assistant.currentEpoch()
		interruption := assistant.interruptRoutes(streamID, force)
		if !interruption.interrupted {
			return false
		}
		responseDeadline.finish(epoch)
		pttUncommitted := pttEvents() && !pttTurn.outputCommitted()
		initiativeActive.Store(false)
		discarded := output.discardChunks(func(chunk *genx.MessageChunk) bool {
			return isDoubaoRealtimeAssistantChunk(chunk, interruption.streamID)
		})
		for _, chunk := range discarded {
			if !chunk.IsBeginOfStream() {
				continue
			}
			switch chunk.Part.(type) {
			case genx.Text:
				interruption.textStarted = false
			case *genx.Blob:
				interruption.audioStarted = false
			}
		}
		if pttUncommitted {
			interruption.textStarted = false
			interruption.audioStarted = false
		}
		if interruption.textOpen {
			if !interruption.textStarted {
				_ = output.Push(&genx.MessageChunk{
					Role: genx.RoleModel,
					Part: genx.Text(""),
					Ctrl: &genx.StreamCtrl{StreamID: interruption.streamID, Label: doubaoRealtimeAssistantLabel, BeginOfStream: true},
				})
			}
			textEOS := &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: genx.Text(""),
				Ctrl: &genx.StreamCtrl{StreamID: interruption.streamID, Label: doubaoRealtimeAssistantLabel, EndOfStream: true, Error: doubaoRealtimeInterrupted},
			}
			_ = output.Push(textEOS)
		}
		if interruption.audioOpen {
			if !interruption.audioStarted {
				_ = output.Push(&genx.MessageChunk{
					Role: genx.RoleModel,
					Part: &genx.Blob{MIMEType: t.outputMIMEType()},
					Ctrl: &genx.StreamCtrl{StreamID: interruption.streamID, Label: doubaoRealtimeAssistantLabel, BeginOfStream: true},
				})
			}
			audioEOS := &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: &genx.Blob{MIMEType: t.outputMIMEType()},
				Ctrl: &genx.StreamCtrl{StreamID: interruption.streamID, Label: doubaoRealtimeAssistantLabel, EndOfStream: true, Error: doubaoRealtimeInterrupted},
			}
			_ = output.Push(audioEOS)
		}
		return true
	}
	interruptAssistant := func(streamID string, force bool) (bool, error) {
		interrupted := interruptAssistantState(streamID, force)
		if !interrupted {
			return false, nil
		}
		if t.mode != ModePushToTalk {
			return true, nil
		}
		if err := session.Interrupt(ctx); err != nil {
			return true, doubaoRealtimeRecoverable("interrupt response", err)
		}
		return true, nil
	}
	pushAssistantOutput := func(epoch uint64, response *doubaoRealtimePTTResponse, chunk *genx.MessageChunk) error {
		if !pttEvents() {
			_, err := assistant.pushIfCurrent(epoch, chunk, func() error {
				return output.Push(chunk)
			})
			return err
		}
		if response == nil {
			return nil
		}
		accepted, err := assistant.pushIfCurrent(epoch, chunk, func() error {
			return response.push(chunk)
		})
		if !accepted {
			return nil
		}
		if !errors.Is(err, errRealtimePTTOutputLimit) {
			return err
		}
		if _, active, _ := pttTurn.discardResponse(response); active {
			_, _, _ = pushToTalk.abort()
		}
		assistant.setAccept(false)
		assistant.nextEpoch()
		if interruptErr := session.Interrupt(ctx); interruptErr != nil {
			return doubaoRealtimeRecoverable("interrupt response after push-to-talk output limit", interruptErr)
		}
		return nil
	}
	spokenResponse := func(response *doubaoRealtimePTTResponse) *doubaoRealtimeSpokenResponse {
		var state *doubaoRealtimeSpokenResponse
		switch {
		case response != nil:
			state = &response.spoken
			state.expectsContent = true
		case t.mode == ModeText:
			current := textResponses.current()
			if current == nil {
				return nil
			}
			state = &current.spoken
			state.expectsContent = true
		default:
			if realtimeSpoken == nil || realtimeSpokenEpoch != assistant.currentEpoch() {
				realtimeSpokenEpoch = assistant.currentEpoch()
				realtimeSpoken = &doubaoRealtimeSpokenResponse{}
			}
			state = realtimeSpoken
		}
		state.textOnly = t.textOutput
		return state
	}
	applySpokenTransition := func(
		epoch uint64,
		response *doubaoRealtimePTTResponse,
		streamID string,
		transition doubaoRealtimeSpokenTransition,
	) error {
		if transition.openText {
			bos := &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: genx.Text(""),
				Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: doubaoRealtimeAssistantLabel, BeginOfStream: true},
			}
			if err := pushAssistantOutput(epoch, response, bos); err != nil {
				return err
			}
		}
		if transition.openAudio {
			bos := &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: &genx.Blob{MIMEType: t.outputMIMEType()},
				Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: doubaoRealtimeAssistantLabel, BeginOfStream: true},
			}
			if err := pushAssistantOutput(epoch, response, bos); err != nil {
				return err
			}
		}
		for _, text := range transition.text {
			chunk := &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: genx.Text(text),
				Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: doubaoRealtimeAssistantLabel},
			}
			if err := pushAssistantOutput(epoch, response, chunk); err != nil {
				return err
			}
		}
		if transition.closeText {
			eos := &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: genx.Text(""),
				Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: doubaoRealtimeAssistantLabel, EndOfStream: true},
			}
			eos.Ctrl.Error = transition.errorText
			if err := pushAssistantOutput(epoch, response, eos); err != nil {
				return err
			}
		}
		if transition.closeAudio {
			eos := &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: &genx.Blob{MIMEType: t.outputMIMEType()},
				Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: doubaoRealtimeAssistantLabel, EndOfStream: true},
			}
			eos.Ctrl.Error = transition.errorText
			if err := pushAssistantOutput(epoch, response, eos); err != nil {
				return err
			}
		}
		return nil
	}
	eventsDone := make(chan struct{})
	eventsResult := make(chan error, 1)
	go func() {
		defer close(eventsDone)
		defer responseDeadline.stop()
		lastTranscriptText := ""
		semanticASR := false
		transcriptOpen := false
		initiativeStarted := false
		var realtimeVADGeneration uint64
		closeInputSegment := func(errText string) error {
			inputStreamID := streamIDs.endInputSegment()
			if err := pushHistoryAudioSegment(output, inputStreamID, historyAudio.take(inputStreamID)); err != nil {
				return err
			}
			doneChunk := &genx.MessageChunk{
				Role: genx.RoleUser,
				Part: genx.Text(""),
				Ctrl: &genx.StreamCtrl{
					StreamID:    inputStreamID,
					Label:       doubaoRealtimeTranscriptLabel,
					EndOfStream: true,
					Error:       errText,
				},
			}
			if err := output.Push(doneChunk); err != nil {
				return err
			}
			lastTranscriptText = ""
			transcriptOpen = false
			return nil
		}
		receive := func() (retErr error) {
			defer func() {
				if t.mode == ModeRealtime && transcriptOpen {
					errText := ""
					if isDoubaoRealtimeRecoverable(retErr) {
						errText = retErr.Error()
					}
					if err := closeInputSegment(errText); retErr == nil && err != nil {
						retErr = err
					}
				}
			}()
			if runtime.claimInitiative(t.initiative) {
				// Agent initiative: the dialogue model opens the conversation from
				// a hidden ChatTextQuery. The query text never reaches output or
				// history; only the assistant response is published on the
				// synthetic "initiative" route.
				streamIDs.beginInput(doubaoRealtimeInitiativeStreamID)
				responseStreamID := streamIDs.endInputSegment()
				assistant.setAccept(true)
				epoch := assistant.nextEpoch()
				realtimeSpoken = &doubaoRealtimeSpokenResponse{expectsContent: true}
				realtimeSpokenEpoch = epoch
				if t.mode == ModeText {
					textResponses.begin()
				}
				markAssistantPending(responseStreamID, epoch)
				if t.mode != ModeText {
					responseDeadline.start(epoch)
				}
				initiativeActive.Store(true)
				slog.InfoContext(ctx, "doubao: sending agent initiative query", "stream_id", responseStreamID)
				if err := session.SendText(ctx, t.initiativeQuery); err != nil {
					initiativeActive.Store(false)
					runtime.releaseInitiative()
					slog.ErrorContext(ctx, "doubao: send initiative query error", "error", err)
					return doubaoRealtimeRecoverable("send initiative query", err)
				}
			}
			for event, err := range session.Recv() {
				if err != nil {
					if timeoutErr := responseDeadlineError(); timeoutErr != nil {
						return timeoutErr
					}
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return doubaoRealtimeRecoverable("receive events", err)
				}
				if event == nil {
					continue
				}
				// The SDK returns 599 as a nonterminal event carrying Error.
				// PTT conservatively replaces the affected dialogue; other input
				// modes keep the SDK's nonterminal policy.
				if t.mode == ModePushToTalk && event.Type == doubaospeech.EventDialogCommonError {
					var cause error = errors.New("provider reported a dialogue error")
					if event.Error != nil {
						cause = event.Error
					}
					return doubaoRealtimeRecoverable("dialog common error", fmt.Errorf(
						"event=%d status=%q question_id=%q reply_id=%q: %w",
						event.Type, event.StatusCode, event.QuestionID, event.ReplyID, cause,
					))
				}

				streamID := streamIDs.response()
				if pttEvents() {
					streamID = firstNonEmptyString(pttTurn.stream(), streamID)
				}
				if t.mode == ModeRealtime {
					if generation := realtimeInputGeneration.Load(); generation != realtimeVADGeneration {
						realtimeVAD = realtimeVADResponses{}
						realtimeVADGeneration = generation
					}
					switch event.Type {
					case doubaospeech.EventASRInfo, doubaospeech.EventASRResponse, doubaospeech.EventASREnded:
						accepted, changed := realtimeVAD.questionStarted(event.QuestionID)
						if !accepted {
							continue
						}
						if changed && realtimeVAD.tagged && realtimeSpoken != nil &&
							realtimeSpokenEpoch == assistant.currentEpoch() &&
							(realtimeSpoken.textOpen || realtimeSpoken.audioOpen) {
							// The provider already accepted the continuing speech.
							// Keep that session; response IDs exclude its old reply.
							interruptAssistantState(streamID, false)
						}
					}
					if !realtimeVAD.acceptsOutput(event) {
						continue
					}
				}

				switch event.Type {
				case doubaospeech.EventASRInfo:
					slog.InfoContext(ctx, "doubao: ASR speech detected", "stream_id", streamIDs.input(), "question_id", event.QuestionID)
					if t.mode == ModeRealtime {
						if strings.TrimSpace(event.QuestionID) != "" && realtimeVAD.tagged {
							continue
						}
						// Before assistant BOS this can be continued speech for an
						// already submitted question. Keep the provider session so
						// its buffered audio can reach the next ASREnded; there is
						// no published assistant route to cut off yet.
						if realtimeSpoken == nil || realtimeSpokenEpoch != assistant.currentEpoch() ||
							(!realtimeSpoken.textOpen && !realtimeSpoken.audioOpen) {
							continue
						}
						interrupted, err := interruptAssistant(streamID, false)
						if err != nil {
							return err
						}
						if interrupted {
							return doubaoRealtimeRecoverable("interrupt handoff", errDoubaoRealtimeInterruptHandoff)
						}
					}

				case doubaospeech.EventASRResponse:
					text := strings.TrimSpace(event.Text)
					if text == "" {
						text = realtimeASRText(event.Payload)
					}
					if t.mode == ModePushToTalk {
						pttControl.Lock()
						generation := pttASR.pending(pttTurn.currentGeneration())
						pttTurn.updateHypothesisFor(generation, text)
						pttControl.Unlock()
						continue
					}
					semanticASR = semanticASR || realtimeTextHasSemantic(text)
					if text != "" {
						delta := realtimeTextDelta(lastTranscriptText, text)
						if delta == "" {
							continue
						}
						if t.mode == ModeRealtime && !transcriptOpen && !realtimeTextHasSemantic(delta) {
							lastTranscriptText = ""
							continue
						}
						lastTranscriptText = text
						outChunk := &genx.MessageChunk{
							Role: genx.RoleUser,
							Part: genx.Text(delta),
							Ctrl: &genx.StreamCtrl{StreamID: streamIDs.input(), Label: doubaoRealtimeTranscriptLabel, BeginOfStream: !transcriptOpen},
						}
						if err := output.Push(outChunk); err != nil {
							return err
						}
						transcriptOpen = true
						if t.mode == ModeRealtime && realtimeASRResponseEndsSegment(event, delta) {
							if err := closeInputSegment(""); err != nil {
								return err
							}
						}
					}

				case doubaospeech.EventASREnded:
					slog.InfoContext(ctx, "doubao: ASR ended", "stream_id", streamIDs.input(), "upstream_session_id", session.SessionID(), "event", event.Type)
					if t.mode == ModePushToTalk {
						pttControl.Lock()
						pttGeneration := pttASR.finish()
						if pttGeneration == 0 {
							pttControl.Unlock()
							continue
						}
						text := strings.TrimSpace(event.Text)
						if text == "" {
							text = realtimeASRText(event.Payload)
						}
						pttTurn.updateHypothesisFor(pttGeneration, text)
						matched, semantic, err := pttTurn.markASREndedFor(pttGeneration)
						if err != nil {
							pttControl.Unlock()
							return err
						}
						if !matched {
							pttControl.Unlock()
							continue
						}
						if !semantic {
							streamID, completed, err := pttTurn.completeEmptyFor(pttGeneration, t.outputMIMEType())
							if err != nil {
								pttControl.Unlock()
								return err
							}
							if completed {
								pushToTalk.completeEmpty(streamID)
								runtime.markEmptyPTTTrailingRoute(streamID)
							}
							pttControl.Unlock()
							if completed {
								// The provider does not accept another PTT ASR turn after an
								// empty ASREnded on this session. Complete the owned routes
								// first, then replace only the provider session while keeping
								// the caller's Transformer stream alive.
								return errDoubaoRealtimeEmptyPTTHandoff
							}
							continue
						}
						assistant.setAccept(true)
						epoch := assistant.nextEpoch()
						response := pttTurn.bindResponseFor(pttGeneration, epoch, doubaoRealtimeEventResponseIdentity(event))
						if response == nil {
							pttControl.Unlock()
							continue
						}
						pttResponses.add(response)
						markAssistantPending(response.streamID, epoch)
						pttControl.Unlock()
						continue
					}
					assistant.setAccept(true)
					epoch := assistant.nextEpoch()
					realtimeSpoken = &doubaoRealtimeSpokenResponse{expectsContent: semanticASR || realtimeTextHasSemantic(event.Text) || realtimeTextHasSemantic(realtimeASRText(event.Payload))}
					realtimeSpokenEpoch = epoch
					if t.mode == ModeRealtime && !semanticASR {
						// No transcript claimed this segment. Its audio must not
						// become part of the next recognized utterance.
						historyAudio.discard()
					}
					semanticASR = false
					responseStreamID := ""
					switch {
					case transcriptOpen:
						if err := closeInputSegment(""); err != nil {
							return err
						}
						responseStreamID = streamIDs.response()
					case streamIDs.response() == "":
						responseStreamID = streamIDs.endInputSegment()
					default:
						responseStreamID = streamIDs.response()
					}
					markAssistantPending(responseStreamID, epoch)
					if t.mode == ModeRealtime {
						responseDeadline.start(epoch)
					}

				case doubaospeech.EventTTSStarted:
					if t.textOutput {
						// Text-only sessions own no audio route; any provider TTS
						// lifecycle is ignored.
						continue
					}
					var response *doubaoRealtimePTTResponse
					var epoch uint64
					if pttEvents() {
						response = pttResponses.startAudio(doubaoRealtimeEventResponseIdentity(event))
						if response == nil {
							continue
						}
						streamID = response.streamID
						epoch = response.epoch
						response.ttsStarted = true
						pushToTalk.responseStarted(streamID, true)
					} else {
						if !assistant.acceptsOutput() {
							continue
						}
						if t.mode == ModeText {
							textResponses.markTTSStarted()
						}
						epoch = markAssistantStarted(streamID)
					}
					state := spokenResponse(response)
					if state == nil {
						continue
					}
					if initiativeActive.Load() {
						initiativeStarted = true
					}
					if err := applySpokenTransition(epoch, response, streamID, state.ttsStarted(event.Text)); err != nil {
						return err
					}

				case doubaospeech.EventTTSSegmentEnd:
					if t.textOutput {
						continue
					}
					var response *doubaoRealtimePTTResponse
					if pttEvents() {
						response = pttResponses.matchAudio(doubaoRealtimeEventResponseIdentity(event))
						if response == nil {
							continue
						}
					} else if !assistant.acceptsOutput() {
						continue
					}
					if state := spokenResponse(response); state != nil {
						state.ttsSegmentEnded(event.Text)
					}

				case doubaospeech.EventChatResponse:
					var response *doubaoRealtimePTTResponse
					epoch := assistant.currentEpoch()
					if pttEvents() {
						response = pttResponses.match(doubaoRealtimeEventResponseIdentity(event))
						if response == nil {
							continue
						}
						streamID = response.streamID
						epoch = response.epoch
						pushToTalk.responseStarted(streamID, false)
					} else if !assistant.acceptsOutput() {
						continue
					} else if t.textOutput {
						// Text-only responses start at their first ChatResponse
						// instead of TTSStarted.
						epoch = markAssistantStarted(streamID)
					}
					state := spokenResponse(response)
					if state == nil {
						continue
					}
					if initiativeActive.Load() {
						initiativeStarted = true
					}
					if err := applySpokenTransition(epoch, response, streamID, state.chat(event.Text)); err != nil {
						return err
					}

				case doubaospeech.EventTTSAudioData:
					if t.textOutput {
						continue
					}
					var response *doubaoRealtimePTTResponse
					epoch := assistant.currentEpoch()
					if pttEvents() {
						response = pttResponses.matchAudio(doubaoRealtimeEventResponseIdentity(event))
						if response == nil {
							continue
						}
						streamID = response.streamID
						epoch = response.epoch
						response.ttsStarted = true
						pushToTalk.responseStarted(streamID, true)
					} else if !assistant.acceptsOutput() {
						continue
					} else if t.mode == ModeText {
						textResponses.markTTSStarted()
					}
					if len(event.Audio) > 0 {
						state := spokenResponse(response)
						if state == nil {
							continue
						}
						if initiativeActive.Load() {
							initiativeStarted = true
						}
						if err := applySpokenTransition(epoch, response, streamID, state.audioStarted()); err != nil {
							return err
						}
						blobs, err := t.outputAudioBlobs(event.Audio)
						if err != nil {
							return err
						}
						for _, blob := range blobs {
							if len(blob.Data) > 0 {
								state.contentEmitted = true
							}
							outChunk := &genx.MessageChunk{
								Role: genx.RoleModel,
								Part: blob,
								Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: doubaoRealtimeAssistantLabel},
							}
							if err := pushAssistantOutput(epoch, response, outChunk); err != nil {
								return err
							}
						}
					}

				case doubaospeech.EventTTSFinished:
					if t.textOutput {
						continue
					}
					var response *doubaoRealtimePTTResponse
					epoch := assistant.currentEpoch()
					if pttEvents() {
						response = pttResponses.match(doubaoRealtimeEventResponseIdentity(event))
						if response == nil {
							continue
						}
						streamID = response.streamID
						epoch = response.epoch
					} else if !assistant.acceptsOutput() {
						if t.mode == ModeText {
							textResponses.markTTSFinished()
						}
						continue
					}
					state := spokenResponse(response)
					if state == nil {
						continue
					}
					if err := applySpokenTransition(epoch, response, streamID, state.finishTTS()); err != nil {
						return err
					}
					if state.done() && (t.mode == ModeRealtime || initiativeActive.Load()) {
						responseDeadline.finish(epoch)
					}
					if response != nil {
						pushToTalk.ttsFinished(streamID)
						response.ttsFinished = true
						pttResponses.finish(response)
					} else if t.mode == ModeText {
						textResponses.markTTSFinished()
					}
					if state.done() {
						initiativeActive.Store(false)
					}

				case doubaospeech.EventChatEnded:
					var response *doubaoRealtimePTTResponse
					epoch := assistant.currentEpoch()
					if pttEvents() {
						response = pttResponses.match(doubaoRealtimeEventResponseIdentity(event))
						if response == nil {
							continue
						}
						streamID = response.streamID
						epoch = response.epoch
						pushToTalk.chatEnded(streamID)
						if t.textOutput {
							// With push-to-talk and text-only output, SC 2.0 does
							// not accept the next audio turn after ChatEnded alone.
							// Release only the turn that still owns the session. A
							// delayed ChatEnded from a replaced response must not
							// interrupt its successor.
							pttSessionControl.Lock()
							var attempt *completionInterrupt
							if pttTurn.ownsResponse(response) {
								interruptCtx, cancel := context.WithCancel(ctx)
								attempt = &completionInterrupt{ctx: interruptCtx, cancel: cancel, done: make(chan struct{})}
								pendingCompletionInterrupt = attempt
							}
							pttSessionControl.Unlock()
							var interruptErr error
							if attempt != nil {
								if attempt.ctx.Err() == nil {
									interruptErr = session.Interrupt(attempt.ctx)
								}
								pttSessionControl.Lock()
								superseded := pendingCompletionInterrupt != attempt
								if !superseded {
									pendingCompletionInterrupt = nil
								}
								pttSessionControl.Unlock()
								attempt.cancel()
								close(attempt.done)
								if interruptErr != nil && !superseded {
									return doubaoRealtimeRecoverable("finish text-only push-to-talk response", interruptErr)
								}
							}
							// ChatEnded completes a text-only response. Record the
							// provider completion before the text EOS can be observed.
							pushToTalk.responseStarted(streamID, false)
							pushToTalk.ttsFinished(streamID)
							response.ttsFinished = true
						}
					} else if !assistant.acceptsOutput() {
						if t.mode == ModeText {
							if t.textOutput {
								textResponses.markTTSFinished()
							}
							textResponses.markChatEnded()
						}
						continue
					}
					state := spokenResponse(response)
					if state == nil {
						continue
					}
					if err := applySpokenTransition(epoch, response, streamID, state.finishChat()); err != nil {
						return err
					}
					if state.done() && (t.mode == ModeRealtime || initiativeActive.Load()) {
						responseDeadline.finish(epoch)
					}
					if response != nil {
						response.chatEnded = true
						pttResponses.finish(response)
					} else if t.mode == ModeText {
						if t.textOutput {
							textResponses.markTTSFinished()
						}
						textResponses.markChatEnded()
					}
					if state.done() {
						initiativeActive.Store(false)
					}

				case doubaospeech.EventUsageResponse:
					t.recordUsage(ctx, event.Usage)

				case doubaospeech.EventSessionFinished:
					slog.InfoContext(ctx, "doubao: session ended")
					return doubaoRealtimeRecoverable("session finished", io.EOF)
				}
			}
			if timeoutErr := responseDeadlineError(); timeoutErr != nil {
				return timeoutErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return doubaoRealtimeRecoverable("receive events", io.EOF)
		}
		err := receive()
		// A provider loss before the opening response started hands the
		// initiative to the replacement session. Once the response started,
		// or the Peer interrupted it, the opening is never repeated.
		if initiativeActive.Swap(false) && !initiativeStarted &&
			isDoubaoRealtimeRecoverable(err) &&
			!errors.Is(err, errDoubaoRealtimeInterruptHandoff) &&
			!errors.Is(err, errDoubaoRealtimeEmptyPTTHandoff) {
			runtime.releaseInitiative()
		}
		eventsResult <- err
	}()
	defer func() {
		timeout := pttASR.stop()
		closeSession()
		<-eventsDone
		if timeout != nil && ctx.Err() == nil && result != nil {
			result = doubaoRealtimeRecoverable("finalize push-to-talk ASR", timeout)
		}
	}()

	slog.InfoContext(ctx, "doubao: starting audio send loop")

	var textInput doubaoRealtimeTextInput
	audioSent := 0
	// turnAudioSent counts the frames submitted for the open push-to-talk turn
	// only, so a turn that captured nothing is recognizable at its EOS.
	turnAudioSent := 0
	turnAudioReceived := false
	inputRouteID := ""
	inputAudioEnded := false
	// completeAudiolessTurn closes a push-to-talk turn the provider never saw,
	// publishing the same empty transcript and assistant routes an empty
	// ASREnded produces. The provider session stays open because it holds no
	// state for the turn.
	completeAudiolessTurn := func(streamID string) error {
		pttControl.Lock()
		generation := pttTurn.currentGeneration()
		if err := pttTurn.markInputEnded(); err != nil {
			pttControl.Unlock()
			return err
		}
		if _, _, err := pttTurn.markASREndedFor(generation); err != nil {
			pttControl.Unlock()
			return err
		}
		routeID, completed, err := pttTurn.completeEmptyFor(generation, t.outputMIMEType())
		if err != nil {
			pttControl.Unlock()
			return err
		}
		if completed {
			pushToTalk.completeEmpty(routeID)
		}
		pttControl.Unlock()
		slog.InfoContext(ctx, "doubao: completed push-to-talk turn without audio", "stream_id", streamID, "completed", completed)
		return nil
	}
	sendAudioFrames := func(frames [][]byte) error {
		for _, audio := range frames {
			if len(audio) == 0 {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			audioSent++
			turnAudioSent++
			if err := session.SendAudio(ctx, audio); err != nil {
				return doubaoRealtimeRecoverable("send audio", err)
			}
		}
		return nil
	}
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-output.Done():
		case <-eventsDone:
		}
		close(stop)
	}()
	for {
		chunk, err, stopped := doubaoRealtimeNextOrDone(input, stop)
		streamlog.ObserveInputRead(ctx, chunk, err)
		if stopped {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			select {
			case <-output.Done():
				return nil
			default:
			}
			return <-eventsResult
		}
		if err != nil {
			if !genx.IsStreamDone(err) {
				slog.ErrorContext(ctx, "doubao: input error", "error", err)
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			frames, err := audioInputs.flush()
			if err != nil {
				return err
			}
			if err := sendAudioFrames(frames); err != nil {
				return err
			}
			slog.InfoContext(ctx, "doubao: input EOF", "audioSent", audioSent)
			var responseDone <-chan struct{}
			var wait bool
			switch t.mode {
			case ModePushToTalk:
				responseDone, wait = pttTurn.responseDone()
			case ModeText:
				responseDone, wait = textResponses.responseDone()
			}
			if wait {
				select {
				case <-responseDone:
					return nil
				default:
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-output.Done():
					return nil
				case <-responseDone:
					return nil
				case eventErr := <-eventsResult:
					return eventErr
				}
			}
			return nil
		}

		if chunk == nil {
			continue
		}
		_, isText := chunk.Part.(genx.Text)
		textBoundary := chunk.Part == nil && (chunk.IsBeginOfStream() || textInput.text.Len() > 0)
		if t.mode == ModeText || isText || textBoundary {
			chunk, err = textInput.push(chunk)
			if err != nil {
				return err
			}
			if chunk == nil {
				continue
			}
		}
		if t.mode == ModePushToTalk && runtime.consumeEmptyPTTTrailingEOS(chunk) {
			continue
		}
		if t.mode == ModePushToTalk && pushToTalk.discard(chunk) {
			if realtimeAudioInputEOS(chunk) {
				streamID := streamIDs.serviceInput(chunk)
				// Discarding ends at this audio boundary. Only now retire the
				// containing route's trailing EOS, so it cannot reach the new
				// session as EOS-before-BOS or keep discarding the next BOS.
				runtime.markFailedPTTTrailingRoute(streamID)
				historyStreamID := streamIDs.historyInput(chunk)
				mimeType := ""
				if blob, ok := chunk.Part.(*genx.Blob); ok {
					mimeType = blob.MIMEType
				}
				if err := runtime.history.close(output, historyStreamID, mimeType); err != nil {
					return err
				}
				audioInputs.closeStream(streamID)
			}
			continue
		}

		if chunk.IsBeginOfStream() && chunk.Ctrl != nil && chunk.Ctrl.StreamID != "" {
			streamID := strings.TrimSpace(chunk.Ctrl.StreamID)
			newRoute := streamID != inputRouteID
			if newRoute {
				// An interrupted route's partial frame must never be padded or
				// carried into the replacement input's encoder.
				audioInputs.close()
			}
			// A control-only BOS always declares a route boundary and must pass
			// through the PTT state machine, where a duplicate is rejected. A
			// part-bearing BOS on the current route only declares that MIME
			// channel and must not begin the route a second time.
			if (newRoute || chunk.Part == nil) && t.mode == ModePushToTalk {
				if pttASR.pending(0) != 0 {
					// Without the previous 459, FIFO cannot distinguish its late
					// events from the new turn's events. Retain this unread BOS and
					// close/join the old session before accepting any new audio.
					// Previously submitted audio is never replayed.
					input.pending = &doubaoRealtimeInputResult{chunk: chunk}
					return doubaoRealtimeRecoverable("replace unresolved push-to-talk ASR", fmt.Errorf(
						"ASREnded missing before new input stream %q", streamID,
					))
				}
				pttSessionControl.Lock()
				var previousCompletionDone <-chan struct{}
				if pendingCompletionInterrupt != nil {
					pendingCompletionInterrupt.cancel()
					previousCompletionDone = pendingCompletionInterrupt.done
					pendingCompletionInterrupt = nil
				}
				pttControl.Lock()
				bargeIn, previousStreamID, err := pushToTalk.begin(streamID)
				if err != nil {
					pttControl.Unlock()
					pttSessionControl.Unlock()
					return err
				}
				interruptStreamID := streamID
				if previousStreamID != "" {
					interruptStreamID = previousStreamID
				}
				interrupted := interruptAssistantState(interruptStreamID, bargeIn)
				if interrupted {
					_, _, _ = pttTurn.discard()
				}
				streamIDs.beginInput(streamID)
				pttTurn.begin(
					output,
					streamIDs.input(),
					doubaoRealtimeAssistantLabel,
					doubaoRealtimePTTOutputLimit,
					realtimePTTOutputByteLimit(doubaoRealtimePTTOutputLimit, t.sampleRate, t.channels),
				)
				pttControl.Unlock()
				pttSessionControl.Unlock()
				// Cancellation does not retract a provider write already in flight.
				// Wait for it to stop before sending any operation for this turn.
				if previousCompletionDone != nil {
					<-previousCompletionDone
				}
				inputRouteID = streamID
				inputAudioEnded = false
				turnAudioSent = 0
				turnAudioReceived = false
				if interrupted {
					if err := session.Interrupt(ctx); err != nil {
						return doubaoRealtimeRecoverable("interrupt response", err)
					}
				}
				slog.InfoContext(ctx, "doubao: received route BOS", "stream_id", streamID)
			}
			if newRoute && t.mode != ModePushToTalk {
				interrupted, err := interruptAssistant(streamID, false)
				if err != nil {
					return err
				}
				streamIDs.beginInput(streamID)
				inputRouteID = streamID
				inputAudioEnded = false
				realtimeInputGeneration.Add(1)
				slog.InfoContext(ctx, "doubao: received route BOS", "stream_id", streamID)
				if t.mode == ModeRealtime && interrupted {
					return doubaoRealtimeRecoverable("interrupt handoff", errDoubaoRealtimeInterruptHandoff)
				}
			}
			if chunk.Part == nil && !chunk.IsEndOfStream() {
				continue
			}
		}

		audioEOS := realtimeAudioInputEOS(chunk)
		if cause := genx.StreamError(chunk.Ctrl); audioEOS && cause != nil {
			streamID := streamIDs.serviceInput(chunk)
			audioInputs.closeStream(streamID)
			if err := ctx.Err(); err != nil {
				return err
			}
			if t.mode == ModePushToTalk && !inputAudioEnded {
				// EndASR would commit the failed capture. Once any audio reached
				// the provider, close and join it before retiring the local turn;
				// only a replacement session may consume the next turn's input.
				if turnAudioSent > 0 {
					closeSession()
					<-eventsDone
				}
				pttControl.Lock()
				_, active, committed := pttTurn.discard()
				_, _, _ = pushToTalk.abort()
				pushToTalk.discard(chunk) // This EOS also ends the discard phase.
				pttControl.Unlock()
				mimeType := ""
				if blob, ok := chunk.Part.(*genx.Blob); ok {
					mimeType = blob.MIMEType
				}
				if err := runtime.history.closeWithError(output, streamIDs.historyInput(chunk), mimeType, cause); err != nil {
					return err
				}
				if active && !committed {
					t.pushInputEOSError(output, streamID, cause)
				}
				inputAudioEnded = true
				runtime.markFailedPTTTrailingRoute(streamID)
				if turnAudioSent > 0 {
					return errDoubaoRealtimeFailedPTTHandoff
				}
			}
			continue
		}

		switch p := chunk.Part.(type) {
		case *genx.Blob:
			if t.mode == ModeText {
				return fmt.Errorf("doubao realtime text mode does not accept audio input")
			}
			if t.mode == ModePushToTalk {
				if err := pushToTalk.requireCapturing("audio"); err != nil {
					return err
				}
			}
			streamID := streamIDs.serviceInput(chunk)
			audioInput, err := audioInputs.streamForBlob(streamID, p)
			if err != nil {
				slog.ErrorContext(ctx, "doubao: prepare audio error", "error", err)
				t.pushInputEOSError(output, streamID, err)
				audioInputs.closeStream(streamID)
				return err
			}
			if len(p.Data) > 0 {
				turnAudioReceived = true
				historyStreamID := streamIDs.historyInput(chunk)
				if t.mode != ModeRealtime {
					if err := runtime.history.push(output, chunk, historyStreamID); err != nil {
						return err
					}
				}
				frames, err := audioInput.prepareFrames(p)
				if err != nil {
					slog.ErrorContext(ctx, "doubao: prepare audio error", "error", err)
					t.pushInputEOSError(output, streamID, err)
					audioInputs.closeStream(streamID)
					return err
				}
				if t.mode == ModeRealtime {
					if err := historyAudio.append(chunk, streamID); err != nil {
						slog.WarnContext(ctx, "doubao: user history audio unavailable", "error", err)
					}
				}
				if err := sendAudioFrames(frames); err != nil {
					return err
				}
			}
		case genx.Text:
			// Empty ASR results and whitespace are not provider queries. Close
			// an audioless PTT turn so the next recording can start. An empty
			// text MIME boundary within an audio turn must not commit its audio.
			if strings.TrimSpace(string(p)) == "" {
				if t.mode == ModePushToTalk && chunk.IsEndOfStream() && !inputAudioEnded && (len(p) > 0 || turnAudioSent == 0 && !turnAudioReceived) {
					if err := pushToTalk.end(); err != nil {
						return err
					}
					if err := completeAudiolessTurn(streamIDs.serviceInput(chunk)); err != nil {
						return err
					}
					inputAudioEnded = true
				}
				continue
			}
			if len(p) > 0 {
				var response *doubaoRealtimeTextResponse
				if t.mode == ModeText {
					response = textResponses.begin()
					if inputStreamID := streamIDs.serviceInput(chunk); inputStreamID != "" {
						streamIDs.beginInput(inputStreamID)
					}
					responseStreamID := streamIDs.endInputSegment()
					assistant.setAccept(true)
					assistant.markPending(responseStreamID, assistant.currentEpoch())
				}
				if t.mode == ModePushToTalk {
					inputAudioEnded = true
					if err := pushToTalk.end(); err != nil {
						return err
					}
					if err := pttTurn.commitText(); err != nil {
						return err
					}
					assistant.setAccept(true)
					epoch := assistant.nextEpoch()
					pttResponse := pttTurn.bindResponseFor(pttTurn.currentGeneration(), epoch, doubaoRealtimePTTResponseIdentity{})
					if pttResponse == nil {
						return fmt.Errorf("doubao realtime text response has no input route")
					}
					markAssistantPending(pttResponse.streamID, epoch)
					pttResponses.add(pttResponse)
				} else if t.mode == ModeRealtime {
					realtimeInputGeneration.Add(1)
					historyAudio.discard()
					responseStreamID := streamIDs.endInputSegment()
					assistant.setAccept(true)
					epoch := assistant.nextEpoch()
					markAssistantPending(responseStreamID, epoch)
					responseDeadline.start(epoch)
				}
				if err := session.SendText(ctx, string(p)); err != nil {
					textResponses.cancel(response)
					slog.ErrorContext(ctx, "doubao: send text error", "error", err)
					return doubaoRealtimeRecoverable("send text", err)
				}
			}
		}
		if audioEOS {
			streamID := streamIDs.serviceInput(chunk)
			frames, err := audioInputs.flushStream(streamID)
			if err != nil {
				return err
			}
			if err := sendAudioFrames(frames); err != nil {
				return err
			}
			if !inputAudioEnded && t.mode == ModePushToTalk {
				if err := pushToTalk.end(); err != nil {
					return err
				}
				historyStreamID := streamIDs.historyInput(chunk)
				slog.InfoContext(ctx, "doubao: received EOS, ending ASR", "stream_id", streamID, "input_stream_id", historyStreamID, "audioSent", audioSent, "turnAudioSent", turnAudioSent)
				mimeType := ""
				if blob, ok := chunk.Part.(*genx.Blob); ok {
					mimeType = blob.MIMEType
				}
				if err := runtime.history.close(output, historyStreamID, mimeType); err != nil {
					return err
				}
				if turnAudioSent == 0 {
					// A turn that carried no audio has nothing for the provider to
					// recognize: EndASR without audio is answered by no ASREnded at
					// all, which would leave this turn queued forever and make every
					// later ASREnded match the wrong turn. Complete it locally
					// instead and keep the provider session untouched.
					if err := completeAudiolessTurn(streamID); err != nil {
						return err
					}
				} else {
					generation := pttTurn.currentGeneration()
					pttASR.begin(generation)
					// Record the local input boundary before asking the provider to
					// finish ASR. EndASR may synchronously release ASREnded to Recv.
					if err := pttTurn.markInputEnded(); err != nil {
						return err
					}
					if err := session.EndASR(ctx); err != nil {
						slog.ErrorContext(ctx, "doubao: end ASR error", "error", err)
						return doubaoRealtimeRecoverable("end ASR", err)
					}
					pttASR.sent(generation, pttASRFinalizationTimeout, closeSession)
					slog.InfoContext(ctx, "doubao: sent EndASR", "stream_id", streamID, "upstream_session_id", session.SessionID(), "event", 400)
				}
			} else if !inputAudioEnded && t.mode != ModeText {
				slog.InfoContext(ctx, "doubao: received realtime EOS, closing local audio input", "stream_id", streamID, "audioSent", audioSent)
			} else if inputAudioEnded && t.mode == ModePushToTalk && chunk.Part == nil &&
				(inputRouteID == "" || strings.TrimSpace(chunk.Ctrl.StreamID) != inputRouteID) {
				// The first control EOS after a MIME EOS closes the containing
				// route. Any further or mismatched control EOS is a duplicate.
				if err := pushToTalk.end(); err != nil {
					return err
				}
			}
			audioInputs.closeStream(streamID)
			if !inputAudioEnded {
				inputAudioEnded = true
			}
		}
		if chunk.Part == nil && chunk.Ctrl != nil && chunk.IsEndOfStream() && strings.TrimSpace(chunk.Ctrl.StreamID) == inputRouteID {
			inputRouteID = ""
		}
	}
}

func isDoubaoRealtimeAssistantChunk(chunk *genx.MessageChunk, streamID string) bool {
	return chunk != nil && chunk.Role == genx.RoleModel && chunk.Ctrl != nil &&
		chunk.Ctrl.StreamID == streamID && chunk.Ctrl.Label == doubaoRealtimeAssistantLabel
}

func (t *Transformer) pushInputEOSError(output *bufferStream, streamID string, err error) {
	if output == nil || err == nil {
		return
	}
	_ = output.Push(&genx.MessageChunk{
		Role: genx.RoleUser,
		Part: genx.Text(""),
		Ctrl: &genx.StreamCtrl{
			StreamID:      streamID,
			Label:         doubaoRealtimeTranscriptLabel,
			BeginOfStream: true,
		},
	})
	terminal := &genx.MessageChunk{
		Role: genx.RoleUser,
		Part: genx.Text(""),
		Ctrl: &genx.StreamCtrl{
			StreamID:    streamID,
			Label:       doubaoRealtimeTranscriptLabel,
			EndOfStream: true,
		},
	}
	genx.SetStreamError(terminal.Ctrl, err)
	_ = output.Push(terminal)
}

func doubaoRealtimeEventResponseIdentity(event *doubaospeech.RealtimeEvent) doubaoRealtimePTTResponseIdentity {
	if event == nil {
		return doubaoRealtimePTTResponseIdentity{}
	}
	return doubaoRealtimePTTResponseIdentity{
		replyID:    strings.TrimSpace(event.ReplyID),
		questionID: strings.TrimSpace(event.QuestionID),
	}
}

func realtimeASRText(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	var decoded struct {
		Extra struct {
			OriginText               string `json:"origin_text"`
			SoftFinishParalinguistic *struct {
				ASRText string `json:"asr_text"`
			} `json:"soft_finish_paralinguistic"`
		} `json:"extra"`
		Results []struct {
			Alternatives []struct {
				Text string `json:"text"`
			} `json:"alternatives"`
		} `json:"results"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return ""
	}
	if decoded.Extra.SoftFinishParalinguistic != nil {
		if text := strings.TrimSpace(decoded.Extra.SoftFinishParalinguistic.ASRText); text != "" {
			return text
		}
	}
	if text := strings.TrimSpace(decoded.Extra.OriginText); text != "" {
		return text
	}
	for i := range slices.Backward(decoded.Results) {
		alternatives := decoded.Results[i].Alternatives
		for j := range slices.Backward(alternatives) {
			if text := strings.TrimSpace(alternatives[j].Text); text != "" {
				return text
			}
		}
	}
	return ""
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func realtimeTextDelta(previous, current string) string {
	if current == "" || current == previous {
		return ""
	}
	if previous != "" && strings.HasPrefix(current, previous) {
		return current[len(previous):]
	}
	if previous != "" {
		if suffix, ok := realtimeTextSuffixAfterNormalizedPrefix(previous, current); ok {
			return suffix
		}
		previousNorm := realtimeNormalizeText(previous)
		currentNorm := realtimeNormalizeText(current)
		if previousNorm != "" && currentNorm != "" && strings.Contains(previousNorm, currentNorm) {
			return ""
		}
	}
	return current
}

func realtimeTextSuffixAfterNormalizedPrefix(previous, current string) (string, bool) {
	previousNorm := realtimeNormalizeText(previous)
	if previousNorm == "" {
		return current, true
	}
	matched := 0
	for i, r := range current {
		norm := realtimeNormalizeText(string(r))
		if norm == "" {
			continue
		}
		if matched >= len(previousNorm) || !strings.HasPrefix(previousNorm[matched:], norm) {
			return "", false
		}
		matched += len(norm)
		if matched == len(previousNorm) {
			return current[i+len(string(r)):], true
		}
	}
	return "", matched == len(previousNorm)
}

func realtimeNormalizeText(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || (r >= '\u4e00' && r <= '\u9fff') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func realtimeTextHasSemantic(text string) bool {
	return realtimeNormalizeText(text) != ""
}

func realtimeASRResponseEndsSegment(event *doubaospeech.RealtimeEvent, delta string) bool {
	if event == nil || !realtimeTextHasSemantic(delta) {
		return false
	}
	for _, result := range event.Results {
		text := strings.TrimSpace(result.Text)
		if text == "" {
			text = strings.TrimSpace(event.Text)
		}
		if text == "" {
			text = strings.TrimSpace(delta)
		}
		if !result.IsInterim && realtimeTextHasSemantic(text) {
			return true
		}
	}
	if event.IsFinal {
		return true
	}
	return false
}

func (t *Transformer) mimeType() string {
	switch strings.ToLower(strings.TrimSpace(t.format)) {
	case "mp3":
		return "audio/mpeg"
	case "ogg_opus":
		return "audio/ogg"
	case "pcm", "pcm_s16le":
		return fmt.Sprintf("audio/x-pcm; rate=%d; channels=%d; format=s16le", t.sampleRate, t.channels)
	default:
		return "audio/pcm"
	}
}

func (t *Transformer) outputMIMEType() string {
	if strings.EqualFold(strings.TrimSpace(t.format), "ogg_opus") {
		return "audio/opus"
	}
	return t.mimeType()
}

func realtimePTTOutputByteLimit(limit time.Duration, sampleRate, channels int) int64 {
	if limit <= 0 {
		return 0
	}
	if sampleRate <= 0 {
		sampleRate = doubaoRealtimeDefaultOutputSampleRate
	}
	if channels <= 0 {
		channels = doubaoRealtimeDefaultOutputChannels
	}
	const bytesPerSample = int64(2)
	const maxInt64 = int64(^uint64(0) >> 1)
	sampleRate64 := int64(sampleRate)
	channels64 := int64(channels)
	if sampleRate64 > maxInt64/channels64/bytesPerSample {
		return doubaoRealtimePTTOutputMaxBytes
	}
	bytesPerSecond := sampleRate64 * channels64 * bytesPerSample
	seconds := int64(limit / time.Second)
	if limit%time.Second != 0 {
		seconds++
	}
	if seconds > maxInt64/bytesPerSecond {
		return doubaoRealtimePTTOutputMaxBytes
	}
	return min(bytesPerSecond*seconds, int64(doubaoRealtimePTTOutputMaxBytes))
}

func (t *Transformer) outputAudioBlobs(audio []byte) ([]*genx.Blob, error) {
	if len(audio) == 0 {
		return nil, nil
	}
	if !strings.EqualFold(strings.TrimSpace(t.format), "ogg_opus") {
		return []*genx.Blob{{MIMEType: t.mimeType(), Data: audio}}, nil
	}
	var blobs []*genx.Blob
	for packet, err := range ogg.Packets(bytes.NewReader(audio)) {
		if err != nil {
			return nil, fmt.Errorf("extract doubao realtime ogg opus packets: %w", err)
		}
		if len(packet.Data) == 0 || codecconv.IsOpusHeadPacket(packet.Data) || codecconv.IsOpusTagsPacket(packet.Data) {
			continue
		}
		frame := append([]byte(nil), packet.Data...)
		blobs = append(blobs, &genx.Blob{MIMEType: "audio/opus", Data: frame})
	}
	return blobs, nil
}
