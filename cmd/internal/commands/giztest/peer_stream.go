package giztestcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/audio/codec/ogg"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/codec/opus"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/codecconv"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/pcm"
	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	rpcpb "github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcproto"
	"github.com/GizClaw/gizclaw-go/pkgs/giztest"
	"github.com/GizClaw/gizclaw-go/sdk/go/gizcli"
)

const (
	realtimeTailSilence     = 4 * time.Second
	emptyInputQuietWindow   = 250 * time.Millisecond
	pushToTalkHoldThreshold = 500 * time.Millisecond
	replyObservationWindow  = 250 * time.Millisecond
)

// peerStream is the PeerStream surface invokePeerStream drives.
// *gizcli.PeerStream satisfies it; tests substitute an in-memory fake.
type peerStream interface {
	Push(ctx context.Context, chunk *genx.MessageChunk) error
	Next() (*genx.MessageChunk, error)
	Close() error
}

type peerStreamAudioDiagnostics interface {
	IgnoredPostEOSAudioPackets() uint64
}

// peerStreamOpener dials one logical PeerStream for a peer_stream step.
type peerStreamOpener func() (peerStream, error)

type peerStreamResponseProgress struct {
	textStarted, audioStarted   bool
	textObserved, audioObserved bool
	textEOS, audioEOS           bool
	textEOSMS, audioEOSMS       int64
	interrupted                 bool
}

// peerStreamOutputRecord is one received text or audio chunk, kept so the
// step result can be rebuilt without the responses a turn abandoned.
type peerStreamOutputRecord struct {
	label      string
	streamID   string
	chunk      *genx.MessageChunk
	receivedAt time.Time
	elapsed    time.Duration
	audio      peerAudioClass
}

// peerStreamOutput is the text and audio a step reports.
type peerStreamOutput struct {
	texts            []string
	audioBytes       int
	assistantPackets [][]byte
	pacing           peerAudioPacing
	lead             peerAudioLead
	concealment      peerAudioConcealment
	firstTextMS      int64
	firstAudioMS     int64
}

// rebuildPeerStreamOutput replays the received text and audio chunks, leaving
// out the responses in skip, with the same accounting the receive loop uses.
func rebuildPeerStreamOutput(records []peerStreamOutputRecord, skip map[string]bool, capture bool) (peerStreamOutput, error) {
	var out peerStreamOutput
	firstText, firstAudio := false, false
	for _, record := range records {
		if record.label == "assistant" && skip[record.streamID] {
			continue
		}
		switch part := record.chunk.Part.(type) {
		case genx.Text:
			if !firstText && record.label == "assistant" && strings.TrimSpace(string(part)) != "" {
				firstText = true
				out.firstTextMS = record.elapsed.Milliseconds()
			}
			out.texts = append(out.texts, string(part))
		case *genx.Blob:
			if record.label == "assistant" && len(part.Data) > 0 {
				out.concealment.observe(record.audio)
				packets, err := peerOriginalOpusPackets(part)
				if err != nil {
					return peerStreamOutput{}, fmt.Errorf("decode assistant audio: %w", err)
				}
				if err := out.pacing.observeBlob(record.receivedAt, part, packets); err != nil {
					return peerStreamOutput{}, fmt.Errorf("observe assistant audio: %w", err)
				}
				if capture {
					out.assistantPackets = append(out.assistantPackets, packets...)
				}
				if !firstAudio && out.lead.observe(record.chunk, record.audio) {
					firstAudio = true
					out.firstAudioMS = record.elapsed.Milliseconds()
				}
			}
			out.audioBytes += peerOriginalAudioBytes(part)
		}
	}
	return out, nil
}

// peerStreamTranscriptAndReply joins the definite user transcript text and
// the kept assistant reply text, so documents can assert and capture each one
// separately from the combined text array.
func peerStreamTranscriptAndReply(records []peerStreamOutputRecord, skip map[string]bool) (string, string) {
	var transcript, reply strings.Builder
	for _, record := range records {
		text, ok := record.chunk.Part.(genx.Text)
		if !ok {
			continue
		}
		switch record.label {
		case "transcript":
			if record.chunk.Ctrl == nil || !record.chunk.Ctrl.TextInterim {
				transcript.WriteString(string(text))
			}
		case "assistant":
			if !skip[record.streamID] {
				reply.WriteString(string(text))
			}
		}
	}
	return transcript.String(), reply.String()
}

type peerStreamSession struct {
	client   string
	stream   peerStream
	streamID string
	next     <-chan nextPeerStreamResult
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.RWMutex
	arrivals *peerStreamFirstResponseArrivals
	history  *peerStreamResponseHistory
}

func newPeerStreamSession(client string, stream peerStream) *peerStreamSession {
	ctx, cancel := context.WithCancel(context.Background())
	return &peerStreamSession{client: client, stream: stream, ctx: ctx, cancel: cancel, history: &peerStreamResponseHistory{}}
}

func (s *peerStreamSession) startReader() {
	if s.next == nil {
		s.next = readPeerStreamObserved(s.ctx, s.stream, s.observeArrival, s.history.observe)
	}
}

func (s *peerStreamSession) observeArrival(chunk *genx.MessageChunk, receivedAt time.Time, audio peerAudioClass) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.arrivals != nil {
		s.arrivals.observe(chunk, receivedAt, audio)
	} else {
		s.history.observe(chunk, receivedAt)
	}
}

func (s *peerStreamSession) setArrivals(arrivals *peerStreamFirstResponseArrivals) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if arrivals != nil {
		arrivals.history = s.history
		if arrivals.filter != nil {
			arrivals.filter.history = s.history
		}
		arrivals.filter.begin(s.history.snapshot())
	}
	s.arrivals = arrivals
}

func (s *peerStreamSession) Close() error {
	s.cancel()
	return s.stream.Close()
}

type peerStreamSessions struct {
	items     map[string]*peerStreamSession
	historyMu sync.Mutex
	histories map[string]*peerStreamResponseHistory
}

func newPeerStreamSessions() *peerStreamSessions {
	return &peerStreamSessions{items: make(map[string]*peerStreamSession)}
}

func (s *peerStreamSessions) historyFor(client string) *peerStreamResponseHistory {
	if s == nil {
		return &peerStreamResponseHistory{}
	}
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	if s.histories == nil {
		s.histories = make(map[string]*peerStreamResponseHistory)
	}
	if s.histories[client] == nil {
		s.histories[client] = &peerStreamResponseHistory{}
	}
	return s.histories[client]
}

func (s *peerStreamSessions) add(name string, session *peerStreamSession) error {
	if _, exists := s.items[name]; exists {
		return fmt.Errorf("peer_stream session %q is already open", name)
	}
	s.items[name] = session
	return nil
}

func (s *peerStreamSessions) take(name, client string) (*peerStreamSession, error) {
	session, exists := s.items[name]
	if !exists {
		return nil, fmt.Errorf("peer_stream session %q is not open", name)
	}
	if session.client != client {
		return nil, fmt.Errorf("peer_stream session %q belongs to client %q, not %q", name, session.client, client)
	}
	delete(s.items, name)
	return session, nil
}

func (s *peerStreamSessions) Close() error {
	var errs []error
	for name, session := range s.items {
		if err := session.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close peer_stream session %q: %w", name, err))
		}
		delete(s.items, name)
	}
	return errors.Join(errs...)
}

// audioObserver synchronously receives borrowed, read-only PCM or legacy Opus.
// Observers copy any bytes they retain after returning. Provenance distinguishes
// real originals from concealed PCM; the observer performs no RTP recovery.
// end marks the logical utterance boundary.
type audioObserver func(client, role string, blob *genx.Blob, end bool) error

type peerAudioPacing struct {
	firstAt          time.Time
	lastAt           time.Time
	gaps             []time.Duration
	arrivals         []time.Duration
	packetDurations  []time.Duration
	playoutFirstAt   time.Time
	playoutArrivals  []time.Duration
	playoutDurations []time.Duration
}

// observe keeps legacy encoded audio on both the original-packet clock and
// the delivered playout clock. Converted PCM is observed separately below.
func (p *peerAudioPacing) observe(receivedAt time.Time, packets [][]byte) {
	p.observeOriginals(receivedAt, packets)
	for _, packet := range packets {
		if len(packet) > 0 {
			duration := time.Duration(codecconv.OpusPacketRTPTicks(packet)) * time.Second / 48000
			p.observePlayout(receivedAt, duration)
		}
	}
}

func (p *peerAudioPacing) observeBlob(receivedAt time.Time, blob *genx.Blob, packets [][]byte) error {
	if isPCM, err := peerPCM16Format(blob); isPCM {
		if err != nil {
			return err
		}
		p.observeOriginals(receivedAt, packets)
		p.observePlayout(receivedAt, pcm.L16Mono16K.Duration(int64(len(blob.Data))))
		return nil
	}
	p.observe(receivedAt, packets)
	return nil
}

func (p *peerAudioPacing) observePlayout(receivedAt time.Time, duration time.Duration) {
	if duration <= 0 {
		return
	}
	if p.playoutFirstAt.IsZero() {
		p.playoutFirstAt = receivedAt
	}
	p.playoutArrivals = append(p.playoutArrivals, receivedAt.Sub(p.playoutFirstAt))
	p.playoutDurations = append(p.playoutDurations, duration)
}

func (p *peerAudioPacing) observeOriginals(receivedAt time.Time, packets [][]byte) {
	for _, packet := range packets {
		if len(packet) == 0 {
			continue
		}
		if p.firstAt.IsZero() {
			p.firstAt = receivedAt
		} else {
			p.gaps = append(p.gaps, receivedAt.Sub(p.lastAt))
		}
		p.lastAt = receivedAt
		p.arrivals = append(p.arrivals, receivedAt.Sub(p.firstAt))
		ticks := codecconv.OpusPacketRTPTicks(packet)
		p.packetDurations = append(p.packetDurations, time.Duration(ticks)*time.Second/48000)
	}
}

func (p *peerAudioPacing) summary() map[string]any {
	if len(p.packetDurations) == 0 && len(p.playoutDurations) == 0 {
		return nil
	}
	audioDuration := time.Duration(0)
	for _, duration := range p.packetDurations {
		audioDuration += duration
	}
	playoutDuration := time.Duration(0)
	for _, duration := range p.playoutDurations {
		playoutDuration += duration
	}
	result := map[string]any{
		"packets":    len(p.packetDurations),
		"audio_ms":   audioDuration.Milliseconds(),
		"playout_ms": playoutDuration.Milliseconds(),
	}
	if len(p.playoutDurations) > 1 {
		maps.Copy(result, p.playback())
	}
	if len(p.gaps) == 0 {
		return result
	}
	targetSpan := audioDuration - p.packetDurations[len(p.packetDurations)-1]
	receiveSpan := p.lastAt.Sub(p.firstAt)
	maximumGap := time.Duration(0)
	maximumGapAfterPacket := 0
	for index, gap := range p.gaps {
		if index == 0 || gap > maximumGap {
			maximumGap = gap
			maximumGapAfterPacket = index + 1
		}
	}
	sortedGaps := slices.Clone(p.gaps)
	slices.Sort(sortedGaps)
	p95Gap := sortedGaps[(len(sortedGaps)*95+99)/100-1]
	drift := receiveSpan - targetSpan
	absDrift := max(drift, -drift)
	intervals := float64(len(p.gaps))
	result["target_span_ms"] = targetSpan.Milliseconds()
	result["receive_span_ms"] = receiveSpan.Milliseconds()
	result["mean_packet_ms"] = float64(targetSpan) / intervals / float64(time.Millisecond)
	result["mean_interval_ms"] = float64(receiveSpan) / intervals / float64(time.Millisecond)
	result["p95_interval_ms"] = float64(p95Gap) / float64(time.Millisecond)
	result["max_interval_ms"] = float64(maximumGap) / float64(time.Millisecond)
	result["max_interval_after_packet"] = maximumGapAfterPacket
	result["max_interval_start_ms"] = float64(p.arrivals[maximumGapAfterPacket-1]) / float64(time.Millisecond)
	result["max_interval_started_at"] = p.firstAt.Add(p.arrivals[maximumGapAfterPacket-1]).UTC().Format(time.RFC3339Nano)
	result["drift_ms"] = float64(drift) / float64(time.Millisecond)
	result["absolute_drift_ms"] = float64(absDrift) / float64(time.Millisecond)
	result["buffer_surplus_ms"] = float64(-drift) / float64(time.Millisecond)
	return result
}

