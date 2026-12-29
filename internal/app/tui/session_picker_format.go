package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/sdk"
)

// SessionKey names info in a history picker: its ID, or
// "<machine>:<ID>" for a session saved on another machine than the one
// the list is for, since two machines can hold the same ID.
func SessionKey(info sdk.SessionInfo) string {
	if info.Node == "" {
		return info.ID
	}
	return info.Node + ":" + info.ID
}

// SplitSessionKey returns the machine a SessionKey or a typed /resume
// reference names, empty for the list's own, and the session ID or prefix.
// Neither node names nor session IDs contain a colon.
func SplitSessionKey(key string) (node, ref string) {
	node, ref, found := strings.Cut(key, ":")
	if !found {
		return "", key
	}
	return node, ref
}

// sessionMachineLabel names node, the machine a listed session is saved on
// when it isn't the list's own.
func sessionMachineLabel(node string) string {
	if node == coord.LocalNodeName {
		return "this machine"
	}
	return sanitizeStatus(node)
}

func sessionInfoDisplayPrompt(info sdk.SessionInfo) string {
	title := sessionInfoTitle(info)
	if info.Node == "" {
		return title
	}
	return sessionMachineLabel(info.Node) + " · " + title
}

// sessionInfoTitle names info by its first prompt or name. Both can come
// from another machine's store, so they are cleaned for the terminal.
func sessionInfoTitle(info sdk.SessionInfo) string {
	if prompt := sanitizeStatus(info.FirstPrompt); prompt != "" {
		return prompt
	}
	if name := sanitizeStatus(info.Name); name != "" {
		return name
	}
	return "(unnamed)"
}

func sessionInfoDisplayMeta(info sdk.SessionInfo) string {
	status := sanitizeStatus(info.Status)
	if status == "" {
		status = "waiting"
	}
	model := sanitizeStatus(info.Model)
	parts := []string{status, fmt.Sprintf("%d", info.MessageCount), relativeSessionTime(sessionInfoTime(info))}
	if model != "" {
		parts = append(parts, model)
	}
	if cwd := sanitizeStatus(info.CWD); cwd != "" {
		parts = append(parts, cwd)
	}
	if from := sanitizeStatus(info.ParentNode); from != "" {
		parts = append(parts, "copied from "+from)
	}
	return strings.Join(parts, " ")
}

func sessionInfoTime(info sdk.SessionInfo) string {
	if info.LastModified != "" {
		return info.LastModified
	}
	return info.Created
}

func relativeSessionTime(created string) string {
	t, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		if len(created) >= 10 {
			return created[:10]
		}
		return created
	}
	d := time.Since(t)
	if d < 0 {
		d = 0
	}
	minute := time.Minute
	hour := time.Hour
	day := 24 * hour
	week := 7 * day
	month := 30 * day
	year := 365 * day
	switch {
	case d < minute:
		return "now"
	case d < hour:
		return fmt.Sprintf("%dm", int(d/minute))
	case d < day:
		return fmt.Sprintf("%dh", int(d/hour))
	case d < week:
		return fmt.Sprintf("%dd", int(d/day))
	case d < month:
		return fmt.Sprintf("%dw", int(d/week))
	case d < year:
		return fmt.Sprintf("%dmo", int(d/month))
	default:
		return fmt.Sprintf("%dy", int(d/year))
	}
}
