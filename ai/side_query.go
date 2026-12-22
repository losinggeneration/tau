package ai

import "context"

// SideQuery is a one-off question about a conversation that must leave the
// conversation as it was.
type SideQuery struct {
	// SessionID names the conversation. A client that keeps conversation
	// state for it may reuse that state, but must not change it.
	SessionID string
	// Transcript is a short text view of the conversation, for clients that
	// can't reuse the conversation itself.
	Transcript string
	// Question is what to answer. It follows the transcript or the reused
	// conversation.
	Question string
}

// SideQuerier is a Client that answers side queries itself, for example by
// forking a conversation it keeps server-side.
type SideQuerier interface {
	SideQuery(ctx context.Context, model *Model, q SideQuery, opts ...Option) (*AssistantMessage, error)
}

// AskSide answers q with the client's own SideQuery when it has one. Otherwise
// it makes one Complete call over the transcript with no tools and no session
// ID, so nothing a provider keeps for the session sees the question.
func AskSide(ctx context.Context, client Client, model *Model, q SideQuery, opts ...Option) (*AssistantMessage, error) {
	if s, ok := client.(SideQuerier); ok {
		return s.SideQuery(ctx, model, q, opts...)
	}
	prompt := &Context{Messages: []Message{{Role: "user", Content: q.Transcript + "\n\n" + q.Question}}}
	return client.Complete(ctx, model, prompt, append(opts, WithSessionID(""))...)
}
