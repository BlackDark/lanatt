package main

import (
	"errors"
	"strings"
	"testing"

	"lanatt/internal/hook"
)

func TestCLIRejectsUnexpectedArgs(t *testing.T) {
	cases := map[string]func() error{
		"daemon": func() error { return runDaemon([]string{"extra"}) },
		"claims": func() error { return runClaims([]string{"extra"}) },
		"hook":   func() error { return runHook([]string{"create", "extra"}) },
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			err := run()
			if err == nil || !strings.Contains(err.Error(), "unexpected arguments") {
				t.Fatalf("got %v, want unexpected arguments error", err)
			}
		})
	}
}

func TestRunHookRequiresStage(t *testing.T) {
	if err := runHook(nil); !errors.Is(err, hook.ErrUsage) {
		t.Fatalf("got %v, want ErrUsage", err)
	}
}
