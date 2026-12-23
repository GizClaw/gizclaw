package doubaoasr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GizClaw/doubao-speech-go"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/codec/mp3"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/codec/opus"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/codecconv"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/resampler"
	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/streamlog"
)

// Transformer is an ASR transformer using Doubao BigModel ASR (大模型语音识别).
//
// Resource ID: volc.bigasr.sauc.duration
//
// Input type: audio/* (audio/ogg, audio/pcm, etc.)
// Output type: text/plain
//
// EoS Handling:
//   - In turn mode, an audio/* EoS marker finishes the current provider session
//   - With interim output enabled, an explicit audio route EoS also finishes
//     the provider session while leaving the outer transformer stream open
//   - Non-audio chunks are passed through unchanged
//
// Note: The transformer adapts common audio containers/codecs to Doubao's
// session format. MP3 and raw PCM input are sent through a PCM ASR session.
type Transformer struct {
	client          *doubaospeech.Client
	format          string
	sampleRate      int
	channels        int
	bits            int
	language        string
	enableITN       bool
	enablePunc      bool
	hotwords        []string
	resultType      string // "single" (default) or "full"
	resourceID      string
	chunkSize       int
	realtimePacing  bool
	emitInterim     bool
	finalizeTimeout time.Duration
	recoveryTimeout time.Duration

	vadSegmentDuration *int
	endWindowSize      *int
	forceToSpeechTime  *int

	newSession func(context.Context, doubaoASRSessionConfig) (doubaoASRSession, error)
}

const (
	doubaoASRPacketWaitTimeout = 45000081
	doubaoASRFinalizeTimeout   = time.Minute
)

var _ genx.Transformer = (*Transformer)(nil)

type doubaoASRSession interface {
	SendAudio(context.Context, []byte, bool) error
	Recv() iter.Seq2[*doubaospeech.ASRV2Result, error]
	// AudioDuration is the audio duration the provider reported processing,
	// including audio without text: the duration it bills for the session.
	AudioDuration() time.Duration
	Close() error
}

type doubaoASRSessionConfig struct {
	format     string
	sampleRate int
	channels   int
	bits       int
}

// Config contains immutable Doubao SAUC configuration. Pointer scalars
// distinguish omitted values from explicit false or zero values.
type Config struct {
	Client            *doubaospeech.Client
	Format            string
	SampleRate        int
	Channels          int
	Bits              int
	Language          string
	EnableITN         *bool
	EnablePunctuation *bool
	Hotwords          []string
	ResultType        string
	EmitInterim       bool
	ResourceID        string
	ChunkSize         int
	RealtimePacing    *bool

	VADSegmentDuration *int
	EndWindowSize      *int
	ForceToSpeechTime  *int
}

// New creates a configured SAUC Transformer without opening a provider
// connection.
func New(config Config) (*Transformer, error) {
	if config.Client == nil {
		return nil, fmt.Errorf("doubaoasr: client is required")
	}
	return newTransformer(config), nil
}

func newTransformer(config Config) *Transformer {
	t := &Transformer{
		client:          config.Client,
		format:          firstNonEmpty(config.Format, "pcm"),
		sampleRate:      firstPositive(config.SampleRate, 16000),
		channels:        firstPositive(config.Channels, 1),
		bits:            firstPositive(config.Bits, 16),
		language:        firstNonEmpty(config.Language, "zh-CN"),
		enableITN:       boolValue(config.EnableITN, true),
		enablePunc:      boolValue(config.EnablePunctuation, true),
		hotwords:        slices.Clone(config.Hotwords),
		resultType:      firstNonEmpty(config.ResultType, "single"),
		emitInterim:     config.EmitInterim,
		resourceID:      firstNonEmpty(config.ResourceID, doubaospeech.ResourceASRStream),
		chunkSize:       config.ChunkSize,
		realtimePacing:  boolValue(config.RealtimePacing, true),
		finalizeTimeout: doubaoASRFinalizeTimeout,
		recoveryTimeout: asrRecoveryTimeout,

		vadSegmentDuration: cloneInt(config.VADSegmentDuration),
		endWindowSize:      cloneInt(config.EndWindowSize),
		forceToSpeechTime:  cloneInt(config.ForceToSpeechTime),
	}
	return t
}

