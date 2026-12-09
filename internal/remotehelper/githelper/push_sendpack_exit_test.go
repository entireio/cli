package githelper

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func startShell(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	if runtime.GOOS == goosWindows {
		t.Skip("uses sh and POSIX signals")
	}
	cmd := exec.Command("sh", "-c", script) //nolint:noctx // the test owns cancellation through sendPackExitedEarly
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting sh: %v", err)
	}
	return cmd
}

func TestSendPackExitedEarly_ClassifiesExit(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name         string
		script       string
		ctx          context.Context
		wantNil      bool
		wantSendPack bool
		wantCanceled bool
	}{
		{name: "clean exit", script: "exit 0", ctx: context.Background(), wantNil: true},
		{name: "non-zero exit is a refusal", script: "exit 3", ctx: context.Background(), wantSendPack: true},
		{name: "killed by signal", script: "kill -KILL $$", ctx: context.Background()},
		{name: "cancelled context", script: "exit 3", ctx: cancelled, wantCanceled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sp := startShell(t, tt.script)
			err := sendPackExitedEarly(tt.ctx, sp, time.Minute)
			if tt.wantNil {
				if err != nil {
					t.Fatalf("sendPackExitedEarly = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("sendPackExitedEarly = nil, want an error")
			}
			if got := errors.Is(err, ErrSendPackFailed); got != tt.wantSendPack {
				t.Errorf("errors.Is(%v, ErrSendPackFailed) = %v, want %v", err, got, tt.wantSendPack)
			}
			if got := errors.Is(err, context.Canceled); got != tt.wantCanceled {
				t.Errorf("errors.Is(%v, context.Canceled) = %v, want %v", err, got, tt.wantCanceled)
			}
		})
	}
}

func TestSendPackExitedEarly_KillsAndReapsAfterGrace(t *testing.T) {
	t.Parallel()
	sp := startShell(t, "exec sleep 30")

	start := time.Now()
	if err := sendPackExitedEarly(context.Background(), sp, 50*time.Millisecond); err != nil {
		t.Fatalf("sendPackExitedEarly = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("sendPackExitedEarly took %v, want it bounded by the grace period", elapsed)
	}
	if sp.ProcessState == nil {
		t.Fatal("send-pack was not reaped")
	}
	if sp.ProcessState.Success() {
		t.Error("send-pack exited cleanly, want it killed")
	}
}

func TestSendPackRequestFailure_CleanExitReturnsReadError(t *testing.T) {
	t.Parallel()
	sp := startShell(t, "exit 0")

	err := sendPackRequestFailure(context.Background(), sp, io.ErrUnexpectedEOF)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("sendPackRequestFailure = %v, want it to wrap io.ErrUnexpectedEOF", err)
	}
	if errors.Is(err, ErrSendPackFailed) {
		t.Errorf("sendPackRequestFailure = %v, want no ErrSendPackFailed for a clean exit", err)
	}
}
