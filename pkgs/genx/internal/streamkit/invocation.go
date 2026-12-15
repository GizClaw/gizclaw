package streamkit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
)

// ErrInactiveResponse reports output for a response that is no longer active.
var ErrInactiveResponse = errors.New("streamkit: response is not active")

// ErrResponseActive reports a duplicate active StreamID.
var ErrResponseActive = errors.New("streamkit: response is already active")

// Invocation owns all mutable stream state for one Transform call. Multiple
// logical responses may be active when an input stream interleaves StreamIDs.
type Invocation struct {
	mu sync.Mutex

	ctx       context.Context
	cancel    context.CancelCauseFunc
	output    *Output
	responses map[string]*Response
	closed    bool
	cancelled bool
}

// NewInvocation creates an independent invocation and output buffer.
func NewInvocation(parent context.Context, outputConfig OutputConfig) *Invocation {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	outputConfig.LogContext = ctx
	invocation := &Invocation{
		ctx:       ctx,
		cancel:    cancel,
		output:    NewOutput(outputConfig),
		responses: make(map[string]*Response),
	}
	if err := parent.Err(); err != nil {
		_ = invocation.Cancel(err)
		return invocation
	}
	go func() {
		select {
		case <-parent.Done():
			_ = invocation.Cancel(context.Cause(parent))
			return
		case <-invocation.output.Done():
			invocation.stopFromOutput()
		}
		select {
		case <-parent.Done():
			_ = invocation.Cancel(context.Cause(parent))
		case <-invocation.output.settled:
		}
	}()
	return invocation
}

func (i *Invocation) stopFromOutput() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return
	}
	i.closed = true
	clear(i.responses)
	i.cancel(context.Canceled)
}

// Context returns the invocation-local cancellation context.
func (i *Invocation) Context() context.Context {
	if i == nil || i.ctx == nil {
		return context.Background()
	}
	return i.ctx
}

// Output returns the pull stream owned by this invocation.
func (i *Invocation) Output() *Output {
	if i == nil {
		return nil
	}
	return i.output
}

// StartResponse registers a logical response and its known MIME routes.
func (i *Invocation) StartResponse(config ResponseConfig, mimeTypes ...string) (*Response, error) {
	if i == nil {
		return nil, io.ErrClosedPipe
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return nil, io.ErrClosedPipe
	}
	response := NewResponse(config)
	if _, active := i.responses[response.StreamID()]; active {
		return nil, fmt.Errorf("%w: stream_id=%s", ErrResponseActive, response.StreamID())
	}
	for _, mimeType := range mimeTypes {
		response.Declare(mimeType)
	}
	i.responses[response.StreamID()] = response
	return response, nil
}

// Emit appends one chunk for an active response. Missing route metadata is
// filled from ResponseConfig; mismatched or late StreamIDs are rejected.
func (i *Invocation) Emit(response *Response, chunk *genx.MessageChunk) error {
	return i.EmitObserved(response, chunk, nil)
}

// EmitObserved appends one chunk and records the supplied observer at the
// final pull boundary. It is used by composition layers that must preserve a
// wrapped producer's delivered-output accounting.
func (i *Invocation) EmitObserved(response *Response, chunk *genx.MessageChunk, observe func(*genx.MessageChunk)) error {
	return i.EmitTracked(response, chunk, observe, nil)
}

// EmitTracked emits one chunk with callbacks for final delivery and for a
// later pre-delivery discard. It lets a composition layer preserve the
// wrapped producer's pull-visible accounting across read-ahead buffering.
func (i *Invocation) EmitTracked(response *Response, chunk *genx.MessageChunk, observe, abandon func(*genx.MessageChunk)) error {
	return i.EmitTrackedWithTerminal(response, chunk, nil, observe, abandon)
}

// EmitTrackedWithTerminal also stamps a caller-owned replacement terminal with
// the accepted chunk's epoch before publication. A source EOS alone cannot tell
// whether a downstream response still has open sibling channels.
func (i *Invocation) EmitTrackedWithTerminal(response *Response, chunk *genx.MessageChunk, terminal *genx.StreamCtrl, observe, abandon func(*genx.MessageChunk)) error {
	if i == nil || response == nil || chunk == nil {
		return ErrInactiveResponse
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return ErrInactiveResponse
	}
	if active := i.responses[response.StreamID()]; active != response {
		return ErrInactiveResponse
	}
	chunk = response.applyMetadata(chunk)
	if !response.Accept(chunk) {
		return ErrInactiveResponse
	}
	response.markEpochEnd(chunk)
	if terminal != nil {
		terminal.ResponseEpoch = chunk.Ctrl.ResponseEpoch
		terminal.ResponseEpochEnd = chunk.Ctrl.ResponseEpochEnd
	}
	if err := i.output.PushTracked(chunk, observe, abandon); err != nil {
		i.closed = true
		clear(i.responses)
		i.cancel(err)
		return err
	}
	return nil
}

// FinishResponse emits EOS for each still-open MIME route and retires the
// response. Already emitted per-route EOS chunks are not duplicated.
func (i *Invocation) FinishResponse(response *Response, errorText string) error {
	return i.finishResponse(response, &genx.StreamCtrl{Error: errorText})
}

// FinishResponseError preserves a typed cause and safe public details on every
// terminal route. PublicError callbacks run before taking invocation locks.
func (i *Invocation) FinishResponseError(response *Response, cause error) error {
	ctrl := &genx.StreamCtrl{}
	genx.SetStreamError(ctrl, cause)
	return i.FinishResponseControl(response, ctrl)
}

