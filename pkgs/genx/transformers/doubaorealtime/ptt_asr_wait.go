package doubaorealtime

import (
	"fmt"
	"sync"
	"time"
)

const pttASRFinalizationTimeout = 8 * time.Second

type pttASRTimeout struct {
	sentAt time.Time
	after  time.Duration
}

func (timeout *pttASRTimeout) Error() string {
	return fmt.Sprintf("ASREnded (459) missing %s after EndASR (400) at %s", timeout.after, timeout.sentAt.UTC().Format(time.RFC3339Nano))
}

func (*pttASRTimeout) PublicError() (string, string, bool) {
	return "ASR_FINALIZATION_TIMEOUT", "Speech recognition timed out. Please try again.", true
}

type pttASRWait struct {
	mu         sync.Mutex
	generation uint64
	timer      *time.Timer
	expired    *pttASRTimeout
}

func (wait *pttASRWait) begin(generation uint64) {
	wait.mu.Lock()
	defer wait.mu.Unlock()
	wait.generation = generation
}

func (wait *pttASRWait) pending(fallback uint64) uint64 {
	wait.mu.Lock()
	defer wait.mu.Unlock()
	if wait.generation != 0 {
		return wait.generation
	}
	return fallback
}

func (wait *pttASRWait) sent(generation uint64, timeout time.Duration, closeSession func()) {
	wait.mu.Lock()
	defer wait.mu.Unlock()
	if wait.generation != generation {
		return
	}
	sentAt := time.Now()
	wait.timer = time.AfterFunc(timeout, func() {
		wait.mu.Lock()
		if wait.generation != generation || wait.timer == nil {
			wait.mu.Unlock()
			return
		}
		wait.expired = &pttASRTimeout{sentAt: sentAt, after: timeout}
		wait.timer = nil
		wait.mu.Unlock()
		closeSession()
	})
}

func (wait *pttASRWait) finish() uint64 {
	wait.mu.Lock()
	defer wait.mu.Unlock()
	if wait.expired != nil {
		return 0
	}
	generation := wait.generation
	wait.generation = 0
	wait.stopTimerLocked()
	return generation
}

func (wait *pttASRWait) stop() *pttASRTimeout {
	wait.mu.Lock()
	defer wait.mu.Unlock()
	wait.stopTimerLocked()
	return wait.expired
}

func (wait *pttASRWait) stopTimerLocked() {
	if wait.timer != nil {
		wait.timer.Stop()
		wait.timer = nil
	}
}
