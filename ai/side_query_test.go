package ai

import (
	"context"
	"testing"
)

type sideRecorder struct {
	prompt *Context
	opts   *options
}

func (r *sideRecorder) Complete(_ context.Context, _ *Model, prompt *Context, opts ...Option) (*AssistantMessage, error) {
	r.prompt, r.opts = prompt, applyOptions(opts)
	return &AssistantMessage{Content: []ContentBlock{{Type: ContentBlockText, Text: "answer"}}}, nil
}

func (r *sideRecorder) Stream(context.Context, *Model, *Context, EventHandler, ...Option) error {
	return nil
}

type sideOverride struct {
	sideRecorder
	got SideQuery
}

func (o *sideOverride) SideQuery(_ context.Context, _ *Model, q SideQuery, _ ...Option) (*AssistantMessage, error) {
	o.got = q
	return &AssistantMessage{}, nil
}

func TestAskSide(t *testing.T) {
	q := SideQuery{SessionID: "tau-1", Transcript: "User: fix it", Question: "What next?"}

	t.Run("default sends one message without the session", func(t *testing.T) {
		rec := &sideRecorder{}
		if _, err := AskSide(context.Background(), rec, &Model{}, q, WithSessionID("tau-1"), WithMaxTokens(10)); err != nil {
			t.Fatal(err)
		}
		if rec.opts.sessionID != "" {
			t.Errorf("session id = %q, want none so no session state sees the query", rec.opts.sessionID)
		}
		if rec.opts.maxTokens != 10 {
			t.Errorf("other options were dropped: %+v", rec.opts)
		}
		if len(rec.prompt.Messages) != 1 || rec.prompt.Messages[0].Role != "user" || rec.prompt.Messages[0].Content != "User: fix it\n\nWhat next?" {
			t.Errorf("messages = %+v", rec.prompt.Messages)
		}
		if len(rec.prompt.Tools) != 0 {
			t.Errorf("tools = %+v, want none", rec.prompt.Tools)
		}
	})

	t.Run("override takes the whole query", func(t *testing.T) {
		o := &sideOverride{}
		if _, err := AskSide(context.Background(), o, &Model{}, q); err != nil {
			t.Fatal(err)
		}
		if o.got != q || o.prompt != nil {
			t.Errorf("override got %+v, default ran: %v", o.got, o.prompt != nil)
		}
	})
}
