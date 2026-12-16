package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n8patty/vspctl/internal/cci"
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

	// ShadowImage dynamic clone with --create-target and --simplex (dry-run).
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{
		"clone",
		"-I", "100",
		"--method", "si",
		"--source", "0x1000",
		"--create-target",
		"--target-pool", "0",
		"--target-name", "prod_db_si_clone",
		"--simplex",
		"--dry-run",
	})
	if code != 0 {
		t.Fatalf("SI dynamic clone exited %d: stderr=%s", code, stderr.String())
	}
	siOut := stdout.String()
	for _, want := range []string{
		"raidcom add ldev -pool 0 -ldev_id auto",
		"raidcom add device_grp",
		"raidcom add copy_grp",
		"HORCC_MRCF=1 paircreate",
		"HORCC_MRCF=1 pairsplit",
		"raidcom delete copy_grp",
	} {
		if !strings.Contains(siOut, want) {
			t.Errorf("SI dynamic clone dry-run missing %q:\n%s", want, siOut)
		}
	}
}

func TestCLIPairCopyGroupAndDeviceGroup(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get copy_grp"):
				return execx.Result{Stdout: "COPY_GROUP LDEV_GROUP MU# JID# Serial#\nora_tc ora_dg_p 0 - 560123\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get device_grp -device_grp_name ora_dg_p"):
				return execx.Result{Stdout: "LDEV_GROUP LDEV_NAME LDEV# Serial#\nora_dg_p vol01 0x100A 560123\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get device_grp"):
				return execx.Result{Stdout: "LDEV_GROUP Serial#\nora_dg_p 560123\n"}, nil
			case spec.Name == "pairdisplay":
				return execx.Result{Stdout: "ora_tc vol01(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR NEVER 100 200a -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout: &stdout,
		Stderr: &stderr,
		Runner: mock,
		Env:    func(string) string { return "" },
	}

	// 1. TrueCopy pair create (dynamic PVOL/SVOL + copy group, dry-run).
	code := app.Run(context.Background(), []string{
		"pair", "create",
		"-I", "100", "-R", "200",
		"--group", "ora_tc", "--dev", "vol01",
		"--pvol", "0x1000", "--svol", "0x2000",
		"--create-copy-group", "--fence", "data",
		"--dry-run",
	})
	if code != 0 {
		t.Fatalf("pair create exited %d: stderr=%s", code, stderr.String())
	}
	for _, want := range []string{"add device_grp", "add copy_grp", "paircreate -g ora_tc -d vol01 -f data -vl"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("pair create dry-run missing %q:\n%s", want, stdout.String())
		}
	}

	// 2. View pairs via `pair list`.
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"pair", "list", "-I", "100", "--group", "ora_tc"})
	if code != 0 {
		t.Fatalf("pair list exited %d: stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "ora_tc") || !strings.Contains(stdout.String(), "PAIR") || !strings.Contains(stdout.String(), "NEVER") {
		t.Errorf("unexpected pair list output:\n%s", stdout.String())
	}

	// 3. View copy groups with `--with-pairs`.
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"cg", "list", "-I", "100", "--with-pairs"})
	if code != 0 {
		t.Fatalf("cg list exited %d: stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "ora_dg_p") || !strings.Contains(stdout.String(), "PAIR:1") {
		t.Errorf("unexpected cg list output:\n%s", stdout.String())
	}

	// 4. View device groups expanded (`dg list --expand`).
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"dg", "list", "-I", "100", "--expand"})
	if code != 0 {
		t.Fatalf("dg list --expand exited %d: stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "0x100A") || !strings.Contains(stdout.String(), "vol01") {
		t.Errorf("unexpected dg list --expand output:\n%s", stdout.String())
	}

	// 5. Rename pair in device_grp mode.
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{
		"pair", "rename", "-I", "100",
		"--dg", "ora_dg_p", "--old", "vol01", "--new", "prod_db_01",
	})
	if code != 0 {
		t.Fatalf("pair rename exited %d: stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "prod_db_01") || !strings.Contains(stdout.String(), "0x100A") {
		t.Errorf("unexpected pair rename output:\n%s", stdout.String())
	}

	// 6. Rename pair in horcm-conf mode.
	tmp := t.TempDir()
	confPath := filepath.Join(tmp, "horcm100.conf")
	_ = os.WriteFile(confPath, []byte("HORCM_MON\nlocalhost 11100 1000 3000\nHORCM_CMD\n/dev/sdc\nHORCM_LDEV\nora_tc vol01 560123 10:0A\n"), 0o640)
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{
		"pair", "rename",
		"--mode", "horcm-conf",
		"--conf", confPath,
		"--group", "ora_tc",
		"--old", "vol01",
		"--new", "prod_db_01",
		"--dry-run",
	})
	if code != 0 {
		t.Fatalf("pair rename horcm-conf exited %d: stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "ora_tc/vol01 -> ora_tc/prod_db_01") {
		t.Errorf("unexpected horcm-conf rename output:\n%s", stdout.String())
	}

	// 7. TrueCopy --create-svol + --split + --svol-rw dry-run, plus standalone split/resync/delete.
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{
		"pair", "create",
		"-I", "100", "-R", "200",
		"--group", "ora_tc", "--dev", "vol01",
		"--pvol", "0x1000", "--create-svol", "--svol-pool", "0",
		"--svol-name", "ora_svol_01", "--svol-dedupe", "--svol-compression",
		"--create-copy-group", "--fence", "data", "--split", "--svol-rw",
		"--dry-run",
	})
	if code != 0 {
		t.Fatalf("pair create --create-svol --split exited %d: stderr=%s", code, stderr.String())
	}
	for _, want := range []string{
		"pairdisplay -d '<LOCAL_SERIAL>' 0x1000 0 -fcx -l -I100",
		"raidcom add ldev -pool 0 -ldev_id auto -capacity '<PVOL_CAPACITY_BLK>' -capacity_saving deduplication_compression",
		"pairsplit -g ora_tc -d vol01 -rw -I100",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("pair create --create-svol dry-run missing %q:\n%s", want, stdout.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"pair", "resync", "-I", "100", "--group", "ora_tc", "--swaps", "--dry-run"}); code != 0 {
		t.Fatalf("pair resync exited %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "pairresync -g ora_tc -swaps -I100") {
		t.Errorf("unexpected pair resync output:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"pair", "delete", "-I", "100", "--group", "ora_tc", "--dry-run"}); code != 0 {
		t.Fatalf("pair delete exited %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "pairsplit -g ora_tc -S -I100") {
		t.Errorf("unexpected pair delete output:\n%s", stdout.String())
	}
}

func TestCLISnapshotWorkflow(t *testing.T) {
	snapOut := `SnapShot_name    P/S    STAT  Serial#  LDEV#  MU#  P-LDEV#  PID  %    MODE  SPLT-TIME            TYPE    RETENTION(H)
prod_imm_daily   P-VOL  PSUS  560123   1000   0    -        0    100  CS    2026-12-15 23:00:00  TI_ADV  168
dev_daily        P-VOL  PSUS  560123   1001   0    2001     1    100  C     2026-12-15 18:00:00  TI      -
`
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if spec.Name == "raidcom" && strings.HasPrefix(joined, "get snapshot") {
				return execx.Result{Stdout: snapOut}, nil
			}
			return execx.Result{}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout: &stdout,
		Stderr: &stderr,
		Runner: mock,
		Env:    func(string) string { return "" },
	}

	// 1. Immutable TIA snapshot create dry-run (multi-LDEV -> cascade + CTG + -retention 168).
	code := app.Run(context.Background(), []string{
		"snapshot", "create", "-I", "100",
		"--ldev", "0x1000-0x1001", "--group", "prod_imm_daily",
		"--immutable", "--retention", "7d", "--dry-run",
	})
	if code != 0 {
		t.Fatalf("snapshot create exited %d: %s", code, stderr.String())
	}
	for _, want := range []string{
		"thin_image_advanced",
		"<S-VOL-less>",
		"168h (7d)",
		"add snapshot -ldev_id 0x1000 -pool '<PVOL_DP_POOL>' -snapshotgroup prod_imm_daily -snap_mode cascade CTG",
		"modify snapshot -snapshotgroup prod_imm_daily -snapshot_data split -retention 168",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("snapshot create dry-run missing %q:\n%s", want, stdout.String())
		}
	}

	// 2. List snapshots (table view + immutable filter JSON).
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"snap", "list", "-I", "100"})
	if code != 0 {
		t.Fatalf("snap list exited %d: %s", code, stderr.String())
	}
	for _, want := range []string{"prod_imm_daily", "<S-VOL-less>", "IMMUTABLE", "168h (7d)", "dev_daily", "2001"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("snap list missing %q:\n%s", want, stdout.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"snap", "list", "-I", "100", "--immutable-only", "--json"})
	if code != 0 {
		t.Fatalf("snap list --immutable-only --json exited %d: %s", code, stderr.String())
	}
	var parsed []cci.SnapshotPair
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil || len(parsed) != 1 || !parsed[0].Immutable {
		t.Fatalf("expected 1 immutable snapshot in JSON, got err=%v items=%+v", err, parsed)
	}

	// 3. List snapshot groups.
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"snap", "groups", "-I", "100"})
	if code != 0 {
		t.Fatalf("snap groups exited %d: %s", code, stderr.String())
	}
	for _, want := range []string{"prod_imm_daily", "IMMUTABLE (1/1)", "168h (7d)", "PSUS:1", "dev_daily"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("snap groups missing %q:\n%s", want, stdout.String())
		}
	}

	// 4. Restore snapshot group.
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"snap", "restore", "-I", "100", "--group", "prod_imm_daily", "--dry-run"})
	if code != 0 {
		t.Fatalf("snap restore exited %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "modify snapshot -snapshotgroup prod_imm_daily -snapshot_data restore") {
		t.Errorf("unexpected snap restore dry-run output:\n%s", stdout.String())
	}

	// 5. Extend retention (retain).
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"snap", "retain", "-I", "100", "--group", "prod_imm_daily", "--retention", "30d", "--dry-run"})
	if code != 0 {
		t.Fatalf("snap retain exited %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "modify snapshot -snapshotgroup prod_imm_daily -snapshot_data renew_retention -retention 720") {
		t.Errorf("unexpected snap retain dry-run output:\n%s", stdout.String())
	}

	// 6. Map with --create-svol and unmap dry-run.
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"snap", "map", "-I", "100", "--ldev", "0x1000", "--mu", "0", "--create-svol", "--svol-name", "rec_vol", "--dry-run"})
	if code != 0 {
		t.Fatalf("snap map exited %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "map snapshot -ldev_id 0x1000 '<AUTO_SVOL_LDEV>' -mirror_id 0") {
		t.Errorf("unexpected snap map dry-run output:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"snap", "unmap", "-I", "100", "--ldev", "0x1000", "--mu", "0", "--dry-run"})
	if code != 0 {
		t.Fatalf("snap unmap exited %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "unmap snapshot -ldev_id 0x1000 -mirror_id 0") {
		t.Errorf("unexpected snap unmap dry-run output:\n%s", stdout.String())
	}

	// 7. Delete fails fast on immutable snapshot!
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"snap", "delete", "-I", "100", "--group", "prod_imm_daily"})
	if code == 0 || !strings.Contains(stderr.String(), "168h remaining") {
		t.Fatalf("expected non-zero exit with remaining retention error, got code=%d stderr=%s", code, stderr.String())
	}
}
