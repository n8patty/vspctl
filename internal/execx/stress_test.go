package execx

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
)

// TestStressOSRunnerVerboseConcurrency tests concurrent OSRunner.Run with
// Verbose=true writing to a shared bytes.Buffer (catches unprotected LogWriter races).
func TestStressOSRunnerVerboseConcurrency(t *testing.T) {
	var logBuf bytes.Buffer
	r := NewOSRunner(true, &logBuf)

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := r.Run(context.Background(), CommandSpec{
				Name: "sh",
				Args: []string{"-c", "echo ok"},
			})
			if err != nil {
				t.Errorf("worker %d failed: %v", idx, err)
			}
			if strings.TrimSpace(res.Stdout) != "ok" {
				t.Errorf("worker %d stdout=%q, want ok", idx, res.Stdout)
			}
		}(i)
	}
	wg.Wait()

	lines := strings.Split(strings.TrimSpace(logBuf.String()), "\n")
	if len(lines) != 16 {
		t.Errorf("expected 16 verbose log lines, got %d:\n%s", len(lines), logBuf.String())
	}
}

// TestStressOSRunnerUnsetEnvAndRedaction checks that UnsetEnv strips ambient
// HORCC_MRCF from parent env and that sudo/su previews redact -login passwords.
func TestStressOSRunnerUnsetEnvAndRedaction(t *testing.T) {
	t.Setenv("HORCC_MRCF", "1")
	if os.Getenv("HORCC_MRCF") != "1" {
		t.Fatal("failed to set ambient HORCC_MRCF")
	}

	r := NewOSRunner(false, nil)
	res, err := r.Run(context.Background(), CommandSpec{
		Name:     "sh",
		Args:     []string{"-c", "printf '%s' \"${HORCC_MRCF:-UNSET}\""},
		UnsetEnv: []string{"HORCC_MRCF"},
	})
	if err != nil {
		t.Fatalf("Run with UnsetEnv failed: %v", err)
	}
	if res.Stdout != "UNSET" {
		t.Errorf("HORCC_MRCF was not unset in child process: got %q", res.Stdout)
	}

	// Verify sudo & su command preview redacts `-login <user> <password>`.
	sudoPreview := formatExecPreview("sudo", []string{
		"-n", "-u", "dsan001", "--", "env", "HORCMINST=100", "/HORCM/usr/bin/raidcom", "-login", "admin", "TopSecret99!", "-I100",
	})
	if strings.Contains(sudoPreview, "TopSecret99!") {
		t.Errorf("sudo preview leaked -login password: %s", sudoPreview)
	}
	suInner := buildShellLineRedacted([]string{"HORCMINST=100"}, "/HORCM/usr/bin/raidcom", []string{"-login", "admin", "TopSecret99!", "-I100"})
	if strings.Contains(suInner, "TopSecret99!") {
		t.Errorf("su preview leaked -login password: %s", suInner)
	}
}