// peerAudioPrebuffer is the downlink audio a client holds before it starts
// playing. Playback then runs on its own clock, so this is exactly the budget
// every later gap has to fit inside.
const peerAudioPrebuffer = 500 * time.Millisecond

// playback replays the arrival trace through a client that prebuffers before it
// starts playing and then consumes audio at its own clock. The buffer it has
// built up must outlast every downlink gap; a gap longer than the audio already
// held is silence the listener hears, so the deficit is reported rather than
// hidden behind an interval percentile that a single stall cannot move.
func (p *peerAudioPacing) playback() map[string]any {
	result := map[string]any{"prebuffer_ms": float64(peerAudioPrebuffer) / float64(time.Millisecond)}
	buffered := time.Duration(0)
	started := -1
	for index, duration := range p.playoutDurations {
		buffered += duration
		if buffered >= peerAudioPrebuffer {
			started = index
			break
		}
	}
	if started < 0 {
		// The whole reply is shorter than the prebuffer, so the client only
		// starts once every packet is in hand and cannot underrun.
		return result
	}
	startAt := p.playoutArrivals[started]
	stalled := time.Duration(0)
	underruns := 0
	longestUnderrun := time.Duration(0)
	minimumBuffer := buffered
	for index := started + 1; index < len(p.playoutArrivals); index++ {
		level := buffered - (p.playoutArrivals[index] - startAt - stalled)
		minimumBuffer = min(minimumBuffer, level)
		if level < 0 {
			underruns++
			longestUnderrun = max(longestUnderrun, -level)
			stalled += -level
		}
		buffered += p.playoutDurations[index]
	}
	result["underruns"] = underruns
	result["underrun_ms"] = float64(stalled) / float64(time.Millisecond)
	result["max_underrun_ms"] = float64(longestUnderrun) / float64(time.Millisecond)
	result["minimum_buffer_ms"] = float64(minimumBuffer) / float64(time.Millisecond)
	return result
}

func observeAudioPackets(observer audioObserver, client, role string, packets [][]byte) error {
	if observer == nil {
		return nil
	}
	for _, packet := range packets {
		if err := observer(client, role, &genx.Blob{MIMEType: "audio/opus", Data: packet}, false); err != nil {
			return err
		}
	}
	return observer(client, role, nil, true)
}

func peerOriginalOpusPackets(blob *genx.Blob) ([][]byte, error) {
	original := peerOriginalAudio(blob)
	if original == nil || len(original.Data) == 0 || !relayOpusMIME(original.MIMEType) {
		return nil, nil
	}
	return decodeOpusPackets(original.Data)
}

func observePeerAudioBlob(observer audioObserver, client, role string, blob *genx.Blob, packets [][]byte) error {
	if observer == nil {
		return nil
	}
	if isPCM, err := peerPCM16Format(blob); isPCM {
		if err != nil {
			return err
		}
		return observer(client, role, blob, false)
	}
	for _, data := range packets {
		if err := observer(client, role, &genx.Blob{MIMEType: "audio/opus", Data: data}, false); err != nil {
			return err
		}
	}
	return nil
}

func openClientPeerStream(client *gizcli.Client) peerStreamOpener {
	return func() (peerStream, error) { return client.OpenPeerStream(64) }
}

func invokePeerStream(ctx context.Context, client *gizcli.Client, open peerStreamOpener, step giztest.Step, input any, audioCaptureMaxBytes int, observers ...audioObserver) (operationResult, error) {
	return invokePeerStreamWithHistory(ctx, client, open, step, input, audioCaptureMaxBytes, nil, observers...)
}

func invokePeerStreamWithHistory(ctx context.Context, client *gizcli.Client, open peerStreamOpener, step giztest.Step, input any, audioCaptureMaxBytes int, history *peerStreamResponseHistory, observers ...audioObserver) (operationResult, error) {
	stream, err := open()
	if err != nil {
		return operationResult{}, err
	}
	defer func() { _ = stream.Close() }()
	if step.PeerStream != nil && step.PeerStream.Mode == "listen" {
		return listenPeerStream(ctx, stream, step, audioCaptureMaxBytes, observers...)
	}
	return invokePeerStreamOnStreamWithHistory(ctx, client, open, stream, nil, "", step, input, audioCaptureMaxBytes, nil, history, observers...)
}

// maxListenTextFragments bounds the text fragments a listen step retains.
const maxListenTextFragments = 1024

// listenPeerStream drives the receive-only listen mode: it pushes nothing and
// records every chunk the PeerStream delivers for the declared duration. Any
// Opus blob counts as received audio regardless of its label, because SFU
// downlink labels identify the remote participant rather than the assistant.
// Receiving no audio is a valid outcome that the document asserts on.
func listenPeerStream(ctx context.Context, stream peerStream, step giztest.Step, audioCaptureMaxBytes int, observers ...audioObserver) (operationResult, error) {
	op := step.PeerStream
	duration, err := time.ParseDuration(op.Duration)
	if err != nil || duration <= 0 || duration > giztest.MaxListenDuration {
		return operationResult{}, fmt.Errorf("invalid listen duration %q", op.Duration)
	}
	var observeAudio audioObserver
	if len(observers) > 0 {
		observeAudio = observers[0]
	}
	started := time.Now()
	if timed, ok := stream.(*packetTimedPeerStream); ok {
		timed.listenStart, timed.listenEnd = started, started.Add(duration)
	}
	window := time.NewTimer(duration)
	defer window.Stop()
	next := readPeerStream(ctx, stream, nil)
	var texts []string
	var captured [][]byte
	var pacing peerAudioPacing
	audioBytes, packets, events, droppedText := 0, 0, 0, 0
	streams := make(map[string]struct{})
	var terminalEvents []map[string]any
	acceptedTerminalErrors := 0
	var firstTextMS, firstTranscriptMS, firstAudioMS, lastEventMS int64
	firstTextObserved, firstTranscriptObserved := false, false
	var lead peerAudioLead
	var concealment peerAudioConcealment
	observationOpen := false
	defer func() {
		if observeAudio != nil && observationOpen {
			_ = observeAudio(step.Client, "assistant", nil, true)
		}
	}()
	evidence := func() map[string]any {
		result := mapsWith(map[string]any{
			"mode": "listen", "duration_ms": duration.Milliseconds(), "events": events, "audio_bytes": audioBytes,
			"packets": packets, "streams": len(streams), "first_text_ms": firstTextMS,
			"first_transcript_ms": firstTranscriptMS, "first_audio_ms": firstAudioMS, "last_event_ms": lastEventMS,
		}, lead.fields())
		maps.Copy(result, concealment.fields())
		if len(terminalEvents) != 0 {
			result["terminal_errors"] = len(terminalEvents)
			result["accepted_terminal_errors"] = acceptedTerminalErrors
			result["terminal_error_events"] = terminalEvents
		}
		return result
	}
	counters := func() string {
		return fmt.Sprintf("events=%d audio_bytes=%d packets=%d streams=%d", events, audioBytes, packets, len(streams))
	}
	finish := func() (operationResult, error) {
		if observeAudio != nil && observationOpen {
			observationOpen = false
			if err := observeAudio(step.Client, "assistant", nil, true); err != nil {
				return operationResult{}, fmt.Errorf("play received audio: %w", err)
			}
		}
		object := mapsWith(map[string]any{
			"text": texts, "audio_bytes": audioBytes, "packets": packets, "events": events, "streams": len(streams),
			"first_text_ms": firstTextMS, "first_transcript_ms": firstTranscriptMS,
			"first_audio_ms": firstAudioMS, "last_event_ms": lastEventMS, "duration_ms": duration.Milliseconds(),
			"listened_ms": time.Since(started).Milliseconds(), "dropped_text": droppedText,
		}, lead.fields())
		maps.Copy(object, concealment.fields())
		if len(terminalEvents) != 0 {
			object["terminal_errors"] = len(terminalEvents)
			object["accepted_terminal_errors"] = acceptedTerminalErrors
			object["terminal_error_events"] = terminalEvents
		}
		result := evidence()
		if summary := pacing.summary(); summary != nil {
			object["audio_pacing"] = summary
			result["audio_pacing"] = summary
		}
		if len(captured) > 0 {
			var audio bytes.Buffer
			if err := codecconv.OpusPacketsToOgg(&audio, int(opus.SampleRate16K), 1, captured); err != nil {
				return operationResult{}, fmt.Errorf("encode received audio evidence: %w", err)
			}
			// The streaming guard above bounds the raw Opus payloads, which
			// keeps memory bounded, but the stored value is the Ogg stream and
			// its container adds pages and two header packets. Enforce the
			// bound on what is actually stored, so a capture that overruns
			// fails here with the capture message instead of later inside
			// variable storage.
			if audioCaptureMaxBytes > 0 && audio.Len() > audioCaptureMaxBytes {
				return operationResult{evidence: evidence()}, fmt.Errorf(
					"captured audio encodes to %d bytes, over output variable max_bytes %d",
					audio.Len(), audioCaptureMaxBytes,
				)
			}
			object["audio"] = append([]byte(nil), audio.Bytes()...)
		}
		return operationResult{assertion: object, saved: object, evidence: result}, nil
	}
	for {
		select {
		case <-window.C:
			return finish()
		case <-ctx.Done():
			cause := context.Cause(ctx)
			deadline := "cancelled"
			if errors.Is(cause, context.DeadlineExceeded) {
				deadline = "timeout"
			}
			failed := evidence()
			failed["deadline"] = deadline
			return operationResult{evidence: failed}, fmt.Errorf("%w (deadline=%s %s)", cause, deadline, counters())
		case result := <-next:
			if result.err != nil {
				if result.err == io.EOF {
					return operationResult{evidence: evidence()}, fmt.Errorf("peer_stream closed before the listen duration elapsed (%s)", counters())
				}
				return operationResult{evidence: evidence()}, result.err
			}
			if result.chunk == nil {
				return operationResult{evidence: evidence()}, fmt.Errorf("peer_stream returned an empty chunk")
			}
			events++
			elapsed := result.receivedAt.Sub(started)
			lastEventMS = elapsed.Milliseconds()
			label := ""
			if result.chunk.Ctrl != nil {
				label = strings.TrimSpace(result.chunk.Ctrl.Label)
				if id := strings.TrimSpace(result.chunk.Ctrl.StreamID); id != "" {
					streams[id] = struct{}{}
				}
				if terminalError := peerStreamTerminalError(result.chunk); terminalError != "" {
					ctrl := result.chunk.Ctrl
					accepted := acceptedTerminalErrors == 0 && matchesAllowedTerminalError(op.AllowedTerminalError, result.chunk)
					terminalEvents = append(terminalEvents, map[string]any{
						"code": ctrl.ErrorCode, "stream_id": ctrl.StreamID, "label": ctrl.Label,
						"retryable": ctrl.ErrorRetryable, "elapsed_ms": elapsed.Milliseconds(), "accepted": accepted,
					})
					if !accepted {
						return operationResult{evidence: evidence()}, fmt.Errorf("peer_stream terminal error: %s", terminalError)
					}
					acceptedTerminalErrors++
					// Even an accepted EOS can carry a payload. Account for it
					// below so an expected error cannot conceal forbidden audio.
				}
			}
			switch part := result.chunk.Part.(type) {
			case genx.Text:
				if strings.TrimSpace(string(part)) == "" {
					continue
				}
				// Downlink labels name the remote participant, so only an
				// explicit transcript label separates the peer's own ASR text
				// from the assistant reply this step is listening for. Timing is
				// recorded before the retention bound, so a flood of fragments
				// cannot hide when the first one arrived.
				if label == "transcript" {
					if !firstTranscriptObserved {
						firstTranscriptObserved = true
						firstTranscriptMS = max(int64(1), elapsed.Milliseconds())
					}
				} else if !firstTextObserved {
					firstTextObserved = true
					firstTextMS = max(int64(1), elapsed.Milliseconds())
				}
				if len(texts) >= maxListenTextFragments {
					droppedText++
					continue
				}
				texts = append(texts, string(part))
			case *genx.Blob:
				isPCM, pcmErr := peerPCM16Format(part)
				if len(part.Data) == 0 || (!relayOpusMIME(part.MIMEType) && !isPCM) {
					continue
				}
				if pcmErr != nil {
					return operationResult{evidence: evidence()}, pcmErr
				}
				opusPackets, err := peerOriginalOpusPackets(part)
				if err != nil {
					return operationResult{evidence: evidence()}, fmt.Errorf("decode received audio: %w", err)
				}
				if err := pacing.observeBlob(result.receivedAt, part, opusPackets); err != nil {
					return operationResult{evidence: evidence()}, fmt.Errorf("observe received audio: %w", err)
				}
				packets += len(opusPackets)
				concealment.observe(result.audio)
				if lead.observe(result.chunk, result.audio) {
					firstAudioMS = max(int64(1), elapsed.Milliseconds())
				}
				if observeAudio != nil {
					if err := observePeerAudioBlob(observeAudio, step.Client, "assistant", part, opusPackets); err != nil {
						return operationResult{evidence: evidence()}, fmt.Errorf("play received audio: %w", err)
					}
					observationOpen = true
				}
				originalBytes := peerOriginalAudioBytes(part)
				if audioCaptureMaxBytes > 0 {
					if audioBytes > audioCaptureMaxBytes-originalBytes {
						return operationResult{evidence: evidence()}, fmt.Errorf("captured audio exceeds output variable max_bytes %d", audioCaptureMaxBytes)
					}
					captured = append(captured, opusPackets...)
				}
				audioBytes += originalBytes
			}
		}
	}
}

