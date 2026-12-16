package cci

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
)

func TestStressShadowImageQuickSplitWithSimplexRejected(t *testing.T) {
	mock := &execx.MockRunner{}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100})

	_, err := CloneAndSplit(context.Background(), client, CloneOptions{
		Method:     CloneMethodSI,
		Group:      "si_grp",
		QuickSplit: true,
		Simplex:    true,
		Wait:       true,
	})
	if err == nil || !strings.Contains(err.Error(), "quick-split") {
		t.Fatalf("expected error refusing --quick-split + --simplex (unsafe data truncation), got %v", err)
	}
	if len(mock.Calls) != 0 {
		t.Errorf("expected 0 commands executed before rejecting invalid flag combo, got %d", len(mock.Calls))
	}
}

func TestStressShadowImagePaircreateFailureCleansUpHorcmAndGroups(t *testing.T) {
	tmp := t.TempDir()
	localConf := filepath.Join(tmp, "horcm100.conf")
	_ = os.WriteFile(localConf, []byte("HORCM_MON\nlocalhost 11100 1000 3000\n\nHORCM_CMD\n/dev/sdc\n"), 0o640)

	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleDRSLDEVOutput}, nil
			case spec.Name == "pairdisplay":
				return execx.Result{Stdout: "LDEV 1000(L) (CL1-A,0,0) 560123 1000..SMPL ---- ------ - ---- -\n"}, nil
			case spec.Name == "paircreate":
				return execx.Result{ExitCode: 255}, errors.New("simulated paircreate failure")
			}
			return execx.Result{}, nil
		},
	}

	curUser := ""
	if u, err := user.Current(); err == nil {
		curUser = u.Username
	}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100})
	_, err := CloneAndSplit(context.Background(), client, CloneOptions{
		Method:     CloneMethodSI,
		SourceLDEV: "0x1000",
		TargetLDEV: "0x2000",
		MirrorID:   -1,
		HorcmSync: HorcmSyncOptions{
			Enabled:   true,
			LocalConf: localConf,
			User:      curUser,
			NoRestart: true,
		},
	})
	if err == nil || !strings.Contains(err.Error(), "paircreate") {
		t.Fatalf("expected paircreate failure after writing horcm100.conf, got %v", err)
	}

	// Verify temporary group was removed from horcm100.conf on paircreate failure!
	raw, _ := os.ReadFile(localConf)
	if strings.Contains(string(raw), "vspctl_si_") {
		t.Errorf("LEAKED temporary ShadowImage group in horcm100.conf after paircreate failure:\n%s", string(raw))
	}
}

func TestStressTrueCopyRemoteSVOLCheckAllFourMUsAndInvalidFlagCombo(t *testing.T) {
	// 1. Refuse --svol-rw without --split (or with --simplex).
	mock := &execx.MockRunner{}
	c := NewClient(ClientConfig{Runner: mock, Instance: 100})
	if _, err := CreateTrueCopyPair(context.Background(), c, TrueCopyCreateOptions{
		Group:         "ora_tc",
		SVOLReadWrite: true,
		Split:         false,
	}); err == nil {
		t.Errorf("expected error when --svol-rw is set without --split")
	}
	if _, err := CreateTrueCopyPair(context.Background(), c, TrueCopyCreateOptions{
		Group:         "ora_tc",
		SVOLReadWrite: true,
		Split:         true,
		Simplex:       true,
	}); err == nil {
		t.Errorf("expected error when --svol-rw is combined with --simplex")
	}

	// 2. Remote S-VOL already paired on MU# 2 (not MU# 0!) when local selects MU# 0 MUST be caught!
	localMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			if spec.Name == "raidcom" {
				return execx.Result{Stdout: sampleDRSLDEVOutput}, nil
			}
			return execx.Result{Stdout: "LDEV 1000(L) (CL1-A,0,0) 560123 1000..SMPL ---- ------ - ---- -\n"}, nil
		},
	}
	remoteMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if spec.Name == "raidcom" {
				return execx.Result{Stdout: "Serial# : 560999\nLDEV : 2000\nVOL_Capacity(BLK) : 209715200\nB_POOLID : 0\nSTS : NML\n"}, nil
			}
			// Remote S-VOL is free on MU# 0, 1, 3, but already an active S-VOL on MU# 2!
			if spec.Name == "pairdisplay" && strings.Contains(joined, "0x2000 2 ") {
				return execx.Result{Stdout: "LDEV 2000(L) (CL1-B,0,0) 560999 2000..S-VOL PAIR NEVER 100 3000 -\n"}, nil
			}
			return execx.Result{Stdout: "LDEV 2000(L) (CL1-B,0,0) 560999 2000..SMPL ---- ------ - ---- -\n"}, nil
		},
	}

	localClient := NewClient(ClientConfig{Runner: localMock, Instance: 100})
	remoteClient := NewClient(ClientConfig{Runner: remoteMock, Instance: 200})

	_, err := CreateTrueCopyPair(context.Background(), localClient, TrueCopyCreateOptions{
		Group:        "ora_tc",
		DevName:      "vol01",
		PVOL:         "0x1000",
		SVOL:         "0x2000",
		RemoteClient: remoteClient,
	})
	if err == nil || !strings.Contains(err.Error(), "MU# 2") {
		t.Fatalf("expected pre-flight detection of remote S-VOL already paired on MU# 2, got %v", err)
	}
}

