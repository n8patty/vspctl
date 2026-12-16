package cci

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/horcm"
)

func TestTrueCopyAndShadowImageUpdateAndRestartHorcm(t *testing.T) {
	tmp := t.TempDir()
	conf100 := filepath.Join(tmp, "horcm100.conf")
	conf200 := filepath.Join(tmp, "horcm200.conf")

	_ = os.WriteFile(conf100, []byte("HORCM_MON\n10.1.1.10 11100 1000 3000\nHORCM_CMD\n\\\\.\\IPCMD-10.20.30.40-31001\n"), 0o640)
	_ = os.WriteFile(conf200, []byte("HORCM_MON\n10.1.1.20 11200 1000 3000\nHORCM_CMD\n\\\\.\\IPCMD-10.20.30.50-31001\n"), 0o640)

	curUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	// 1. TrueCopy with --update-horcm edits BOTH horcm100.conf & horcm200.conf and restarts both BEFORE paircreate.
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "add ldev"):
				return execx.Result{Stdout: "REQID : 00000901\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get command_status"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000901 - - - 560999 0x200A -\n"}, nil
			case spec.Name == "pairdisplay" && strings.HasPrefix(joined, "-d "):
				return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n"}, nil
			case spec.Name == "pairdisplay":
				return execx.Result{Stdout: "ora_tc vol01(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR DATA 100 560999 200a -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	local := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})
	remote := NewClient(ClientConfig{Runner: mock, Instance: 200, PollInterval: time.Millisecond})

	tcRes, err := CreateTrueCopyPair(context.Background(), local, TrueCopyCreateOptions{
		Group:           "ora_tc",
		DevName:         "vol01",
		Fence:           FenceData,
		PVOL:            "0x100A",
		CreateSVOL:      true,
		SVOLPoolID:      0,
		CreateCopyGroup: true,
		RemoteClient:    remote,
		Wait:            true,
		HorcmSync: HorcmSyncOptions{
			Enabled: true,
			Mode:    HorcmModeLDEVG,
			ConfDir: tmp,
			User:    curUser.Username,
		},
	})
	if err != nil {
		t.Fatalf("TrueCopy with HorcmSync failed: %v", err)
	}
	if tcRes.HorcmSync == nil || len(tcRes.HorcmSync.UpdatedFiles) != 2 || len(tcRes.HorcmSync.RestartedInstances) != 2 {
		t.Fatalf("expected 2 updated files and 2 restarted instances, got %+v", tcRes.HorcmSync)
	}

	// Verify horcm100.conf points to horcm200 (10.1.1.20:11200) and horcm200.conf points to horcm100 (10.1.1.10:11100).
	c100, _ := horcm.ParseFile(conf100)
	c200, _ := horcm.ParseFile(conf200)
	if len(c100.LDEVGs) != 1 || c100.LDEVGs[0].GroupName != "ora_tc_P" || c100.LDEVGs[0].Serial != "560123" ||
		len(c100.Insts) != 1 || c100.Insts[0].IPAddress != "10.1.1.20" || c100.Insts[0].Service != "11200" {
		t.Errorf("unexpected horcm100.conf content: LDEVGs=%+v Insts=%+v", c100.LDEVGs, c100.Insts)
	}
	if len(c200.LDEVGs) != 1 || c200.LDEVGs[0].GroupName != "ora_tc_S" || c200.LDEVGs[0].Serial != "560999" ||
		len(c200.Insts) != 1 || c200.Insts[0].IPAddress != "10.1.1.10" || c200.Insts[0].Service != "11100" {
		t.Errorf("unexpected horcm200.conf content: LDEVGs=%+v Insts=%+v", c200.LDEVGs, c200.Insts)
	}

	// Verify BOTH horcmstart.sh 100 and horcmstart.sh 200 ran BEFORE paircreate!
	start100Idx, start200Idx, pairCreateIdx := -1, -1, -1
	for idx, c := range mock.RecordedCalls() {
		if c.Name == "horcmstart.sh" && len(c.Args) == 1 && c.Args[0] == "100" {
			start100Idx = idx
		}
		if c.Name == "horcmstart.sh" && len(c.Args) == 1 && c.Args[0] == "200" {
			start200Idx = idx
		}
		if c.Name == "paircreate" {
			pairCreateIdx = idx
		}
	}
	if start100Idx < 0 || start200Idx < 0 || pairCreateIdx < 0 || start100Idx > pairCreateIdx || start200Idx > pairCreateIdx {
		t.Errorf("expected horcmstart 100 (%d) and 200 (%d) BEFORE paircreate (%d)", start100Idx, start200Idx, pairCreateIdx)
	}

	// 2. ShadowImage with --update-horcm + --simplex edits horcm100.conf, restarts before paircreate,
	//    then removes temporary group from horcm100.conf and restarts cleanly after simplex unpair!
	siMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "add ldev"):
				return execx.Result{Stdout: "REQID : 00000902\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get command_status"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000902 - - - 560123 0x200B -\n"}, nil
			case spec.Name == "pairdisplay":
				return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	siClient := NewClient(ClientConfig{Runner: siMock, Instance: 100, PollInterval: time.Millisecond})
	siRes, err := CloneAndSplit(context.Background(), siClient, CloneOptions{
		Method:       CloneMethodSI,
		SourceLDEV:   "0x100A",
		CreateTarget: true,
		TargetPoolID: 0,
		MirrorID:     -1,
		Simplex:      true,
		Wait:         true,
		HorcmSync: HorcmSyncOptions{
			Enabled: true,
			Mode:    HorcmModeLDEVG,
			ConfDir: tmp,
			User:    curUser.Username,
		},
	})
	if err != nil {
		t.Fatalf("ShadowImage with HorcmSync failed: %v", err)
	}
	if siRes.HorcmSync == nil || len(siRes.HorcmSync.RestartedInstances) != 1 || !siRes.GroupsCleaned {
		t.Fatalf("unexpected SI HorcmSync result: %+v", siRes)
	}

	// Verify temporary vspctl_si_* group was cleaned out of horcm100.conf while ora_tc remained intact!
	afterSI, _ := horcm.ParseFile(conf100)
	if len(afterSI.LDEVGs) != 1 || afterSI.LDEVGs[0].DevGroup != "ora_tc" {
		t.Errorf("temporary SI group leaked in horcm100.conf: %+v", afterSI.LDEVGs)
	}
	// Expect 2 horcmstart.sh 100 calls: 1 before paircreate, 1 after cleanup.
	starts := 0
	for _, c := range siMock.RecordedCalls() {
		if c.Name == "horcmstart.sh" {
			starts++
		}
	}
	if starts != 2 {
		t.Errorf("expected 2 horcmstart.sh calls (pre-paircreate + post-cleanup), got %d", starts)
	}
}