func matchesAllowedTerminalError(expected *giztest.PeerStreamTerminalErrorExpectation, chunk *genx.MessageChunk) bool {
	if expected == nil || chunk == nil || chunk.Ctrl == nil || !chunk.IsEndOfStream() {
		return false
	}
	ctrl := chunk.Ctrl
	return ctrl.ErrorCode == expected.Code && ctrl.Error == expected.Message &&
		ctrl.StreamID == expected.StreamID && ctrl.Label == expected.Label &&
		ctrl.ErrorRetryable == expected.Retryable
}

// opusPacketsDuration sums the RTP clock of every packet.
func opusPacketsDuration(packets [][]byte) time.Duration {
	total := time.Duration(0)
	for _, packet := range packets {
		total += time.Duration(codecconv.OpusPacketRTPTicks(packet)) * time.Second / 48000
	}
	return total
}

func invokePeerStreamWithSessions(ctx context.Context, client *gizcli.Client, open peerStreamOpener, sessions *peerStreamSessions, step giztest.Step, input any, audioCaptureMaxBytes int, observers ...audioObserver) (operationResult, error) {
	op := step.PeerStream
	if op == nil || (!op.KeepOpen && op.AwaitRearm == "") {
		return invokePeerStreamWithHistory(ctx, client, open, step, input, audioCaptureMaxBytes, sessions.historyFor(step.Client), observers...)
	}
	if op.KeepOpen && op.AwaitRearm == "" && sessions.items[op.Session] == nil {
		stream, err := open()
		if err != nil {
			return operationResult{}, err
		}
		session := newPeerStreamSession(step.Client, stream)
		session.history = sessions.historyFor(step.Client)
		result, invokeErr := invokePeerStreamOnStream(ctx, client, open, stream, session, "", step, input, audioCaptureMaxBytes, nil, observers...)
		if invokeErr != nil {
			_ = session.Close()
			return result, invokeErr
		}
		if err := sessions.add(op.Session, session); err != nil {
			_ = session.Close()
			return operationResult{}, err
		}
		result.evidence = mapsWith(result.evidence, map[string]any{"session_retained": true})
		return result, nil
	}
	session, err := sessions.take(op.Session, step.Client)
	if err != nil {
		return operationResult{}, err
	}
	closeSession := true
	defer func() {
		if closeSession {
			_ = session.Close()
		}
	}()
	rearmEvidence := map[string]any{"session_connection_reused": true}
	if op.AwaitRearm != "" {
		rearmEvidence, err = waitForPeerStreamRearm(ctx, op.Session, session, op.AwaitRearm)
		if err != nil {
			return operationResult{evidence: rearmEvidence}, err
		}
	}
	replacementID, err := newStreamID()
	if err != nil {
		return operationResult{evidence: rearmEvidence}, err
	}
	if replacementID == "" || replacementID == session.streamID {
		return operationResult{evidence: rearmEvidence}, fmt.Errorf("peer_stream generated an invalid replacement stream ID")
	}
	result, invokeErr := invokePeerStreamOnStream(ctx, client, open, session.stream, session, replacementID, step, input, audioCaptureMaxBytes, func() {
		rearmEvidence["replacement_bos_sent"] = true
		rearmEvidence["stream_id_changed"] = true
	}, observers...)
	if invokeErr == nil {
		if op.KeepOpen {
			if err := sessions.add(op.Session, session); err != nil {
				result.evidence = mapsWith(result.evidence, rearmEvidence)
				return result, err
			}
			closeSession = false
			rearmEvidence["session_retained"] = true
		}
	}
	result.evidence = mapsWith(result.evidence, rearmEvidence)
	return result, invokeErr
}

func invokePeerStreamOnStream(ctx context.Context, client *gizcli.Client, open peerStreamOpener, stream peerStream, session *peerStreamSession, initialStreamID string, step giztest.Step, input any, audioCaptureMaxBytes int, onBOSSent func(), observers ...audioObserver) (operationResult, error) {
	return invokePeerStreamOnStreamWithHistory(ctx, client, open, stream, session, initialStreamID, step, input, audioCaptureMaxBytes, onBOSSent, nil, observers...)
}

