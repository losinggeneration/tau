package sdk

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	sessionpkg "github.com/losinggeneration/tau/agent/session"
	"github.com/losinggeneration/tau/ai"
)

// NextPromptSuggester guesses what the user will type next.
type NextPromptSuggester interface {
	// SuggestNextPrompt returns the guess, or "" when there isn't one. It
	// returns ErrSessionBusy while a run is going, and never changes the
	// session.
	SuggestNextPrompt(ctx context.Context) (string, error)
}

const (
	suggestExchanges    = 5
	suggestMessageRunes = 2000
	suggestTimeout      = 30 * time.Second
)

const suggestInstruction = `Predict the next message the user will send in this conversation. Write it the way they write their replies in the conversation above: same length, tone, capitalization and punctuation. Reply with only that message, no quotes or preamble. If you can't predict it with confidence, reply with nothing.`

// SuggestNextPrompt asks the session's model for the user's likely next
// prompt. It needs two typed prompts to go on. The question runs as a side
// query: nothing is written to the session, no events fire, and usage goes
// only to the global usage log.
func (s *agentSession) SuggestNextPrompt(ctx context.Context) (string, error) {
	s.mu.Lock()
	closed, busy, writer := s.closed, s.cancelFn != nil || s.agent.State().IsStreaming, s.sessionWriter
	s.mu.Unlock()
	if closed {
		return "", errors.New("session closed")
	}
	if busy {
		return "", ErrSessionBusy
	}
	if writer == nil {
		return "", nil
	}
	reader, err := sessionpkg.ReadFile(writer.Path())
	if err != nil {
		return "", fmt.Errorf("read session: %w", err)
	}
	exchanges := reader.Exchanges()
	if len(exchanges) < 2 {
		return "", nil
	}

	ctx, cancel := context.WithTimeout(ctx, suggestTimeout)
	defer cancel()
	model, level, err := s.directModel(ctx)
	if err != nil {
		return "", fmt.Errorf("suggestion model: %w", err)
	}
	client, err := s.getClient(model)
	if err != nil {
		return "", fmt.Errorf("get AI client: %w", err)
	}
	opts, err := s.compactionCompletionOptions(ctx, model, level)
	if err != nil {
		return "", fmt.Errorf("suggestion request options: %w", err)
	}
	msg, err := ai.AskSide(ctx, client, model, nextPromptQuery(s.id, exchanges), opts...)
	if msg != nil && hasUsage(msg.Usage) {
		s.logUsage(sessionpkg.NormalizeUsage(msg.Usage), model.ID)
	}
	if err != nil {
		return "", fmt.Errorf("suggestion: %w", err)
	}
	return suggestionText(msg), nil
}

// nextPromptQuery shows the last few exchanges, then the first prompt as a
// sample of how the user writes when they start something.
func nextPromptQuery(sessionID string, exchanges []sessionpkg.Exchange) ai.SideQuery {
	var t strings.Builder
	for i, e := range exchanges[max(0, len(exchanges)-suggestExchanges):] {
		if i > 0 {
			t.WriteString("\n\n")
		}
		t.WriteString("User: " + truncateText(e.Prompt, suggestMessageRunes))
		if e.Reply != "" {
			t.WriteString("\n\nAssistant: " + truncateText(e.Reply, suggestMessageRunes))
		}
	}
	question := "Original request (shows writing style only, not how this user replies):\n" +
		truncateText(exchanges[0].Prompt, suggestMessageRunes) + "\n\n" + suggestInstruction
	return ai.SideQuery{SessionID: sessionID, Transcript: t.String(), Question: question}
}

// suggestionText keeps a reply only when it finished cleanly as plain text.
func suggestionText(msg *ai.AssistantMessage) string {
	if msg == nil || msg.StopReason == ai.StopReasonError || msg.StopReason == ai.StopReasonAborted || msg.StopReason == ai.StopReasonLength {
		return ""
	}
	var b strings.Builder
	for _, block := range msg.Content {
		switch block.Type {
		case ai.ContentBlockToolCall:
			return ""
		case ai.ContentBlockText:
			b.WriteString(block.Text)
		}
	}
	return strings.TrimSpace(b.String())
}
