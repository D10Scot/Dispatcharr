package relaytest

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// TestStandIn is this package's own trampoline, the shape every package uses.
func TestStandIn(_ *testing.T) { Trampoline() }

// TestIsStandInPlainInvocation: an ordinary test run is not the stand-in.
func TestIsStandInPlainInvocation(t *testing.T) {
	if IsStandIn() {
		t.Fatalf("IsStandIn() true in a plain test run")
	}
	if StandInArgs() != nil {
		t.Fatalf("StandInArgs() = %v in a plain test run, want nil", StandInArgs())
	}
}

// TestIsStandInLaunchedByBuilder: a process started from StandInCommand's
// (command, argv) is the stand-in and runs it (here `-i pipe:0`, a copy of
// stdin to stdout), which also proves the command resolves to the test binary.
func TestIsStandInLaunchedByBuilder(t *testing.T) {
	command, argv := StandInCommand("-i", "pipe:0")
	cmd := exec.CommandContext(t.Context(), command, argv...)
	cmd.Stdin = strings.NewReader("ping")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("stand-in child failed: %v", err)
	}
	if string(out) != "ping" {
		t.Fatalf("stand-in child wrote %q, want %q (it ran as ordinary tests, not as the stand-in)", out, "ping")
	}
}

// TestHalfLaunchedChildStopsLoudly: the builder's run pattern without its "--"
// marker must exit 98 naming the stand-in, never return quietly as a pass.
func TestHalfLaunchedChildStopsLoudly(t *testing.T) {
	command, _ := StandInCommand()
	cmd := exec.CommandContext(t.Context(), command, standInRunPattern)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 98 {
		t.Fatalf("half-launched child: err=%v, want exit 98; output %q", err, out)
	}
	if !strings.Contains(string(out), "stand-in") {
		t.Fatalf("half-launched child output %q does not name the stand-in", out)
	}
}
