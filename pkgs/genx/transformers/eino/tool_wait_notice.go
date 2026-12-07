package eino

import (
	"context"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

func (notice ToolWaitNotice) valid() bool {
	alias := strings.TrimSpace(notice.ToolAlias)
	switch notice.Scope {
	case "", ToolWaitNoticeScopeCall, ToolWaitNoticeScopeTurn:
	default:
		return false
	}
	if alias == "" || alias != notice.ToolAlias || utf8.RuneCountInString(alias) > 256 ||
		notice.Delay < 100*time.Millisecond || notice.Delay > 10*time.Second ||
		len(notice.Messages) < 1 || len(notice.Messages) > 8 {
		return false
	}
	for _, message := range notice.Messages {
		last, _ := utf8.DecodeLastRuneInString(message)
		if message != strings.TrimSpace(message) || utf8.RuneCountInString(message) > 80 ||
			!strings.ContainsRune("。！？!?", last) || strings.ContainsAny(message, "\r\n") {
			return false
		}
	}
	return true
}

func scheduleToolWaitNotice(ctx context.Context, delay time.Duration, publish func() error) func() (bool, error) {
	var finished atomic.Bool
	done := make(chan struct{})
	var sent bool
	var err error
	timer := time.AfterFunc(delay, func() {
		defer close(done)
		if finished.Load() || ctx.Err() != nil {
			return
		}
		sent = true
		err = publish()
	})
	return func() (bool, error) {
		finished.Store(true)
		if timer.Stop() {
			return false, nil
		}
		<-done
		return sent, err
	}
}

// turnWaitNotice times one turn-scoped notice inside a single Generate call.
// Its lock serializes the notice with reply text, so the notice is published
// whole before the reply or not at all. A nil receiver is inactive.
type turnWaitNotice struct {
	mu    sync.Mutex
	timer *time.Timer
	done  bool
	err   error
}

// start arms the timer once. It does nothing after finish or a previous start.
func (notice *turnWaitNotice) start(ctx context.Context, delay time.Duration, publish func() error) {
	if notice == nil {
		return
	}
	notice.mu.Lock()
	defer notice.mu.Unlock()
	if notice.done || notice.timer != nil {
		return
	}
	notice.timer = time.AfterFunc(delay, func() {
		notice.mu.Lock()
		defer notice.mu.Unlock()
		if notice.done || ctx.Err() != nil {
			return
		}
		notice.done = true
		notice.err = publish()
	})
}

// finish prevents any later notice, waiting for one that is being published,
// and returns that notice's publication error once.
func (notice *turnWaitNotice) finish() error {
	if notice == nil {
		return nil
	}
	notice.mu.Lock()
	defer notice.mu.Unlock()
	notice.done = true
	if notice.timer != nil {
		notice.timer.Stop()
	}
	err := notice.err
	notice.err = nil
	return err
}

func (chatModel *streamingChatModel) publishWaitNotice(state *runState, textField string, notice *ToolWaitNotice) error {
	text := notice.Messages[rand.IntN(len(notice.Messages))] + " "
	for _, output := range chatModel.published {
		if output.Field == textField && output.MIMEType == "text/plain" {
			if err := state.emit(output, text); err != nil {
				return err
			}
		}
	}
	return nil
}