func cloneInt(value *int) *int {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func boolValue(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func firstPositive(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func firstNonEmpty(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}

// Transform converts audio Blob chunks to Text chunks.
// Transformer creates sessions on demand, so it returns immediately.
// The ctx is the parent lifecycle for lazy session creation, provider sends,
// pacing timers, and result forwarding.
func (t *Transformer) Transform(ctx context.Context, input genx.Stream) (genx.Stream, error) {
	ctx = streamlog.StartStage(ctx, "doubaoasr", streamlog.Model{Provider: "volc", Model: t.resourceID, Kind: "asr"})
	ctx, cancel := context.WithCancel(ctx)
	output := newBufferStream(100, ctx)
	go func() {
		select {
		case <-ctx.Done():
			_ = output.CloseWithError(ctx.Err())
		case <-output.Done():
		}
		cancel()
		_ = input.CloseWithError(ctx.Err())
	}()

	go t.transformLoop(ctx, input, output)

	return output, nil
}

func (t *Transformer) transformLoop(parentCtx context.Context, input genx.Stream, output *bufferStream) {
	defer output.Close()

	// Local cancel context tied to the loop lifecycle.
	// When the loop exits, defer cancel() cancels any in-flight WebSocket
	// dial or audio send operation.
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	inputReader := newASRInput(ctx, input, output)
	var discardStreamID string

	// Track last chunk for metadata
	var lastChunk *genx.MessageChunk
	var session doubaoASRSession
	defer func() {
		if session != nil {
			_ = session.Close()
		}
	}()
	var resultsCh chan *genx.MessageChunk
	var resultsDone chan error
	var resultsForwarded chan struct{}
	var pendingAudio []byte
	var packetBuffer audioPacketBuffer
	var sessionConfig doubaoASRSessionConfig
	var sessionStartedAt time.Time
	var sentAudioDuration time.Duration
	var historyAudio *doubaoASRHistoryAudioBuffer
	var activeStreamID string
	var sessionSourceChunk *genx.MessageChunk
	var sessionRoute *doubaoASRRouteState
	var lastSessionTranscriptBegan bool
	var activeTranscriptBegan bool
	var realtimeSegmentStreamID string
	var sessionNextSegment *atomic.Int64
	realtimeNextSegment := 1
	type historyRouteKey struct {
		streamID string
		mimeType string
	}
	historyRoutes := make(map[historyRouteKey]struct{})
	var rawOpusDecoder *opus.Decoder
	var pcmInput *codecconv.PCM16Converter
	defer func() {
		if rawOpusDecoder != nil {
			_ = rawOpusDecoder.Close()
		}
		_ = pcmInput.Close()
	}()

	// Helper to start a new ASR session
	sourceChunkForStream := func(chunk *genx.MessageChunk, streamID string) *genx.MessageChunk {
		if chunk == nil {
			chunk = &genx.MessageChunk{}
		} else {
			chunk = chunk.Clone()
		}
		if chunk.Ctrl == nil {
			chunk.Ctrl = &genx.StreamCtrl{}
		}
		chunk.Ctrl.StreamID = streamID
		return chunk
	}
	resolveStreamID := func(chunk *genx.MessageChunk) string {
		streamID := chunkInputStreamID(chunk, activeStreamID)
		if strings.TrimSpace(streamID) == "" {
			streamID = "audio"
		}
		return streamID
	}
	ensureHistoryRoute := func(streamID, mimeType string) error {
		mimeType = canonicalHistoryAudioMIME(mimeType)
		key := historyRouteKey{streamID: streamID, mimeType: mimeType}
		if _, ok := historyRoutes[key]; ok {
			return nil
		}
		historyRoutes[key] = struct{}{}
		return output.Push(historyUserAudioBOSChunk(streamID, mimeType))
	}
	closeHistoryRoute := func(key historyRouteKey, cause error, errorCode string) error {
		delete(historyRoutes, key)
		terminal := historyUserAudioEOSChunk(key.streamID, key.mimeType)
		genx.SetStreamError(terminal.Ctrl, cause)
		if terminal.Ctrl.ErrorCode == "" && errorCode != "" {
			terminal.Ctrl.ErrorCode = errorCode
		}
		return output.Push(terminal)
	}
	closeHistoryStream := func(streamID, fallbackMIME string, cause error, errorCode string) error {
		keys := make([]historyRouteKey, 0)
		for key := range historyRoutes {
			if key.streamID == streamID {
				keys = append(keys, key)
			}
		}
		if len(keys) == 0 {
			fallbackMIME = canonicalHistoryAudioMIME(fallbackMIME)
			if err := ensureHistoryRoute(streamID, fallbackMIME); err != nil {
				return err
			}
			keys = append(keys, historyRouteKey{streamID: streamID, mimeType: fallbackMIME})
		}
		slices.SortFunc(keys, func(a, b historyRouteKey) int {
			return strings.Compare(a.mimeType, b.mimeType)
		})
		for _, key := range keys {
			if err := closeHistoryRoute(key, cause, errorCode); err != nil {
				return err
			}
		}
		return nil
	}
	closeHistoryRoutes := func() error {
		keys := make([]historyRouteKey, 0, len(historyRoutes))
		for key := range historyRoutes {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, func(a, b historyRouteKey) int {
			if order := strings.Compare(a.streamID, b.streamID); order != 0 {
				return order
			}
			return strings.Compare(a.mimeType, b.mimeType)
		})
		for _, key := range keys {
			if err := closeHistoryRoute(key, nil, ""); err != nil {
				return err
			}
		}
		return nil
	}

	startSession := func(cfg doubaoASRSessionConfig, sourceChunk *genx.MessageChunk) error {
		var err error
		openSession := t.openSession
		if t.newSession != nil {
			openSession = t.newSession
		}
		sessionRoute = newDoubaoASRRouteState(sourceChunk)
		next, err := newRecoveringSession(ctx, cfg, sessionRoute, t.emitInterim, t.recoveryTimeout, openSession, inputReader.activate)
		if err != nil {
			return &providerStartupError{cause: err}
		}
		session = next
		sessionConfig = cfg
		packetBuffer.reset(t.audioChunkSize(cfg))
		sessionStartedAt = time.Time{}
		sentAudioDuration = 0
		historyAudio = nil
		var nextSegment *atomic.Int64
		if t.emitInterim {
			historyAudio = newDoubaoASRHistoryAudioBuffer(cfg)
			baseID := ""
			if sourceChunk != nil && sourceChunk.Ctrl != nil {
				baseID = strings.TrimSpace(sourceChunk.Ctrl.StreamID)
			}
			if baseID != realtimeSegmentStreamID {
				realtimeSegmentStreamID = baseID
				realtimeNextSegment = 1
			}
			nextSegment = &atomic.Int64{}
			nextSegment.Store(int64(realtimeNextSegment))
		}
		sessionNextSegment = nextSegment
		sessionSourceChunk = sourceChunk
		lastSessionTranscriptBegan = activeTranscriptBegan
		initialTranscriptOpen := !t.emitInterim && activeTranscriptBegan
		resultsCh = make(chan *genx.MessageChunk, 100)
		resultsDone = make(chan error, 1)
		resultsForwarded = make(chan struct{})
		providerDone := make(chan error, 1)
		go t.receiveResults(ctx, session, sessionSourceChunk, sessionRoute, historyAudio, initialTranscriptOpen, nextSegment, resultsCh, providerDone)
		// Forward results to output as they arrive
		forwarded := resultsForwarded
		resultStream := resultsCh
		completed := resultsDone
		go func() {
			defer close(forwarded)
			for chunk := range resultStream {
				output.Push(chunk)
			}
			err := <-providerDone
			completed <- err
			if err != nil && ctx.Err() == nil && next.ctx.Err() == nil && !isRecoverablePacketWaitTimeout(err) {
				_ = output.Fail(err)
			}
		}()
		return nil
	}

	sendAudio := func(data []byte, isLast bool) error {
		if t.realtimePacing && len(data) > 0 && sessionConfig.isPCM() {
			if sessionStartedAt.IsZero() {
				sessionStartedAt = time.Now()
			}
			if delay := sessionStartedAt.Add(sentAudioDuration).Sub(time.Now()); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return ctx.Err()
				}
			}
		}
		if err := session.SendAudio(ctx, data, isLast); err != nil {
			return err
		}
		if len(data) > 0 && sessionConfig.isPCM() {
			sentAudioDuration += audioDuration(data, sessionConfig)
		}
		return nil
	}

	clearSession := func() {
		if sessionRoute != nil && sessionRoute.transcriptStarted() {
			lastSessionTranscriptBegan = true
			activeTranscriptBegan = true
		}
		if sessionNextSegment != nil {
			if n := int(sessionNextSegment.Load()); n > 0 {
				realtimeNextSegment = n
			}
			sessionNextSegment = nil
		}
		if session != nil {
			_ = session.Close()
		}
		session = nil
		inputReader.active.Store(nil)
		resultsCh = nil
		resultsDone = nil
		resultsForwarded = nil
		pendingAudio = nil
		packetBuffer.reset(0)
		_ = pcmInput.Close()
		pcmInput = nil
		if rawOpusDecoder != nil {
			_ = rawOpusDecoder.Close()
			rawOpusDecoder = nil
		}
		sessionConfig = doubaoASRSessionConfig{}
		sessionStartedAt = time.Time{}
		sentAudioDuration = 0
		historyAudio = nil
		sessionSourceChunk = nil
		sessionRoute = nil
	}
	emitTranscriptEOS := func(sourceChunk *genx.MessageChunk, cause error, errorCode string) error {
		if !lastSessionTranscriptBegan && !activeTranscriptBegan {
			if err := output.Push(transcriptTextChunk(sourceChunk, "", true, false)); err != nil {
				return err
			}
		}
		lastSessionTranscriptBegan = false
		activeTranscriptBegan = false
		terminal := transcriptTextChunk(sourceChunk, "", false, true)
		genx.SetStreamError(terminal.Ctrl, cause)
		if terminal.Ctrl.ErrorCode == "" && errorCode != "" {
			terminal.Ctrl.ErrorCode = errorCode
		}
		return output.Push(terminal)
	}

	// Providers may complete an otherwise healthy realtime ASR session after
	// an idle interval. Reap that provider-local session without completing the
	// outer transformer stream so the next audio route can open a replacement.
	reapCompletedSession := func() (bool, error) {
		if session == nil || resultsDone == nil {
			return false, nil
		}
		select {
		case err := <-resultsDone:
			if resultsForwarded != nil {
				<-resultsForwarded
			}
			clearSession()
			return true, err
		default:
			return false, nil
		}
	}

	// Helper to finish current session
	finishSession := func() (result error) {
		finishingRoute := sessionRoute
		defer func() {
			if finishingRoute != nil && finishingRoute.interruption() != "" {
				result = nil
			}
		}()
		if session == nil {
			return nil
		}
		if completed, err := reapCompletedSession(); completed {
			if isRecoverablePacketWaitTimeout(err) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			clearSession()
			return err
		}
		drainTimeout := func(err error) error {
			if isRecoverablePacketWaitTimeout(err) {
				if resultsForwarded != nil {
					<-resultsForwarded
				}
				clearSession()
				return nil
			}
			clearSession()
			return err
		}
		if pcmInput != nil {
			tail, err := pcmInput.Flush()
			if err != nil {
				clearSession()
				return err
			}
			if historyAudio != nil {
				historyAudio.appendPCMTail(tail)
			}
			var sendErr error
			packetBuffer.append(tail, func(audio []byte) bool {
				sendErr = sendAudio(audio, false)
				return sendErr == nil
			})
			if sendErr != nil {
				return drainTimeout(sendErr)
			}
		}
		finalSent := false
		if remainingAudio := packetBuffer.flush(); len(remainingAudio) > 0 {
			if err := sendAudio(remainingAudio, true); err != nil {
				return drainTimeout(err)
			}
			finalSent = true
		}
		if !finalSent && len(pendingAudio) > 0 {
			if err := sendAudio(pendingAudio, true); err != nil {
				return drainTimeout(err)
			}
			pendingAudio = nil
		} else if !finalSent {
			if err := sendAudio(nil, true); err != nil {
				return drainTimeout(err)
			}
		}
		var err error
		timer := time.NewTimer(t.finalizeTimeout)
		select {
		case err = <-resultsDone:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			<-resultsForwarded
			clearSession()
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			clearSession()
			return ctx.Err()
		case <-timer.C:
			clearSession()
			return fmt.Errorf("doubao asr: finalization timeout after %s", t.finalizeTimeout)
		}
		if isRecoverablePacketWaitTimeout(err) {
			return nil
		}
		return err
	}
	interruptSession := func(cause error, errorCode string) error {
		if session == nil && !activeTranscriptBegan && len(historyRoutes) == 0 {
			return nil
		}
		interruptedSource := sessionSourceChunk
		interruptedID := activeStreamID
		if sessionRoute != nil {
			interruptedID, _ = sessionRoute.current()
		}
		if interruptedSource == nil {
			interruptedSource = sourceChunkForStream(lastChunk, interruptedID)
		}
		if sessionRoute != nil {
			sessionRoute.interruptWithErrorCode(cause, errorCode)
		}
		if session != nil {
			_ = session.Close()
		}
		if resultsForwarded != nil {
			<-resultsForwarded
		}
		clearSession()
		if !t.emitInterim {
			// A replacement must retire the old input's History channels even
			// when it interrupts recognition before that input's audio EOS.
			if err := closeHistoryStream(interruptedID, "audio/pcm", cause, errorCode); err != nil {
				return err
			}
			if err := emitTranscriptEOS(interruptedSource, cause, errorCode); err != nil {
				return err
			}
		} else {
			lastSessionTranscriptBegan = false
			activeTranscriptBegan = false
		}
		return nil
	}

	// Process input stream
	for {

		chunk, err := inputReader.next()
		if err != nil {
			if !genx.IsStreamDone(err) {
				if session != nil {
					session.Close()
				}
				output.CloseWithError(err)
				return
			}
			// EOF: finish current session
			hadSession := session != nil || activeTranscriptBegan
			sourceChunk := sessionSourceChunk
			if sourceChunk == nil {
				sourceChunk = lastChunk
			}
			if err := finishSession(); err != nil {
				output.CloseWithError(err)
				return
			}
			if !t.emitInterim {
				if err := closeHistoryRoutes(); err != nil {
					return
				}
			}
			if hadSession && !t.emitInterim {
				if err := emitTranscriptEOS(sourceChunk, nil, ""); err != nil {
					return
				}
			}
			return
		}

		if chunk == nil {
			continue
		}
		if sessionRoute != nil && sessionRoute.interruption() != "" {
			discardStreamID, _ = sessionRoute.current()
			if err := interruptSession(sessionRoute.interruptionCause(), sessionRoute.interruptionErrorCode()); err != nil {
				output.CloseWithError(err)
				return
			}
		}
		if discardStreamID != "" {
			if !chunk.IsBeginOfStream() || chunk.Ctrl == nil || chunk.Ctrl.StreamID == discardStreamID {
				continue
			}
			discardStreamID = ""
		}

		lastChunk = chunk
		if chunk.IsBeginOfStream() && chunk.Ctrl != nil && strings.TrimSpace(chunk.Ctrl.StreamID) != "" {
			nextStreamID := strings.TrimSpace(chunk.Ctrl.StreamID)
			if (session != nil || activeTranscriptBegan || len(historyRoutes) > 0) && activeStreamID != "" && nextStreamID != activeStreamID {
				if err := interruptSession(errors.New("interrupted"), ""); err != nil {
					output.CloseWithError(err)
					return
				}
			}
			activeStreamID = nextStreamID
			if sessionRoute != nil {
				sessionRoute.set(activeStreamID)
			}
		}

		// Check for EoS marker with audio MIME type
		if chunk.IsEndOfStream() {
			if blob, ok := chunk.Part.(*genx.Blob); ok && isAudioMIME(blob.MIMEType) {
				if cause := genx.StreamError(chunk.Ctrl); cause != nil {
					if err := ctx.Err(); err != nil {
						output.CloseWithError(err)
						return
					}
					// The input channel failed; its outer transport remains usable.
					// Retire and join this session without finalizing buffered audio.
					discardStreamID = resolveStreamID(chunk)
					errorCode := ""
					if chunk.Ctrl != nil {
						errorCode = chunk.Ctrl.ErrorCode
					}
					if err := interruptSession(cause, errorCode); err != nil {
						output.CloseWithError(err)
						return
					}
					activeStreamID = ""
					continue
				}
				finishingRoute := sessionRoute
				if t.emitInterim {
					activeStreamID = ""
					if err := finishSession(); err != nil {
						output.CloseWithError(err)
						return
					}
					if finishingRoute != nil && finishingRoute.interruption() != "" {
						discardStreamID, _ = finishingRoute.current()
					}
					continue
				}
				historyStreamID := resolveStreamID(chunk)
				sourceChunk := sessionSourceChunk
				if sourceChunk == nil {
					sourceChunk = sourceChunkForStream(chunk, historyStreamID)
				}
				if !t.emitInterim {
					if err := closeHistoryStream(historyStreamID, blob.MIMEType, nil, ""); err != nil {
						return
					}
				}
				// Audio EoS: finish current session, emit text EoS
				if err := finishSession(); err != nil {
					output.CloseWithError(err)
					return
				}
				if finishingRoute != nil && finishingRoute.interruption() != "" {
					discardStreamID, _ = finishingRoute.current()
					activeStreamID = ""
					continue
				}
				if !t.emitInterim {
					if err := emitTranscriptEOS(sourceChunk, nil, ""); err != nil {
						return
					}
				}
				activeStreamID = ""
				continue
			}
			if chunk.Part == nil {
				if cause := genx.StreamError(chunk.Ctrl); cause != nil && (session != nil || activeTranscriptBegan || len(historyRoutes) > 0) {
					streamID := ""
					errorCode := ""
					if chunk.Ctrl != nil {
						streamID = strings.TrimSpace(chunk.Ctrl.StreamID)
						errorCode = chunk.Ctrl.ErrorCode
					}
					if streamID == "" || streamID == activeStreamID {
						if err := ctx.Err(); err != nil {
							output.CloseWithError(err)
							return
						}
						discardStreamID = resolveStreamID(chunk)
						if err := interruptSession(cause, errorCode); err != nil {
							output.CloseWithError(err)
							return
						}
						activeStreamID = ""
						continue
					}
				}
			}
			// Non-audio EoS: pass through
			if err := output.Push(chunk); err != nil {
				return
			}
			continue
		}

		// Handle audio blob
		if blob, ok := chunk.Part.(*genx.Blob); ok && isAudioMIME(blob.MIMEType) {
			if completed, err := reapCompletedSession(); completed && err != nil {
				if !isRecoverablePacketWaitTimeout(err) {
					output.CloseWithError(err)
					return
				}
			}
			historyStreamID := resolveStreamID(chunk)
			if activeStreamID == "" {
				activeStreamID = historyStreamID
				if sessionRoute != nil {
					sessionRoute.set(activeStreamID)
				}
			}
			recorded := blob
			if blob.OriginalAudio != nil {
				recorded = blob.OriginalAudio
			}
			if len(recorded.Data) > 0 && !blob.ConcealedAudio && !t.emitInterim {
				if err := ensureHistoryRoute(historyStreamID, recorded.MIMEType); err != nil {
					return
				}
				if err := output.Push(historyUserAudioChunk(chunk, historyStreamID)); err != nil {
					return
				}
			}
			var target *doubaoASRSessionConfig
			if session != nil {
				target = &sessionConfig
			}
			audioData, cfg, err := t.prepareAudioBlob(blob, target, &rawOpusDecoder, &pcmInput)
			if err != nil {
				if session != nil {
					session.Close()
				}
				output.CloseWithError(err)
				return
			}
			// Start session on first audio chunk after MIME-based format detection.
			if session == nil {
				if err := startSession(cfg, sourceChunkForStream(chunk, historyStreamID)); err != nil {
					if sessionRoute != nil && sessionRoute.interruption() != "" {
						discardStreamID = historyStreamID
						clearSession()
						continue
					}
					output.CloseWithError(err)
					return
				}
			}
			if historyAudio != nil && len(blob.Data) > 0 {
				historyAudio.appendChunk(chunk, historyStreamID, audioData, cfg)
			}
			if len(audioData) > 0 {
				var sendErr error
				sendWithTimeoutReopen := func(audio []byte) error {
					err := sendAudio(audio, false)
					if err == nil || !isRecoverablePacketWaitTimeout(err) {
						return err
					}
					if resultsForwarded != nil {
						<-resultsForwarded
					}
					clearSession()
					if err := startSession(cfg, sourceChunkForStream(chunk, historyStreamID)); err != nil {
						return err
					}
					if historyAudio != nil && len(audio) > 0 {
						historyAudio.appendChunk(chunk, historyStreamID, audio, cfg)
					}
					return sendAudio(audio, false)
				}
				sendPacket := func(audio []byte) bool {
					if sessionConfig.isPCM() || t.emitInterim {
						sendErr = sendWithTimeoutReopen(audio)
						return sendErr == nil
					}
					if len(pendingAudio) > 0 {
						sendErr = sendWithTimeoutReopen(pendingAudio)
						if sendErr != nil {
							return false
						}
					}
					pendingAudio = audio
					return true
				}
				if sessionConfig.isPCM() {
					packetBuffer.append(audioData, sendPacket)
				} else {
					for audio := range splitDoubaoASRAudio(audioData, t.audioChunkSize(cfg)) {
						if !sendPacket(audio) {
							break
						}
					}
				}
				if sendErr != nil {
					if sessionRoute != nil && sessionRoute.interruption() != "" {
						continue
					}
					if session != nil {
						session.Close()
					}
					output.CloseWithError(sendErr)
					return
				}
			}
		} else {
			// Non-audio chunk: pass through
			if err := output.Push(chunk); err != nil {
				return
			}
		}
	}
}

func isRecoverablePacketWaitTimeout(err error) bool {
	providerErr, ok := doubaospeech.AsError(err)
	return ok && providerErr.Code == doubaoASRPacketWaitTimeout
}

func isRecoverableRealtimeSessionError(err error) bool {
	return err == nil || isRecoverablePacketWaitTimeout(err)
}

func (t *Transformer) prepareAudioBlob(blob *genx.Blob, target *doubaoASRSessionConfig, rawOpusDecoder **opus.Decoder, pcmInput **codecconv.PCM16Converter) ([]byte, doubaoASRSessionConfig, error) {
	cfg := t.defaultSessionConfig()
	if target != nil {
		cfg = *target
	}
	if blob == nil {
		return nil, cfg, nil
	}

	mimeType := baseAudioMIME(blob.MIMEType)
	// Empty MIME BOS chunks still declare the provider encoding. Select PCM
	// before opening a session, including when Format was configured ogg_opus.
	if isASRPCMMIME(mimeType) || isASRMP3MIME(mimeType) {
		cfg = cfg.withPCM()
	}
	if len(blob.Data) == 0 {
		return nil, cfg, nil
	}
	if isASRMP3MIME(mimeType) {
		cfg = cfg.withPCM()
		pcm, err := t.decodeMP3ToPCM(blob.Data, cfg)
		if err != nil {
			return nil, cfg, err
		}
		return pcm, cfg, nil
	}
	if isASRPCMMIME(mimeType) {
		if cfg.bits != 16 || cfg.channels != 1 && cfg.channels != 2 {
			return nil, cfg, fmt.Errorf("doubao asr PCM conversion requires 16-bit mono or stereo")
		}
		if *pcmInput == nil {
			*pcmInput = codecconv.NewPCM16Converter(resampler.Format{SampleRate: cfg.sampleRate, Stereo: cfg.channels == 2})
		}
		pcm, err := (*pcmInput).Convert(blob.MIMEType, blob.Data)
		return pcm, cfg, err
	}
	if isASRWAVMIME(mimeType) {
		cfg = cfg.withWAV()
		return blob.Data, cfg, nil
	}
	if cfg.isPCM() && isOggAudioMIME(mimeType) {
		var pcm bytes.Buffer
		if _, err := codecconv.OggToPCM(&pcm, bytes.NewReader(blob.Data), opus.OpusSampleRate(cfg.sampleRate)); err != nil {
			return nil, cfg, fmt.Errorf("decode ogg opus for doubao asr pcm input: %w", err)
		}
		return pcm.Bytes(), cfg, nil
	}
	if cfg.isPCM() && isASROpusMIME(mimeType) {
		pcm, err := decodeRawOpusToPCM(blob.Data, cfg, rawOpusDecoder)
		if err != nil {
			return nil, cfg, err
		}
		return pcm, cfg, nil
	}
	return blob.Data, cfg, nil
}

func (t *Transformer) defaultSessionConfig() doubaoASRSessionConfig {
	return doubaoASRSessionConfig{
		format:     t.format,
		sampleRate: t.sampleRate,
		channels:   t.channels,
		bits:       t.bits,
	}
}

func (c doubaoASRSessionConfig) withPCM() doubaoASRSessionConfig {
	c.format = "pcm"
	if c.sampleRate <= 0 {
		c.sampleRate = 16000
	}
	if c.channels <= 0 {
		c.channels = 1
	}
	if c.bits <= 0 {
		c.bits = 16
	}
	return c
}

func (c doubaoASRSessionConfig) withWAV() doubaoASRSessionConfig {
	c.format = "wav"
	if c.sampleRate <= 0 {
		c.sampleRate = 16000
	}
	if c.channels <= 0 {
		c.channels = 1
	}
	if c.bits <= 0 {
		c.bits = 16
	}
	return c
}

func (c doubaoASRSessionConfig) isPCM() bool {
	format := strings.ToLower(strings.TrimSpace(c.format))
	return format == "pcm" || format == "pcm_s16le"
}

func (t *Transformer) openSession(ctx context.Context, cfg doubaoASRSessionConfig) (doubaoASRSession, error) {
	format := cfg.format
	if format == "ogg" {
		format = string(doubaospeech.FormatOGG)
	}

	config := &doubaospeech.ASRV2Config{
		Format:     doubaospeech.AudioFormat(format),
		SampleRate: doubaospeech.SampleRate(cfg.sampleRate),
		Channels:   cfg.channels,
		Bits:       cfg.bits,
		Language:   doubaospeech.Language(t.language),
		EnableITN:  t.enableITN,
		EnablePunc: t.enablePunc,
		Hotwords:   t.hotwords,
		ResultType: t.resultType,
		ResourceID: t.resourceID,
	}
	if t.vadSegmentDuration != nil || t.endWindowSize != nil || t.forceToSpeechTime != nil {
		config.Request = &doubaospeech.ASRV2RequestConfig{
			VADSegmentDuration: t.vadSegmentDuration,
			EndWindowSize:      t.endWindowSize,
			ForceToSpeechTime:  t.forceToSpeechTime,
		}
	}
	session, err := t.client.ASRV2.OpenStreamSession(ctx, config)
	if session == nil {
		// Avoid wrapping a nil *ASRV2Session in a non-nil interface.
		return nil, err
	}
	return session, err
}

func (t *Transformer) audioChunkSize(cfg doubaoASRSessionConfig) int {
	if t.chunkSize > 0 {
		return t.chunkSize
	}
	if cfg.isPCM() {
		bytesPerSample := cfg.bits / 8
		if bytesPerSample <= 0 {
			bytesPerSample = 2
		}
		channels := cfg.channels
		if channels <= 0 {
			channels = 1
		}
		sampleRate := cfg.sampleRate
		if sampleRate <= 0 {
			sampleRate = 16000
		}
		return sampleRate * bytesPerSample * channels / 10
	}
	return 0
}

func audioDuration(data []byte, cfg doubaoASRSessionConfig) time.Duration {
	bytesPerSample := cfg.bits / 8
	if bytesPerSample <= 0 {
		bytesPerSample = 2
	}
	channels := cfg.channels
	if channels <= 0 {
		channels = 1
	}
	sampleRate := cfg.sampleRate
	if sampleRate <= 0 {
		sampleRate = 16000
	}
	bytesPerSecond := sampleRate * channels * bytesPerSample
	if bytesPerSecond <= 0 {
		return 0
	}
	return time.Duration(len(data)) * time.Second / time.Duration(bytesPerSecond)
}

type doubaoASRHistoryAudioBuffer struct {
	mu          sync.Mutex
	cfg         doubaoASRSessionConfig
	pcm         []byte
	opus        timestampedHistoryAudioBuffer
	hasOpus     bool
	audioCursor time.Duration
}

type doubaoASRRouteState struct {
	mu                sync.RWMutex
	streamID          string
	generation        uint64
	transcriptBegan   bool
	terminalCause     error
	terminalErrorCode string
}

func newDoubaoASRRouteState(chunk *genx.MessageChunk) *doubaoASRRouteState {
	state := &doubaoASRRouteState{}
	if chunk != nil && chunk.Ctrl != nil {
		state.set(chunk.Ctrl.StreamID)
	}
	return state
}

func (s *doubaoASRRouteState) set(streamID string) {
	if s == nil {
		return
	}
	streamID = strings.TrimSpace(streamID)
	if streamID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if streamID == s.streamID {
		return
	}
	s.streamID = streamID
	s.generation++
}

func (s *doubaoASRRouteState) current() (string, uint64) {
	if s == nil {
		return "", 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.streamID, s.generation
}

func (s *doubaoASRRouteState) markTranscriptStarted() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.transcriptBegan = true
	s.mu.Unlock()
}

func (s *doubaoASRRouteState) transcriptStarted() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.transcriptBegan
}

