package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/horcm"
)

func TestCLIHorcmInitAndAudit(t *testing.T) {
	tmp := t.TempDir()
	confDir := filepath.Join(tmp, "etc")
	procDir := filepath.Join(tmp, "proc")
	udsDir := filepath.Join(tmp, "uds")
	_ = os.MkdirAll(confDir, 0o755)
	_ = os.MkdirAll(procDir, 0o755)
	_ = os.MkdirAll(udsDir, 0o755)
	_ = os.WriteFile(filepath.Join(procDir, "uptime"), []byte("100.0 50.0\n"), 0o644)

	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout:   &stdout,
		Stderr:   &stderr,
		Runner:   &execx.MockRunner{},
		Env:      func(string) string { return "" },
		ProcRoot: procDir,
		UDSDir:   udsDir,
	}

	// Dry-run horcm init verifies default user is dsan001 and IPCMD formatting.
	code := app.Run(context.Background(), []string{
		"horcm", "init",
		"-I", "100",
		"--conf-dir", confDir,
		"--ipcmd", "10.20.30.40",
		"--ipcmd", "10.20.30.41",
		"--dry-run", "--json",
	})
	if code != 0 {
		t.Fatalf("horcm init --dry-run exited %d: stderr=%s", code, stderr.String())
	}

	var initRes horcm.InitResult
	if err := json.Unmarshal(stdout.Bytes(), &initRes); err != nil {
		t.Fatalf("invalid JSON from horcm init: %v\nraw=%s", err, stdout.String())
	}
	if initRes.User != "dsan001" || initRes.Service != "11100" {
		t.Errorf("unexpected init result: %+v", initRes)
	}
	if !strings.Contains(initRes.ConfigContent, `\\.\IPCMD-10.20.30.40-31001`) ||
		!strings.Contains(initRes.ConfigContent, `\\.\IPCMD-10.20.30.41-31001`) {
		t.Errorf("missing expected IPCMD paths in config:\n%s", initRes.ConfigContent)
	}

	// Write a stopped config and verify `horcm audit --strict` exits 1.
	_ = os.WriteFile(filepath.Join(confDir, "horcm100.conf"), []byte(initRes.ConfigContent), 0o640)
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{
		"horcm", "audit",
		"--conf-dir", confDir,
		"--user", "",
		"--strict",
		"--json",
	})
	if code != 1 {
		t.Errorf("expected exit 1 from horcm audit --strict with stopped instance, got %d", code)
	}
	var report horcm.AuditReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("invalid audit JSON: %v", err)
	}
	if report.Summary.Stopped != 1 {
		t.Errorf("expected 1 stopped instance, got %+v", report.Summary)
	}
}

func TestCLILDEVCreateAndCloneDryRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout: &stdout,
		Stderr: &stderr,
		Runner: &execx.MockRunner{},
		Env:    func(k string) string { return "" },
	}

	// Create + name + dedupe + compression in one command (dry-run JSON).
	code := app.Run(context.Background(), []string{
		"--dry-run", "--json",
		"ldev", "create",
		"-I", "100",
		"--pool", "0",
		"--ldev", "0x1000",
		"--size", "500G",
		"--name", "prod_db_01",
		"--dedupe", "--compression",
		"--saving-mode", "inline",
	})
	if code != 0 {
		t.Fatalf("ldev create exited %d: stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"deduplication_compression",
		"inline",
		"prod_db_01",
		"0x1000",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("ldev create output missing %q:\n%s", want, out)
		}
	}

	// Top-level `clone` shortcut (Thin Image with --create-target and --full-clone).
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{
		"clone",
		"-I", "100",
		"--source", "0x1000",
		"--create-target",
		"--snap-pool", "1",
		"--target-name", "prod_db_01_clone",
		"--full-clone",
		"--simplex",
		"--dry-run",
	})
	if code != 0 {
		t.Fatalf("clone exited %d: stderr=%s", code, stderr.String())
	}
	cloneOut := stdout.String()
	for _, want := range []string{
		"add ldev",
		"add snapshot",
		"-snapshot_data clone",
		"delete snapshot",
	} {
		if !strings.Contains(cloneOut, want) {
			t.Errorf("clone dry-run output missing %q:\n%s", want, cloneOut)
		}
	}
}