// FinishResponseControl publishes already-projected terminal error fields.
// Composition layers use it when holding an emission barrier: this method
// invokes no error methods or caller-provided projection callbacks.
func (i *Invocation) FinishResponseControl(response *Response, ctrl *genx.StreamCtrl) error {
	if ctrl == nil {
		ctrl = &genx.StreamCtrl{}
	}
	snapshot := *ctrl
	return i.finishResponse(response, &snapshot)
}

func (i *Invocation) finishResponse(response *Response, ctrl *genx.StreamCtrl) error {
	if i == nil || response == nil {
		return ErrInactiveResponse
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed || i.responses[response.StreamID()] != response {
		return ErrInactiveResponse
	}
	terminals := response.End(ctrl.Error)
	setTerminalError(terminals, ctrl)
	if err := i.pushTerminalLocked(terminals); err != nil {
		return err
	}
	delete(i.responses, response.StreamID())
	return nil
}

func setTerminalError(chunks []*genx.MessageChunk, ctrl *genx.StreamCtrl) {
	for _, chunk := range chunks {
		chunk.Ctrl.ErrorCause = ctrl.ErrorCause
		chunk.Ctrl.Error = ctrl.Error
		chunk.Ctrl.ErrorCode = ctrl.ErrorCode
		chunk.Ctrl.ErrorRetryable = ctrl.ErrorRetryable
	}
}

// Interrupt discards unpulled chunks for one response, emits terminal EOS for
// each open MIME route, and rejects later events for that response. An empty
// error text is reported as "interrupted".
func (i *Invocation) Interrupt(response *Response, errorText string) error {
	if i == nil || response == nil {
		return ErrInactiveResponse
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return ErrInactiveResponse
	}
	if active := i.responses[response.StreamID()]; active != response {
		return ErrInactiveResponse
	}
	streamID := response.StreamID()
	discarded := i.output.discardChunks(func(chunk *genx.MessageChunk) bool {
		return chunkStreamID(chunk) == streamID
	})
	if strings.TrimSpace(errorText) == "" {
		errorText = "interrupted"
	}
	if err := i.pushTerminalLocked(response.endAfterDiscard(errorText, discarded)); err != nil {
		return err
	}
	delete(i.responses, response.StreamID())
	return nil
}

// Fail emits terminal EOS/error for every active response and closes output
// without discarding already-buffered chunks. After the buffered chunks drain,
// the output reports cause instead of io.EOF so downstream stages and the
// final consumer can name the failing stage rather than observing a clean end.
func (i *Invocation) Fail(cause error) error {
	errorCtrl := &genx.StreamCtrl{}
	genx.SetStreamError(errorCtrl, cause)
	class, _ := genx.FailureClassOf(cause)
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return nil
	}
	i.closed = true
	i.cancel(cause)
	if cause == nil {
		errorCtrl.Error = "failed"
	}
	errorText := errorCtrl.Error
	for _, response := range i.responses {
		terminals := response.End(errorText)
		setTerminalError(terminals, errorCtrl)
		for _, terminal := range terminals {
			if terminal != nil && terminal.Ctrl != nil {
				terminal.Ctrl.FailureClass = class
			}
		}
		if err := i.pushTerminalLocked(terminals); err != nil {
			return err
		}
	}
	clear(i.responses)
	return i.output.Fail(cause)
}

// Cancel terminates the complete invocation. Active responses receive
// terminal EOS/error after unpulled output is discarded.
func (i *Invocation) Cancel(cause error) error {
	errorCtrl := &genx.StreamCtrl{}
	genx.SetStreamError(errorCtrl, cause)
	if cause == nil {
		errorCtrl.Error = "cancelled"
	}
	if i == nil {
		return nil
	}
	i.mu.Lock()
	if i.cancelled {
		i.mu.Unlock()
		return nil
	}
	i.cancelled = true
	if i.closed {
		i.mu.Unlock()
		return i.output.CloseWithError(cause)
	}
	i.closed = true
	i.cancel(cause)
	responses := i.responses
	i.responses = nil
	i.mu.Unlock()
	i.output.cancelObservations()
	discarded := i.output.discardChunks(func(*genx.MessageChunk) bool { return true })
	errorText := errorCtrl.Error
	for _, response := range responses {
		responseDiscarded := make([]*genx.MessageChunk, 0, len(discarded))
		for _, chunk := range discarded {
			if chunkStreamID(chunk) == response.StreamID() {
				responseDiscarded = append(responseDiscarded, chunk)
			}
		}
		terminals := response.endAfterDiscard(errorText, responseDiscarded)
		setTerminalError(terminals, errorCtrl)
		if err := i.pushTerminalLocked(terminals); err != nil {
			return err
		}
	}
	return i.output.Close()
}

// Close completes the invocation and drains already-buffered output.
func (i *Invocation) Close() error {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return nil
	}
	i.closed = true
	i.cancel(context.Canceled)
	for _, response := range i.responses {
		if err := i.pushTerminalLocked(response.End("")); err != nil {
			return err
		}
	}
	clear(i.responses)
	return i.output.Close()
}

func (i *Invocation) pushTerminalLocked(chunks []*genx.MessageChunk) error {
	for _, chunk := range chunks {
		if err := i.output.Push(chunk); err != nil {
			i.cancel(err)
			return fmt.Errorf("streamkit: emit terminal chunk: %w", err)
		}
	}
	return nil
}

func chunkStreamID(chunk *genx.MessageChunk) string {
	if chunk == nil || chunk.Ctrl == nil {
		return ""
	}
	return chunk.Ctrl.StreamID
}