func (s *doubaoASRRouteState) interrupt(errorText string) {
	var cause error
	if errorText = strings.TrimSpace(errorText); errorText != "" {
		cause = errors.New(errorText)
	}
	s.interruptWithError(cause)
}

func (s *doubaoASRRouteState) interruptWithError(cause error) {
	s.interruptWithErrorCode(cause, "")
}

func (s *doubaoASRRouteState) interruptWithErrorCode(cause error, errorCode string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.terminalCause = cause
	s.terminalErrorCode = errorCode
	s.mu.Unlock()
}

func (s *doubaoASRRouteState) interruptionCause() error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.terminalCause
}

func (s *doubaoASRRouteState) interruptionErrorCode() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.terminalErrorCode
}

func (s *doubaoASRRouteState) interruption() string {
	if cause := s.interruptionCause(); cause != nil {
		return cause.Error()
	}
	return ""
}

func newDoubaoASRHistoryAudioBuffer(cfg doubaoASRSessionConfig) *doubaoASRHistoryAudioBuffer {
	return &doubaoASRHistoryAudioBuffer{cfg: cfg.withPCM()}
}

func (b *doubaoASRHistoryAudioBuffer) appendChunk(chunk *genx.MessageChunk, streamID string, data []byte, cfg doubaoASRSessionConfig) {
	if b == nil {
		return
	}
	duration := audioDuration(data, cfg)
	if chunk != nil {
		if blob, ok := chunk.Part.(*genx.Blob); ok && blob != nil && isASRPCMMIME(blob.MIMEType) {
			if source, err := codecconv.ParsePCM16Format(blob.MIMEType, resampler.Format{SampleRate: cfg.sampleRate, Stereo: cfg.channels == 2}); err == nil {
				sourceConfig := cfg
				sourceConfig.sampleRate, sourceConfig.channels, sourceConfig.bits = source.SampleRate, 1, 16
				if source.Stereo {
					sourceConfig.channels = 2
				}
				duration = audioDuration(blob.Data, sourceConfig)
			}
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	start := b.audioCursor
	if cfg.isPCM() {
		b.audioCursor += duration
	}
	if chunk != nil {
		if blob, ok := chunk.Part.(*genx.Blob); ok && blob != nil {
			if blob.ConcealedAudio {
				b.opus.appendInterval(nil, 0, 0, int(b.audioCursor/time.Millisecond))
				return
			}
			if original := blob.OriginalAudio; original != nil && baseAudioMIME(original.MIMEType) == "audio/opus" {
				// Provider times include every uploaded PCM sample. Recording
				// retains real originals at those positions, without PLC bytes.
				var recording *genx.MessageChunk
				if len(original.Data) > 0 {
					recording = historyUserAudioChunk(chunk, streamID)
					b.hasOpus = true
				}
				b.opus.appendInterval(recording, int(start/time.Millisecond),
					int((b.audioCursor+time.Millisecond-1)/time.Millisecond), int(b.audioCursor/time.Millisecond))
				return
			}
			if baseAudioMIME(blob.MIMEType) == "audio/opus" {
				b.opus.append(chunk, streamID)
				b.hasOpus = true
				return
			}
		}
	}
	if cfg.isPCM() {
		b.pcm = append(b.pcm, data...)
	}
}

func (b *doubaoASRHistoryAudioBuffer) appendPCMTail(data []byte) {
	if b == nil || len(data) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasOpus {
		b.pcm = append(b.pcm, data...)
	}
}

func (b *doubaoASRHistoryAudioBuffer) emitSegment(resultsCh chan<- *genx.MessageChunk, streamID string, startMS, endMS int) {
	if b == nil || resultsCh == nil {
		return
	}
	if b.hasOpusAudio() {
		chunks := b.opusSegment(streamID, startMS, endMS)
		if len(chunks) == 0 {
			return
		}
		for _, chunk := range chunks {
			resultsCh <- chunk
		}
		resultsCh <- historyUserAudioEOSChunk(streamID, "audio/opus")
		return
	}
	data, mimeType := b.segment(startMS, endMS)
	if len(data) == 0 {
		return
	}
	resultsCh <- &genx.MessageChunk{
		Role: genx.RoleUser,
		Name: "transcript",
		Part: &genx.Blob{MIMEType: mimeType, Data: data},
		Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: genx.HistoryUserAudioLabel},
	}
	resultsCh <- historyUserAudioEOSChunk(streamID, mimeType)
}

func (b *doubaoASRHistoryAudioBuffer) hasOpusAudio() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hasOpus
}

