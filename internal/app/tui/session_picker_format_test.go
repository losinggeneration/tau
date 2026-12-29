package tui

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/losinggeneration/tau/sdk"
)

func TestSessionKeyRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name      string
		info      sdk.SessionInfo
		key       string
		node, ref string
	}{
		{name: "the list's own machine", info: sdk.SessionInfo{ID: "0190a1b2-0000-7000-8000-00000000000a"}, key: "0190a1b2-0000-7000-8000-00000000000a", ref: "0190a1b2-0000-7000-8000-00000000000a"},
		{name: "a node", info: sdk.SessionInfo{ID: "0190a1b2", Node: "n64"}, key: "n64:0190a1b2", node: "n64", ref: "0190a1b2"},
		{name: "this machine from a node's view", info: sdk.SessionInfo{ID: "0190a1b2", Node: "local"}, key: "local:0190a1b2", node: "local", ref: "0190a1b2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.key, SessionKey(tc.info))
			node, ref := SplitSessionKey(tc.key)
			assert.Equal(t, tc.node, node)
			assert.Equal(t, tc.ref, ref)
		})
	}
}
