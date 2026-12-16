package horcm

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/n8patty/vspctl/internal/execx"
)

func TestFormatIPCMD(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"10.20.30.40", `\\.\IPCMD-10.20.30.40-31001`, false},
		{"10.20.30.40:31002", `\\.\IPCMD-10.20.30.40-31002`, false},
		{`\\.\IPCMD-10.20.30.40-31001`, `\\.\IPCMD-10.20.30.40-31001`, false},
		{"IPCMD-10.20.30.40-31001", `\\.\IPCMD-10.20.30.40-31001`, false},
		{"", "", true},
		{"10.20.30.40:99999", "", true},
	}

	for _, tc := range tests {
		got, err := FormatIPCMD(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("FormatIPCMD(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("FormatIPCMD(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("FormatIPCMD(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRenderAndParseRoundTrip(t *testing.T) {
	cfg := Config{
		Instance: 100,
		Mon: MonitorConfig{
			IPAddress: "127.0.0.1",
			Service:   "11100",
			Poll:      1000,
			Timeout:   3000,
		},
		CmdUnits: [][]string{
			{`\\.\IPCMD-10.20.30.40-31001`, `\\.\IPCMD-10.20.30.41-31001`},
		},
		LDEVs: []LDEVEntry{
			{DevGroup: "dbgrp", DevName: "vol01", Serial: "512345", LDEVID: "0x1000"},
		},
		Insts: []InstEntry{
			{DevGroup: "dbgrp", IPAddress: "10.20.30.99", Service: "11100"},
		},
	}

	rendered, err := Render(cfg)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}

	parsed, err := Parse(strings.NewReader(rendered), 100, "/etc/horcm100.conf")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !parsed.HasMon || parsed.Mon.Service != "11100" || parsed.Mon.IPAddress != "127.0.0.1" {
		t.Errorf("unexpected parsed HORCM_MON: %+v", parsed.Mon)
	}
	if len(parsed.CmdUnits) != 1 || len(parsed.CmdUnits[0]) != 2 {
		t.Errorf("expected 1 HA unit with 2 paths, got %+v", parsed.CmdUnits)
	}
	if len(parsed.LDEVs) != 1 || parsed.LDEVs[0].LDEVID != "0x1000" {
		t.Errorf("unexpected parsed LDEVs: %+v", parsed.LDEVs)
	}
	if len(parsed.Insts) != 1 || parsed.Insts[0].IPAddress != "10.20.30.99" {
		t.Errorf("unexpected parsed Insts: %+v", parsed.Insts)
	}
}

func writeFakeProc(t *testing.T, procRoot string, pid int, comm string, uid int, rssKB int64) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte("/HORCM/usr/bin/"+comm+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("Name:\t%s\nPPid:\t1\nUid:\t%d\t%d\t%d\t%d\nVmRSS:\t%d kB\n", comm, uid, uid, uid, uid, rssKB)
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (%s) S 1 1 1 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 1000 0 0\n", pid, comm)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAuditFullScenario(t *testing.T) {
	tmp := t.TempDir()
	confDir := filepath.Join(tmp, "etc")
	procDir := filepath.Join(tmp, "proc")
	udsDir := filepath.Join(tmp, "uds")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(procDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(udsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(procDir, "uptime"), []byte("1000.00 500.00\n"), 0o644)

	curUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	curUID, _ := strconv.Atoi(curUser.Uid)

	// Instance 0: Running cleanly, matches current user.
	_ = os.WriteFile(filepath.Join(confDir, "horcm0.conf"), []byte(`
HORCM_MON
localhost 11000 1000 3000
HORCM_CMD
\\.\IPCMD-10.1.1.10-31001
`), 0o640)
	writeFakeProc(t, procDir, 1001, "horcmd_00", curUID, 4096)

	// Instance 10: Stopped, with stale UDS socket and port conflict with instance 11.
	_ = os.WriteFile(filepath.Join(confDir, "horcm10.conf"), []byte(`
HORCM_MON
localhost 11010 1000 3000
HORCM_CMD
\\.\IPCMD-10.1.1.11-31001
`), 0o640)
	_ = os.WriteFile(filepath.Join(udsDir, ".uds_10"), []byte{}, 0o600)

	// Instance 11: Stopped, conflicts on port 11010 and references missing /dev/sdzzz.
	_ = os.WriteFile(filepath.Join(confDir, "horcm11.conf"), []byte(`
HORCM_MON
localhost 11010 1000 3000
HORCM_CMD
/dev/sdzzz_nonexistent
`), 0o640)

	// Instance 99: Orphaned process (no horcm99.conf), plus unrelated noise process.
	writeFakeProc(t, procDir, 2099, "horcmd_99", 0, 2048)
	writeFakeProc(t, procDir, 3000, "systemd", 0, 8192)

	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			if spec.Name == "raidqry" {
				return execx.Result{
					Stdout: "No  Group  Hostname  HORCM_ver  Uid  Serial#  Micro_ver  Cache(MB)\n1   ---    stor01    01-67-03   0    560123   90-08-01   524288\n",
				}, nil
			}
			return execx.Result{}, nil
		},
	}

	report, err := Audit(context.Background(), AuditOptions{
		ConfDirs:     []string{confDir},
		ProcRoot:     procDir,
		UDSDir:       udsDir,
		ExpectedUser: curUser.Username,
		CheckDevices: true,
		Probe:        true,
		Runner:       mock,
	})
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}

	if report.Summary.Total != 4 {
		t.Errorf("Summary.Total = %d, want 4", report.Summary.Total)
	}
	if report.Summary.Running != 1 {
		t.Errorf("Summary.Running = %d, want 1", report.Summary.Running)
	}
	if report.Summary.Stopped != 2 {
		t.Errorf("Summary.Stopped = %d, want 2", report.Summary.Stopped)
	}
	if report.Summary.Orphaned != 1 {
		t.Errorf("Summary.Orphaned = %d, want 1", report.Summary.Orphaned)
	}
	if report.Summary.PortConflicts != 1 {
		t.Errorf("Summary.PortConflicts = %d, want 1", report.Summary.PortConflicts)
	}

	byInst := make(map[int]AuditEntry)
	for _, e := range report.Entries {
		byInst[e.Instance] = e
	}

	e0 := byInst[0]
	if e0.State != StateRunning || e0.PID != 1001 || e0.ArraySerial != "560123" || len(e0.Issues) != 0 {
		t.Errorf("unexpected instance 0 audit: %+v", e0)
	}

	e10 := byInst[10]
	if e10.State != StateStopped || !e10.StaleSocket {
		t.Errorf("expected instance 10 STOPPED with stale socket, got %+v", e10)
	}

	e11 := byInst[11]
	foundMissingDev := false
	for _, iss := range e11.Issues {
		if strings.Contains(iss, "command device missing") {
			foundMissingDev = true
		}
	}
	if !foundMissingDev {
		t.Errorf("expected missing command device issue on instance 11, got %v", e11.Issues)
	}

	e99 := byInst[99]
	if e99.State != StateOrphaned || e99.PID != 2099 {
		t.Errorf("expected instance 99 ORPHANED, got %+v", e99)
	}
}

func TestInitAndStart(t *testing.T) {
	tmp := t.TempDir()
	confDir := filepath.Join(tmp, "etc")
	procDir := filepath.Join(tmp, "proc")
	_ = os.MkdirAll(procDir, 0o755)
	_ = os.WriteFile(filepath.Join(procDir, "uptime"), []byte("500.00 200.00\n"), 0o644)

	curUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	curUID, _ := strconv.Atoi(curUser.Uid)

	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			if spec.Name == "horcmstart.sh" {
				// Simulate daemon spawning on start.
				writeFakeProc(t, procDir, 4242, "horcmd_100", curUID, 3072)
				return execx.Result{Stdout: "starting HORCM inst 100\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	// Test dry-run with default user dsan001 (doesn't require dsan001 to exist on test host).
	dryRes, err := InitAndStart(context.Background(), mock, InitOptions{
		Config: Config{
			Instance: 100,
			CmdUnits: [][]string{{`\\.\IPCMD-10.20.30.40-31001`}},
		},
		ConfDir: confDir,
		DryRun:  true,
	})
	if err != nil {
		t.Fatalf("dry-run InitAndStart failed: %v", err)
	}
	if dryRes.User != "dsan001" {
		t.Errorf("default user = %q, want dsan001", dryRes.User)
	}
	if !strings.Contains(dryRes.StartCommand, "[as dsan001]") || !strings.Contains(dryRes.StartCommand, "horcmstart.sh 100") {
		t.Errorf("unexpected dry-run StartCommand: %s", dryRes.StartCommand)
	}

	// Test live write + start + verify using current user (no root required in test).
	res, err := InitAndStart(context.Background(), mock, InitOptions{
		Config: Config{
			Instance: 100,
			CmdUnits: [][]string{{`\\.\IPCMD-10.20.30.40-31001`, `\\.\IPCMD-10.20.30.41-31001`}},
		},
		ConfDir:     confDir,
		User:        curUser.Username,
		VerifyStart: true,
		ProcRoot:    procDir,
	})
	if err != nil {
		t.Fatalf("InitAndStart failed: %v", err)
	}
	if !res.Written || !res.Started || !res.Verified || res.PID != 4242 {
		t.Errorf("unexpected InitResult: %+v", res)
	}

	// Verify port conflict prevention for a second instance requesting the same port 11100.
	_, err = InitAndStart(context.Background(), mock, InitOptions{
		Config: Config{
			Instance: 101,
			Mon:      MonitorConfig{Service: "11100"},
			CmdUnits: [][]string{{`\\.\IPCMD-10.20.30.42-31001`}},
		},
		ConfDir: confDir,
		User:    curUser.Username,
		DryRun:  true,
	})
	if err == nil || !strings.Contains(err.Error(), "already used by instance 100") {
		t.Errorf("expected port conflict error, got: %v", err)
	}
}

func TestRenamePairInFile(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "horcm100.conf")
	orig := `# Header comment
HORCM_MON
localhost 11100 1000 3000

HORCM_CMD
\\.\IPCMD-10.20.30.40-31001

HORCM_LDEV
#dev_group dev_name Serial# CU:LDEV
ora_tc	vol01	560123	10:0A # keep inline comment
ora_tc	vol02	560123	10:0B
`
	if err := os.WriteFile(path, []byte(orig), 0o640); err != nil {
		t.Fatal(err)
	}

	curUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	// Refuse collision with existing name.
	if _, _, err := RenamePairInFile(path, "ora_tc", "vol01", "vol02", curUser.Username, false); err == nil {
		t.Error("expected duplicate name error")
	}

	// Successful rename preserves comments & updates dev_name.
	ldev, _, err := RenamePairInFile(path, "ora_tc", "vol01", "prod_db_01", curUser.Username, false)
	if err != nil {
		t.Fatalf("RenamePairInFile failed: %v", err)
	}
	if ldev != "10:0A" {
		t.Errorf("ldev = %q, want 10:0A", ldev)
	}
	gotBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "ora_tc\tprod_db_01\t560123\t10:0A # keep inline comment") {
		t.Errorf("unexpected renamed horcm.conf:\n%s", got)
	}
	if !strings.Contains(got, "# Header comment") {
		t.Errorf("header comment lost:\n%s", got)
	}
}

func TestUpsertAndRemoveHorcmEntries(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "horcm100.conf")
	base := `# Production HORCM 100
HORCM_MON
10.1.1.10 11100 1000 3000

HORCM_CMD
\\.\IPCMD-10.20.30.40-31001
`
	if err := os.WriteFile(path, []byte(base), 0o640); err != nil {
		t.Fatal(err)
	}
	curUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	opts := UpsertEntriesOptions{
		LDEVGs: []LDEVGroupEntry{{DevGroup: "ora_tc", GroupName: "ora_tc_P", Serial: "560123"}},
		Insts:  []InstEntry{{DevGroup: "ora_tc", IPAddress: "10.1.1.20", Service: "11200"}},
	}

	// First upsert adds both sections cleanly.
	changed, _, err := UpsertEntriesInFile(path, opts, curUser.Username, false)
	if err != nil || !changed {
		t.Fatalf("first UpsertEntriesInFile = (changed=%v, err=%v), want true, nil", changed, err)
	}

	// Second identical upsert must be idempotent (changed == false).
	changed, _, err = UpsertEntriesInFile(path, opts, curUser.Username, false)
	if err != nil || changed {
		t.Fatalf("second UpsertEntriesInFile = (changed=%v, err=%v), want false, nil", changed, err)
	}

	// Parse back and verify exact HORCM_LDEVG column order: copy_group, ldev_group, Serial#.
	parsed, err := ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}
	if len(parsed.LDEVGs) != 1 || parsed.LDEVGs[0].DevGroup != "ora_tc" ||
		parsed.LDEVGs[0].GroupName != "ora_tc_P" || parsed.LDEVGs[0].Serial != "560123" {
		t.Errorf("unexpected parsed LDEVGs: %+v", parsed.LDEVGs)
	}
	if len(parsed.Insts) != 1 || parsed.Insts[0].IPAddress != "10.1.1.20" || parsed.Insts[0].Service != "11200" {
		t.Errorf("unexpected parsed Insts: %+v", parsed.Insts)
	}

	// Appending a second group inserts into existing sections without duplicating headers.
	opts2 := UpsertEntriesOptions{
		LDEVGs: []LDEVGroupEntry{{DevGroup: "app_tc", GroupName: "app_tc_P", Serial: "560123"}},
		Insts:  []InstEntry{{DevGroup: "app_tc", IPAddress: "10.1.1.20", Service: "11200"}},
	}
	changed, content2, err := UpsertEntriesInFile(path, opts2, curUser.Username, false)
	if err != nil || !changed {
		t.Fatalf("second group upsert failed: changed=%v err=%v", changed, err)
	}
	if strings.Count(content2, "HORCM_LDEVG") != 1 || strings.Count(content2, "HORCM_INST") != 1 {
		t.Errorf("duplicate section headers created:\n%s", content2)
	}

	// Remove ora_tc leaves app_tc intact.
	removed, _, err := RemoveGroupEntriesInFile(path, "ora_tc", curUser.Username, false)
	if err != nil || !removed {
		t.Fatalf("RemoveGroupEntriesInFile failed: removed=%v err=%v", removed, err)
	}
	after, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.LDEVGs) != 1 || after.LDEVGs[0].DevGroup != "app_tc" || len(after.Insts) != 1 || after.Insts[0].DevGroup != "app_tc" {
		t.Errorf("unexpected state after removing ora_tc: LDEVGs=%+v Insts=%+v", after.LDEVGs, after.Insts)
	}
}

