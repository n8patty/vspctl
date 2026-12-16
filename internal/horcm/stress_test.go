package horcm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
)

// TestStressAuditDuplicatesAndMissingSections verifies subtle audit edge cases:
//   - Duplicate horcm<N>.conf across multiple --conf-dir directories
//   - Config missing HORCM_CMD or HORCM_MON must be INVALID (not STOPPED)
//   - Port conflicts must NOT double-count the same instance against itself
//   - Summary counts must always sum to Summary.Total
func TestStressAuditDuplicatesAndMissingSections(t *testing.T) {
	tmp := t.TempDir()
	dirA := filepath.Join(tmp, "etcA")
	dirB := filepath.Join(tmp, "etcB")
	procDir := filepath.Join(tmp, "proc")
	udsDir := filepath.Join(tmp, "uds")
	for _, d := range []string{dirA, dirB, procDir, udsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(procDir, "uptime"), []byte("1000.0 500.0\n"), 0o644)

	// Duplicate horcm10.conf in both dirA and dirB with same port 11010.
	validConf := "HORCM_MON\nlocalhost 11010 1000 3000\nHORCM_CMD\n\\\\.\\IPCMD-10.1.1.10-31001\n"
	_ = os.WriteFile(filepath.Join(dirA, "horcm10.conf"), []byte(validConf), 0o640)
	_ = os.WriteFile(filepath.Join(dirB, "horcm10.conf"), []byte(validConf), 0o640)

	// Broken config missing HORCM_CMD (has HORCM_MON only) -> must be INVALID, not STOPPED!
	_ = os.WriteFile(filepath.Join(dirA, "horcm20.conf"), []byte("HORCM_MON\nlocalhost 11020 1000 3000\n"), 0o640)

	// Broken config missing HORCM_MON (has HORCM_CMD only) -> must be INVALID, not STOPPED!
	_ = os.WriteFile(filepath.Join(dirA, "horcm21.conf"), []byte("HORCM_CMD\n\\\\.\\IPCMD-10.1.1.21-31001\n"), 0o640)

	rep, err := Audit(context.Background(), AuditOptions{
		ConfDirs: []string{dirA, dirB},
		ProcRoot: procDir,
		UDSDir:   udsDir,
	})
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}

	// Summary invariant: Total == Running + Stopped + Orphaned + Invalid.
	sum := rep.Summary.Running + rep.Summary.Stopped + rep.Summary.Orphaned + rep.Summary.Invalid
	if sum != rep.Summary.Total {
		t.Errorf("Summary counts do not add up: Total=%d, sum=%d (%+v)", rep.Summary.Total, sum, rep.Summary)
	}

	// Duplicate same-instance config must NOT create a bogus self-port-conflict [10 10].
	if rep.Summary.PortConflicts != 0 {
		t.Errorf("expected 0 port conflicts for duplicate same-instance config, got %d", rep.Summary.PortConflicts)
	}

	for _, e := range rep.Entries {
		if e.State == "" {
			t.Errorf("entry for instance %d (%s) has empty State!", e.Instance, e.ConfigPath)
		}
		if (e.Instance == 20 || e.Instance == 21) && e.State != StateInvalid {
			t.Errorf("broken config instance %d has State=%q, want INVALID", e.Instance, e.State)
		}
		for _, iss := range e.Issues {
			if strings.Contains(iss, "[10 10]") {
				t.Errorf("bogus self-conflict reported: %s", iss)
			}
		}
	}
}

// TestStressParseLDEVSpecAndConfigValidation checks CU:LDEV colon parsing and
// whitespace/newline injection resistance.
func TestStressParseLDEVSpecAndConfigValidation(t *testing.T) {
	// CU:LDEV notation in HORCM_LDEV spec (no MU#)
	e1, err := ParseLDEVSpec("dbgrp:vol01:560123:10:0A")
	if err != nil {
		t.Fatalf("ParseLDEVSpec CU:LDEV failed: %v", err)
	}
	if e1.LDEVID != "10:0A" || e1.MirrorID != "" {
		t.Errorf("CU:LDEV broken: got LDEVID=%q MirrorID=%q, want LDEVID=10:0A MirrorID=''", e1.LDEVID, e1.MirrorID)
	}

	// CU:LDEV notation WITH MU#
	e2, err := ParseLDEVSpec("dbgrp:vol01:560123:10:0A:2")
	if err != nil {
		t.Fatalf("ParseLDEVSpec CU:LDEV:MU failed: %v", err)
	}
	if e2.LDEVID != "10:0A" || e2.MirrorID != "2" {
		t.Errorf("CU:LDEV:MU broken: got LDEVID=%q MirrorID=%q, want LDEVID=10:0A MirrorID=2", e2.LDEVID, e2.MirrorID)
	}

	// Standard 0xHHHH with MU#
	e3, err := ParseLDEVSpec("dbgrp:vol01:560123:0x100A:1")
	if err != nil {
		t.Fatalf("ParseLDEVSpec 0xHHHH:MU failed: %v", err)
	}
	if e3.LDEVID != "0x100A" || e3.MirrorID != "1" {
		t.Errorf("0xHHHH:MU broken: got LDEVID=%q MirrorID=%q", e3.LDEVID, e3.MirrorID)
	}

	// Reject newline/whitespace injection in FormatIPCMD and Config.Validate.
	if _, err := FormatIPCMD("10.1.1.1\nHORCM_LDEV"); err == nil {
		t.Error("FormatIPCMD accepted newline injection")
	}
	if _, err := FormatIPCMD("10.1.1.1 10.1.1.2"); err == nil {
		t.Error("FormatIPCMD accepted embedded space")
	}
	badCfg := Config{
		Instance: 100,
		Mon:      MonitorConfig{IPAddress: "localhost\nbad", Service: "11100", Poll: 1000, Timeout: 3000},
		CmdUnits: [][]string{{`\\.\IPCMD-10.1.1.1-31001`}},
	}
	if err := badCfg.Validate(); err == nil {
		t.Error("Config.Validate accepted newline in HORCM_MON IPAddress")
	}
}

