package audiodock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/internal/streamkit"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/streamlog"
)

const initialOutputCapacity = 64

var _ genx.Transformer = (*Dock)(nil)

// Dock composes ASR, a text or audio Agent, and TTS concurrently. Every
// Transform call owns independent streams, cancellation, routes, and buffers.
type Dock struct {
	config Config

	// finishRouteHook, when set by tests, observes every finishRoute attempt
	// before it contends for ttsEmitMu.
	finishRouteHook func(errorText string)
}

// New validates Config without opening provider sessions.
func New(config Config) (*Dock, error) {
	normalized, err := normalizeConfig(config)
	if err != nil {
		return nil, err
	}
	return &Dock{config: normalized}, nil
}

// Transform starts one independent Audio Dock invocation.
func (d *Dock) Transform(ctx context.Context, input genx.Stream) (genx.Stream, error) {
	ctx = streamlog.StartStage(ctx, "audiodock")
	if d == nil || d.config.Agent == nil {
		return nil, fmt.Errorf("audiodock: Dock is nil")
	}
	if input == nil {
		return nil, fmt.Errorf("audiodock: input Stream is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	invocation := streamkit.NewInvocation(ctx, streamkit.OutputConfig{InitialCapacity: initialOutputCapacity})
	router, err := newInputRouter(invocation.Context(), input, d.config.ASR, d.config.AgentAudioInput)
	if err != nil {
		_ = invocation.Cancel(err)
		return nil, err
	}
	run := &dockRun{
		dock:             d,
		invocation:       invocation,
		router:           router,
		routes:           make(map[string]*dockRoute),
		discardSourceIDs: make(map[string]bool),
	}
	transcriptDone := make(chan error, 1)
	if transcriptOutput := router.TranscriptOutput(); transcriptOutput != nil {
		go func() { transcriptDone <- run.forwardTranscripts(transcriptOutput) }()
	} else {
		transcriptDone <- nil
	}

	agentOutput, err := d.config.Agent.Transform(invocation.Context(), router.AgentInput())
	if err != nil {
		router.CloseWithError(err)
		_ = invocation.Cancel(err)
		return nil, fmt.Errorf("audiodock: start Agent: %w", err)
	}
	responseStream, err := streamkit.NewResponseStream(agentOutput)
	if err != nil {
		closePipelineStream(agentOutput, err)
		router.CloseWithError(err)
		_ = invocation.Cancel(err)
		return nil, err
	}
	responseStream.DeferOutputObservation()

	run.source = responseStream
	for _, event := range router.ActivateEvents() {
		if event.begin {
			if err := run.beginInputTurn(event.streamID); err != nil {
				closePipelineStream(agentOutput, err)
				router.CloseWithError(err)
				_ = invocation.Cancel(err)
				return nil, err
			}
		} else {
			run.endInputTurn(event.streamID)
		}
	}
	go run.execute(transcriptDone)
	return &dockStream{Output: invocation.Output(), invocation: invocation}, nil
}

// The returned stream belongs to the consumer. Its close must cancel delivery,
// while Invocation.Close remains the producer's buffer-preserving completion.
type dockStream struct {
	*streamkit.Output
	invocation *streamkit.Invocation
}

func (s *dockStream) Close() error {
	return s.invocation.Cancel(io.EOF)
}

func (s *dockStream) CloseWithError(err error) error {
	return s.invocation.Cancel(err)
}

type dockRun struct {
	dock       *Dock
	invocation *streamkit.Invocation
	source     *streamkit.ResponseStream
	router     *inputRouter

	// routes is keyed by the Agent's source StreamID, which can be empty. The
	// response itself may synthesize a non-empty StreamID for downstream use;
	// using that generated ID here would create a new route for every later
	// chunk from an unnamed source stream.
	stateMu          sync.Mutex
	routes           map[string]*dockRoute
	discardSourceIDs map[string]bool
	inputStreamID    string
	tts              sync.WaitGroup
}

type inputEvent struct {
	begin           bool
	streamID        string
	acknowledgement chan struct{}
}

type dockRoute struct {
	response  *streamkit.Response
	role      genx.Role
	name      string
	label     string
	mu        sync.Mutex
	ttsEmitMu sync.Mutex

	// deferredEOS keeps the source terminal private until Audio Dock has
	// resolved or aborted every sibling TTS route. Publishing it earlier could
	// expose ResponseEpochEnd while sibling cleanup is still in progress.
	deferredEOS *genx.MessageChunk
	// messageEnds waits for each generated message's sibling audio to finish,
	// while the enclosing playback route stays open across messages.
	messageEnds map[string]*genx.MessageChunk
	ttsRoutes   map[string]*dockTTSRoute
	ttsPipes    map[string]*ttsPipe
	ttsDone     sync.WaitGroup
	endOnce     sync.Once
	finish      sync.Once
	closed      atomic.Bool

	deliveryMu      sync.Mutex
	pendingTerminal map[string]*genx.MessageChunk
	preserveEpoch   bool
	speakers        speakerParser
	lastSegment     *ttsPipe
	// segmentAudioMIME is the audio MIME type of the first speaker segment.
	// Consumers decode one response route as one audio stream, so every later
	// segment must use the same MIME type. It is guarded by mu.
	segmentAudioMIME string
}

type dockTTSRoute struct {
	begun bool
	done  bool
}

type dockTTSChildRouteKey struct {
	streamID string
	mimeType string
}

type ttsPipe struct {
	// messageID is protected by the owning route.mu. Non-backpressure TTS
	// providers may omit it from their generated audio chunks.
	messageID     string
	name          string
	input         *streamkit.Output
	output        genx.Stream
	cancel        context.CancelFunc
	pattern       string
	previous      <-chan struct{}
	prefetchAfter <-chan struct{}
	done          chan struct{}
}

func (r *dockRun) execute(transcriptDone <-chan error) {
	ctx := r.invocation.Context()
	beginWatchDone := make(chan struct{})
	go func() {
		defer close(beginWatchDone)
		for {
			select {
			case event := <-r.router.InputEvents():
				var eventErr error
				if event.begin {
					eventErr = r.beginInputTurn(event.streamID)
				} else {
					r.endInputTurn(event.streamID)
				}
				close(event.acknowledgement)
				if eventErr != nil {
					r.closeRoutes(eventErr)
					r.router.CloseWithError(eventErr)
					_ = r.invocation.Fail(eventErr)
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	stopSource := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = r.source.CloseWithError(ctx.Err())
		case <-stopSource:
		}
	}()
	defer close(stopSource)
	defer func() {
		r.closeSources(nil)
		<-beginWatchDone
	}()

	for {
		chunk, err := r.source.Next()
		if chunk != nil && streamDone(err) {
			err = nil
		}
		if err != nil {
			if streamDone(err) {
				if err := <-transcriptDone; err != nil {
					r.closeRoutes(err)
					_ = r.invocation.Fail(err)
					return
				}
				r.finishOpenRoutes()
				r.tts.Wait()
				for _, route := range r.routeSnapshot() {
					r.finishRoute(route, nil)
				}
				_ = r.invocation.Close()
				return
			}
			r.closeRoutes(err)
			r.router.CloseWithError(err)
			<-transcriptDone
			_ = r.invocation.Fail(err)
			return
		}
		if chunk == nil {
			continue
		}
		if chunk.Role != genx.RoleModel {
			if err := r.invocation.Output().PushObserved(chunk, r.source.ObserveOutput); err != nil {
				r.closeRoutes(err)
				return
			}
			continue
		}
		if err := r.forwardModelChunk(ctx, chunk); err != nil {
			r.closeRoutes(err)
			_ = r.invocation.Fail(err)
			return
		}
	}
}

func (r *dockRun) forwardTranscripts(output genx.Stream) error {
	defer output.Close()
	routes := make(map[string]*streamkit.Response)
	finishRoutes := func(cause error) {
		for key, response := range routes {
			_ = r.invocation.FinishResponseError(response, cause)
			delete(routes, key)
		}
	}
	for {
		chunk, err := output.Next()
		if chunk != nil && streamDone(err) {
			err = nil
		}
		if err != nil {
			if streamDone(err) {
				finishRoutes(nil)
				return nil
			}
			finishRoutes(err)
			return fmt.Errorf("audiodock: read visible ASR output: %w", err)
		}
		if chunk == nil {
			continue
		}
		streamID := ""
		label := "transcript"
		if chunk.Ctrl != nil {
			streamID = strings.TrimSpace(chunk.Ctrl.StreamID)
			if configured := strings.TrimSpace(chunk.Ctrl.Label); configured != "" {
				label = configured
			}
		}
		if label == genx.HistoryUserAudioLabel {
			// History audio is a sideband that deliberately shares the transcript
			// StreamID. Its channel EOS must not finish the visible text response.
			if err := r.invocation.Output().Push(chunk); err != nil {
				return fmt.Errorf("audiodock: emit history-only ASR audio: %w", err)
			}
			if observer, ok := output.(interface{ ObserveOutput(*genx.MessageChunk) }); ok {
				observer.ObserveOutput(chunk)
			}
			continue
		}
		response := routes[streamID]
		if response == nil {
			response, err = r.invocation.StartResponse(streamkit.ResponseConfig{
				StreamID:      streamID,
				Role:          genx.RoleUser,
				Name:          chunk.Name,
				Label:         label,
				ResponseEpoch: genx.NewResponseEpoch(streamID),
			})
			if err != nil {
				return fmt.Errorf("audiodock: start transcript response: %w", err)
			}
			routes[streamID] = response
		}
		if err := r.invocation.Emit(response, chunk); err != nil {
			return fmt.Errorf("audiodock: emit transcript: %w", err)
		}
		if observer, ok := output.(interface{ ObserveOutput(*genx.MessageChunk) }); ok {
			observer.ObserveOutput(chunk)
		}
		if chunk.IsEndOfStream() {
			if err := r.invocation.FinishResponse(response, ""); err != nil {
				return fmt.Errorf("audiodock: finish transcript: %w", err)
			}
			delete(routes, streamID)
		}
	}
}

func (r *dockRun) forwardModelChunk(ctx context.Context, chunk *genx.MessageChunk) error {
	if r.discardSourceChunk(chunk) {
		r.source.AbandonOutputObservation(chunk)
		return nil
	}
	route, err := r.route(chunk)
	if err != nil {
		return err
	}
	text, textChunk := chunk.Part.(genx.Text)
	var segments []speakerText
	if len(r.dock.config.SpeakerVoices) != 0 && (textChunk || chunk.IsEndOfStream()) {
		segments = route.speakers.feed(string(text), chunk.IsEndOfStream(), r.dock.config.SpeakerVoices)
		var cleaned strings.Builder
		for _, segment := range segments {
			cleaned.WriteString(segment.text)
		}
		text = genx.Text(cleaned.String())
		if textChunk || text != "" {
			textChunk = true
			chunk.Part = text
			historyText := genx.Text("")
			if text != "" {
				historyText = route.speakers.takeHistoryText()
			}
			chunk.HistoryText = &historyText
		}
	}
	var pipe *ttsPipe
	hasSpeech := strings.TrimSpace(string(text)) != ""
	if len(r.dock.config.SpeakerVoices) != 0 && text != "" && route.hasTTSPipes() {
		hasSpeech = true
	}
	// Whitespace belongs in the same delivery queue as preceding narration.
	// Publishing it directly would move paragraph breaks ahead of text that
	// TTS has not consumed yet.
	queuedWhitespace := textChunk && !hasSpeech && text != "" && r.dock.config.Backpressure && route.hasTTSPipes()
	resolveTTS := textChunk && (hasSpeech || queuedWhitespace) && r.dock.config.TTS != nil
	var publishText func(*genx.MessageChunk)

	route.ttsEmitMu.Lock()
	if route.closed.Load() {
		route.ttsEmitMu.Unlock()
		r.source.AbandonOutputObservation(chunk)
		return nil
	}
	deferEOS := chunk.IsEndOfStream() && (resolveTTS || route.hasTTSPipes() ||
		(chunk.Ctrl != nil && (chunk.Ctrl.Error != "" || chunk.Ctrl.ErrorCode != "")))
	deferMessage := chunk.Ctrl != nil && chunk.Ctrl.MessageEnd && !chunk.IsEndOfStream() && route.hasTTSPipes()
	if deferMessage {
		route.mu.Lock()
		if route.messageEnds == nil {
			route.messageEnds = make(map[string]*genx.MessageChunk)
		}
		route.messageEnds[chunk.Ctrl.MessageID] = chunk
		route.mu.Unlock()
	}
	if deferEOS {
		route.mu.Lock()
		route.deferredEOS = chunk
		route.mu.Unlock()
	}
	// A terminal may carry the only text in a reply. Publish its content now;
	// only the terminal boundary belongs behind sibling TTS completion.
	emitted := chunk
	if deferEOS && textChunk && text != "" {
		emitted = chunk.Clone()
		emitted.Ctrl.EndOfStream = false
		emitted.Ctrl.ResponseEpochEnd = false
		genx.SetStreamError(emitted.Ctrl, nil)
		emitted.Ctrl.ErrorCode = ""
		emitted.Ctrl.ErrorRetryable = false
		emitted.Ctrl.FailureClass = ""
	}
	if (!deferEOS || emitted != chunk) && !deferMessage {
		if resolveTTS && r.dock.config.Backpressure {
			// Publish only when TTS takes this text. A slow synthesizer therefore
			// also holds the Agent's delivered-output acknowledgement, bounding
			// continuation without counting invisible text in History.
			publishText = func(*genx.MessageChunk) {
				route.ttsEmitMu.Lock()
				err := r.emitSourceChunkLocked(route, emitted, chunk)
				route.ttsEmitMu.Unlock()
				if err != nil {
					_ = r.invocation.Fail(err)
				}
			}
		} else if err := r.emitSourceChunkLocked(route, emitted, chunk); err != nil {
			route.ttsEmitMu.Unlock()
			return err
		}
	}
	route.ttsEmitMu.Unlock()

	if resolveTTS {
		if len(r.dock.config.SpeakerVoices) == 0 {
			pipe = r.ttsPipe(ctx, route, chunk, "", "")
		} else {
			for _, segment := range segments {
				if segment.text == "" {
					continue
				}
				child := emitted.Clone()
				child.Part = genx.Text(segment.text)
				child.Ctrl = cloneCtrl(emitted.Ctrl)
				if child.Ctrl == nil {
					child.Ctrl = &genx.StreamCtrl{}
				}
				child.Ctrl.BeginOfStream = false
				child.Ctrl.EndOfStream = false
				segmentPipe := r.ttsPipe(ctx, route, child, fmt.Sprintf("segment:%d", segment.segment), segment.pattern)
				if segmentPipe != nil {
					if err := segmentPipe.input.Push(child); err != nil && !errors.Is(err, io.ErrClosedPipe) {
						return err
					}
				}
			}
		}
	}
	if deferMessage {
		pipe = r.ttsPipe(ctx, route, chunk, "", "")
	}
	if pipe != nil {
		var err error
		if publishText != nil {
			err = pipe.input.PushTracked(emitted, publishText, func(*genx.MessageChunk) {
				r.source.AbandonOutputObservation(chunk)
			})
		} else if deferMessage {
			err = pipe.input.PushTracked(emitted, nil, func(*genx.MessageChunk) {
				r.source.AbandonOutputObservation(chunk)
			})
		} else {
			err = pipe.input.Push(emitted)
		}
		if err != nil && (publishText != nil || deferMessage) {
			r.source.AbandonOutputObservation(chunk)
		}
		if err != nil && !errors.Is(err, io.ErrClosedPipe) {
			r.finishRoute(route, err)
			return nil
		}
	} else if publishText != nil || deferMessage {
		r.source.AbandonOutputObservation(chunk)
	}
	if !chunk.IsEndOfStream() {
		return nil
	}
	if chunk.Ctrl != nil && (chunk.Ctrl.Error != "" || chunk.Ctrl.ErrorCode != "") {
		cleanupError := genx.StreamError(chunk.Ctrl)
		// Hold ttsEmitMu across abort and finish. A sibling TTS pipe that fails
		// only because of this abort would otherwise race to finish the route
		// with its secondary cancellation error instead of the source error.
		route.ttsEmitMu.Lock()
		r.abortTTS(route, cleanupError)
		r.finishRouteLocked(route, cloneCtrl(chunk.Ctrl))
		route.ttsEmitMu.Unlock()
		return nil
	}
	if route.hasTTSPipes() {
		r.endTTS(route, chunk)
		return nil
	}
	if route.response.Complete() {
		r.finishRoute(route, nil)
	}
	return nil
}

// emitSourceChunkLocked runs under the route's publication barrier, including
// when TTS pulls deferred narration. It never waits for a downstream consumer.
func (r *dockRun) emitSourceChunkLocked(route *dockRoute, emitted, source *genx.MessageChunk) error {
	if route.closed.Load() {
		r.source.AbandonOutputObservation(source)
		return nil
	}
	mimeType, terminal := route.trackPendingTerminal(emitted)
	err := r.invocation.EmitTrackedWithTerminal(route.response, emitted, route.terminalControl(terminal), func(*genx.MessageChunk) {
		route.clearPendingTerminal(mimeType, terminal)
		r.source.ObserveOutput(source)
	}, func(*genx.MessageChunk) {
		route.clearPendingTerminal(mimeType, terminal)
		r.source.AbandonOutputObservation(source)
	})
	if err != nil {
		route.clearPendingTerminal(mimeType, terminal)
		r.source.AbandonOutputObservation(source)
	}
	return err
}

func (r *dockRun) route(chunk *genx.MessageChunk) (*dockRoute, error) {
	streamID := ""
	label := ""
	if chunk.Ctrl != nil {
		streamID = strings.TrimSpace(chunk.Ctrl.StreamID)
		label = strings.TrimSpace(chunk.Ctrl.Label)
	}
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if route := r.routes[streamID]; route != nil {
		return route, nil
	}
	// An adapter may first observe an old producer response after a new input
	// BOS. Its immutable epoch still belongs to that producer's input route.
	var epoch *genx.ResponseEpoch
	if chunk.Ctrl != nil {
		epoch = chunk.Ctrl.ResponseEpoch
	}
	if epoch == nil {
		epoch = genx.NewResponseEpoch(r.inputStreamID)
	}
	response, err := r.invocation.StartResponse(streamkit.ResponseConfig{
		StreamID:      streamID,
		Role:          chunk.Role,
		Name:          chunk.Name,
		Label:         label,
		ResponseEpoch: epoch,
	})
	if err != nil {
		return nil, err
	}
	route := &dockRoute{
		response:      response,
		role:          chunk.Role,
		name:          chunk.Name,
		label:         label,
		preserveEpoch: r.dock.config.PreserveNamedOutputEpoch && label == "assistant" && chunk.Name != "" && chunk.Name != label,
		ttsPipes:      make(map[string]*ttsPipe),
		ttsRoutes:     make(map[string]*dockTTSRoute),
	}
	r.routes[streamID] = route
	return route, nil
}

// ttsPipe registers a cancellable pipe before resolving a voice or opening a
// provider session. Its growable input keeps the model reader independent of
// provider startup, synthesis and downstream audio cadence.
func (r *dockRun) ttsPipe(ctx context.Context, route *dockRoute, chunk *genx.MessageChunk, segmentKey, pattern string) *ttsPipe {
	key := strings.TrimSpace(chunk.Name)
	if segmentKey != "" {
		key = segmentKey
	}
	route.ttsEmitMu.Lock()
	defer route.ttsEmitMu.Unlock()
	if route.closed.Load() {
		return nil
	}
	route.mu.Lock()
	defer route.mu.Unlock()
	if pipe, resolved := route.ttsPipes[key]; resolved {
		if pipe.messageID == "" && chunk.Ctrl != nil {
			pipe.messageID = chunk.Ctrl.MessageID
		}
		return pipe
	}
	if segmentKey != "" && strings.TrimSpace(string(chunk.Part.(genx.Text))) == "" {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	inputConfig := streamkit.OutputConfig{InitialCapacity: initialOutputCapacity}
	if r.dock.config.Backpressure {
		ctx = streamkit.WithTTSBackpressure(ctx)
		inputConfig.MaxBytes = maxPendingSpeechBytes
	}
	pipe := &ttsPipe{
		name:   chunk.Name,
		input:  streamkit.NewOutput(inputConfig),
		cancel: cancel,
	}
	if chunk.Ctrl != nil {
		pipe.messageID = chunk.Ctrl.MessageID
	}
	if segmentKey != "" {
		pipe.pattern = pattern
		pipe.done = make(chan struct{})
		if previous := route.lastSegment; previous != nil {
			pipe.previous = previous.done
			pipe.prefetchAfter = previous.previous
			_ = previous.input.Push(&genx.MessageChunk{Role: chunk.Role, Name: previous.name, Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: route.response.StreamID(), EndOfStream: true}})
			_ = previous.input.Close()
		}
		route.lastSegment = pipe
		begin := chunk.Clone()
		begin.Part = genx.Text("")
		begin.Ctrl = &genx.StreamCtrl{StreamID: route.response.StreamID(), BeginOfStream: true}
		_ = pipe.input.Push(begin)
	}
	route.ttsPipes[key] = pipe
	route.ttsDone.Add(1)
	r.tts.Add(1)
	go r.startTTS(ctx, route, pipe, chunk.Clone())
	return pipe
}

func (r *dockRun) startTTS(ctx context.Context, route *dockRoute, pipe *ttsPipe, chunk *genx.MessageChunk) {
	defer r.tts.Done()
	defer route.ttsDone.Done()
	defer pipe.cancel()
	defer pipe.input.Close()
	if pipe.done != nil {
		defer close(pipe.done)
	}
	if pipe.prefetchAfter != nil {
		select {
		case <-pipe.prefetchAfter:
		case <-ctx.Done():
			return
		}
	}
	if ctx.Err() != nil || route.closed.Load() {
		return
	}
	pattern := pipe.pattern
	var err error
	if pattern == "" {
		pattern, err = resolveVoice(ctx, r.dock.config.ResolveVoice, chunk)
	}
	if err == nil && pattern != "" && ctx.Err() == nil {
		var output genx.Stream
		output, err = r.dock.config.TTS.Transform(ctx, pattern, pipe.input)
		if err == nil && output == nil {
			err = fmt.Errorf("TTS returned a nil stream")
		}
		if output != nil {
			defer output.Close()
			if r.dock.config.Backpressure {
				if observer, ok := output.(ttsDeliveryStream); ok {
					observer.DeferOutputObservation()
				} else {
					err = fmt.Errorf("audiodock: Backpressure requires TTS output delivery observation")
				}
			}
			// Publish the handle under the same lock used by abortTTS. If an
			// interrupt won startup, close the late handle without emitting it.
			route.mu.Lock()
			active := !route.closed.Load() && ctx.Err() == nil
			if active {
				pipe.output = output
			}
			route.mu.Unlock()
			if active && err == nil {
				if pipe.previous != nil {
					select {
					case <-pipe.previous:
					case <-ctx.Done():
						return
					}
				}
				r.forwardTTS(route, pipe)
				return
			}
		}
		if err != nil {
			err = fmt.Errorf("audiodock: start TTS pattern=%q: %w", pattern, err)
		}
	}
	if err == nil && pattern == "" && r.dock.config.Backpressure {
		// An empty Voice pattern disables speech. Consume its input so text
		// acknowledgements still progress without opening a provider session.
		for {
			chunk, readErr := pipe.input.Next()
			if readErr != nil {
				break
			}
			if chunk != nil && chunk.Ctrl != nil && chunk.Ctrl.MessageEnd {
				route.ttsEmitMu.Lock()
				err = r.emitMessageEndLocked(route, chunk.Ctrl.MessageID)
				route.ttsEmitMu.Unlock()
				if err != nil {
					break
				}
			}
		}
	}
	if err != nil && ctx.Err() == nil {
		r.abortTTS(route, err)
		r.finishRoute(route, err)
	}
}

func (r *dockRun) forwardTTS(route *dockRoute, pipe *ttsPipe) {
	childRoutes := make(map[dockTTSChildRouteKey]*dockTTSRoute)
	for {
		chunk, err := pipe.output.Next()
		if chunk != nil && streamDone(err) {
			err = nil
		}
		if err != nil {
			if streamDone(err) {
				err = validateTTSTermination(childRoutes)
			}
			if err != nil {
				r.abortTTS(route, err)
				r.finishRoute(route, err)
			}
			return
		}
		if chunk == nil {
			continue
		}
		emitted := chunk.Clone()
		if emitted.Ctrl == nil {
			emitted.Ctrl = &genx.StreamCtrl{}
		}
		childStreamID := strings.TrimSpace(emitted.Ctrl.StreamID)
		mimeType, ok := emitted.MIMEType()
		if !ok {
			err := fmt.Errorf("audiodock: TTS emitted a non-MIME chunk")
			r.abortTTS(route, err)
			r.finishRoute(route, err)
			return
		}
		if pipe.done != nil {
			if err := route.claimSegmentAudioMIME(mimeType); err != nil {
				r.abortTTS(route, err)
				r.finishRoute(route, err)
				return
			}
		}
		childKey := dockTTSChildRouteKey{streamID: childStreamID, mimeType: mimeType}
		state := childRoutes[childKey]
		if state == nil {
			state = &dockTTSRoute{}
			childRoutes[childKey] = state
		}
		if emitted.IsBeginOfStream() {
			if state.begun || state.done {
				err := fmt.Errorf("audiodock: TTS emitted duplicate BOS for %s", mimeType)
				r.abortTTS(route, err)
				r.finishRoute(route, err)
				return
			}
			state.begun = true
		} else if !state.begun {
			err := fmt.Errorf("audiodock: TTS emitted %s before its BOS", mimeType)
			r.abortTTS(route, err)
			r.finishRoute(route, err)
			return
		} else if state.done {
			err := fmt.Errorf("audiodock: TTS emitted %s after its EOS", mimeType)
			r.abortTTS(route, err)
			r.finishRoute(route, err)
			return
		}

		var terminalError error
		if emitted.IsEndOfStream() {
			state.done = true
			terminalError = genx.StreamError(emitted.Ctrl)
		}
		emitted.Ctrl.StreamID = route.response.StreamID()

		route.ttsEmitMu.Lock()
		if route.closed.Load() {
			route.ttsEmitMu.Unlock()
			return
		}
		route.mu.Lock()
		if !r.dock.config.Backpressure && emitted.Ctrl.MessageID == "" {
			emitted.Ctrl.MessageID = pipe.messageID
		}
		merged := route.ttsRoutes[mimeType]
		if merged == nil {
			merged = &dockTTSRoute{}
			route.ttsRoutes[mimeType] = merged
		}
		emitBOS := emitted.IsBeginOfStream() && !merged.begun
		if emitBOS {
			merged.begun = true
		}
		route.mu.Unlock()
		if emitted.IsBeginOfStream() && !emitBOS {
			emitted.Ctrl.BeginOfStream = false
		}
		if emitted.IsEndOfStream() {
			emitted.Ctrl.EndOfStream = false
		}
		if terminalError != nil {
			// The final merged route owns the error. A child may legally combine
			// its empty BOS and error EOS in one chunk, so merge the BOS before
			// closing the final MIME route with the error EOS.
			genx.SetStreamError(emitted.Ctrl, nil)
		}
		emitChunk := emitted.IsBeginOfStream() || ttsChunkHasData(emitted) || emitted.Ctrl.MessageEnd
		if emitChunk {
			var emitErr error
			if observer, ok := pipe.output.(ttsDeliveryStream); ok && r.dock.config.Backpressure {
				emitErr = r.invocation.EmitTracked(route.response, emitted, func(*genx.MessageChunk) {
					observer.ObserveOutput(chunk)
				}, func(*genx.MessageChunk) {
					observer.AbandonOutputObservation(chunk)
				})
			} else {
				emitErr = r.invocation.Emit(route.response, emitted)
			}
			if emitErr != nil {
				route.ttsEmitMu.Unlock()
				return
			}
		}
		if emitted.Ctrl.MessageEnd {
			if err := r.emitMessageEndLocked(route, emitted.Ctrl.MessageID); err != nil {
				route.ttsEmitMu.Unlock()
				return
			}
		}
		if terminalError != nil {
			r.abortTTS(route, terminalError)
			route.ttsEmitMu.Unlock()
			r.finishRoute(route, terminalError)
			return
		}
		route.ttsEmitMu.Unlock()
		if !emitChunk && r.dock.config.Backpressure {
			if observer, ok := pipe.output.(ttsDeliveryStream); ok {
				observer.ObserveOutput(chunk)
			}
		}
	}
}

func (r *dockRun) emitMessageEndLocked(route *dockRoute, messageID string) error {
	route.mu.Lock()
	source := route.messageEnds[messageID]
	delete(route.messageEnds, messageID)
	route.mu.Unlock()
	if source == nil {
		return nil
	}
	return r.emitSourceChunkLocked(route, source, source)
}

func validateTTSTermination(routes map[dockTTSChildRouteKey]*dockTTSRoute) error {
	if len(routes) == 0 {
		return fmt.Errorf("audiodock: TTS ended without a MIME lifecycle")
	}
	keys := make([]dockTTSChildRouteKey, 0, len(routes))
	for key := range routes {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b dockTTSChildRouteKey) int {
		if order := strings.Compare(a.streamID, b.streamID); order != 0 {
			return order
		}
		return strings.Compare(a.mimeType, b.mimeType)
	})
	for _, key := range keys {
		state := routes[key]
		if !state.begun {
			return fmt.Errorf("audiodock: TTS ended without BOS for stream %q %s", key.streamID, key.mimeType)
		}
		if !state.done {
			return fmt.Errorf("audiodock: TTS ended without EOS for stream %q %s", key.streamID, key.mimeType)
		}
	}
	return nil
}

func ttsChunkHasData(chunk *genx.MessageChunk) bool {
	if chunk == nil {
		return false
	}
	switch part := chunk.Part.(type) {
	case *genx.Blob:
		return len(part.Data) > 0
	case genx.Text:
		return len(part) > 0
	default:
		return chunk.Part != nil
	}
}

func (r *dockRun) endTTS(route *dockRoute, sourceEOS *genx.MessageChunk) {
	if route == nil {
		return
	}
	route.endOnce.Do(func() {
		route.mu.Lock()
		pipes := make([]*ttsPipe, 0, len(route.ttsPipes))
		for _, pipe := range route.ttsPipes {
			if pipe != nil {
				pipes = append(pipes, pipe)
			}
		}
		route.mu.Unlock()
		for _, pipe := range pipes {
			end := &genx.MessageChunk{Role: sourceEOS.Role, Name: pipe.name, Part: genx.Text(""), Ctrl: cloneCtrl(sourceEOS.Ctrl)}
			end.Ctrl.BeginOfStream = false
			end.Ctrl.StreamID = route.response.StreamID()
			_ = pipe.input.Push(end)
			_ = pipe.input.Close()
		}
		go func() {
			done := make(chan struct{})
			go func() {
				route.ttsDone.Wait()
				close(done)
			}()
			select {
			case <-done:
				r.finishRoute(route, nil)
			case <-r.invocation.Context().Done():
				r.abortTTS(route, r.invocation.Context().Err())
			}
		}()
	})
}

func (r *dockRun) finishRoute(route *dockRoute, cause error) {
	if route == nil {
		return
	}
	ctrl := &genx.StreamCtrl{}
	genx.SetStreamError(ctrl, cause)
	if hook := r.dock.finishRouteHook; hook != nil {
		hook(ctrl.Error)
	}
	route.ttsEmitMu.Lock()
	failInvocation := cause != nil && !route.closed.Load() && r.dock.config.Backpressure
	r.finishRouteLocked(route, ctrl)
	route.ttsEmitMu.Unlock()
	if failInvocation {
		_ = r.invocation.Fail(cause)
	}
}

// finishRouteLocked copies cached public fields while serializing terminal
// publication. Error projection callbacks run before acquiring this barrier.
func (r *dockRun) finishRouteLocked(route *dockRoute, ctrl *genx.StreamCtrl) {
	route.finish.Do(func() {
		if err := r.emitDeferredEOS(route, ctrl); err != nil && ctrl.ErrorCause == nil && ctrl.Error == "" {
			ctrl = &genx.StreamCtrl{ErrorCause: err, Error: "Audio Dock terminal delivery failed."}
		}
		if err := r.emitPendingTTSEOS(route, ctrl); err != nil && ctrl.ErrorCause == nil && ctrl.Error == "" {
			ctrl = &genx.StreamCtrl{ErrorCause: err, Error: "Audio Dock terminal delivery failed."}
		}
		route.closed.Store(true)
		_ = r.invocation.FinishResponseControl(route.response, ctrl)
	})
}

func copyTerminalError(target, source *genx.StreamCtrl) {
	target.ErrorCause = source.ErrorCause
	target.Error = source.Error
	target.ErrorCode = source.ErrorCode
	target.ErrorRetryable = source.ErrorRetryable
}

// claimSegmentAudioMIME records the audio MIME type of a speaker segment's TTS
// output and rejects a segment whose audio differs from earlier segments. A
// consumer that decodes each (StreamID, MIME) pair as its own track would
// otherwise mix the segments concurrently instead of playing them in order.
func (r *dockRoute) claimSegmentAudioMIME(mimeType string) error {
	if !isAudioMIME(mimeType) {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.segmentAudioMIME == "" {
		r.segmentAudioMIME = mimeType
		return nil
	}
	if r.segmentAudioMIME != mimeType {
		return fmt.Errorf("audiodock: speaker segment audio %q differs from response audio %q; configure every speaker Voice with the same output format", mimeType, r.segmentAudioMIME)
	}
	return nil
}

func isAudioMIME(mimeType string) bool {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	return strings.HasPrefix(mimeType, "audio/") || strings.HasPrefix(mimeType, "application/ogg")
}

func (r *dockRoute) hasTTSPipes() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, pipe := range r.ttsPipes {
		if pipe != nil {
			return true
		}
	}
	return false
}

// emitPendingTTSEOS closes the MIME routes owned by Audio Dock after every
// child TTS pipe has completed its own validated BOS/data/EOS lifecycle.
func (r *dockRun) emitPendingTTSEOS(route *dockRoute, ctrl *genx.StreamCtrl) error {
	if route == nil {
		return nil
	}
	route.mu.Lock()
	mimeTypes := make([]string, 0, len(route.ttsRoutes))
	for mimeType, state := range route.ttsRoutes {
		if state.begun && !state.done {
			mimeTypes = append(mimeTypes, mimeType)
			state.done = true
		}
	}
	route.mu.Unlock()
	sort.Strings(mimeTypes)
	for _, mimeType := range mimeTypes {
		chunk := &genx.MessageChunk{
			Role: genx.RoleModel,
			Part: &genx.Blob{MIMEType: mimeType},
			Ctrl: &genx.StreamCtrl{
				StreamID:    route.response.StreamID(),
				EndOfStream: true,
			},
		}
		copyTerminalError(chunk.Ctrl, ctrl)
		trackedMIME, trackedTerminal := route.trackPendingTerminal(chunk)
		if err := r.invocation.EmitTrackedWithTerminal(route.response, chunk, route.terminalControl(trackedTerminal), func(*genx.MessageChunk) {
			route.clearPendingTerminal(trackedMIME, trackedTerminal)
		}, func(*genx.MessageChunk) {
			route.clearPendingTerminal(trackedMIME, trackedTerminal)
		}); err != nil {
			route.clearPendingTerminal(trackedMIME, trackedTerminal)
			return err
		}
	}
	return nil
}

func (r *dockRun) emitDeferredEOS(route *dockRoute, ctrl *genx.StreamCtrl) error {
	if route == nil {
		return nil
	}
	route.mu.Lock()
	source := route.deferredEOS
	hasAudio := len(route.ttsRoutes) != 0
	route.deferredEOS = nil
	route.mu.Unlock()
	if source == nil {
		return nil
	}
	if (ctrl.ErrorCause != nil || ctrl.Error != "") && !hasAudio && source.Ctrl.Error == "" && source.Ctrl.ErrorCode == "" {
		// No child declared a MIME route. FinishResponse owns the single
		// generated error terminal for the still-open text channel.
		r.source.AbandonOutputObservation(source)
		return nil
	}
	emitted := source.Clone()
	if text, ok := emitted.Part.(genx.Text); ok && text != "" {
		emitted.Part = genx.Text("")
		emitted.HistoryText = nil
		emitted.Ctrl.BeginOfStream = false
	}
	if emitted.Ctrl == nil {
		emitted.Ctrl = &genx.StreamCtrl{}
	}
	if genx.StreamError(emitted.Ctrl) == nil {
		copyTerminalError(emitted.Ctrl, ctrl)
	}
	mimeType, trackedTerminal := route.trackPendingTerminal(emitted)
	err := r.invocation.EmitTrackedWithTerminal(route.response, emitted, route.terminalControl(trackedTerminal), func(*genx.MessageChunk) {
		route.clearPendingTerminal(mimeType, trackedTerminal)
		r.source.ObserveOutput(source)
	}, func(*genx.MessageChunk) {
		route.clearPendingTerminal(mimeType, trackedTerminal)
		r.source.AbandonOutputObservation(source)
	})
	if err != nil {
		route.clearPendingTerminal(mimeType, trackedTerminal)
	}
	return err
}

func (r *dockRun) abortTTS(route *dockRoute, err error) {
	if route == nil {
		return
	}
	route.mu.Lock()
	pipes := make([]*ttsPipe, 0, len(route.ttsPipes))
	var outputs []genx.Stream
	messageEnds := make([]*genx.MessageChunk, 0, len(route.messageEnds))
	for _, chunk := range route.messageEnds {
		messageEnds = append(messageEnds, chunk)
	}
	clear(route.messageEnds)
	for _, pipe := range route.ttsPipes {
		if pipe != nil {
			pipe.cancel()
			pipes = append(pipes, pipe)
			if pipe.output != nil {
				outputs = append(outputs, pipe.output)
			}
		}
	}
	route.mu.Unlock()
	for _, chunk := range messageEnds {
		r.source.AbandonOutputObservation(chunk)
	}
	for _, pipe := range pipes {
		_ = pipe.input.CloseWithError(err)
	}
	for _, output := range outputs {
		_ = output.CloseWithError(err)
	}
}

func (r *dockRun) finishOpenRoutes() {
	for _, route := range r.routeSnapshot() {
		if route.hasTTSPipes() {
			r.endTTS(route, &genx.MessageChunk{Role: genx.RoleModel, Part: genx.Text(""), Ctrl: &genx.StreamCtrl{EndOfStream: true}})
			continue
		}
		r.finishRoute(route, nil)
	}
}

func (r *dockRun) closeRoutes(err error) {
	for _, route := range r.routeSnapshot() {
		r.abortTTS(route, err)
	}
}

func (r *dockRun) interruptOpenRoutes(errorText string) error {
	var errs error
	for _, route := range r.routeSnapshot() {
		if route == nil {
			continue
		}
		route.ttsEmitMu.Lock()
		var routeErr error
		if !route.closed.Load() {
			route.finish.Do(func() {
				route.closed.Store(true)
				needsControlEOS := route.hasPendingTTSWithoutOutput()
				r.abortTTS(route, errors.New(errorText))
				if err := r.invocation.Interrupt(route.response, errorText); err != nil {
					routeErr = fmt.Errorf("audiodock: interrupt response %q: %w", route.response.StreamID(), err)
					return
				}
				if needsControlEOS {
					if err := r.invocation.Output().Push(&genx.MessageChunk{
						Role: route.role,
						Name: route.name,
						Ctrl: &genx.StreamCtrl{
							StreamID:    route.response.StreamID(),
							Label:       route.label,
							Error:       errorText,
							EndOfStream: true,
						},
					}); err != nil {
						routeErr = fmt.Errorf("audiodock: emit interrupted response terminal %q: %w", route.response.StreamID(), err)
					}
				}
			})
		}
		terminals := route.pendingTerminalInterrupts(errorText)
		for _, terminal := range terminals {
			if err := r.invocation.Output().Push(terminal); err != nil {
				routeErr = errors.Join(routeErr, fmt.Errorf(
					"audiodock: replace pending terminal for response %q: %w",
					route.response.StreamID(),
					err,
				))
			}
		}
		route.ttsEmitMu.Unlock()
		errs = errors.Join(errs, routeErr)
	}
	return errs
}

func (r *dockRoute) hasPendingTTSWithoutOutput() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, pipe := range r.ttsPipes {
		if pipe != nil {
			return len(r.ttsRoutes) == 0
		}
	}
	return false
}

func (r *dockRun) beginInputTurn(streamID string) error {
	ids := r.source.AbandonAllOutputObservations()
	r.stateMu.Lock()
	for _, id := range ids {
		r.discardSourceIDs[id] = true
	}
	for id, route := range r.routes {
		if route != nil && !route.closed.Load() {
			r.discardSourceIDs[id] = true
		}
	}
	r.stateMu.Unlock()
	if err := r.interruptOpenRoutes("interrupted"); err != nil {
		return fmt.Errorf("audiodock: begin input turn %q: %w", streamID, err)
	}
	r.stateMu.Lock()
	r.inputStreamID = strings.TrimSpace(streamID)
	r.stateMu.Unlock()
	return nil
}

// Publication and interruption both hold ttsEmitMu. Delivery callbacks only
// remove the pending entry by identity and never read its control fields.
func (r *dockRoute) terminalControl(terminal *genx.MessageChunk) *genx.StreamCtrl {
	if !r.preserveEpoch || terminal == nil {
		return nil
	}
	return terminal.Ctrl
}

func (r *dockRoute) trackPendingTerminal(chunk *genx.MessageChunk) (string, *genx.MessageChunk) {
	if r == nil || chunk == nil || !chunk.IsEndOfStream() || chunk.Ctrl == nil || chunk.Ctrl.Error != "" {
		return "", nil
	}
	mimeType, ok := chunk.MIMEType()
	if !ok {
		return "", nil
	}
	terminal := chunk.Clone()
	if terminal.Ctrl == nil {
		terminal.Ctrl = &genx.StreamCtrl{}
	}
	if strings.TrimSpace(terminal.Ctrl.StreamID) == "" {
		terminal.Ctrl.StreamID = r.response.StreamID()
	}
	if terminal.Ctrl.Label == "" {
		terminal.Ctrl.Label = r.label
	}
	if terminal.Role == "" {
		terminal.Role = r.role
	}
	if terminal.Name == "" {
		terminal.Name = r.name
	}
	r.deliveryMu.Lock()
	if r.pendingTerminal == nil {
		r.pendingTerminal = make(map[string]*genx.MessageChunk)
	}
	r.pendingTerminal[mimeType] = terminal
	r.deliveryMu.Unlock()
	return mimeType, terminal
}

func (r *dockRoute) clearPendingTerminal(mimeType string, terminal *genx.MessageChunk) {
	if r == nil || mimeType == "" || terminal == nil {
		return
	}
	r.deliveryMu.Lock()
	if r.pendingTerminal[mimeType] == terminal {
		delete(r.pendingTerminal, mimeType)
	}
	r.deliveryMu.Unlock()
}

func (r *dockRoute) pendingTerminalInterrupts(errorText string) []*genx.MessageChunk {
	if r == nil {
		return nil
	}
	r.deliveryMu.Lock()
	mimeTypes := make([]string, 0, len(r.pendingTerminal))
	// Sorting by MIME alone can close the response before its text terminal.
	var last string
	for mimeType, terminal := range r.pendingTerminal {
		if r.preserveEpoch && terminal.Ctrl.ResponseEpochEnd {
			last = mimeType
			continue
		}
		mimeTypes = append(mimeTypes, mimeType)
	}
	sort.Strings(mimeTypes)
	if last != "" {
		mimeTypes = append(mimeTypes, last)
	}
	interrupts := make([]*genx.MessageChunk, 0, len(mimeTypes))
	for _, mimeType := range mimeTypes {
		interrupt := r.pendingTerminal[mimeType].Clone()
		interrupt.Ctrl.Error = errorText
		interrupts = append(interrupts, interrupt)
		delete(r.pendingTerminal, mimeType)
	}
	r.deliveryMu.Unlock()
	return interrupts
}

func (r *dockRun) endInputTurn(streamID string) {
	// Input EOS is not required to release newly created output routes. Realtime
	// providers may delimit turns from silence while keeping the original audio
	// route open. beginInputTurn records the response IDs that existed at BOS;
	// only those stale routes remain blocked until their own EOS arrives.
	_ = streamID
}

func (r *dockRun) discardSourceChunk(chunk *genx.MessageChunk) bool {
	streamID := ""
	if chunk != nil && chunk.Ctrl != nil {
		streamID = strings.TrimSpace(chunk.Ctrl.StreamID)
	}
	r.stateMu.Lock()
	discard := r.discardSourceIDs[streamID]
	if discard && chunk != nil && chunk.IsEndOfStream() {
		delete(r.discardSourceIDs, streamID)
	}
	r.stateMu.Unlock()
	return discard
}

func (r *dockRun) routeSnapshot() []*dockRoute {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	routes := make([]*dockRoute, 0, len(r.routes))
	for _, route := range r.routes {
		routes = append(routes, route)
	}
	return routes
}

func (r *dockRun) closeSources(err error) {
	closePipelineStream(r.source, err)
	if r.router != nil {
		r.router.CloseWithError(err)
	}
}

// inputRouter routes audio to ASR and optionally to an audio Agent. Text and
// other non-audio input bypass ASR unchanged.
type inputRouter struct {
	ctx context.Context

	input      genx.Stream
	agentInput *streamkit.Output
	asrInput   *streamkit.Output
	asrOutput  genx.Stream
	transcript *streamkit.Output
	agentAudio bool
	inputTexts inputTexts
	events     chan inputEvent

	producers   sync.WaitGroup
	closeOnce   sync.Once
	failOnce    sync.Once
	eventsMu    sync.Mutex
	eventsReady bool
	pending     []inputEvent
}

func newInputRouter(ctx context.Context, input genx.Stream, asr genx.Transformer, agentAudio bool) (*inputRouter, error) {
	router := &inputRouter{
		ctx: ctx, input: input,
		events: make(chan inputEvent),
	}
	router.agentAudio = agentAudio
	router.agentInput = streamkit.NewOutput(streamkit.OutputConfig{
		InitialCapacity: initialOutputCapacity,
		Observe:         router.observeAgentInput,
	})
	if asr == nil {
		router.producers.Add(1)
		go router.routeInput()
		go func() {
			router.producers.Wait()
			_ = router.agentInput.Close()
		}()
		go func() {
			<-ctx.Done()
			router.CloseWithError(ctx.Err())
		}()
		return router, nil
	}
	router.asrInput = streamkit.NewOutput(streamkit.OutputConfig{InitialCapacity: initialOutputCapacity})
	router.transcript = streamkit.NewOutput(streamkit.OutputConfig{InitialCapacity: initialOutputCapacity})
	router.transcript.DeferOutputObservation()
	asrOutput, err := asr.Transform(ctx, router.asrInput)
	if err != nil {
		router.CloseWithError(err)
		return nil, fmt.Errorf("audiodock: start ASR: %w", err)
	}
	router.asrOutput = asrOutput
	router.producers.Add(2)
	go router.routeInput()
	go router.forwardASR()
	go func() {
		router.producers.Wait()
		_ = router.agentInput.Close()
	}()
	go func() {
		<-ctx.Done()
		router.CloseWithError(ctx.Err())
	}()
	return router, nil
}

func (r *inputRouter) AgentInput() genx.Stream {
	return r.agentInput
}

func (r *inputRouter) InputEvents() <-chan inputEvent {
	if r == nil {
		closed := make(chan inputEvent)
		close(closed)
		return closed
	}
	return r.events
}

func (r *inputRouter) ActivateEvents() []inputEvent {
	if r == nil {
		return nil
	}
	r.eventsMu.Lock()
	r.eventsReady = true
	pending := r.pending
	r.pending = nil
	r.eventsMu.Unlock()
	return pending
}

func (r *inputRouter) TranscriptOutput() genx.Stream {
	if r == nil || r.transcript == nil {
		return nil
	}
	return r.transcript
}

func (r *inputRouter) routeInput() {
	defer r.producers.Done()
	if r.asrInput != nil {
		defer r.asrInput.Close()
	}
	var routedAudioID string
	var routedAudioMIME string
	audioRouted := false
	audioOpen := false
	var announcedAudioID string
	audioAnnounced := false
	var transcriptID string
	transcriptAnnounced := false
	var currentText *inputText
	var inputID string
	inputEnded := false
	for {
		chunk, err := streamlog.ReadInput(r.ctx, r.input)
		if err != nil {
			if streamDone(err) {
				return
			}
			r.fail(fmt.Errorf("audiodock: read input: %w", err))
			return
		}
		if chunk == nil {
			continue
		}
		if r.agentAudio && r.asrInput != nil {
			// Control and MIME boundaries for an unnamed turn must use the same
			// ID in the Agent, ASR, and visible transcript routes.
			if chunk.IsBeginOfStream() {
				if inputEnded || chunk.Part == nil {
					inputID = ""
				}
				inputEnded = false
			}
			if id := dockStreamID(chunk); id != "" {
				inputID = id
			} else {
				if inputID == "" {
					inputID = genx.NewStreamID()
				}
				chunk = chunk.Clone()
				if chunk.Ctrl == nil {
					chunk.Ctrl = &genx.StreamCtrl{}
				}
				chunk.Ctrl.StreamID = inputID
			}
			inputEnded = inputEnded || chunk.IsEndOfStream()
		}
		if chunk.IsBeginOfStream() {
			if r.agentAudio {
				r.inputTexts.interrupt()
			}
			nextID := dockStreamID(chunk)
			mimeType, hasMIME := chunk.MIMEType()
			isAudioBOS := hasMIME && strings.HasPrefix(mimeType, "audio/")
			if r.asrInput != nil && audioOpen && routedAudioID != "" && nextID != routedAudioID && !isAudioBOS {
				// A non-audio BOS (such as an abort or a new control route whose
				// audio has not begun) supersedes the open ASR audio route; close
				// ASR immediately instead of leaving its provider session idle.
				interruptMIME := routedAudioMIME
				if interruptMIME == "" {
					interruptMIME = "audio/pcm"
				}
				interrupt := &genx.MessageChunk{
					Role: genx.RoleUser,
					Part: &genx.Blob{MIMEType: interruptMIME},
					Ctrl: &genx.StreamCtrl{
						StreamID:    routedAudioID,
						EndOfStream: true,
						Error:       "interrupted",
					},
				}
				if err := r.asrInput.Push(interrupt); err != nil {
					if r.ctx.Err() == nil && !errors.Is(err, io.ErrClosedPipe) {
						r.fail(fmt.Errorf("audiodock: interrupt superseded ASR audio: %w", err))
					}
					return
				}
				audioOpen = false
				routedAudioID = ""
				routedAudioMIME = ""
			}
			audioRouted = false
			if chunk.Part == nil {
				announcedAudioID, audioAnnounced = nextID, true
			}
			if !r.sendInputEvent(true, nextID) {
				return
			}
		}
		target := r.agentInput
		if r.asrInput != nil {
			if mimeType, ok := chunk.MIMEType(); ok && strings.HasPrefix(mimeType, "audio/") {
				target = r.asrInput
				routedAudioID, audioRouted = dockStreamID(chunk), true
				routedAudioMIME = mimeType
				audioOpen = !chunk.IsEndOfStream()
			} else if chunk.Part == nil && chunk.IsEndOfStream() && (audioRouted || audioOpen) &&
				(dockStreamID(chunk) == "" || dockStreamID(chunk) == routedAudioID) {
				if genx.StreamError(chunk.Ctrl) == nil {
					// Control EOS can arrive before audio EOS while RTP drains.
					// Once this input has audio, ASR owns its transcript terminal;
					// control EOS must not commit a partial recognition result.
					continue
				}
				if audioOpen {
					// A bare control-only cancel/error EOS terminates the open
					// audio route; forward it to ASR with the active audio MIME
					// so ASR closes its provider session immediately instead of
					// timing out waiting for the next audio packet.
					audioCancel := chunk.Clone()
					if audioCancel.Ctrl == nil {
						audioCancel.Ctrl = &genx.StreamCtrl{EndOfStream: true}
					}
					if strings.TrimSpace(audioCancel.Ctrl.StreamID) == "" {
						audioCancel.Ctrl.StreamID = routedAudioID
					}
					cancelMIME := routedAudioMIME
					if cancelMIME == "" {
						cancelMIME = "audio/pcm"
					}
					audioCancel.Part = &genx.Blob{MIMEType: cancelMIME}
					chunk = audioCancel
					target = r.asrInput
					audioOpen = false
					audioRouted = false
					routedAudioID = ""
					routedAudioMIME = ""
				}
			} else if _, text := chunk.Part.(genx.Text); text {
				audioRouted = false
				audioOpen = false
			}
		}
		if target == r.asrInput && chunk.IsBeginOfStream() && (!audioAnnounced || announcedAudioID != dockStreamID(chunk)) {
			// The raw audio payload belongs only to ASR, but the downstream text
			// Agent must observe the replacement BOS immediately so it can cancel
			// an active turn. Realtime ASR implementations are not required to
			// repeat BOS on their transcript stream.
			// An upstream control BOS already announced this route; its audio
			// MIME BOS must not become a second control BOS for a text Agent.
			begin := chunk.Clone()
			begin.Part = nil
			if !r.agentAudio {
				if err := r.agentInput.Push(begin); err != nil {
					if r.ctx.Err() == nil && !errors.Is(err, io.ErrClosedPipe) {
						r.fail(fmt.Errorf("audiodock: forward audio BOS to Agent: %w", err))
					}
					return
				}
			}
			announcedAudioID, audioAnnounced = dockStreamID(chunk), true
		}
		if target == r.asrInput && r.agentAudio {
			if !transcriptAnnounced || transcriptID != dockStreamID(chunk) {
				currentText = r.inputTexts.start(dockStreamID(chunk))
				if !r.announceTranscript(dockStreamID(chunk)) {
					return
				}
				transcriptID, transcriptAnnounced = dockStreamID(chunk), true
			}
			original := chunk.Clone()
			original.InputText = currentText.wait
			if err := r.agentInput.Push(original); err != nil {
				r.fail(fmt.Errorf("audiodock: forward audio to Agent: %w", err))
				return
			}
		}
		if err := target.Push(chunk); err != nil {
			if r.ctx.Err() == nil && !errors.Is(err, io.ErrClosedPipe) {
				r.fail(fmt.Errorf("audiodock: route input: %w", err))
			}
			return
		}
		if chunk.IsEndOfStream() {
			audioAnnounced = false
			transcriptAnnounced = false
		}
	}
}

// announceTranscript declares the user route before Agent can publish a reply.
// This preserves History order without waiting for recognition to finish.
func (r *inputRouter) announceTranscript(streamID string) bool {
	ready := make(chan struct{})
	chunk := &genx.MessageChunk{
		Role: genx.RoleUser, Name: "transcript", Part: genx.Text(""),
		Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "transcript", BeginOfStream: true},
	}
	if err := r.transcript.PushObserved(chunk, func(*genx.MessageChunk) { close(ready) }); err != nil {
		r.fail(fmt.Errorf("audiodock: announce audio transcript: %w", err))
		return false
	}
	select {
	case <-ready:
		return true
	case <-r.ctx.Done():
		return false
	}
}

func (r *inputRouter) observeAgentInput(chunk *genx.MessageChunk) {
	if chunk != nil && chunk.IsEndOfStream() {
		_ = r.sendInputEvent(false, dockStreamID(chunk))
	}
}

func (r *inputRouter) sendInputEvent(begin bool, streamID string) bool {
	r.eventsMu.Lock()
	if !r.eventsReady {
		r.pending = append(r.pending, inputEvent{begin: begin, streamID: streamID})
		r.eventsMu.Unlock()
		return true
	}
	r.eventsMu.Unlock()
	acknowledgement := make(chan struct{})
	select {
	case r.events <- inputEvent{begin: begin, streamID: streamID, acknowledgement: acknowledgement}:
	case <-r.ctx.Done():
		return false
	}
	select {
	case <-acknowledgement:
		return true
	case <-r.ctx.Done():
		return false
	}
}

func (r *inputRouter) forwardASR() {
	defer r.producers.Done()
	defer closePipelineStream(r.asrOutput, nil)
	defer r.transcript.Close()
	defer r.inputTexts.close(io.ErrUnexpectedEOF)
	for {
		chunk, err := r.asrOutput.Next()
		if err != nil {
			if streamDone(err) {
				return
			}
			r.fail(fmt.Errorf("audiodock: read ASR output: %w", err))
			return
		}
		if chunk == nil {
			continue
		}
		if r.agentAudio {
			r.inputTexts.append(chunk)
		}
		if r.agentAudio && chunk.IsBeginOfStream() && (chunk.Ctrl == nil || chunk.Ctrl.Label != genx.HistoryUserAudioLabel) {
			chunk = chunk.Clone()
			chunk.Ctrl.BeginOfStream = false
		}
		// Continuous audio can produce another transcript route without a new
		// caller audio BOS. Apply the same interruption barrier before exposing
		// that utterance or letting its Agent response begin.
		if !r.agentAudio && chunk.IsBeginOfStream() && (chunk.Ctrl == nil || strings.TrimSpace(chunk.Ctrl.Label) != genx.HistoryUserAudioLabel) {
			if !r.sendInputEvent(true, dockStreamID(chunk)) {
				return
			}
		}
		historyAudio := chunk.Ctrl != nil && strings.TrimSpace(chunk.Ctrl.Label) == genx.HistoryUserAudioLabel
		var published chan struct{}
		var observe func(*genx.MessageChunk)
		if !r.agentAudio && !historyAudio {
			published = make(chan struct{})
			observe = func(*genx.MessageChunk) { close(published) }
		}
		if err := r.transcript.PushObserved(chunk.Clone(), observe); err != nil {
			if r.ctx.Err() == nil && !errors.Is(err, io.ErrClosedPipe) {
				r.fail(fmt.Errorf("audiodock: expose ASR output: %w", err))
			}
			return
		}
		if r.agentAudio {
			continue
		}
		if historyAudio {
			// The outer recorder consumes this sideband from transcript output.
			// Sending it through Agent lets non-text bypass return a second copy.
			continue
		}
		// Text and EOS must reach combined output before Agent can reply. A bare
		// control BOS alone does not establish the user's History entry order.
		select {
		case <-published:
		case <-r.ctx.Done():
			return
		}
		if chunk.Ctrl != nil && chunk.Ctrl.TextInterim {
			if _, ok := chunk.Part.(genx.Text); ok {
				// Keep route identity and interruption boundaries even when the
				// only text received so far is a replacement hypothesis.
				chunk = chunk.Clone()
				chunk.Part = genx.Text("")
			}
		}
		if err := r.agentInput.Push(chunk); err != nil {
			if r.ctx.Err() == nil && !errors.Is(err, io.ErrClosedPipe) {
				r.fail(fmt.Errorf("audiodock: forward ASR output: %w", err))
			}
			return
		}
	}
}

func (r *inputRouter) fail(err error) {
	r.failOnce.Do(func() {
		r.inputTexts.close(err)
		_ = r.agentInput.CloseWithError(err)
		_ = r.asrInput.CloseWithError(err)
		_ = r.transcript.CloseWithError(err)
		closePipelineStream(r.asrOutput, err)
		closePipelineStream(r.input, err)
	})
}

func (r *inputRouter) CloseWithError(err error) {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		if r.agentInput == nil {
			closePipelineStream(r.input, err)
			return
		}
		if err == nil {
			err = context.Canceled
		}
		r.fail(err)
	})
}

func closePipelineStream(stream genx.Stream, err error) {
	if stream == nil {
		return
	}
	if err != nil {
		_ = stream.CloseWithError(err)
		return
	}
	_ = stream.Close()
}

func streamDone(err error) bool {
	return genx.IsStreamDone(err)
}

func cloneCtrl(ctrl *genx.StreamCtrl) *genx.StreamCtrl {
	if ctrl == nil {
		return nil
	}
	copyCtrl := *ctrl
	return &copyCtrl
}

func dockStreamID(chunk *genx.MessageChunk) string {
	if chunk == nil || chunk.Ctrl == nil {
		return ""
	}
	return strings.TrimSpace(chunk.Ctrl.StreamID)
}