func (b *doubaoASRHistoryAudioBuffer) opusSegment(streamID string, startMS, endMS int) []*genx.MessageChunk {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	chunks := b.opus.segment(startMS, endMS)
	for _, chunk := range chunks {
		if chunk.Ctrl == nil {
			chunk.Ctrl = &genx.StreamCtrl{}
		}
		chunk.Ctrl.StreamID = streamID
	}
	return chunks
}

func (b *doubaoASRHistoryAudioBuffer) segment(startMS, endMS int) ([]byte, string) {
	if b == nil || endMS <= startMS {
		return nil, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	bytesPerSecond := b.bytesPerSecond()
	frameBytes := b.frameBytes()
	if bytesPerSecond <= 0 || frameBytes <= 0 {
		return nil, ""
	}
	start := int((int64(max(startMS, 0)) * int64(bytesPerSecond)) / 1000)
	end := int((int64(endMS) * int64(bytesPerSecond)) / 1000)
	start = alignPCMOffset(start, frameBytes)
	end = alignPCMOffset(end, frameBytes)
	if start < 0 {
		start = 0
	}
	if end > len(b.pcm) {
		end = alignPCMOffset(len(b.pcm), frameBytes)
	}
	if start >= end {
		return nil, b.mimeType()
	}
	return append([]byte(nil), b.pcm[start:end]...), b.mimeType()
}

func (b *doubaoASRHistoryAudioBuffer) bytesPerSecond() int {
	if b == nil {
		return 0
	}
	return b.cfg.sampleRate * b.cfg.channels * b.bytesPerSample()
}

func (b *doubaoASRHistoryAudioBuffer) frameBytes() int {
	if b == nil {
		return 0
	}
	return b.cfg.channels * b.bytesPerSample()
}

func (b *doubaoASRHistoryAudioBuffer) bytesPerSample() int {
	if b == nil {
		return 0
	}
	bytesPerSample := b.cfg.bits / 8
	if bytesPerSample <= 0 {
		return 2
	}
	return bytesPerSample
}

func (b *doubaoASRHistoryAudioBuffer) mimeType() string {
	if b == nil {
		return "audio/pcm"
	}
	sampleRate := b.cfg.sampleRate
	if sampleRate <= 0 {
		sampleRate = 16000
	}
	channels := b.cfg.channels
	if channels <= 0 {
		channels = 1
	}
	return fmt.Sprintf("audio/L16; rate=%d; channels=%d", sampleRate, channels)
}

func alignPCMOffset(offset, frameBytes int) int {
	if frameBytes <= 0 {
		return offset
	}
	return offset - offset%frameBytes
}

func transcriptTextChunk(chunk *genx.MessageChunk, text string, bos, eos bool) *genx.MessageChunk {
	streamID := ""
	if chunk != nil && chunk.Ctrl != nil {
		streamID = strings.TrimSpace(chunk.Ctrl.StreamID)
	}
	streamID = asrSegmentStreamID(streamID, 1)
	return &genx.MessageChunk{
		Role: genx.RoleUser,
		Name: "transcript",
		Part: genx.Text(text),
		Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "transcript", BeginOfStream: bos, EndOfStream: eos},
	}
}

