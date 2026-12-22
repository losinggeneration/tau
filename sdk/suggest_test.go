package sdk

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sessionpkg "github.com/losinggeneration/tau/agent/session"
	"github.com/losinggeneration/tau/ai"
)

func newSuggestSession(t *testing.T, prompts ...string) (*agentSession, *recordingProvider) {
	t.Helper()
	provider, model := registerRecordingProvider(t, "done")
	rt, err := NewRuntime(RuntimeOptions{
		Settings:        &ai.Settings{},
		SessionsDir:     t.TempDir(),
		CredentialStore: &mockCredStore{getCred: ai.NewAPIKeyCredential("key")},
		ExplicitModel:   model,
	})
	require.NoError(t, err)
	sess, err := rt.NewSession(testContext(t), SessionOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sess.Close(testContext(t))) })
	for _, p := range prompts {
		events, err := sess.Send(testContext(t), Message{Text: p})
		require.NoError(t, err)
		collectSessionEvents(t, events)
	}
	return sess.(*agentSession), provider
}

func TestSuggestNextPrompt(t *testing.T) {
	t.Run("one exchange asks nothing", func(t *testing.T) {
		s, provider := newSuggestSession(t, "fix the bug")
		before := provider.LastPrompt()
		got, err := s.SuggestNextPrompt(testContext(t))
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Same(t, before, provider.LastPrompt(), "the model was called")
	})

	t.Run("asks over the transcript and leaves the session alone", func(t *testing.T) {
		s, provider := newSuggestSession(t, "fix the bug", "now add tests")
		path := s.sessionWriter.Path()
		saved, err := os.ReadFile(path)
		require.NoError(t, err)
		provider.responseText = "  run them  \n"

		got, err := s.SuggestNextPrompt(testContext(t))
		require.NoError(t, err)
		assert.Equal(t, "run them", got)

		prompt := provider.LastPrompt()
		require.Len(t, prompt.Messages, 1)
		text, ok := prompt.Messages[0].Content.(string)
		require.True(t, ok, "content = %T", prompt.Messages[0].Content)
		assert.Contains(t, text, "User: fix the bug")
		assert.Contains(t, text, "User: now add tests\n\nAssistant: done")
		assert.Contains(t, text, "Original request")
		assert.Empty(t, prompt.Tools)
		assert.Empty(t, provider.CompleteOptions().SessionID)

		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, string(saved), string(after), "the session file changed")
		assert.Len(t, s.GetMessages(), 4)
	})

	t.Run("busy session", func(t *testing.T) {
		s, _ := newSuggestSession(t, "fix the bug", "now add tests")
		s.mu.Lock()
		s.cancelFn = func() {}
		s.mu.Unlock()
		defer func() { s.mu.Lock(); s.cancelFn = nil; s.mu.Unlock() }()
		_, err := s.SuggestNextPrompt(testContext(t))
		assert.ErrorIs(t, err, ErrSessionBusy)
	})
}

func TestNextPromptQuery(t *testing.T) {
	var exchanges []sessionpkg.Exchange
	for _, p := range []string{"first", "two", "three", "four", "five", "six", "seven"} {
		exchanges = append(exchanges, sessionpkg.Exchange{Prompt: p, Reply: "re " + p})
	}
	exchanges[6].Reply = strings.Repeat("x", 3000)

	q := nextPromptQuery("tau-1", exchanges)
	assert.Equal(t, "tau-1", q.SessionID)
	assert.NotContains(t, q.Transcript, "User: two\n", "only the last five exchanges")
	assert.Contains(t, q.Transcript, "User: three\n\nAssistant: re three")
	assert.Contains(t, q.Transcript, "Assistant: "+strings.Repeat("x", suggestMessageRunes)+"...")
	assert.NotContains(t, q.Transcript, strings.Repeat("x", suggestMessageRunes+1))
	assert.Contains(t, q.Question, "Original request (shows writing style only, not how this user replies):\nfirst")
	assert.NotContains(t, q.Question, "re three", "the style block repeats no transcript")
}

func TestSuggestionText(t *testing.T) {
	text := func(s string) ai.ContentBlock { return ai.ContentBlock{Type: ai.ContentBlockText, Text: s} }
	tests := []struct {
		name string
		msg  *ai.AssistantMessage
		want string
	}{
		{"nil", nil, ""},
		{"trimmed text", &ai.AssistantMessage{StopReason: ai.StopReasonStop, Content: []ai.ContentBlock{text("\n run "), text("it ")}}, "run it"},
		{"tool call", &ai.AssistantMessage{StopReason: ai.StopReasonToolUse, Content: []ai.ContentBlock{text("x"), {Type: ai.ContentBlockToolCall}}}, ""},
		{"cut off", &ai.AssistantMessage{StopReason: ai.StopReasonLength, Content: []ai.ContentBlock{text("half a")}}, ""},
		{"error", &ai.AssistantMessage{StopReason: ai.StopReasonError, Content: []ai.ContentBlock{text("x")}}, ""},
		{"aborted", &ai.AssistantMessage{StopReason: ai.StopReasonAborted, Content: []ai.ContentBlock{text("x")}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, suggestionText(tt.msg))
		})
	}
}
