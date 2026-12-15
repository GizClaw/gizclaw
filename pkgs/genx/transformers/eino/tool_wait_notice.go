package eino

import (
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

func (notice ToolWaitNotice) valid() bool {
	switch notice.Scope {
	case "", ToolWaitNoticeScopeCall, ToolWaitNoticeScopeTurn:
	default:
		return false
	}
	aliases := notice.AdditionalToolAliases
	if aliases != nil && (len(aliases) == 0 || len(aliases) > 15) {
		return false
	}
	for i, alias := range aliases {
		if !validToolNoticeAlias(alias) || alias == notice.ToolAlias || slices.Contains(aliases[:i], alias) {
			return false
		}
	}
	return notice.Delay >= 100*time.Millisecond && notice.Delay <= 10*time.Second &&
		validToolNotice(notice.ToolAlias, notice.Messages)
}

func (notice ToolWaitNotice) matches(alias string) bool {
	return alias == notice.ToolAlias || slices.Contains(notice.AdditionalToolAliases, alias)
}

func validToolNoticeAlias(alias string) bool {
	return alias != "" && alias == strings.TrimSpace(alias) && utf8.RuneCountInString(alias) <= 256
}

func validToolNotice(alias string, messages []string) bool {
	if !validToolNoticeAlias(alias) || len(messages) < 1 || len(messages) > 8 {
		return false
	}
	for _, message := range messages {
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
// finish waits for a notice already being published, so the notice is
// published whole before reply text or not at all. The lock guards only the
// state transitions; publication and waiting happen outside it. A nil receiver
// is inactive.
type turnWaitNotice struct {
	mu    sync.Mutex
	timer *time.Timer
	// closed prevents any later notice once one fired or finish ran.
	closed bool
	// publishing is closed when an in-flight notice publication ends.
	publishing chan struct{}
	err        error
}

// start arms the timer once. It does nothing after finish or a previous start.
func (notice *turnWaitNotice) start(ctx context.Context, delay time.Duration, publish func() error) {
	if notice == nil {
		return
	}
	notice.mu.Lock()
	if !notice.closed && notice.timer == nil {
		notice.timer = time.AfterFunc(delay, func() { notice.fire(ctx, publish) })
	}
	notice.mu.Unlock()
}

func (notice *turnWaitNotice) fire(ctx context.Context, publish func() error) {
	notice.mu.Lock()
	if notice.closed || ctx.Err() != nil {
		notice.mu.Unlock()
		return
	}
	notice.closed = true
	published := make(chan struct{})
	notice.publishing = published
	notice.mu.Unlock()

	err := publish()

	notice.mu.Lock()
	notice.err = err
	notice.publishing = nil
	notice.mu.Unlock()
	close(published)
}

// finish prevents any later notice, waits for one that is being published,
// and returns that notice's publication error once.
func (notice *turnWaitNotice) finish() error {
	if notice == nil {
		return nil
	}
	notice.mu.Lock()
	notice.closed = true
	if notice.timer != nil {
		notice.timer.Stop()
	}
	published := notice.publishing
	notice.mu.Unlock()
	if published != nil {
		<-published
	}
	notice.mu.Lock()
	err := notice.err
	notice.err = nil
	notice.mu.Unlock()
	return err
}

func (chatModel *streamingChatModel) publishToolNotice(state *runState, textField string, messages []string) error {
	text := messages[rand.IntN(len(messages))] + " "
	for _, output := range chatModel.published {
		if output.Field == textField && output.MIMEType == "text/plain" {
			if err := state.emit(output, text); err != nil {
				return err
			}
		}
	}
	return nil
}
