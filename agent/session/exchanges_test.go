package session

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestExchanges(t *testing.T) {
	user := func(text string) string { return `{"role":"user","content":` + quote(text) + `}` }
	reply := func(text string) string {
		return `{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":` + quote(text) + `}]}`
	}
	toolCall := `{"role":"assistant","content":[{"type":"text","text":"Let me check."},{"type":"toolCall","id":"c1","name":"read","arguments":{}}]}`
	toolResult := `{"role":"toolResult","toolCallId":"c1","toolName":"read","content":[{"type":"text","text":"file"}]}`

	tests := []struct {
		name    string
		entries []string
		want    []Exchange
	}{
		{
			name: "empty",
		},
		{
			name:    "prompt without reply",
			entries: []string{user("fix it")},
			want:    []Exchange{{Prompt: "fix it"}},
		},
		{
			name:    "keeps the turn's last reply, not the narration between tools",
			entries: []string{user("fix it"), toolCall, toolResult, reply("Fixed."), user("commit it"), reply("Committed.")},
			want:    []Exchange{{Prompt: "fix it", Reply: "Fixed."}, {Prompt: "commit it", Reply: "Committed."}},
		},
		{
			name:    "steering after a tool result is not a prompt",
			entries: []string{user("fix it"), toolCall, toolResult, user("use the other file"), reply("Fixed."), user("thanks")},
			want:    []Exchange{{Prompt: "fix it", Reply: "Fixed."}, {Prompt: "thanks"}},
		},
		{
			name: "skips slash commands, skills, custom and empty messages",
			entries: []string{
				user("fix it"), reply("Fixed."),
				`{"role":"user","content":"expanded template","details":{"slashCommand":"review"}}`,
				user(`<skill name="tdd" location="x">body</skill>`),
				`{"role":"user","content":[{"type":"image","data":"x","mimeType":"image/png"}]}`,
				reply("Reviewed."),
				user("ok"),
			},
			want: []Exchange{{Prompt: "fix it", Reply: "Reviewed."}, {Prompt: "ok"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reader{}
			var parent *string
			for _, raw := range tt.entries {
				e := NewMessageEntry(parent, json.RawMessage(raw), nil)
				r.entries = append(r.entries, e)
				parent = &e.ID
			}
			if got := r.Exchanges(); !slices.Equal(got, tt.want) {
				t.Errorf("Exchanges() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestExchangesSurviveCompaction(t *testing.T) {
	r, _, _ := forgetFixture(t)
	want := []Exchange{{Prompt: "1", Reply: "2"}, {Prompt: "3", Reply: "4"}}
	if got := r.Exchanges(); !slices.Equal(got, want) {
		t.Errorf("Exchanges() = %+v, want %+v", got, want)
	}
}

func TestExchangesSkipBash(t *testing.T) {
	prompt := NewMessageEntry(nil, json.RawMessage(`{"role":"user","content":"fix it"}`), nil)
	bash := NewCustomMessageEntry("bashExecution", nil, json.RawMessage(`{"role":"user","customType":"bashExecution","content":"ls"}`))
	bash.ParentID = &prompt.ID
	r := &Reader{entries: []Entry{prompt, bash}}
	want := []Exchange{{Prompt: "fix it"}}
	if got := r.Exchanges(); !slices.Equal(got, want) {
		t.Errorf("Exchanges() = %+v, want %+v", got, want)
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