func TestStressTrueCopyHorcmSyncFailureRollsBackGroups(t *testing.T) {
	var localDelDG, remoteDelDG, localDelCG, remoteDelCG bool
	localMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleDRSLDEVOutput}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "delete device_grp"):
				localDelDG = true
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "delete copy_grp"):
				localDelCG = true
			case spec.Name == "pairdisplay":
				return execx.Result{Stdout: "LDEV 1000(L) (CL1-A,0,0) 560123 1000..SMPL ---- ------ - ---- -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}
	remoteMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: "Serial# : 560999\nLDEV : 2000\nVOL_Capacity(BLK) : 209715200\nB_POOLID : 0\nSTS : NML\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "delete device_grp"):
				remoteDelDG = true
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "delete copy_grp"):
				remoteDelCG = true
			case spec.Name == "pairdisplay":
				return execx.Result{Stdout: "LDEV 2000(L) (CL1-B,0,0) 560999 2000..SMPL ---- ------ - ---- -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	localClient := NewClient(ClientConfig{Runner: localMock, Instance: 100})
	remoteClient := NewClient(ClientConfig{Runner: remoteMock, Instance: 200})

	// Point --local-conf to a nonexistent path so syncHorcmConfigs fails AFTER groups are created.
	_, err := CreateTrueCopyPair(context.Background(), localClient, TrueCopyCreateOptions{
		Group:           "ora_tc",
		DevName:         "vol01",
		PVOL:            "0x1000",
		SVOL:            "0x2000",
		CreateCopyGroup: true,
		RemoteClient:    remoteClient,
		HorcmSync: HorcmSyncOptions{
			Enabled:   true,
			LocalConf: filepath.Join(t.TempDir(), "does_not_exist.conf"),
		},
	})
	if err == nil {
		t.Fatalf("expected syncHorcmConfigs error")
	}
	if !localDelCG || !remoteDelCG || !localDelDG || !remoteDelDG {
		t.Errorf("expected full rollback of copy_grp/device_grp on syncHorcmConfigs failure: localCG=%v remoteCG=%v localDG=%v remoteDG=%v",
			localDelCG, remoteDelCG, localDelDG, remoteDelDG)
	}
}

func TestStressClientRecordDryRunMonotonicity(t *testing.T) {
	c := NewClient(ClientConfig{Instance: 100, DryRun: true})
	var wg sync.WaitGroup
	wg.Add(32)
	for range 32 {
		go func() {
			defer wg.Done()
			for range 100 {
				c.RecordDryRunNote("note")
			}
		}()
	}
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.plannedCommands) != 3200 {
		t.Fatalf("got %d entries, want 3200", len(c.plannedCommands))
	}
	for i := 1; i < len(c.plannedCommands); i++ {
		if c.plannedCommands[i].seq <= c.plannedCommands[i-1].seq {
			t.Fatalf("non-monotonic sequence numbers in plannedCommands at index %d: %d <= %d",
				i, c.plannedCommands[i].seq, c.plannedCommands[i-1].seq)
		}
	}
}

func TestStressConcurrentCloneAndSnapshotCancellation(t *testing.T) {
	// Ensure WaitForTargetSnapshots & WaitCommandStatus exit immediately on context cancel.
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			return execx.Result{
				Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)\ng1 P-VOL SMPP 560123 1000 0 - 0 10 C - TI_ADV -\n",
			}, nil
		},
	}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: 5 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := waitForTargetSnapshots(ctx, client, nil, "g1", -1, "PSUS", 5*time.Minute, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("cancellation took too long: %s", elapsed)
	}
}