func invokePeerStreamOnStreamWithHistory(ctx context.Context, client *gizcli.Client, open peerStreamOpener, stream peerStream, session *peerStreamSession, initialStreamID string, step giztest.Step, input any, audioCaptureMaxBytes int, onBOSSent func(), history *peerStreamResponseHistory, observers ...audioObserver) (operationResult, error) {
	started := time.Now()
	op := step.PeerStream
	if op == nil {
		return operationResult{}, fmt.Errorf("peer_stream operation required")
	}
	if op.OverlapInput {
		return invokeOverlappingPeerInput(ctx, stream, op, input)
	}
	var historyBefore map[string]bool
	if op.WaitForHistory {
		result, err := queryWorkspaceHistory(ctx, client, step.ID+"-history-before")
		if err != nil {
			return operationResult{}, fmt.Errorf("snapshot Workspace history before input: %w", err)
		}
		historyBefore = workspaceHistoryNames(result)
	}
	diagnostics, hasAudioDiagnostics := stream.(peerStreamAudioDiagnostics)
	var ignoredPostEOSAtStart uint64
	if hasAudioDiagnostics {
		ignoredPostEOSAtStart = diagnostics.IgnoredPostEOSAudioPackets()
	}
	var observeAudio audioObserver
	if len(observers) > 0 {
		observeAudio = observers[0]
	}
	firstResponse := op.Completion == "first_response"
	inputSent := op.Completion == "input_sent"
	inputPackets := 0
	var pushedPackets atomic.Int64
	var inputDuration time.Duration
	var responseStarted time.Time
	var speechEnded <-chan time.Time
	var speechEndNotify chan time.Time
	if firstResponse && op.Mode == "realtime" {
		speechEndNotify = make(chan time.Time, 1)
		speechEnded = speechEndNotify
	}
	var next <-chan nextPeerStreamResult
	// Read ownership and latency observations share one operation recorder.
	if history == nil {
		history = &peerStreamResponseHistory{}
	}
	arrivals := &peerStreamFirstResponseArrivals{history: history}
	if (op.Mode == "push-to-talk" || op.Mode == "realtime") && !op.EmptyInput && !op.CancelInput && !inputSent {
		arrivals.filter = &peerStreamResponseFilter{history: history, allowEarly: op.Mode == "realtime"}
		arrivals.filter.begin(history.snapshot())
	}
	if session != nil {
		session.setArrivals(arrivals)
		defer session.setArrivals(nil)
		next = session.next
	}
	var idleTimeout time.Duration
	if op.IdleTimeout != "" {
		duration, parseErr := time.ParseDuration(op.IdleTimeout)
		if parseErr != nil || duration <= 0 {
			return operationResult{}, fmt.Errorf("invalid idle_timeout %q", op.IdleTimeout)
		}
		idleTimeout = duration
	} else if op.EmptyInput || op.CancelInput {
		idleTimeout = emptyInputQuietWindow
	}
	streamID := initialStreamID
	if streamID == "" {
		var err error
		streamID, err = newStreamID()
		if err != nil {
			return operationResult{}, err
		}
	}
	if session != nil {
		session.streamID = streamID
	}
	// A push-to-talk turn can be answered as soon as its EOS is submitted, so an
	// assistant response already under way before that belongs to an earlier
	// turn, such as an agent opening that this input interrupts. Such a
	// response may end with an error-free EOS, so it is recognized by receipt
	// time instead: the reader starts before the push and the responses it
	// saw first are ignored. Realtime excludes already known response IDs but
	// still accepts fresh full-duplex output before input finishes.
	skipEarlierResponses := arrivals.filter != nil
	if (inputSent || firstResponse || op.Mode == "realtime" || skipEarlierResponses) && next == nil {
		// Realtime output can arrive while input is still being paced. Start
		// reading before the first input chunk so those arrival timestamps are
		// not shifted to the end of input; a reader started afterwards drains
		// the whole transport backlog at once and collapses every elapsed time
		// to zero. first_response retains its separate response-only clock,
		// which starts once the user's speech is on the wire.
		//
		// push-to-talk reads ahead only to recognize earlier responses: it
		// closes its turn with an end-of-stream rather than tail silence, and
		// its response clock still starts once that input is complete, so the
		// receipts read ahead are never measured against that origin.
		if session == nil {
			next = readPeerStream(ctx, stream, arrivals)
		} else {
			session.startReader()
			next = session.next
		}
	}
	interrupted := false
	observedInterrupted := false
	firstAssistantStreamID := ""
	secondAssistantStreamID := ""
	var sendInterrupt func(context.Context) error
	var initialPush func(context.Context) error
	var keepInputAlive func(context.Context) error
	switch op.Mode {
	case "text":
		text, ok := input.(string)
		if !ok {
			return operationResult{}, fmt.Errorf("text peer_stream input must be string")
		}
		pushTextTurn := func(sendCtx context.Context, id string) error {
			chunks := textInputChunks(op, id, text)
			for _, chunk := range chunks {
				if err := stream.Push(sendCtx, chunk); err != nil {
					return err
				}
				if chunk.IsBeginOfStream() && onBOSSent != nil {
					onBOSSent()
					onBOSSent = nil
				}
			}
			return nil
		}
		if err := pushTextTurn(ctx, streamID); err != nil {
			return operationResult{}, err
		}
		sendInterrupt = func(sendCtx context.Context) error {
			replacementID, err := newStreamID()
			if err != nil {
				return err
			}
			return pushTextTurn(sendCtx, replacementID)
		}
	case "push-to-talk", "realtime":
		mimeType := "audio/opus"
		var packets [][]byte
		if !op.EmptyInput {
			audio, ok := input.([]byte)
			if !ok {
				return operationResult{}, fmt.Errorf("audio peer_stream input must be in-memory Opus bytes")
			}
			decoded, err := decodeOpusPackets(audio)
			if err != nil {
				return operationResult{}, err
			}
			packets = decoded
			if op.TrimTrailingSilence {
				trimmed, err := trimTrailingSilentOpusPackets(packets)
				if err != nil {
					return operationResult{}, fmt.Errorf("trim trailing silence: %w", err)
				}
				packets = trimmed
			}
		}
		var err error
		inputPackets, inputDuration = len(packets), opusPacketsDuration(packets)
		if observeAudio != nil && len(packets) > 0 {
			if err := observeAudioPackets(observeAudio, step.Client, "user", packets); err != nil {
				return operationResult{}, fmt.Errorf("play user audio: %w", err)
			}
		}
		// Realtime input carries no end-of-stream: the tail silence is what lets
		// the provider close the turn. The user stops speaking when the last
		// real packet is on the wire, so that instant, not the end of the
		// padded push, is the origin of the first_response clock.
		speechChunks := 0
		if op.Mode == "realtime" {
			if firstResponse {
				speechChunks = 1 + inputPackets // begin-of-stream chunk plus the speech packets
			}
			packets, err = appendRealtimeTailSilence(packets, realtimeTailSilence)
			if err != nil {
				return operationResult{}, fmt.Errorf("prepare realtime tail silence: %w", err)
			}
		}
		pause := time.Duration(0)
		if op.Pacing != "" {
			pause, err = time.ParseDuration(op.Pacing)
			if err != nil || pause < 0 {
				return operationResult{}, fmt.Errorf("invalid pacing %q", op.Pacing)
			}
		}
		hold := pushToTalkHoldThreshold
		if op.HoldBeforeAudio != "" {
			hold, err = time.ParseDuration(op.HoldBeforeAudio)
			if err != nil || hold < 0 {
				return operationResult{}, fmt.Errorf("invalid hold_before_audio %q", op.HoldBeforeAudio)
			}
		}
		pushTurn := func(sendCtx context.Context, id string) error {
			if op.Mode == "push-to-talk" {
				arrivals.filter.begin(arrivals.history.snapshot())
			}
			var chunks []*genx.MessageChunk
			if op.Mode == "push-to-talk" && op.CancelInput {
				chunks = canceledAudioInputChunks(id, mimeType, packets)
			} else {
				chunks = audioInputChunks(op.Mode, id, mimeType, packets)
			}
			heldAt := time.Now()
			for index, chunk := range chunks {
				if op.Mode == "push-to-talk" && index == 1 && chunk.IsBeginOfStream() {
					if err := waitPeerInput(sendCtx, time.Until(heldAt.Add(hold))); err != nil {
						return err
					}
				}
				if op.Label != "" {
					chunk.Ctrl.Label = op.Label
				}
				// Publish the cutoff before the duplex write can release a reply.
				// A failed Push still fails the operation; this is only the
				// ownership cutoff, not the response latency clock origin.
				if skipEarlierResponses && op.Mode == "push-to-talk" && chunk.IsEndOfStream() {
					arrivals.filter.commit(time.Now())
				}
				if err := stream.Push(sendCtx, chunk); err != nil {
					return err
				}
				if blob, ok := chunk.Part.(*genx.Blob); ok && len(blob.Data) > 0 {
					pushedPackets.Add(1)
				}
				if chunk.IsBeginOfStream() && onBOSSent != nil {
					onBOSSent()
					onBOSSent = nil
				}
				// Publish the original speech boundary to the output consumer;
				// tail silence must neither delay reading nor move its clock.
				if speechChunks > 0 && index+1 == speechChunks {
					speechEndedAt := time.Now()
					speechEndNotify <- speechEndedAt
				}
				if blob, ok := chunk.Part.(*genx.Blob); ok && len(blob.Data) > 0 {
					if err := waitPeerInput(sendCtx, pause); err != nil {
						return err
					}
				}
			}
			if op.Mode == "realtime" && !inputSent {
				// Keep the microphone live while a long reply drains. The
				// fixed tail establishes VAD silence; stopping upload after
				// that tail would instead idle out a streaming provider.
				silence := packets[len(packets)-1]
				label := op.Label
				if label == "" {
					label = "user"
				}
				keepInputAlive = func(liveCtx context.Context) error {
					return pushRealtimeSilence(liveCtx, stream, id, label, silence, &pushedPackets)
				}
			}
			return nil
		}
		if op.Mode == "realtime" {
			initialPush = func(sendCtx context.Context) error { return pushTurn(sendCtx, streamID) }
		} else if err := pushTurn(ctx, streamID); err != nil {
			return operationResult{}, err
		}
		sendInterrupt = func(sendCtx context.Context) error {
			replacementID, err := newStreamID()
			if err != nil {
				return err
			}
			if err := pushTurn(sendCtx, replacementID); err != nil {
				return err
			}
			return nil
		}
	default:
		return operationResult{}, fmt.Errorf("peer_stream mode %q requires an existing stream", op.Mode)
	}
	if err := arrivals.filter.err(); err != nil {
		return operationResult{}, err
	}
	var initialDone <-chan struct{}
	var initialError error
	var sendFailures <-chan error
	var stopSend func()
	defer func() {
		if stopSend != nil {
			stopSend()
		}
	}()
	startPush := func(push func(context.Context) error) {
		if stopSend != nil {
			stopSend()
		}
		sendCtx, cancelSend := context.WithCancel(ctx)
		done, sent := make(chan struct{}), make(chan struct{})
		failures := make(chan error, 1)
		initialDone, sendFailures = sent, failures
		go func() {
			defer close(done)
			initialError = push(sendCtx)
			close(sent)
			if initialError == nil && keepInputAlive != nil {
				if err := keepInputAlive(sendCtx); err != nil && sendCtx.Err() == nil {
					failures <- err
				}
			}
		}()
		stopSend = func() {
			cancelSend()
			<-done
		}
	}
	if initialPush != nil {
		startPush(initialPush)
	}
	if firstResponse && speechEnded == nil {
		responseStarted = time.Now()
		arrivals.setStarted(responseStarted)
	}
	if next == nil {
		if session == nil {
			next = readPeerStream(ctx, stream, arrivals)
		} else {
			session.startReader()
			next = session.next
		}
	}
	// The inactivity timer is armed once the turn input has been pushed and is
	// reset on every chunk the PeerStream delivers, regardless of label or part.
	var idle <-chan time.Time
	var idleTimer *time.Timer
	armIdle := func() {
		if idleTimeout <= 0 || initialDone != nil {
			return
		}
		if idleTimer == nil {
			idleTimer = time.NewTimer(idleTimeout)
		} else {
			idleTimer.Reset(idleTimeout)
		}
		idle = idleTimer.C
	}
	stopIdle := func() {
		if idleTimer != nil {
			idleTimer.Stop()
			idle = nil
		}
	}
	defer stopIdle()
	armIdle()
	var interrupt <-chan time.Time
	var interruptTimer *time.Timer
	var interruptDelay time.Duration
	if op.InterruptAfter != "" {
		duration, parseErr := time.ParseDuration(op.InterruptAfter)
		if parseErr != nil || duration <= 0 || sendInterrupt == nil {
			return operationResult{}, fmt.Errorf("invalid interrupt_after %q", op.InterruptAfter)
		}
		interruptDelay = duration
		defer func() {
			if interruptTimer != nil {
				interruptTimer.Stop()
			}
		}()
	}
	armInterrupt := func() {
		if interruptDelay > 0 && interruptTimer == nil {
			interruptTimer = time.NewTimer(interruptDelay)
			interrupt = interruptTimer.C
		}
	}
	var texts []string
	var assistantPackets [][]byte
	var audioPacing peerAudioPacing
	assistantObservationOpen := false
	defer func() {
		if observeAudio != nil && assistantObservationOpen {
			_ = observeAudio(step.Client, "assistant", nil, true)
		}
	}()
	audioBytes, events := 0, 0
	assistantTextEvents, assistantAudioEvents, assistantEOS := 0, 0, 0
	transcriptTextEvents, transcriptEOS, otherEOS := 0, 0, 0
	var terminalErrors []string
	var expectedTerminal map[string]any
	var firstTranscriptMS, firstTextMS, firstAudioMS, textEOSMS, audioEOSMS, lastEventMS int64
	var firstTextElapsed, firstAudioElapsed time.Duration
	var lead peerAudioLead
	var concealment peerAudioConcealment
	firstTranscriptObserved, firstTextObserved, firstAudioObserved := false, false, false
	textEOS, audioEOS := false, false
	responses := make(map[string]*peerStreamResponseProgress)
	// abandonedResponses holds responses that ended without the required
	// content; outputRecords lets finish report the turn without them.
	abandonedResponses := make(map[string]bool)
	var outputRecords []peerStreamOutputRecord
	counters := func() string {
		return fmt.Sprintf("events=%d assistant_text=%d assistant_audio=%d assistant_eos=%d transcript_text=%d transcript_eos=%d other_eos=%d interrupt_sent=%t interrupt_observed=%t incomplete_responses=%d", events, assistantTextEvents, assistantAudioEvents, assistantEOS, transcriptTextEvents, transcriptEOS, otherEOS, interrupted, observedInterrupted, len(abandonedResponses))
	}
	baseEvidence := func() map[string]any {
		evidence := map[string]any{"events": events, "first_transcript_ms": firstTranscriptMS, "last_event_ms": lastEventMS}
		if op.Mode == "push-to-talk" && !inputSent && !op.EmptyInput && !op.CancelInput {
			evidence["pre_release_response_count"] = arrivals.filter.preReleaseResponses()
		}
		if expectedTerminal != nil {
			evidence["terminal_error"] = expectedTerminal
		}
		if idleTimeout > 0 {
			evidence["idle_timeout_ms"] = idleTimeout.Milliseconds()
		}
		maps.Copy(evidence, concealment.fields())
		return evidence
	}
	failedEvidence := func(deadline string) map[string]any {
		evidence := baseEvidence()
		evidence["deadline"] = deadline
		evidence["first_text_ms"] = firstTextMS
		evidence["first_audio_ms"] = firstAudioMS
		return mapsWith(evidence, lead.fields())
	}
	terminalLabel := strings.TrimSpace(op.TerminalLabel)
	if terminalLabel == "" {
		terminalLabel = "assistant"
	}
	replyObservation := replyObservationWindow
	if op.ReplyObservation != "" {
		var err error
		replyObservation, err = time.ParseDuration(op.ReplyObservation)
		if err != nil || replyObservation <= 0 {
			return operationResult{}, fmt.Errorf("invalid reply_observation %q", op.ReplyObservation)
		}
	}
	// An empty push-to-talk turn has no audio channel or required response.
	// Observe a bounded quiet window after its control EOS instead.
	// A whitespace text probe explicitly disables both reply modalities and
	// observes a bounded quiet window. It must still send the original bytes.
	textInput, _ := input.(string)
	quietText := op.Mode == "text" && strings.TrimSpace(textInput) == "" && !firstResponse && op.RequireText != nil && !*op.RequireText && op.RequireAudio != nil && !*op.RequireAudio && idleTimeout > 0
	emptyTurn := op.EmptyInput
	cancelTurn := op.CancelInput
	quietTurn := emptyTurn || cancelTurn
	requireText := !quietTurn && op.ExpectedTerminalError == nil && (op.RequireText == nil || *op.RequireText)
	requireAudio := !quietTurn && op.ExpectedTerminalError == nil && (op.RequireAudio == nil || *op.RequireAudio)
	var firstTextDeadline, firstAudioDeadline <-chan time.Time
	var firstTextTimer, firstAudioTimer *time.Timer
	var firstTextTimeout, firstAudioTimeout time.Duration
	if firstResponse {
		firstTextTimeout, _ = time.ParseDuration(op.FirstTextTimeout)
		firstAudioTimeout, _ = time.ParseDuration(op.FirstAudioTimeout)
	}
	armFirstResponse := func(origin time.Time) {
		responseStarted = origin
		arrivals.setStarted(origin)
		if requireText && !firstTextObserved {
			firstTextTimer = time.NewTimer(time.Until(origin.Add(firstTextTimeout)))
			firstTextDeadline = firstTextTimer.C
		}
		if requireAudio && !firstAudioObserved {
			firstAudioTimer = time.NewTimer(time.Until(origin.Add(firstAudioTimeout)))
			firstAudioDeadline = firstAudioTimer.C
		}
	}
	defer func() {
		if firstTextTimer != nil {
			firstTextTimer.Stop()
		}
		if firstAudioTimer != nil {
			firstAudioTimer.Stop()
		}
	}()
	if firstResponse && speechEnded == nil {
		armFirstResponse(responseStarted)
	}

	var audioIntegrity peerAudioIntegrity
	finish := func() (operationResult, error) {
		if stopSend != nil {
			stopSend()
			stopSend = nil
		}
		select {
		case err := <-sendFailures:
			return operationResult{}, fmt.Errorf("continue realtime input: %w", err)
		default:
		}
		sentPackets := int(pushedPackets.Load())
		if len(terminalErrors) != 0 {
			return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream terminal error: %s", strings.Join(terminalErrors, "; "))
		}
		if op.ExpectedTerminalError != nil && expectedTerminal == nil {
			return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream ended without the expected terminal error")
		}
		if len(abandonedResponses) > 0 {
			// Report only the responses the turn kept: an abandoned partial
			// response must not satisfy assertions meant for the reply.
			kept, err := rebuildPeerStreamOutput(outputRecords, abandonedResponses, audioCaptureMaxBytes > 0)
			if err != nil {
				return operationResult{evidence: baseEvidence()}, err
			}
			texts, audioBytes, assistantPackets = kept.texts, kept.audioBytes, kept.assistantPackets
			audioPacing, lead, concealment = kept.pacing, kept.lead, kept.concealment
			firstTextMS, firstAudioMS = kept.firstTextMS, kept.firstAudioMS
		}
		if observeAudio != nil && assistantObservationOpen {
			assistantObservationOpen = false
			if err := observeAudio(step.Client, "assistant", nil, true); err != nil {
				return operationResult{}, fmt.Errorf("play assistant audio: %w", err)
			}
		}
		transcript, reply := peerStreamTranscriptAndReply(outputRecords, abandonedResponses)
		object := map[string]any{"text": texts, "transcript": transcript, "reply": reply, "audio_bytes": audioBytes, "events": events, "text_eos": textEOS, "audio_eos": audioEOS, "interrupted": interrupted, "interrupt_observed": observedInterrupted, "first_transcript_ms": firstTranscriptMS, "first_text_ms": firstTextMS, "first_audio_ms": firstAudioMS, "text_eos_ms": textEOSMS, "audio_eos_ms": audioEOSMS}
		if expectedTerminal != nil {
			object["terminal_error"] = expectedTerminal
		}
		responseCount := 0
		for id, response := range responses {
			if !abandonedResponses[id] && !response.interrupted && (response.textObserved || response.audioObserved) {
				responseCount++
			}
		}
		object["response_count"] = responseCount
		if op.Mode == "push-to-talk" && !inputSent && !op.EmptyInput && !op.CancelInput {
			object["pre_release_response_count"] = arrivals.filter.preReleaseResponses()
		}
		if op.Mode == "push-to-talk" || op.Mode == "realtime" {
			object["input_packets"] = inputPackets
			object["input_ms"] = inputDuration.Milliseconds()
			object["pushed_packets"] = sentPackets
		}
		integritySummary := audioIntegrity.summary()
		if hasAudioDiagnostics {
			ignored := audioIntegrity.ignoredPostEOSPackets + diagnostics.IgnoredPostEOSAudioPackets() - ignoredPostEOSAtStart
			integritySummary["ignored_post_eos_packets"] = json.Number(strconv.FormatUint(ignored, 10))
		}
		object["audio_integrity"] = integritySummary
		maps.Copy(object, lead.fields())
		maps.Copy(object, concealment.fields())
		if inputSent {
			object["input_sent"] = true
			object["input_packets"] = inputPackets
			object["input_ms"] = inputDuration.Milliseconds()
			object["pushed_packets"] = sentPackets
			object["input_sent_ms"] = time.Since(started).Milliseconds()
		}
		pacingSummary := audioPacing.summary()
		if pacingSummary != nil {
			object["audio_pacing"] = pacingSummary
		}
		if len(assistantPackets) > 0 {
			var audio bytes.Buffer
			if err := codecconv.OpusPacketsToOgg(&audio, int(opus.SampleRate16K), 1, assistantPackets); err != nil {
				return operationResult{}, fmt.Errorf("encode assistant audio evidence: %w", err)
			}
			object["audio"] = append([]byte(nil), audio.Bytes()...)
		}
		stopIdle()
		if op.WaitForHistory {
			historyName, err := waitForWorkspaceHistory(ctx, client, step.ID, historyBefore, peerStreamHistoryRequiresAgent(terminalLabel, responseCount))
			if err != nil {
				return operationResult{}, err
			}
			object["history_name"] = historyName
		}
		evidence := baseEvidence()
		if op.WaitForHistory {
			evidence["history_name"] = object["history_name"]
			evidence["history_baseline_count"] = len(historyBefore)
		}
		evidence["response_count"] = responseCount
		if op.Mode == "push-to-talk" || op.Mode == "realtime" {
			evidence["input_packets"] = inputPackets
			evidence["input_ms"] = inputDuration.Milliseconds()
			evidence["pushed_packets"] = sentPackets
		}
		integrityEvidence := maps.Clone(integritySummary)
		delete(integrityEvidence, "sha256")
		evidence["audio_integrity"] = integrityEvidence
		evidence["audio_bytes"] = audioBytes
		evidence["first_text_ms"] = firstTextMS
		evidence["first_audio_ms"] = firstAudioMS
		maps.Copy(evidence, lead.fields())
		evidence["text_eos_ms"] = textEOSMS
		evidence["audio_eos_ms"] = audioEOSMS
		if pacingSummary != nil {
			evidence["audio_pacing"] = pacingSummary
		}
		if inputSent {
			evidence["input_sent"] = true
			evidence["input_packets"] = inputPackets
			evidence["input_ms"] = inputDuration.Milliseconds()
			evidence["pushed_packets"] = sentPackets
		}
		return operationResult{assertion: object, saved: object, evidence: evidence}, nil
	}
	if inputSent {
		// The turn is complete once its input is on the wire. Output that has
		// already arrived on a step-owned stream is recorded without waiting;
		// a retained session keeps its queue for the step that consumes it.
		var retained []nextPeerStreamResult
		if session != nil {
			defer func() { session.prependOutput(retained) }()
		}
		for {
			var result nextPeerStreamResult
			if initialDone != nil {
				select {
				case <-ctx.Done():
					return operationResult{}, context.Cause(ctx)
				case <-initialDone:
					initialDone = nil
					if initialError != nil {
						return operationResult{}, initialError
					}
					continue
				case result = <-next:
				}
			} else {
				if session != nil {
					return finish()
				}
				select {
				case result = <-next:
				default:
					return finish()
				}
			}
			if session != nil {
				retained = append(retained, result)
			}
			if result.err != nil || result.chunk == nil {
				if initialDone == nil {
					return finish()
				}
				next = nil
				continue
			}
			if session != nil {
				continue
			}

			events++
			lastEventMS = time.Since(started).Milliseconds()
			switch part := result.chunk.Part.(type) {
			case genx.Text:
				texts = append(texts, string(part))
				if !firstTextObserved && strings.TrimSpace(string(part)) != "" {
					firstTextObserved = true
					firstTextMS = lastEventMS
				}
			case *genx.Blob:
				concealment.observe(result.audio)
				if lead.observe(result.chunk, result.audio) {
					firstAudioObserved = true
					firstAudioMS = lastEventMS
				}
				audioBytes += peerOriginalAudioBytes(part)
			}
		}
	}
	responseComplete, interruptPending, replyClosed := false, false, false
	observeReply := !firstResponse && !quietTurn && !quietText && terminalLabel == "assistant"
	var replyTimer *time.Timer
	var replyDeadline <-chan time.Time
	var retainedAfterReply []nextPeerStreamResult
	defer func() {
		if replyTimer != nil {
			replyTimer.Stop()
		}
		if session != nil {
			session.prependOutput(retainedAfterReply)
		}
	}()
	hasOpenReply := func() bool {
		for _, response := range responses {
			if (response.textStarted && !response.textEOS) || (response.audioStarted && !response.audioEOS) {
				return true
			}
		}
		return false
	}
	observeCompletedReply := func() {
		if hasOpenReply() {
			armIdle()
			return
		}
		if replyTimer == nil {
			stopIdle()
			replyTimer = time.NewTimer(replyObservation)
			replyDeadline = replyTimer.C
		}
	}
	for {
		select {
		case err := <-sendFailures:
			return operationResult{}, fmt.Errorf("continue realtime input: %w", err)
		case <-replyDeadline:
			if hasOpenReply() {
				replyTimer, replyDeadline = nil, nil
				armIdle()
				continue
			}
			return finish()
		case origin := <-speechEnded:
			speechEnded = nil
			armFirstResponse(origin)
		case <-initialDone:
			initialDone = nil
			if initialError != nil {
				return operationResult{}, initialError
			}
			if responseComplete {
				if !observeReply || replyClosed {
					return finish()
				}
				observeCompletedReply()
				continue
			}
			armIdle()
			if interruptPending {
				interruptTimer.Reset(0)
				interrupt = interruptTimer.C
			}
		case <-interrupt:
			interrupt = nil
			if initialDone != nil {
				interruptPending = true
				continue
			}
			// The inactivity bound covers received output, not the reopen and
			// replacement push; it restarts once the interrupting turn is sent.
			stopIdle()
			if stopSend != nil {
				stopSend()
				stopSend = nil
			}
			select {
			case err := <-sendFailures:
				return operationResult{}, fmt.Errorf("continue realtime input: %w", err)
			default:
			}
			sendFailures = nil
			if err := stream.Close(); err != nil {
				return operationResult{}, fmt.Errorf("close interrupted PeerStream: %w", err)
			}
			replacement, openErr := open()
			if openErr != nil {
				return operationResult{}, fmt.Errorf("reopen PeerStream after interrupt: %w", openErr)
			}
			stream = replacement
			next = readPeerStream(ctx, stream, arrivals)
			interrupted = true
			interruptPending = false
			startPush(func(sendCtx context.Context) error {
				if err := sendInterrupt(sendCtx); err != nil {
					return fmt.Errorf("send interrupting turn: %w", err)
				}
				return nil
			})
			textEOS, audioEOS = false, false
			textEOSMS, audioEOSMS = 0, 0
			armIdle()
		case <-idle:
			if quietText || quietTurn {
				if len(terminalErrors) != 0 {
					kind := "whitespace input"
					if emptyTurn {
						kind = "empty turn"
					} else if cancelTurn {
						kind = "canceled turn"
					}
					return operationResult{}, fmt.Errorf("%s terminal error: %s", kind, strings.Join(terminalErrors, "; "))
				}
				return finish()
			}
			return operationResult{evidence: failedEvidence("idle_timeout")}, fmt.Errorf("peer_stream idle timeout exceeded after %s (deadline=idle_timeout last_event_ms=%d %s)", op.IdleTimeout, lastEventMS, counters())
		case <-firstTextDeadline:
			if arrivals.firstTextWithin(firstTextTimeout) {
				firstTextDeadline = nil
				continue
			}
			return operationResult{evidence: failedEvidence("first_text_timeout")}, fmt.Errorf("peer_stream first text timeout exceeded after %s (deadline=first_text_timeout %s): %w", op.FirstTextTimeout, counters(), context.DeadlineExceeded)
		case <-firstAudioDeadline:
			if arrivals.firstAudioWithin(firstAudioTimeout) {
				firstAudioDeadline = nil
				continue
			}
			return operationResult{evidence: failedEvidence("first_audio_timeout")}, fmt.Errorf("peer_stream first audio timeout exceeded after %s (deadline=first_audio_timeout %s): %w", op.FirstAudioTimeout, counters(), context.DeadlineExceeded)
		case result := <-next:
			if op.AwaitRearm != "" && assistantTerminalHasError(result.chunk) {
				return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream assistant terminal error after re-arm: code=%q message=%q", result.chunk.Ctrl.ErrorCode, result.chunk.Ctrl.Error)
			}
			if responseComplete && firstResponse {
				continue
			}
			eventElapsed := time.Since(started)
			if firstResponse {
				// Give a queued speech-end notification priority over this receipt.
				// Receipts consumed before that boundary have zero latency.
				select {
				case origin := <-speechEnded:
					speechEnded = nil
					armFirstResponse(origin)
				default:
				}
				// A realtime provider may answer before the user stops
				// speaking, which puts the receipt ahead of the response clock
				// origin. That is zero latency, not negative latency, so the
				// reported timings stay monotonic.
				eventElapsed = 0
				if !responseStarted.IsZero() {
					eventElapsed = max(result.receivedAt.Sub(responseStarted), 0)
				}
			}
			if result.err != nil {
				if result.err == io.EOF {
					if responseComplete && observeReply {
						if hasOpenReply() {
							return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream closed with an unfinished reply (%s)", counters())
						}
						if initialDone == nil {
							return finish()
						}
						replyClosed, next = true, nil
						continue
					}
					return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream closed before terminal output")
				}
				return operationResult{evidence: baseEvidence()}, result.err
			}
			if result.chunk == nil {
				return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream returned an empty chunk")
			}
			label := ""
			actualStreamID := ""
			if result.chunk.Ctrl != nil {
				label = strings.TrimSpace(result.chunk.Ctrl.Label)
				actualStreamID = strings.TrimSpace(result.chunk.Ctrl.StreamID)
			}
			if label == "" {
				switch result.chunk.Part.(type) {
				case genx.Text, *genx.Blob:
					label = "assistant"
				}
			}
			if err := arrivals.filter.err(); err != nil {
				return operationResult{evidence: baseEvidence()}, err
			}
			if !arrivals.filter.accepts(result.chunk, result.receivedAt) {
				if response := responses[actualStreamID]; label == "assistant" && response != nil && result.chunk.IsEndOfStream() {
					// A replacement PTT input excludes the first reply's later
					// payload, but its terminal still belongs to this operation.
					if terminalError := peerStreamTerminalError(result.chunk); terminalError != "" {
						return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream terminal error: %s", terminalError)
					}
					if result.chunk.Ctrl != nil && strings.EqualFold(strings.TrimSpace(result.chunk.Ctrl.Error), "interrupted") {
						observedInterrupted = true
						response.interrupted = true
					}
					// The admitted prefix remains part of an explicit interrupt
					// probe. Its terminal still closes the original MIME channel.
					response.recordEOS(result.chunk, eventElapsed.Milliseconds())
					audioIntegrity.observe(result.chunk)
					if responseComplete && observeReply && initialDone == nil {
						observeCompletedReply()
					}
				}
				// Earlier output is still connection activity. It must not count
				// as this reply or rescue a first-response modality deadline.
				events++
				lastEventMS = eventElapsed.Milliseconds()
				if replyTimer == nil {
					armIdle()
				}
				continue
			}
			if label == "assistant" && !audioIntegrity.observe(result.chunk) {
				continue
			}
			events++
			lastEventMS = eventElapsed.Milliseconds()
			if replyTimer == nil {
				armIdle()
			}
			rearm := result.chunk.Ctrl != nil && result.chunk.Ctrl.ErrorCode == "INPUT_ROUTE_RELOADED"
			if responseComplete && observeReply && session != nil && (rearm || (initialDone == nil && label != "assistant" && peerStreamTerminalError(result.chunk) == "")) {
				// Re-arm and transcript events after this reply belong to the
				// retained session's next operation. Other errors still fail
				// this observation instead of being deferred to another step.
				retainedAfterReply = append(retainedAfterReply, result)
				continue
			}
			if result.chunk.Ctrl != nil {
				if terminalError := peerStreamTerminalError(result.chunk); terminalError != "" {
					ctrl := result.chunk.Ctrl
					expected := op.ExpectedTerminalError
					canceledOwnTranscript := cancelTurn && result.chunk.IsEndOfStream() &&
						label == "transcript" && streamIDMatches(actualStreamID, streamID) &&
						isConsistentCanceledError(ctrl)
					if canceledOwnTranscript {
						// Expected echo of the canceled turn's transcript EOS.
					} else if expected != nil && result.chunk.IsEndOfStream() && strings.TrimSpace(ctrl.StreamID) != "" &&
						ctrl.ErrorCode == expected.Code && ctrl.Error == expected.Message &&
						ctrl.Label == expected.Label && ctrl.ErrorRetryable == expected.Retryable {
						expectedTerminal = map[string]any{
							"code": ctrl.ErrorCode, "message": ctrl.Error, "label": ctrl.Label,
							"stream_id": ctrl.StreamID, "retryable": ctrl.ErrorRetryable, "end_of_stream": true,
						}
					} else {
						terminalErrors = append(terminalErrors, terminalError)
					}
				}
				if label == "assistant" && strings.EqualFold(strings.TrimSpace(result.chunk.Ctrl.Error), "interrupted") {
					observedInterrupted = true
				}
			}
			if quietTurn && label == "assistant" {
				turnKind := "empty turn"
				if cancelTurn {
					turnKind = "canceled turn"
				}
				switch part := result.chunk.Part.(type) {
				case genx.Text:
					if strings.TrimSpace(string(part)) != "" {
						return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream %s produced assistant content", turnKind)
					}
				case *genx.Blob:
					if len(part.Data) > 0 {
						return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream %s produced assistant content", turnKind)
					}
				}
			}
			var response *peerStreamResponseProgress
			if label == "assistant" {
				response = responses[actualStreamID]
				responseInterrupted := result.chunk.Ctrl != nil && strings.EqualFold(strings.TrimSpace(result.chunk.Ctrl.Error), "interrupted")
				hasContent := false
				if quietText && label == "assistant" {
					switch part := result.chunk.Part.(type) {
					case genx.Text:
						if strings.TrimSpace(string(part)) != "" {
							return operationResult{}, fmt.Errorf("whitespace input produced assistant text")
						}
					case *genx.Blob:
						if len(part.Data) > 0 {
							return operationResult{}, fmt.Errorf("whitespace input produced assistant audio")
						}
					}
					continue
				}
				switch part := result.chunk.Part.(type) {
				case genx.Text:
					hasContent = strings.TrimSpace(string(part)) != ""
				case *genx.Blob:
					hasContent = peerOriginalAudioBytes(part) > 0
				}
				if response == nil && (result.chunk.IsBeginOfStream() || hasContent || responseInterrupted) {
					response = &peerStreamResponseProgress{}
					responses[actualStreamID] = response
				}
				if responseInterrupted {
					response.interrupted = true
					if !interrupted {
						abandonedResponses[actualStreamID] = true
					}
				}
				// Only an explicit MIME BOS declares a channel that must close.
				// Payload without BOS remains an integrity violation, not a new
				// lifecycle that can hold completion open indefinitely.
				if response != nil && result.chunk.IsBeginOfStream() {
					newChannel := false
					switch result.chunk.Part.(type) {
					case genx.Text:
						newChannel = !response.textStarted
						response.textStarted = true
					case *genx.Blob:
						newChannel = !response.audioStarted
						response.audioStarted = true
					}
					if newChannel && !firstResponse && terminalLabel == "assistant" {
						// A later response or MIME channel must finish before an
						// earlier reply's observation window can end the turn.
						replyClosed = false
						if replyTimer != nil {
							replyTimer.Stop()
							replyTimer, replyDeadline = nil, nil
						}
						armIdle()
					}
				}
			}
			if response != nil && actualStreamID != "" {
				switch {
				case !interrupted && firstAssistantStreamID == "":
					firstAssistantStreamID = actualStreamID
				case interrupted && firstAssistantStreamID != "" && streamIDMatches(actualStreamID, firstAssistantStreamID):
					// The first response may emit its interrupted terminal event on
					// the reopened logical PeerStream.
				case interrupted && secondAssistantStreamID == "":
					secondAssistantStreamID = actualStreamID
				}
			}
			switch result.chunk.Part.(type) {
			case genx.Text, *genx.Blob:
				outputRecords = append(outputRecords, peerStreamOutputRecord{
					label: label, streamID: actualStreamID, chunk: result.chunk,
					receivedAt: result.receivedAt, elapsed: eventElapsed, audio: result.audio,
				})
			}
			switch part := result.chunk.Part.(type) {
			case genx.Text:
				if label == "assistant" && strings.TrimSpace(string(part)) != "" {
					assistantTextEvents++
					if response != nil {
						response.textObserved = true
					}
				} else if label == "transcript" && strings.TrimSpace(string(part)) != "" {
					transcriptTextEvents++
				}
				if !firstTranscriptObserved && label == "transcript" && strings.TrimSpace(string(part)) != "" {
					firstTranscriptObserved = true
					firstTranscriptMS = max(int64(1), eventElapsed.Milliseconds())
				}
				if !firstTextObserved && label == "assistant" && strings.TrimSpace(string(part)) != "" {
					firstTextObserved = true
					firstTextElapsed = eventElapsed
					firstTextMS = firstTextElapsed.Milliseconds()
					if firstTextTimer != nil {
						firstTextTimer.Stop()
						firstTextDeadline = nil
					}
					armInterrupt()
				}
				texts = append(texts, string(part))
			case *genx.Blob:
				if label == "assistant" && len(part.Data) > 0 {
					concealment.observe(result.audio)
					if peerOriginalAudioBytes(part) > 0 {
						assistantAudioEvents++
						if response != nil {
							response.audioObserved = true
						}
					}
					packets, err := peerOriginalOpusPackets(part)
					if err != nil {
						return operationResult{evidence: baseEvidence()}, fmt.Errorf("decode assistant audio: %w", err)
					}
					if err := audioPacing.observeBlob(result.receivedAt, part, packets); err != nil {
						return operationResult{evidence: baseEvidence()}, fmt.Errorf("observe assistant audio: %w", err)
					}
					if observeAudio != nil {
						if err := observePeerAudioBlob(observeAudio, step.Client, "assistant", part, packets); err != nil {
							return operationResult{evidence: baseEvidence()}, fmt.Errorf("play assistant audio: %w", err)
						}
						assistantObservationOpen = true
					}
					if audioCaptureMaxBytes > 0 {
						if audioBytes > audioCaptureMaxBytes-peerOriginalAudioBytes(part) {
							return operationResult{}, fmt.Errorf("captured assistant audio exceeds output variable max_bytes %d", audioCaptureMaxBytes)
						}
						assistantPackets = append(assistantPackets, packets...)
					}
				}
				// First audio is the first audible frame: silence the downlink
				// sends ahead of it is time the listener still waits, so it is
				// reported as leading_silence_ms rather than as a response.
				if label == "assistant" && len(part.Data) > 0 && lead.observe(result.chunk, result.audio) {
					firstAudioObserved = true
					firstAudioElapsed = eventElapsed
					firstAudioMS = firstAudioElapsed.Milliseconds()
					armInterrupt()
					if firstAudioTimer != nil {
						firstAudioTimer.Stop()
						firstAudioDeadline = nil
					}
				}
				audioBytes += peerOriginalAudioBytes(part)
			}
			// An arrival that was queued while the turn input was still being
			// pushed reaches the loop in the same iteration its deadline timer
			// becomes ready, so expiry is decided from the recorded receipt
			// rather than from whichever select case the scheduler picks, and
			// as soon as that modality is seen rather than once every required
			// modality has been.
			if expectedTerminal != nil {
				return finish()
			}
			if firstResponse {
				if requireText && firstTextObserved && firstTextElapsed > firstTextTimeout {
					return operationResult{evidence: failedEvidence("first_text_timeout")}, fmt.Errorf("peer_stream first text timeout exceeded after %s (deadline=first_text_timeout %s): %w", op.FirstTextTimeout, counters(), context.DeadlineExceeded)
				}
				if requireAudio && firstAudioObserved && firstAudioElapsed > firstAudioTimeout {
					return operationResult{evidence: failedEvidence("first_audio_timeout")}, fmt.Errorf("peer_stream first audio timeout exceeded after %s (deadline=first_audio_timeout %s): %w", op.FirstAudioTimeout, counters(), context.DeadlineExceeded)
				}
			}
			if firstResponse && (!requireText || firstTextObserved) && (!requireAudio || firstAudioObserved) {
				if len(terminalErrors) != 0 {
					evidence := baseEvidence()
					evidence["terminal_errors"] = len(terminalErrors)
					return operationResult{evidence: evidence}, fmt.Errorf("peer_stream terminal error: %s", strings.Join(terminalErrors, "; "))
				}
				if initialDone != nil {
					responseComplete = true
					continue
				}
				return finish()
			}
			if result.chunk.IsEndOfStream() {
				mimeType, _ := result.chunk.MIMEType()
				if label == "assistant" && (result.chunk.Part == nil || relayTerminalMedia("audio", mimeType)) && observeAudio != nil && assistantObservationOpen {
					assistantObservationOpen = false
					if err := observeAudio(step.Client, "assistant", nil, true); err != nil {
						return operationResult{evidence: baseEvidence()}, fmt.Errorf("finish assistant playback: %w", err)
					}
				}
				if len(terminalErrors) != 0 {
					evidence := baseEvidence()
					evidence["terminal_errors"] = len(terminalErrors)
					return operationResult{evidence: evidence}, fmt.Errorf("peer_stream terminal error: %s", strings.Join(terminalErrors, "; "))
				}
				switch label {
				case "assistant":
					assistantEOS++
				case "transcript":
					transcriptEOS++
				default:
					otherEOS++
				}
				// Record lifecycle closure even when the planned interruption
				// guards intentionally defer using this reply as completion.
				if label == "assistant" && response != nil {
					response.recordEOS(result.chunk, eventElapsed.Milliseconds())
					if responseComplete && observeReply && initialDone == nil {
						observeCompletedReply()
					}
				}
				if label != terminalLabel {
					continue
				}
				if interruptDelay > 0 && !interrupted {
					continue
				}
				if interrupted {
					if label == "assistant" && actualStreamID != "" && streamIDMatches(actualStreamID, firstAssistantStreamID) {
						continue
					}
					if label == "assistant" && secondAssistantStreamID == "" {
						continue
					}
				}
				if label == "assistant" {
					// An EOS without an observed response may belong to the
					// previous turn on this connection. Modalities must finish
					// on the same response, with actual required content.
					if response == nil {
						continue
					}
					if response.interrupted {
						continue
					}
					if quietTurn {
						if !response.textEOS || !response.audioEOS {
							continue
						}
						if response.textObserved || response.audioObserved {
							turnKind := "empty turn"
							if cancelTurn {
								turnKind = "canceled turn"
							}
							return operationResult{evidence: baseEvidence()}, fmt.Errorf("peer_stream %s response %q produced assistant content (%s)", turnKind, actualStreamID, counters())
						}
						if cancelTurn {
							// Keep observing the full quiet window after an
							// empty assistant EOS so delayed unexpected output
							// or terminal errors are not missed.
							continue
						}
					} else {
						if (requireText && !response.textEOS) || (requireAudio && !response.audioEOS) {
							continue
						}
						if (requireText && !response.textObserved) || (requireAudio && !response.audioObserved) {
							// A normal interruption ends a response with an
							// error-free EOS, so a response that ends without its
							// required content was abandoned, for example when
							// continued user speech barged in. The reply is a
							// later response; if none arrives, the idle or step
							// deadline fails the turn.
							response.interrupted = true
							abandonedResponses[actualStreamID] = true
							continue
						}
					}
					textEOS, audioEOS = response.textEOS, response.audioEOS
					textEOSMS, audioEOSMS = response.textEOSMS, response.audioEOSMS
				}
				if initialDone != nil {
					responseComplete = true
					continue
				}
				if observeReply {
					responseComplete = true
					observeCompletedReply()
					continue
				}
				return finish()
			}
		case <-ctx.Done():
			cause := context.Cause(ctx)
			deadline := "cancelled"
			if errors.Is(cause, context.DeadlineExceeded) {
				deadline = "timeout"
			}
			return operationResult{evidence: failedEvidence(deadline)}, fmt.Errorf("%w (deadline=%s %s)", cause, deadline, counters())
		}
	}
}