// TestStressAuditConcurrentProcChurn runs parallel audits while /proc entries
// are simultaneously created and deleted (simulating live Linux process churn).
func TestStressAuditConcurrentProcChurn(t *testing.T) {
	tmp := t.TempDir()
	confDir := filepath.Join(tmp, "etc")
	procDir := filepath.Join(tmp, "proc")
	udsDir := filepath.Join(tmp, "uds")
	for _, d := range []string{confDir, procDir, udsDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	_ = os.WriteFile(filepath.Join(procDir, "uptime"), []byte("5000.0 1000.0\n"), 0o644)

	for i := range 60 {
		body := fmt.Sprintf("HORCM_MON\nlocalhost %d 1000 3000\nHORCM_CMD\n\\\\.\\IPCMD-10.0.1.%d-31001\n", 11000+i, i+1)
		_ = os.WriteFile(filepath.Join(confDir, fmt.Sprintf("horcm%d.conf", i)), []byte(body), 0o640)
	}
	// Stable running daemons 0..29.
	for i := range 30 {
		writeFakeProc(t, procDir, 5000+i, DaemonName(i), 0, 1024)
	}

	// Simulate vanishing/incomplete /proc entry (comm exists, status missing -> exited mid-scan).
	ghostDir := filepath.Join(procDir, "9999")
	_ = os.MkdirAll(ghostDir, 0o755)
	_ = os.WriteFile(filepath.Join(ghostDir, "comm"), []byte("horcmd_59\n"), 0o644)

	stopChurn := make(chan struct{})
	var churnWG sync.WaitGroup
	churnWG.Add(1)
	go func() {
		defer churnWG.Done()
		for iter := 0; ; iter++ {
			select {
			case <-stopChurn:
				return
			default:
			}
			pidDir := filepath.Join(procDir, strconv.Itoa(8000+(iter%20)))
			_ = os.MkdirAll(pidDir, 0o755)
			_ = os.WriteFile(filepath.Join(pidDir, "comm"), []byte(DaemonName(30+(iter%20))+"\n"), 0o644)
			_ = os.WriteFile(filepath.Join(pidDir, "status"), []byte("Name:\thorcmd\nPPid:\t1\nUid:\t0\t0\t0\t0\nVmRSS:\t512 kB\n"), 0o644)
			_ = os.RemoveAll(pidDir)
		}
	}()

	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			return execx.Result{Stdout: "No Group Hostname HORCM_ver Uid Serial# Micro_ver Cache(MB)\n1 --- h1 01-67 0 560123 90-08 524288\n"}, nil
		},
	}

	var auditWG sync.WaitGroup
	for range 8 {
		auditWG.Add(1)
		go func() {
			defer auditWG.Done()
			for range 5 {
				rep, err := Audit(context.Background(), AuditOptions{
					ConfDirs:    []string{confDir},
					ProcRoot:    procDir,
					UDSDir:      udsDir,
					Probe:       true,
					ExecAs:      execx.ExecAsSudo,
					Concurrency: 8,
					Runner:      mock,
				})
				if err != nil {
					t.Errorf("concurrent Audit failed: %v", err)
					return
				}
				// Vanished ghost PID 9999 (missing status file) must NOT be counted as RUNNING!
				for _, e := range rep.Entries {
					if e.Instance == 59 && e.State == StateRunning {
						t.Errorf("vanished /proc/9999 (no status file) reported as RUNNING: %+v", e)
					}
				}
				sum := rep.Summary.Running + rep.Summary.Stopped + rep.Summary.Orphaned + rep.Summary.Invalid
				if sum != rep.Summary.Total {
					t.Errorf("summary mismatch under churn: %+v", rep.Summary)
				}
			}
		}()
	}
	auditWG.Wait()
	close(stopChurn)
	churnWG.Wait()
}

// TestStressRenamePairCRLF verifies RenamePairInFile handles Windows CRLF files cleanly.
func TestStressRenamePairCRLF(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "horcm100.conf")
	orig := "HORCM_MON\r\nlocalhost 11100 1000 3000\r\nHORCM_CMD\r\n/dev/sdc\r\nHORCM_LDEV\r\nora_tc\tvol01\t560123\t10:0A\r\n"
	_ = os.WriteFile(path, []byte(orig), 0o640)

	_, updated, err := RenamePairInFile(path, "ora_tc", "vol01", "vol01_new", "", true)
	if err != nil {
		t.Fatalf("CRLF RenamePairInFile failed: %v", err)
	}
	if !strings.Contains(updated, "ora_tc\tvol01_new\t560123\t10:0A\r\n") {
		t.Errorf("CRLF formatting corrupted:\n%q", updated)
	}

	// Reject whitespace in newName.
	if _, _, err := RenamePairInFile(path, "ora_tc", "vol01", "bad name", "", true); err == nil {
		t.Error("RenamePairInFile accepted whitespace in newName")
	}

	// Quick timing sanity check to keep unused time import clean.
	_ = time.Second
}
