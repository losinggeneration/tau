package session

import (
	"strings"

	"github.com/losinggeneration/tau/ai"
)

// SlashCommandDetail is the Details key on a user message that was expanded
// from a prompt template or skill instead of typed. Its value is the command
// name.
const SlashCommandDetail = "slashCommand"

// Exchange is a prompt the user typed and the agent's last text reply after
// it.
type Exchange struct{ Prompt, Reply string }

// Exchanges returns the prompts the user typed on the active branch, oldest
// first, each with the agent's last text reply before the next one. It reads
// through compactions.
//
// Slash commands, skills, bash and plugin messages aren't typed prompts.
// Neither is steering, a user message right after a tool result, since it may
// not answer the agent. The agent's replies to those still count, so the last
// reply is always what the user saw last.
func (r *Reader) Exchanges() []Exchange {
	var out []Exchange
	var prev MessageRole
	for _, e := range r.AllEntries() {
		if e.Type != EntryTypeMessage {
			continue
		}
		msg := e.ToAgentMessage()
		if msg == nil {
			continue
		}
		switch msg.Role {
		case MessageRoleUser:
			if text := messageText(msg); text != "" && prev != MessageRoleTool && typed(msg, text) {
				out = append(out, Exchange{Prompt: text})
			}
		case MessageRoleAssistant:
			if text := messageText(msg); text != "" && len(out) > 0 {
				out[len(out)-1].Reply = text
			}
		}
		prev = msg.Role
	}
	return out
}

func typed(msg *Message, text string) bool {
	if msg.CustomType != "" || msg.Data != nil || msg.ExcludeFromContext {
		return false
	}
	if details, ok := msg.Details.(map[string]any); ok && details[SlashCommandDetail] != nil {
		return false
	}
	// Skills expanded before SlashCommandDetail existed only show as their
	// wrapper; see artifacts.FormatSkillInvocation.
	return !strings.HasPrefix(text, `<skill name="`)
}

func messageText(msg *Message) string {
	var parts []string
	for _, block := range msg.Content {
		if block.Type == ai.ContentBlockText && strings.TrimSpace(block.Text) != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