func (t *Transformer) decodeMP3ToPCM(data []byte, cfg doubaoASRSessionConfig) ([]byte, error) {
	decoded, sampleRate, channels, err := mp3.DecodeFull(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode mp3 for doubao asr pcm input: %w", err)
	}
	if sampleRate <= 0 {
		return nil, fmt.Errorf("decode mp3 for doubao asr pcm input: invalid sample rate %d", sampleRate)
	}
	if channels != 1 && channels != 2 {
		return nil, fmt.Errorf("decode mp3 for doubao asr pcm input: unsupported channels %d", channels)
	}
	if cfg.channels != 1 && cfg.channels != 2 {
		return nil, fmt.Errorf("doubao asr unsupported target channels %d", cfg.channels)
	}

	srcFmt := resampler.Format{SampleRate: sampleRate, Stereo: channels == 2}
	dstFmt := resampler.Format{SampleRate: cfg.sampleRate, Stereo: cfg.channels == 2}
	if srcFmt == dstFmt {
		return decoded, nil
	}

	rs, err := resampler.New(bytes.NewReader(decoded), srcFmt, dstFmt)
	if err != nil {
		return nil, fmt.Errorf("create mp3 pcm resampler for doubao asr: %w", err)
	}
	defer func() {
		_ = rs.Close()
	}()
	pcm, err := io.ReadAll(rs)
	if err != nil {
		return nil, fmt.Errorf("resample mp3 pcm for doubao asr: %w", err)
	}
	return pcm, nil
}

