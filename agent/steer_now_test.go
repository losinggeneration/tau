package agent

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/losinggeneration/tau/ai"
	"github.com/stretchr/testify/require"
)

func replyText(text string) ai.AssistantMessage {
	return ai.AssistantMessage{Role: "assistant", Content: []ai.ContentBlock{{Type: ai.ContentBlockText, Text: text}}, StopReason: ai.StopReasonStop}
}

func lastUserText(prompt *ai.Context) string {
	for i := len(prompt.Messages) - 1; i >= 0; i-- {
		if m := prompt.Messages[i]; m.Role == "user" {
			if text, ok := m.Content.(string); ok {
				return text
			}
			blocks, _ := m.Content.([]ai.ContentBlock)
			if len(blocks) > 0 {
				return blocks[0].Text
			}
		}
	}
	return ""
}

func TestSteerNowStopsTheReplyAndKeepsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var prompts []string
		a, err := New(NewConfig(WithModel(&ai.Model{ID: "m", Provider: ai.ProviderOpenAI}), WithClientFactory(func(*ai.Model) (ai.Client, error) {
			return stubClient{stream: func(ctx context.Context, _ *ai.Model, prompt *ai.Context, handler ai.EventHandler, _ ...ai.Option) error {
				prompts = append(prompts, lastUserText(prompt))
				if len(prompts) > 1 {
					handler(ctx, ai.Done{Reason: ai.StopReasonStop, Message: replyText("ok")})
					return nil
				}
				partial := ai.AssistantMessage{Role: "assistant", Content: []ai.ContentBlock{{Type: ai.ContentBlockText, Text: "half"}}}
				handler(ctx, ai.Start{Partial: partial})
				<-ctx.Done()
				handler(ctx, ai.StreamError{Err: ctx.Err(), Msg: partial})
				return nil
			}}, nil
		})))
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- a.Prompt(t.Context(), NewUserMessage("hi")) }()
		synctest.Wait()
		a.SteerNow(NewUserMessage("now"))
		synctest.Wait()
		require.NoError(t, <-done)

		require.Equal(t, []string{"hi", "now"}, prompts)
		messages := a.Messages()
		require.Len(t, messages, 4)
		stopped := messages[1]
		require.Equal(t, ai.StopReasonAborted, stopped.StopReason)
		require.Equal(t, errSteerNow.Error(), stopped.ErrorMessage)
		require.Equal(t, "half", messageText(stopped))
		require.Equal(t, "now", messageText(messages[2]))
		require.Equal(t, "ok", messageText(messages[3]))
	})
}

func TestSteerNowLetsTheRunningToolFinish(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		name := "sequential"
		if parallel {
			name = "parallel"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				var ran []string
				var a *Agent
				calls := []ai.ContentBlock{
					{Type: "toolCall", ID: "1", Name: "slow", Arguments: json.RawMessage(`{}`)},
					{Type: "toolCall", ID: "2", Name: "fast", Arguments: json.RawMessage(`{}`)},
				}
				var requests int
				slow := Tool{Name: "slow", Parameters: map[string]any{}, Execute: func(ToolContext) (*ToolResult, error) {
					ran = append(ran, "slow")
					<-release
					return &ToolResult{Content: "slow done"}, nil
				}}
				fast := Tool{Name: "fast", Parameters: map[string]any{}, Execute: func(ToolContext) (*ToolResult, error) {
					ran = append(ran, "fast")
					return &ToolResult{Content: "fast done"}, nil
				}}
				config := Config{
					Model: &ai.Model{ID: "m"},
					Tools: []Tool{slow, fast},
					ClientFactory: func(*ai.Model) (ai.Client, error) {
						return stubClient{stream: func(ctx context.Context, _ *ai.Model, prompt *ai.Context, handler ai.EventHandler, _ ...ai.Option) error {
							requests++
							msg := replyText("done")
							if requests == 1 {
								msg = ai.AssistantMessage{Role: "assistant", Content: calls, StopReason: ai.StopReasonToolUse}
								if parallel {
									// Both start together, so the steer lands while slow runs.
									msg.Content = calls[:1]
								}
							}
							handler(ctx, ai.Done{Message: msg})
							return nil
						}}, nil
					},
				}
				if parallel {
					config.Capabilities = ai.Capabilities{ParallelToolCalls: true}
				}
				a, err := New(config)
				require.NoError(t, err)
				done := make(chan error, 1)
				go func() { done <- a.Prompt(t.Context(), NewUserMessage("hi")) }()
				synctest.Wait()
				require.Equal(t, []string{"slow"}, ran)
				a.SteerNow(NewUserMessage("now"))
				close(release)
				synctest.Wait()
				require.NoError(t, <-done)

				require.Equal(t, []string{"slow"}, ran, "a tool that hadn't started must not run")
				var results []string
				for _, m := range a.Messages() {
					if m.Role == RoleTool {
						results = append(results, messageText(m))
					}
				}
				want := []string{"slow done"}
				if !parallel {
					want = append(want, skippedForSteerNow().Content)
				}
				require.Equal(t, want, results)
				messages := a.Messages()
				require.Equal(t, "now", messageText(messages[len(messages)-2]))
			})
		})
	}
}

