package main

import (
	"errors"
	"flag"
	"strings"
	"testing"
)

func TestSubcommandHelpPrintsFlags(t *testing.T) {
	out, err := captureStdout(t, func() error { return run([]string{"list", "--help"}) })
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("expected flag.ErrHelp, got %v", err)
	}
	if !strings.Contains(out, "Usage: bossman list") || !strings.Contains(out, "--limit") {
		t.Fatalf("unexpected help output: %q", out)
	}
}