// recordEOS handles both MIME-specific terminals and a route-wide terminal.
func (r *peerStreamResponseProgress) recordEOS(chunk *genx.MessageChunk, elapsedMS int64) {
	if r == nil || chunk == nil || !chunk.IsEndOfStream() {
		return
	}
	if chunk.Part == nil {
		r.textEOS, r.audioEOS = true, true
		r.textEOSMS, r.audioEOSMS = elapsedMS, elapsedMS
		return
	}
	mimeType, _ := chunk.MIMEType()
	switch {
	case mimeType == "text/plain":
		r.textEOS, r.textEOSMS = true, elapsedMS
	case strings.HasPrefix(mimeType, "audio/") || strings.HasPrefix(mimeType, "application/ogg"):
		r.audioEOS, r.audioEOSMS = true, elapsedMS
	}
}

func isConsistentCanceledError(ctrl *genx.StreamCtrl) bool {
	if ctrl == nil {
		return false
	}
	code := strings.TrimSpace(ctrl.ErrorCode)
	msg := strings.TrimSpace(ctrl.Error)
	if code == "" && msg == "" {
		return false
	}
	return (code == "" || strings.EqualFold(code, "canceled")) &&
		(msg == "" || strings.EqualFold(msg, "canceled"))
}

func peerStreamTerminalError(chunk *genx.MessageChunk) string {
	if chunk == nil || chunk.Ctrl == nil {
		return ""
	}
	err := strings.TrimSpace(chunk.Ctrl.Error)
	if strings.EqualFold(err, "interrupted") {
		return ""
	}
	if code := strings.TrimSpace(chunk.Ctrl.ErrorCode); code != "" && !strings.Contains(err, code) {
		return code + ": " + err
	}
	return err
}