func TestSteerNowSkipsParallelCallsThatHaveNotStarted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran int
		var a *Agent
		tool := Tool{Name: "t", Parameters: map[string]any{}, Execute: func(ToolContext) (*ToolResult, error) {
			ran++
			return &ToolResult{Content: "ran"}, nil
		}}
		var requests int
		a, err := New(Config{
			Model:        &ai.Model{ID: "m"},
			Tools:        []Tool{tool},
			Capabilities: ai.Capabilities{ParallelToolCalls: true},
			// The steer arrives while the second call is being prepared.
			BeforeToolCall: func(_ context.Context, call ToolCallContext) (BeforeToolCallResult, error) {
				if call.ToolCallID == "2" {
					a.SteerNow(NewUserMessage("now"))
				}
				return BeforeToolCallResult{}, nil
			},
			ClientFactory: func(*ai.Model) (ai.Client, error) {
				return stubClient{stream: func(ctx context.Context, _ *ai.Model, _ *ai.Context, handler ai.EventHandler, _ ...ai.Option) error {
					requests++
					msg := replyText("done")
					if requests == 1 {
						msg = ai.AssistantMessage{Role: "assistant", StopReason: ai.StopReasonToolUse, Content: []ai.ContentBlock{
							{Type: "toolCall", ID: "1", Name: "t", Arguments: json.RawMessage(`{}`)},
							{Type: "toolCall", ID: "2", Name: "t", Arguments: json.RawMessage(`{}`)},
							{Type: "toolCall", ID: "3", Name: "t", Arguments: json.RawMessage(`{}`)},
						}}
					}
					handler(ctx, ai.Done{Message: msg})
					return nil
				}}, nil
			},
		})
		require.NoError(t, err)
		require.NoError(t, a.Prompt(t.Context(), NewUserMessage("hi")))
		require.Zero(t, ran)
		var skipped int
		for _, m := range a.Messages() {
			if m.Role == RoleTool && messageText(m) == skippedForSteerNow().Content {
				skipped++
			}
		}
		require.Equal(t, 3, skipped)
	})
}

func TestSteerNowRetriesAUsageLimitWithTheMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var prompts []string
		a, err := New(NewConfig(WithModel(&ai.Model{ID: "m", Provider: ai.ProviderOpenAI}), WithClientFactory(func(*ai.Model) (ai.Client, error) {
			return stubClient{stream: func(ctx context.Context, _ *ai.Model, prompt *ai.Context, handler ai.EventHandler, _ ...ai.Option) error {
				prompts = append(prompts, lastUserText(prompt))
				if len(prompts) == 1 {
					return &ai.CodexUsageLimitError{StatusCode: 429, ResetsAt: time.Now().Add(time.Hour)}
				}
				handler(ctx, ai.Done{Reason: ai.StopReasonStop, Message: replyText("ok")})
				return nil
			}}, nil
		})))
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- a.Prompt(t.Context(), NewUserMessage("hi")) }()
		synctest.Wait()
		a.SteerNow(NewUserMessage("now"))
		synctest.Wait()
		require.NoError(t, <-done)
		require.Equal(t, []string{"hi", "now"}, prompts)
	})
}

func TestSteerNowGoesAheadOfAPausedQueue(t *testing.T) {
	a, err := New(Config{Model: &ai.Model{ID: "m"}})
	require.NoError(t, err)
	a.Steer(NewUserMessage("queued"))
	require.NoError(t, a.PauseQueue(QueueSteering))
	a.FollowUp(NewUserMessage("later"))
	_, followUp := a.QueuedMessages()
	taken, ok := a.TakeQueuedMessage(followUp[0].ID)
	require.True(t, ok)
	require.Equal(t, "later", messageText(taken))
	_, ok = a.TakeQueuedMessage(followUp[0].ID)
	require.False(t, ok)

	a.SteerNow(NewUserMessage("now"))
	messages, steering := a.drainNext()
	require.True(t, steering)
	require.Equal(t, "now", messageText(messages[0]))
	require.Len(t, messages, 1)
	steeringQueue, _ := a.QueuedMessages()
	require.Len(t, steeringQueue, 1, "the regular queue keeps its message")

	a.SteerNow(NewUserMessage("leftover"))
	require.True(t, a.RequeueSteerNow())
	require.False(t, a.HasSteerNow())
	steeringQueue, _ = a.QueuedMessages()
	require.Equal(t, "leftover", messageText(steeringQueue[0].Message))
	require.Equal(t, "queued", messageText(steeringQueue[1].Message))
}

func TestSteerNowAfterTheReplyFinishedSkipsItsTools(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var a *Agent
		var ran bool
		var prompts []string
		tool := Tool{Name: "t", Parameters: map[string]any{}, Execute: func(ToolContext) (*ToolResult, error) {
			ran = true
			return &ToolResult{Content: "ran"}, nil
		}}
		a, err := New(Config{
			Model: &ai.Model{ID: "m"},
			Tools: []Tool{tool},
			ClientFactory: func(*ai.Model) (ai.Client, error) {
				return stubClient{stream: func(ctx context.Context, _ *ai.Model, prompt *ai.Context, handler ai.EventHandler, _ ...ai.Option) error {
					prompts = append(prompts, lastUserText(prompt))
					if len(prompts) > 1 {
						handler(ctx, ai.Done{Message: replyText("ok")})
						return nil
					}
					handler(ctx, ai.Done{Message: ai.AssistantMessage{Role: "assistant", StopReason: ai.StopReasonToolUse, Content: []ai.ContentBlock{
						{Type: "toolCall", ID: "1", Name: "t", Arguments: json.RawMessage(`{}`)},
					}}})
					// The stop lands while the provider is still cleaning up.
					a.SteerNow(NewUserMessage("now"))
					return nil
				}}, nil
			},
		})
		require.NoError(t, err)
		require.NoError(t, a.Prompt(t.Context(), NewUserMessage("hi")))
		require.False(t, ran)
		require.Equal(t, []string{"hi", "now"}, prompts)
		messages := a.Messages()
		messages = messages[len(messages)-4:]
		require.Equal(t, ai.StopReasonToolUse, messages[0].StopReason, "a finished reply isn't marked aborted")
		require.Equal(t, skippedForSteerNow().Content, messageText(messages[1]))
		require.Equal(t, "now", messageText(messages[2]))
	})
}
