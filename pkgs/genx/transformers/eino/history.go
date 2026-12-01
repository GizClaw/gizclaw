package eino

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/GizClaw/gizclaw-go/pkgs/store/memory"
	"github.com/cloudwego/eino/schema"
)

type conversationHistory struct {
	config                *HistoryConfig
	mu                    sync.Mutex
	live                  []*schema.Message
	liveAfterInterruption int
}

func (history *conversationHistory) load(ctx context.Context, excludeTurnID ...string) ([]*schema.Message, error) {
	messages, _, err := history.snapshot(ctx, excludeTurnID...)
	return messages, err
}

func (history *conversationHistory) snapshot(ctx context.Context, excludeTurnID ...string) ([]*schema.Message, int, error) {
	if history.config == nil || history.config.Store == nil {
		history.mu.Lock()
		defer history.mu.Unlock()
		start := max(0, len(history.live)-history.limit())
		return cloneMessages(history.live[start:]), max(0, history.liveAfterInterruption-start), nil
	}
	query := memory.HistoryQuery{ConversationID: history.config.Scope, Limit: history.config.Limit, Descending: true}
	if len(excludeTurnID) != 0 {
		query.ExcludeTurnID = excludeTurnID[0]
	}
	page, err := history.config.Store.Query(ctx, query)
	if err != nil {
		return nil, 0, fmt.Errorf("eino: load History: %w", err)
	}
	if len(page.Entries) > query.Limit {
		return nil, 0, fmt.Errorf("eino: History reader exceeded the query limit")
	}
	messages := make([]*schema.Message, 0, len(page.Entries))
	afterInterruption := 0
	for _, entry := range slices.Backward(page.Entries) {
		if entry.ConversationID != query.ConversationID {
			return nil, 0, fmt.Errorf("eino: History reader returned another conversation")
		}
		hasText := strings.TrimSpace(entry.Text) != ""
		if hasText {
			switch entry.Role {
			case memory.RoleUser:
				messages = append(messages, schema.UserMessage(entry.Text))
			case memory.RoleAssistant:
				messages = append(messages, schema.AssistantMessage(entry.Text, nil))
			default:
				return nil, 0, fmt.Errorf("eino: unsupported History role %q", entry.Role)
			}
		}
		// An opaque user turn might also have closed an older request.
		if entry.Interrupted || (entry.Role == memory.RoleUser && !hasText) {
			afterInterruption = len(messages)
		}
	}
	return messages, afterInterruption, nil
}

// toolHistory keeps the conversational context after the last unanswered
// turn. A prior user-only record can represent either an already dispatched
// operation or a cancellation whose reply was lost.
func toolHistory(messages []*schema.Message) []*schema.Message {
	start := 0
	unanswered := false
	for index, message := range messages {
		switch message.Role {
		case schema.User:
			if unanswered {
				start = index
			}
			unanswered = true
		case schema.Assistant:
			unanswered = false
		}
	}
	if unanswered {
		return nil
	}
	return messages[start:]
}

func (history *conversationHistory) append(_ context.Context, messages []*schema.Message, failed bool) error {
	// A supplied reader is authoritative. Never create a second durable history.
	if history.config != nil && history.config.Store != nil {
		return nil
	}
	history.mu.Lock()
	defer history.mu.Unlock()
	history.live = append(history.live, cloneMessages(messages)...)
	if failed {
		history.liveAfterInterruption = len(history.live)
	}
	if start := len(history.live) - history.limit(); start > 0 {
		history.live = slices.Clone(history.live[start:])
		history.liveAfterInterruption = max(0, history.liveAfterInterruption-start)
	}
	return nil
}

func (history *conversationHistory) limit() int {
	if history.config != nil {
		return history.config.Limit
	}
	return 50
}