func decodeRawOpusToPCM(data []byte, cfg doubaoASRSessionConfig, decoder **opus.Decoder) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if cfg.sampleRate <= 0 {
		cfg.sampleRate = 16000
	}
	if cfg.channels <= 0 {
		cfg.channels = 1
	}
	if cfg.channels != 1 && cfg.channels != 2 {
		return nil, fmt.Errorf("doubao asr unsupported raw opus target channels %d", cfg.channels)
	}
	if *decoder == nil {
		dec, err := opus.NewDecoder(cfg.sampleRate, cfg.channels)
		if err != nil {
			return nil, fmt.Errorf("create raw opus decoder for doubao asr pcm input: %w", err)
		}
		*decoder = dec
	}
	frameSize := (cfg.sampleRate * 3) / 50
	samples, err := (*decoder).Decode(data, frameSize, false)
	if err != nil {
		return nil, fmt.Errorf("decode raw opus for doubao asr pcm input: %w", err)
	}
	return pcm16LE(samples), nil
}

func splitDoubaoASRAudio(data []byte, chunkSize int) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		if chunkSize <= 0 {
			if len(data) > 0 {
				yield(data)
			}
			return
		}
		for offset := 0; offset < len(data); offset += chunkSize {
			end := min(offset+chunkSize, len(data))
			if !yield(data[offset:end]) {
				return
			}
		}
	}
}