func audioInputChunks(mode, streamID, mimeType string, packets [][]byte) []*genx.MessageChunk {
	var chunks []*genx.MessageChunk
	if mode == "push-to-talk" {
		chunks = append(chunks, &genx.MessageChunk{Role: genx.RoleUser, Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user", BeginOfStream: true}})
	}
	if mode != "push-to-talk" || len(packets) > 0 {
		declaredMode := mode
		if mode == "push-to-talk" {
			declaredMode = ""
		}
		chunks = append(chunks, &genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: mimeType}, Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user", InputMode: declaredMode, BeginOfStream: true}})
	}
	for _, packet := range packets {
		chunks = append(chunks, &genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: mimeType, Data: packet}, Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user"}})
	}
	if mode == "push-to-talk" {
		if len(packets) > 0 {
			chunks = append(chunks, &genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: mimeType}, Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user", EndOfStream: true}})
		}
		chunks = append(chunks, &genx.MessageChunk{Role: genx.RoleUser, Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user", EndOfStream: true}})
	}
	return chunks
}

func canceledAudioInputChunks(streamID, mimeType string, packets [][]byte) []*genx.MessageChunk {
	chunks := []*genx.MessageChunk{
		{Role: genx.RoleUser, Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user", BeginOfStream: true}},
		{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: mimeType}, Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user", BeginOfStream: true}},
	}
	for _, packet := range packets {
		chunks = append(chunks, &genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: mimeType, Data: packet}, Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user"}})
	}
	chunks = append(chunks, &genx.MessageChunk{
		Role: genx.RoleUser,
		Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: "user", EndOfStream: true, ErrorCode: "canceled", Error: "canceled"},
	})
	return chunks
}

func waitPeerInput(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func streamIDMatches(actual, expected string) bool {
	actual = strings.TrimSpace(actual)
	expected = strings.TrimSpace(expected)
	return actual == expected || (expected != "" && strings.HasPrefix(actual, expected+":"))
}

func appendRealtimeTailSilence(packets [][]byte, duration time.Duration) ([][]byte, error) {
	if duration <= 0 {
		return packets, nil
	}
	const sampleRate = 16000
	const channels = 1
	enc, err := opus.NewEncoder(sampleRate, channels, opus.ApplicationAudio)
	if err != nil {
		return nil, fmt.Errorf("create Opus encoder: %w", err)
	}
	defer func() { _ = enc.Close() }()
	frameSize := sampleRate / 50
	frame := make([]int16, frameSize*channels)
	frameCount := int((duration + 20*time.Millisecond - 1) / (20 * time.Millisecond))
	out := make([][]byte, 0, len(packets)+frameCount)
	out = append(out, packets...)
	for range frameCount {
		packet, err := enc.Encode(frame, frameSize)
		if err != nil {
			return nil, fmt.Errorf("encode Opus silence: %w", err)
		}
		out = append(out, packet)
	}
	return out, nil
}

type nextPeerStreamResult struct {
	chunk      *genx.MessageChunk
	err        error
	receivedAt time.Time
	// audio classifies the chunk's audio payload, decoded on the reader
	// goroutine so the receipt time is not delayed by the operation loop.
	audio peerAudioClass
}

func mapsWith(base, extra map[string]any) map[string]any {
	if base == nil {
		base = make(map[string]any, len(extra))
	}
	maps.Copy(base, extra)
	return base
}

// Rearm checks include normal-interruption errors that ordinary interrupt
// scenarios tolerate: workspace handoff must deliver an error-free terminal.
func assistantTerminalHasError(chunk *genx.MessageChunk) bool {
	if chunk == nil || chunk.Ctrl == nil || !chunk.IsEndOfStream() {
		return false
	}
	label := strings.TrimSpace(chunk.Ctrl.Label)
	if label == "" {
		switch chunk.Part.(type) {
		case genx.Text, *genx.Blob:
			label = "assistant"
		}
	}
	return label == "assistant" && (chunk.Ctrl.ErrorCode != "" || chunk.Ctrl.Error != "")
}

func waitForPeerStreamRearm(ctx context.Context, name string, session *peerStreamSession, code string) (map[string]any, error) {
	evidence := map[string]any{
		"session_connection_reused": true,
		"reload_eos_observed":       false,
		"replacement_bos_sent":      false,
		"stream_id_changed":         false,
	}
	for {
		select {
		case result := <-session.next:
			if result.err != nil {
				if result.err == io.EOF {
					return evidence, fmt.Errorf("peer_stream session closed while waiting for re-arm %s", code)
				}
				return evidence, fmt.Errorf("wait for peer_stream re-arm %s: %w", code, result.err)
			}
			chunk := result.chunk
			if chunk == nil || chunk.Ctrl == nil || !chunk.IsEndOfStream() {
				continue
			}
			if assistantTerminalHasError(chunk) {
				return evidence, fmt.Errorf("peer_stream assistant terminal error while waiting for re-arm: code=%q message=%q", chunk.Ctrl.ErrorCode, chunk.Ctrl.Error)
			}
			mimeType, _ := chunk.MIMEType()
			ctrl := chunk.Ctrl
			if ctrl.StreamID != session.streamID || strings.TrimSpace(ctrl.Label) != "user" || !relayOpusMIME(mimeType) || ctrl.ErrorCode != code || ctrl.Error != "input route reloaded" || !ctrl.ErrorRetryable {
				continue
			}
			evidence["reload_eos_observed"] = true
			return evidence, nil
		case <-ctx.Done():
			cause := context.Cause(ctx)
			return evidence, fmt.Errorf("peer_stream timed out waiting for re-arm %s on retained session %q: %w", code, name, cause)
		}
	}
}

// peerStreamFirstResponseArrivals records when the first assistant text and
// audible audio actually arrived, so a first_response deadline that fires while those
// chunks are still queued for the operation loop can be rescued. Receipts are
// stored as absolute nanoseconds because the reader observes them before the
// response clock origin is known: the origin is applied by setStarted once the
// turn input is on the wire.
type peerStreamFirstResponseArrivals struct {
	history    *peerStreamResponseHistory
	filter     *peerStreamResponseFilter
	started    time.Time
	firstText  atomic.Int64
	firstAudio atomic.Int64
}

func (a *peerStreamFirstResponseArrivals) setStarted(started time.Time) {
	if a == nil {
		return
	}
	a.started = started
}

func (a *peerStreamFirstResponseArrivals) observe(chunk *genx.MessageChunk, receivedAt time.Time, audio peerAudioClass) {
	if a == nil || chunk == nil {
		return
	}
	a.history.observe(chunk, receivedAt)
	if !a.filter.accepts(chunk, receivedAt) {
		return
	}
	label := ""
	if chunk.Ctrl != nil {
		label = strings.TrimSpace(chunk.Ctrl.Label)
	}
	if label == "" {
		switch chunk.Part.(type) {
		case genx.Text, *genx.Blob:
			label = "assistant"
		}
	}
	if label != "assistant" {
		return
	}
	// Zero marks "not seen yet", so a receipt that lands exactly on the epoch
	// is nudged by a nanosecond rather than being read back as missing.
	receipt := receivedAt.UnixNano()
	if receipt == 0 {
		receipt = 1
	}
	switch part := chunk.Part.(type) {
	case genx.Text:
		if strings.TrimSpace(string(part)) != "" {
			a.firstText.CompareAndSwap(0, receipt)
		}
	case *genx.Blob:
		if audio.audible {
			a.firstAudio.CompareAndSwap(0, receipt)
		}
	}
}

func (a *peerStreamFirstResponseArrivals) firstTextWithin(timeout time.Duration) bool {
	return a.arrivalWithin(&a.firstText, timeout)
}

func (a *peerStreamFirstResponseArrivals) firstAudioWithin(timeout time.Duration) bool {
	return a.arrivalWithin(&a.firstAudio, timeout)
}

func (a *peerStreamFirstResponseArrivals) arrivalWithin(arrival *atomic.Int64, timeout time.Duration) bool {
	if a == nil {
		return false
	}
	receipt := arrival.Load()
	if receipt == 0 {
		return false
	}
	return time.Unix(0, receipt).Sub(a.started) <= timeout
}

func readPeerStream(ctx context.Context, stream peerStream, arrivals *peerStreamFirstResponseArrivals) <-chan nextPeerStreamResult {
	var rawObserve func(*genx.MessageChunk, time.Time)
	if arrivals != nil {
		rawObserve = arrivals.history.observe
	}
	return readPeerStreamObserved(ctx, stream, arrivals.observe, rawObserve)
}

// Timestamp reads before Opus audibility decoding and event observation. Those
// can be delayed under parallel Giztest load; charging their work to the next
// packet would report a receive gap that did not occur on the PeerStream.
func readPeerStreamObserved(ctx context.Context, stream peerStream, observe func(*genx.MessageChunk, time.Time, peerAudioClass), rawObservers ...func(*genx.MessageChunk, time.Time)) <-chan nextPeerStreamResult {
	raw := make(chan nextPeerStreamResult, 64)
	next := make(chan nextPeerStreamResult, 64)
	go func() {
		defer close(raw)
		for {
			chunk, err := stream.Next()
			result := nextPeerStreamResult{chunk: chunk, err: err, receivedAt: time.Now()}
			for _, observer := range rawObservers {
				if observer != nil {
					observer(chunk, result.receivedAt)
				}
			}
			if observer, ok := stream.(interface {
				observePacketArrival(*genx.MessageChunk, time.Time)
			}); ok && err == nil {
				observer.observePacketArrival(chunk, result.receivedAt)
			}
			select {
			case raw <- result:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		var audibility peerAudioAudibility
		defer audibility.Close()
		for {
			var result nextPeerStreamResult
			select {
			case received, ok := <-raw:
				if !ok {
					return
				}
				result = received
			case <-ctx.Done():
				return
			}
			result.audio = audibility.classify(result.chunk)
			if observe != nil {
				observe(result.chunk, result.receivedAt, result.audio)
			}
			select {
			case next <- result:
			case <-ctx.Done():
				return
			}
			if result.err != nil {
				return
			}
		}
	}()
	return next
}

func queryWorkspaceHistory(ctx context.Context, client *gizcli.Client, stepID string) (map[string]any, error) {
	if client == nil {
		return nil, fmt.Errorf("Workspace history requires a connected client")
	}
	historyStep := giztest.Step{
		ID: stepID,
		RPC: &giztest.RPCOperation{
			Method:  "server.run.workspace.history",
			Request: map[string]any{"limit": 20, "order": rpcpb.PeerRunHistoryListRequestOrder_PEER_RUN_HISTORY_LIST_REQUEST_ORDER_DESC.String()},
		},
	}
	return invokeUnary(ctx, client, historyStep, historyStep.RPC.Request)
}

func waitForWorkspaceHistory(ctx context.Context, client *gizcli.Client, stepID string, before map[string]bool, requireAgent bool) (string, error) {
	return waitForCurrentWorkspaceHistory(ctx, func(ctx context.Context) (map[string]any, error) {
		return queryWorkspaceHistory(ctx, client, stepID+"-history")
	}, before, requireAgent)
}

func decodeOpusPackets(audio []byte) ([][]byte, error) {
	if !bytes.HasPrefix(audio, []byte("OggS")) {
		if len(audio) == 0 {
			return nil, fmt.Errorf("Opus input is empty")
		}
		return [][]byte{append([]byte(nil), audio...)}, nil
	}
	var packets [][]byte
	for packet, err := range ogg.Packets(bytes.NewReader(audio)) {
		if err != nil {
			return nil, fmt.Errorf("decode Ogg Opus input: %w", err)
		}
		if bytes.HasPrefix(packet.Data, []byte("OpusHead")) || bytes.HasPrefix(packet.Data, []byte("OpusTags")) {
			continue
		}
		packets = append(packets, append([]byte(nil), packet.Data...))
	}
	if len(packets) == 0 {
		return nil, fmt.Errorf("Ogg input contains no Opus audio packets")
	}
	return packets, nil
}

// prependOutput preserves output drained during input_sent for the next retained
// session consumer. The relay exits with the session and keeps arrival order.
func (s *peerStreamSession) prependOutput(results []nextPeerStreamResult) {
	if len(results) == 0 {
		return
	}
	source := s.next
	out := make(chan nextPeerStreamResult)
	s.next = out
	go func() {
		defer close(out)
		send := func(result nextPeerStreamResult) bool {
			select {
			case out <- result:
				return true
			case <-s.ctx.Done():
				return false
			}
		}
		for _, result := range results {
			if !send(result) {
				return
			}
		}
		for {
			select {
			case <-s.ctx.Done():
				return
			case result, ok := <-source:
				if !ok || !send(result) {
					return
				}
			}
		}
	}()
}

// textInputChunks preserves the device wire format: a part-free BOS followed
// by a single TEXT_DONE carrying the entire message, including zero timestamps.
func textInputChunks(op *giztest.PeerStreamOperation, id, text string) []*genx.MessageChunk {
	label := op.Label
	if label == "" {
		label = "user"
	}
	var timestamp int64
	if op.Timestamp == "unix_ms" {
		timestamp = time.Now().UnixMilli()
	}
	control := func() *genx.StreamCtrl {
		return &genx.StreamCtrl{StreamID: id, Label: label, Timestamp: timestamp}
	}
	bos := &genx.MessageChunk{Role: genx.RoleUser, Ctrl: control()}
	bos.Ctrl.BeginOfStream = true
	done := &genx.MessageChunk{Role: genx.RoleUser, Part: genx.Text(""), Ctrl: control()}
	done.Ctrl.EndOfStream = true
	if op.TextDone {
		done.Part = genx.Text(text)
		return []*genx.MessageChunk{bos, done}
	}
	return []*genx.MessageChunk{bos, {Role: genx.RoleUser, Part: genx.Text(text), Ctrl: control()}, done}
}
