package cli

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/n8patty/vspctl/internal/execx"
)

// TestStressCLIEdgeCasesAndConcurrency validates flag parsing edge cases,
// negative/garbage instance IDs, batch creation partial failures, and
// concurrency bounds.
func TestStressCLIEdgeCasesAndConcurrency(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout: &stdout,
		Stderr: &stderr,
		Runner: &execx.MockRunner{},
		Env:    func(string) string { return "" },
	}

	// Bug check: `-I 100abc` must be rejected (fmt.Sscanf used to silently accept 100!).
	for _, bad := range []string{"100abc", "10.5", "-1", "99999"} {
		stdout.Reset()
		stderr.Reset()
		code := app.Run(context.Background(), []string{"pool", "list", "-I", bad})
		if code == 0 {
			t.Errorf("expected non-zero exit for invalid instance -I %q, got 0", bad)
		}
	}

	// Bug check: negative --timeout must be rejected.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"--timeout", "-5s", "version"}); code == 0 {
		t.Error("expected non-zero exit for negative --timeout")
	}

	// Stress batch ldev create (24 LDEVs across 8 workers) with injected partial failures:
	// must report ALL errors and warn about already-created LDEVs.
	var createdCount atomic.Int32
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if strings.HasPrefix(joined, "add ldev") {
				if strings.Contains(joined, "0x1005") || strings.Contains(joined, "0x100C") {
					return execx.Result{}, fmt.Errorf("pool full for %s", joined)
				}
				createdCount.Add(1)
				return execx.Result{Stdout: "REQID : 00000101\n"}, nil
			}
			if strings.HasPrefix(joined, "get command_status") {
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000101 - - - 560123 - -\n"}, nil
			}
			if strings.HasPrefix(joined, "modify ldev") {
				return execx.Result{Stdout: "REQID : 00000102\n"}, nil
			}
			if strings.HasPrefix(joined, "get ldev") {
				return execx.Result{Stdout: "Serial# : 560123\nLDEV : 1000\nSTS : NML\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	stdout.Reset()
	stderr.Reset()
	app.Runner = mock
	code := app.Run(context.Background(), []string{
		"ldev", "create",
		"-I", "100",
		"--pool", "0",
		"--ldev", "0x1000-0x1017",
		"--size", "100G",
		"--name", "stress_{i}",
		"--dedupe",
		"--concurrency", "8",
	})
	if code == 0 {
		t.Fatal("expected non-zero exit on partial batch failure")
	}
	errOut := stderr.String()
	if !strings.Contains(errOut, "0x1005") || !strings.Contains(errOut, "0x100C") {
		t.Errorf("batch failure should report ALL failed LDEVs (both 0x1005 and 0x100C), got:\n%s", errOut)
	}
	if createdCount.Load() != 22 {
		t.Errorf("expected 22 succeeded out of 24, got %d", createdCount.Load())
	}

	// Verify `cg list --with-pairs --concurrency 1` actually respects concurrency=1 (max 1 in-flight pairdisplay).
	var inFlight, maxInFlight atomic.Int32
	cgMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if spec.Name == "raidcom" && strings.HasPrefix(joined, "get copy_grp") {
				return execx.Result{Stdout: "COPY_GROUP LDEV_GROUP MU# JID# Serial#\ncg1 dg1 0 - 560123\ncg2 dg2 0 - 560123\ncg3 dg3 0 - 560123\ncg4 dg4 0 - 560123\n"}, nil
			}
			if spec.Name == "pairdisplay" {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)
				return execx.Result{Stdout: "cg1 vol1(L) (CL1-A,0,0) 560123 1000..P-VOL PAIR NEVER 100 2000 -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}
	stdout.Reset()
	stderr.Reset()
	app.Runner = cgMock
	code = app.Run(context.Background(), []string{"cg", "list", "-I", "100", "--with-pairs", "--concurrency", "1"})
	if code != 0 {
		t.Fatalf("cg list exited %d: %s", code, stderr.String())
	}
	if maxInFlight.Load() > 1 {
		t.Errorf("--concurrency 1 was ignored: observed %d concurrent pairdisplay calls", maxInFlight.Load())
	}
}