func (t *Transformer) receiveResults(ctx context.Context, session doubaoASRSession, lastChunk *genx.MessageChunk, route *doubaoASRRouteState, historyAudio *doubaoASRHistoryAudioBuffer, initialTranscriptOpen bool, nextSegment *atomic.Int64, resultsCh chan<- *genx.MessageChunk, done chan<- error) {
	defer close(resultsCh)
	// finish reports the session's billed audio before its completion, so
	// callers that observe the completion also observe the usage.
	finish := func(err error) {
		t.recordUsage(ctx, session)
		done <- err
	}

	// Track processed utterances by identity. SAUC utterance timestamps are not
	// guaranteed to be globally monotonic across incremental frames.
	seenUtterances := map[string]struct{}{}
	resultCount := 0
	textCount := 0
	var receivedGeneration uint64
	lastInterimText := ""
	lastResultText := ""
	lastDefiniteText := ""
	lastUtteranceCount := 0
	lastFinal := false
	sawInterimText := false
	transcriptOpen := initialTranscriptOpen
	transcriptDefinite := false
	transcriptSegment := 1
	if nextSegment != nil {
		if n := int(nextSegment.Load()); n > 0 {
			transcriptSegment = n
		}
	}
	baseStreamID := ""
	routeGeneration := uint64(0)
	if lastChunk != nil && lastChunk.Ctrl != nil {
		baseStreamID = strings.TrimSpace(lastChunk.Ctrl.StreamID)
	}
	if routeStreamID, generation := route.current(); routeStreamID != "" {
		baseStreamID = routeStreamID
		routeGeneration = generation
	}

	selectTranscriptRoute := func() {
		if transcriptOpen {
			return
		}
		streamID, generation := route.current()
		if streamID == "" || generation == routeGeneration {
			return
		}
		baseStreamID = streamID
		routeGeneration = generation
		transcriptSegment = 1
		if nextSegment != nil {
			nextSegment.Store(1)
		}
	}
	streamCtrl := func(begin, end bool, errText string) *genx.StreamCtrl {
		ctrl := &genx.StreamCtrl{
			Label:         "transcript",
			BeginOfStream: begin,
			EndOfStream:   end,
			Error:         errText,
		}
		ctrl.StreamID = asrSegmentStreamID(baseStreamID, transcriptSegment)
		return ctrl
	}
	emitTranscriptBOS := func() {
		if !t.emitInterim || transcriptOpen {
			return
		}
		selectTranscriptRoute()
		outChunk := &genx.MessageChunk{
			Role: genx.RoleUser,
			Name: "transcript",
			Ctrl: streamCtrl(true, false, ""),
		}
		resultsCh <- outChunk
		route.markTranscriptStarted()
		transcriptOpen = true
		transcriptDefinite = false
		lastInterimText = ""
	}
	emitTranscriptText := func(text string, definite bool) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		begin := false
		if t.emitInterim {
			emitTranscriptBOS()
		} else if !transcriptOpen {
			selectTranscriptRoute()
			transcriptOpen = true
			begin = true
			route.markTranscriptStarted()
		}
		outChunk := &genx.MessageChunk{
			Role: genx.RoleUser,
			Name: "transcript",
			Part: genx.Text(text),
			Ctrl: streamCtrl(begin, false, ""),
		}
		outChunk.Ctrl.TextInterim = !definite
		resultsCh <- outChunk
		if definite {
			transcriptDefinite = true
			lastDefiniteText = text
		}
	}
	var closeTranscript func(string)
	emitDefiniteUtterance := func(text string, startTime, endTime int) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		selectTranscriptRoute()
		streamID := asrSegmentStreamID(baseStreamID, transcriptSegment)
		if t.emitInterim && historyAudio != nil {
			historyAudio.emitSegment(resultsCh, streamID, startTime, endTime)
		}
		emitTranscriptText(text, true)
	}
	closeTranscript = func(errText string) {
		if !t.emitInterim || !transcriptOpen {
			return
		}
		if interrupted := route.interruption(); interrupted != "" {
			errText = interrupted
		}
		if errText == "" && !transcriptDefinite {
			errText = "asr transcript ended before definite result"
		}
		outChunk := &genx.MessageChunk{
			Role: genx.RoleUser,
			Name: "transcript",
			Part: genx.Text(""),
			Ctrl: streamCtrl(false, true, errText),
		}
		if cause := route.interruptionCause(); cause != nil {
			genx.SetStreamError(outChunk.Ctrl, cause)
			if code := route.interruptionErrorCode(); outChunk.Ctrl.ErrorCode == "" && code != "" {
				outChunk.Ctrl.ErrorCode = code
			}
		}
		resultsCh <- outChunk
		transcriptOpen = false
		transcriptDefinite = false
		lastInterimText = ""
		if errText == "" || errText == "interrupted" {
			transcriptSegment++
			if nextSegment != nil {
				nextSegment.Store(int64(transcriptSegment))
			}
		}
	}

	for result, err := range session.Recv() {
		if err != nil {
			if interrupted := route.interruption(); interrupted != "" {
				closeTranscript(interrupted)
				finish(nil)
				return
			}
			if isRecoverablePacketWaitTimeout(err) {
				if t.emitInterim && transcriptOpen {
					closeTranscript("interrupted")
				}
				finish(err)
				return
			}
			closeTranscript(err.Error())
			finish(err)
			return
		}
		if interrupted := route.interruption(); interrupted != "" {
			closeTranscript(interrupted)
			finish(nil)
			return
		}
		if source, ok := session.(*recoveringSession); ok {
			if generation := source.resultGeneration(); generation != receivedGeneration {
				// A replacement can finish with final text without timed utterances.
				// Prior generations' definite text must not suppress that fallback.
				textCount = 0
				lastResultText = ""
				lastDefiniteText = ""
				receivedGeneration = generation
			}
		}
		previousResultText := lastResultText
		lastResultText = strings.TrimSpace(result.Text)
		resultCount++
		lastUtteranceCount = len(result.Utterances)
		lastFinal = result.IsFinal

		// Process definite utterances from the utterances array
		emittedResultText := false
		if len(result.Utterances) > 0 {
			for _, utt := range result.Utterances {
				if !utt.Definite && strings.TrimSpace(utt.Text) != "" {
					sawInterimText = true
				}
				if utt.Definite && strings.TrimSpace(utt.Text) != "" {
					key := fmt.Sprintf("%d:%d:%s", utt.StartTime, utt.EndTime, utt.Text)
					if _, ok := seenUtterances[key]; ok {
						continue
					}
					seenUtterances[key] = struct{}{}
					emitDefiniteUtterance(utt.Text, utt.StartTime, utt.EndTime)
					textCount++
					emittedResultText = true
					closeTranscript("")
				}
			}
		}
		if !result.IsFinal && strings.TrimSpace(result.Text) != "" {
			sawInterimText = true
		}
		if !emittedResultText && t.emitInterim && !result.IsFinal {
			interimText := strings.TrimSpace(result.Text)
			pendingUtterance := false
			for _, utterance := range result.Utterances {
				text := strings.TrimSpace(utterance.Text)
				if !utterance.Definite && text != "" {
					pendingUtterance = true
					if interimText == "" {
						interimText = text
					}
					break
				}
			}
			// A text-only snapshot can repeat an already completed utterance.
			// Preserve new timed hypotheses, including the same words again.
			if !pendingUtterance && (interimText == lastDefiniteText || !transcriptOpen && interimText == previousResultText) {
				interimText = ""
			}
			if interimText != "" && interimText != lastInterimText {
				emitTranscriptText(interimText, false)
				lastInterimText = interimText
			}
		}
		if !emittedResultText && result.IsFinal && strings.TrimSpace(result.Text) != "" && textCount == 0 {
			emitTranscriptText(result.Text, true)
			textCount++
			closeTranscript("")
		}
	}
	if interrupted := route.interruption(); interrupted != "" {
		closeTranscript(interrupted)
		finish(nil)
		return
	}
	if textCount == 0 {
		if !sawInterimText {
			finish(nil)
			return
		}
		err := fmt.Errorf("doubao asr returned no text: results=%d last_final=%t last_utterances=%d", resultCount, lastFinal, lastUtteranceCount)
		closeTranscript(err.Error())
		finish(err)
		return
	}
	closeTranscript("")
	finish(nil)
}