func BenchmarkAudit100Configs500Procs(b *testing.B) {
	tmp := b.TempDir()
	confDir := filepath.Join(tmp, "etc")
	procDir := filepath.Join(tmp, "proc")
	udsDir := filepath.Join(tmp, "uds")
	_ = os.MkdirAll(confDir, 0o755)
	_ = os.MkdirAll(procDir, 0o755)
	_ = os.MkdirAll(udsDir, 0o755)
	_ = os.WriteFile(filepath.Join(procDir, "uptime"), []byte("86400.00 10000.00\n"), 0o644)

	for i := range 100 {
		body := fmt.Sprintf("HORCM_MON\nlocalhost %d 1000 3000\nHORCM_CMD\n\\\\.\\IPCMD-10.0.0.%d-31001\n", 11000+i, i+1)
		_ = os.WriteFile(filepath.Join(confDir, fmt.Sprintf("horcm%d.conf", i)), []byte(body), 0o640)
	}
	for pid := 1000; pid < 1500; pid++ {
		dir := filepath.Join(procDir, strconv.Itoa(pid))
		_ = os.MkdirAll(dir, 0o755)
		comm := "worker"
		if pid < 1050 {
			comm = DaemonName(pid - 1000)
		}
		_ = os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644)
		if pid < 1050 {
			_ = os.WriteFile(filepath.Join(dir, "cmdline"), []byte("/HORCM/usr/bin/"+comm+"\x00"), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "status"), []byte("Name:\t"+comm+"\nPPid:\t1\nUid:\t0\t0\t0\t0\nVmRSS:\t2048 kB\n"), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "stat"), []byte(fmt.Sprintf("%d (%s) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 100 0 0\n", pid, comm)), 0o644)
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep, err := Audit(context.Background(), AuditOptions{
			ConfDirs:     []string{confDir},
			ProcRoot:     procDir,
			UDSDir:       udsDir,
			CheckDevices: false,
		})
		if err != nil {
			b.Fatal(err)
		}
		if rep.Summary.Running != 50 || rep.Summary.Stopped != 50 {
			b.Fatalf("unexpected summary: %+v", rep.Summary)
		}
	}
}
