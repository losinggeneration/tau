package server

import (
	"fmt"
	"os"
	"testing"

	"github.com/losinggeneration/tau/internal/testenv"
)

func TestMain(m *testing.M) {
	root, err := testenv.Sandbox()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox server tests: %v\n", err)
		os.Exit(1)
	}

	code := m.Run()

	if err := os.RemoveAll(root); err != nil {
		fmt.Fprintf(os.Stderr, "remove server test sandbox: %v\n", err)
		code = 1
	}
	os.Exit(code)
}