func asrSegmentStreamID(base string, segment int) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "audio"
	}
	if segment <= 1 {
		return base
	}
	return fmt.Sprintf("%s:asr:%d", base, segment)
}

// isAudioMIME checks if a MIME type is audio
func isAudioMIME(mimeType string) bool {
	return strings.HasPrefix(baseAudioMIME(mimeType), "audio/")
}

func isOggAudioMIME(mimeType string) bool {
	mimeType = baseAudioMIME(mimeType)
	return mimeType == "audio/ogg" || mimeType == "application/ogg"
}

func isASRMP3MIME(mimeType string) bool {
	mimeType = baseAudioMIME(mimeType)
	return mimeType == "audio/mpeg" || mimeType == "audio/mp3" || mimeType == "audio/x-mpeg" || mimeType == "audio/x-mp3"
}

func isASRPCMMIME(mimeType string) bool {
	mimeType = baseAudioMIME(mimeType)
	return strings.HasPrefix(mimeType, "audio/l16") || mimeType == "audio/pcm" || mimeType == "audio/x-pcm"
}

func isASRWAVMIME(mimeType string) bool {
	mimeType = baseAudioMIME(mimeType)
	return mimeType == "audio/wav" || mimeType == "audio/wave" || mimeType == "audio/x-wav"
}

func isASROpusMIME(mimeType string) bool {
	return baseAudioMIME(mimeType) == "audio/opus"
}

func baseAudioMIME(mimeType string) string {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	if i := strings.IndexByte(mimeType, ';'); i >= 0 {
		mimeType = strings.TrimSpace(mimeType[:i])
	}
	return mimeType
}

// recordUsage reports the audio duration the provider billed for one session.
func (t *Transformer) recordUsage(ctx context.Context, session doubaoASRSession) {
	genx.RecordUsage(ctx, genx.UsageRecord{
		Provider: "volc",
		Model:    t.resourceID,
		Modality: genx.UsageModalityAudio,
		Unit:     genx.UsageUnitMillisecond,
		Input:    session.AudioDuration().Milliseconds(),
	})
}
