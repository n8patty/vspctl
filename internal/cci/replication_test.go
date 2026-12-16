package cci

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
)

func TestParsePairDisplayAllFormats(t *testing.T) {
	raw := `Group   PairVol(L/R) (Port#,TID,LU),Seq#,LDEV#.P/S,Status,Fence,%,P-LDEV# M
ora_tc  vol01(L)     (CL1-A , 0,  0) 560123  100a..P-VOL PAIR NEVER 100 200a -
ora_tc  vol01(R)     (CL1-B , 0,  0) 560999  200a..S-VOL PAIR NEVER 100 100a -
ora_tc  vol02(L)     (CL1-A,0,1) 560123 100b..P-VOL COPY DATA 64 560999 200b -
ora_tc  vol03(L)     (CL1-A,0,2) 560123 100c..SMPL ---- ------ - ---- -
sigrp   svol1 L CL1-A 0 1 560123 100d P-VOL PSUS 100 560123 200d -
`
	pairs, err := ParsePairDisplayOutput(raw)
	if err != nil {
		t.Fatalf("ParsePairDisplayOutput failed: %v", err)
	}
	if len(pairs) != 5 {
		t.Fatalf("got %d pairs, want 5: %+v", len(pairs), pairs)
	}

	if pairs[0].Group != "ora_tc" || pairs[0].PairVol != "vol01" || pairs[0].Location != "L" ||
		pairs[0].Serial != "560123" || pairs[0].LDEV != "100a" || pairs[0].Role != "P-VOL" ||
		pairs[0].Status != "PAIR" || pairs[0].Fence != "NEVER" || pairs[0].CopyPct != 100 || pairs[0].PairedLDEV != "200a" {
		t.Errorf("pairs[0] mismatch: %+v", pairs[0])
	}
	if pairs[2].Status != "COPY" || pairs[2].Fence != "DATA" || pairs[2].CopyPct != 64 ||
		pairs[2].RemoteSerial != "560999" || pairs[2].PairedLDEV != "200b" {
		t.Errorf("pairs[2] mismatch: %+v", pairs[2])
	}
	if pairs[3].Role != "SMPL" || pairs[3].Status != "SMPL" {
		t.Errorf("pairs[3] mismatch: %+v", pairs[3])
	}
	if pairs[4].Group != "sigrp" || pairs[4].Location != "L" || pairs[4].Status != "PSUS" || pairs[4].PairedLDEV != "200d" {
		t.Errorf("pairs[4] mismatch: %+v", pairs[4])
	}
}

func TestParseCopyAndDeviceGroups(t *testing.T) {
	cgOut := `COPY_GROUP LDEV_GROUP MU# JID# Serial#
ora_tc     ora_dg_p   0   -    560123
si_grp     si_dg_p    0   -    560123
si_grp     si_dg_s    0   -    560123
`
	cgs, err := ParseCopyGroupOutput(cgOut)
	if err != nil || len(cgs) != 3 {
		t.Fatalf("ParseCopyGroupOutput = (%+v, %v)", cgs, err)
	}
	if cgs[0].CopyGroup != "ora_tc" || cgs[0].DeviceGroup != "ora_dg_p" || cgs[0].MirrorID != "0" || cgs[0].Serial != "560123" {
		t.Errorf("unexpected cg[0]: %+v", cgs[0])
	}

	dgListOut := `LDEV_GROUP Serial#
ora_dg_p   560123
app_dg_p   560123
`
	dgs, err := ParseDeviceGroupListOutput(dgListOut)
	if err != nil || len(dgs) != 2 || dgs[0].DeviceGroup != "ora_dg_p" {
		t.Fatalf("ParseDeviceGroupListOutput = (%+v, %v)", dgs, err)
	}

	dgMembersOut := `LDEV_GROUP LDEV_NAME LDEV# Serial#
ora_dg_p   vol01     4106  560123
ora_dg_p   vol02     0x100b 560123
`
	members, err := ParseDeviceGroupMembersOutput(dgMembersOut)
	if err != nil || len(members) != 2 {
		t.Fatalf("ParseDeviceGroupMembersOutput = (%+v, %v)", members, err)
	}
	if members[0].DeviceName != "vol01" || members[0].LDEVHex != "0x100A" || members[0].LDEVColon != "10:0A" {
		t.Errorf("unexpected member[0]: %+v", members[0])
	}
	if members[1].DeviceName != "vol02" || members[1].LDEVHex != "0x100B" {
		t.Errorf("unexpected member[1]: %+v", members[1])
	}
}

func TestCreateTrueCopyPairDynamicAndWait(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			case spec.Name == "pairdisplay" && strings.HasPrefix(joined, "-d "):
				return execx.Result{Stdout: "LDEV 1000(L) (CL1-A,0,0) 560123 1000..SMPL ---- ------ - ---- -\n"}, nil
			case spec.Name == "pairdisplay":
				return execx.Result{
					Stdout: "Group PairVol(L/R) (Port#,TID,LU),Seq#,LDEV#.P/S,Status,Fence,%,P-LDEV# M\nora_tc vol01(L) (CL1-A,0,0) 560123 1000..P-VOL PAIR DATA 100 2000 -\n",
				}, nil
			}
			return execx.Result{}, nil
		},
	}

	local := NewClient(ClientConfig{Runner: mock, Instance: 100})
	remote := NewClient(ClientConfig{Runner: mock, Instance: 200})

	mu := 0
	res, err := CreateTrueCopyPair(context.Background(), local, TrueCopyCreateOptions{
		Group:           "ora_tc",
		DevName:         "vol01",
		Fence:           FenceData,
		Direction:       "local",
		CopyPace:        5,
		PVOL:            "0x1000",
		SVOL:            "0x2000",
		CreateCopyGroup: true,
		MirrorID:        &mu,
		RemoteClient:    remote,
		Wait:            true,
		Timeout:         60 * time.Second,
	})
	if err != nil {
		t.Fatalf("CreateTrueCopyPair failed: %v", err)
	}
	if !res.RegisteredDGs || !res.CreatedCopyGrp || res.FinalStatus != "PAIR" || res.CopyPct != 100 || res.MirrorID != "0" {
		t.Fatalf("unexpected TrueCopyCreateResult: %+v", res)
	}

	var pc *execx.CommandSpec
	for i := range mock.RecordedCalls() {
		c := mock.RecordedCalls()[i]
		if c.Name == "paircreate" {
			pc = &c
			break
		}
	}
	if pc == nil {
		t.Fatal("paircreate was not called")
	}
	for _, kv := range pc.Env {
		if strings.HasPrefix(kv, "HORCC_MRCF=") {
			t.Errorf("TrueCopy paircreate should not set HORCC_MRCF, got env %v", pc.Env)
		}
	}
	pcArgs := strings.Join(pc.Args, " ")
	for _, want := range []string{"-g ora_tc", "-d vol01", "-f data", "-vl", "-c 5", "-I100"} {
		if !strings.Contains(pcArgs, want) {
			t.Errorf("paircreate args %q missing %q", pcArgs, want)
		}
	}
}

func TestCreateTrueCopyPairAutoSVOLAutoMUAndAutoSplit(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "add ldev"):
				return execx.Result{Stdout: "REQID : 00000801\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "modify ldev"):
				return execx.Result{Stdout: "REQID : 00000802\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get command_status -request_id 00000801"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000801 - - - 560999 0x200A -\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get command_status -request_id 00000802"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000802 - - - 560999 - -\n"}, nil
			case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 0"):
				return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR NEVER 100 560888 3000 -\n"}, nil
			case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 1"):
				return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL PSUS NEVER 100 560777 3001 -\n"}, nil
			case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 2"):
				return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n"}, nil
			case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 3"):
				return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n"}, nil
			case spec.Name == "pairdisplay":
				return execx.Result{Stdout: "ora_tc vol01(L) (CL1-A,0,0) 560123 100a..P-VOL PSUS DATA 100 560999 200a -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	local := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})
	remote := NewClient(ClientConfig{Runner: mock, Instance: 200, PollInterval: time.Millisecond})

	res, err := CreateTrueCopyPair(context.Background(), local, TrueCopyCreateOptions{
		Group:           "ora_tc",
		DevName:         "vol01",
		Fence:           FenceData,
		PVOL:            "0x100A",
		CreateSVOL:      true,
		SVOLPoolID:      -1, // Inherit P-VOL pool 0
		SVOLName:        "ora_svol_01",
		SVOLDedupe:      true,
		SVOLCompression: true,
		SVOLSavingMode:  "inline",
		SVOLDRS:         true,
		CreateCopyGroup: true,
		RemoteClient:    remote,
		Split:           true,
		SVOLReadWrite:   true,
		Timeout:         60 * time.Second,
	})
	if err != nil {
		t.Fatalf("CreateTrueCopyPair auto-svol+split failed: %v", err)
	}
	if !res.SVOLCreated || res.SVOL != "0x200A" || res.SVOLName != "ora_svol_01" || res.MirrorID != "2" || res.FinalStatus != "PSUS" {
		t.Fatalf("unexpected result: %+v", res)
	}

	var sawRemoteAddLDEV, sawCopyGrpMU2, sawSplitRW bool
	for _, c := range mock.RecordedCalls() {
		line := strings.Join(c.Args, " ")
		if c.Name == "raidcom" && strings.Contains(line, "add ldev -pool 0 -ldev_id auto -capacity 1048576000 -capacity_saving deduplication_compression -capacity_saving_mode inline -drs enable") && strings.HasSuffix(line, "-I200") {
			sawRemoteAddLDEV = true
		}
		if c.Name == "raidcom" && strings.Contains(line, "add copy_grp -copy_grp_name ora_tc") && strings.Contains(line, "-mirror_id 2") {
			sawCopyGrpMU2 = true
		}
		if c.Name == "pairsplit" && strings.Contains(line, "-g ora_tc -d vol01 -rw -I100") {
			sawSplitRW = true
		}
	}
	if !sawRemoteAddLDEV || !sawCopyGrpMU2 || !sawSplitRW {
		t.Errorf("missing expected calls: remoteAddLDEV=%v copyGrpMU2=%v splitRW=%v", sawRemoteAddLDEV, sawCopyGrpMU2, sawSplitRW)
	}
}

func TestCreateTrueCopyPairGuards(t *testing.T) {
	// 1. All 4 TC MUs occupied -> fails fast BEFORE allocating remote S-VOL.
	t.Run("all_4_mus_occupied_no_remote_svol_created", func(t *testing.T) {
		var remoteAllocated atomic.Bool
		mock := &execx.MockRunner{
			Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
					return execx.Result{Stdout: sampleGetLDEVOutput}, nil
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "add ldev"):
					remoteAllocated.Store(true)
				case spec.Name == "pairdisplay" && strings.HasPrefix(joined, "-d 560123 0x100A "):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR NEVER 100 560999 2000 -\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		local := NewClient(ClientConfig{Runner: mock, Instance: 100})
		remote := NewClient(ClientConfig{Runner: mock, Instance: 200})
		_, err := CreateTrueCopyPair(context.Background(), local, TrueCopyCreateOptions{
			Group:        "ora_tc",
			DevName:      "vol01",
			PVOL:         "0x100A",
			CreateSVOL:   true,
			SVOLPoolID:   0,
			RemoteClient: remote,
		})
		if err == nil || !strings.Contains(err.Error(), "all 4 TrueCopy mirror units") {
			t.Fatalf("expected all 4 MUs occupied error, got: %v", err)
		}
		if remoteAllocated.Load() {
			t.Fatal("MUST NOT create remote S-VOL when all 4 TrueCopy MUs are occupied")
		}
	})

	// 2. Existing remote S-VOL block size mismatch -> fails fast before adding groups.
	t.Run("capacity_mismatch_fails_fast", func(t *testing.T) {
		mock := &execx.MockRunner{
			Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case spec.Name == "raidcom" && strings.Contains(joined, "get ldev -ldev_id 0x100A"):
					return execx.Result{Stdout: sampleGetLDEVOutput}, nil
				case spec.Name == "raidcom" && strings.Contains(joined, "get ldev -ldev_id 0x2000"):
					return execx.Result{Stdout: "Serial# : 560999\nLDEV : 2000\nVOL_Capacity(BLK) : 524288000\nSTS : NML\n"}, nil
				case spec.Name == "pairdisplay" && strings.HasPrefix(joined, "-d "):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		local := NewClient(ClientConfig{Runner: mock, Instance: 100})
		remote := NewClient(ClientConfig{Runner: mock, Instance: 200})
		_, err := CreateTrueCopyPair(context.Background(), local, TrueCopyCreateOptions{
			Group:        "ora_tc",
			DevName:      "vol01",
			PVOL:         "0x100A",
			SVOL:         "0x2000",
			RemoteClient: remote,
		})
		if err == nil || !strings.Contains(err.Error(), "capacity mismatch") {
			t.Fatalf("expected capacity mismatch error, got: %v", err)
		}
	})

	// 3. Existing remote S-VOL already an active S-VOL -> fails fast.
	t.Run("existing_remote_svol_already_paired", func(t *testing.T) {
		mock := &execx.MockRunner{
			Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
					return execx.Result{Stdout: sampleGetLDEVOutput}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n"}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x2000"):
					return execx.Result{Stdout: "LDEV 2000(L) (CL1-B,0,0) 560123 2000..S-VOL PAIR DATA 100 560123 0999 -\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		local := NewClient(ClientConfig{Runner: mock, Instance: 100})
		remote := NewClient(ClientConfig{Runner: mock, Instance: 200})
		_, err := CreateTrueCopyPair(context.Background(), local, TrueCopyCreateOptions{
			Group:        "ora_tc",
			DevName:      "vol01",
			PVOL:         "0x100A",
			SVOL:         "0x2000",
			RemoteClient: remote,
		})
		if err == nil || !strings.Contains(err.Error(), "already paired") {
			t.Fatalf("expected already paired error, got: %v", err)
		}
	})
}

func TestSplitAndResyncPair(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			if spec.Name == "pairdisplay" {
				return execx.Result{Stdout: "ora_tc vol01(L) (CL1-A,0,0) 560123 1000..P-VOL PSUS DATA 100 560999 2000 -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100})

	sRes, err := SplitPair(context.Background(), client, PairActionOptions{
		Group:         "ora_tc",
		DevName:       "vol01",
		SVOLReadWrite: true,
		Wait:          true,
		Timeout:       10 * time.Second,
	})
	if err != nil || sRes.FinalStatus != "PSUS" {
		t.Fatalf("SplitPair failed: res=%+v err=%v", sRes, err)
	}

	rRes, err := ResyncPair(context.Background(), client, PairActionOptions{
		Group:      "ora_tc",
		DevName:    "vol01",
		CopyPace:   7,
		SwapResync: true,
		Wait:       true,
		Timeout:    10 * time.Second,
	})
	if err != nil || rRes.Action != "resync" {
		t.Fatalf("ResyncPair failed: res=%+v err=%v", rRes, err)
	}

	var sawSplitRW, sawResyncSwaps bool
	for _, c := range mock.RecordedCalls() {
		line := strings.Join(c.Args, " ")
		if c.Name == "pairsplit" && strings.Contains(line, "-g ora_tc -d vol01 -rw -I100") {
			sawSplitRW = true
		}
		if c.Name == "pairresync" && strings.Contains(line, "-g ora_tc -d vol01 -c 7 -swaps -I100") {
			sawResyncSwaps = true
		}
	}
	if !sawSplitRW || !sawResyncSwaps {
		t.Errorf("missing expected lifecycle calls: splitRW=%v resyncSwaps=%v", sawSplitRW, sawResyncSwaps)
	}
}

func TestListPairsConcurrentAndFilter(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if spec.Name == "raidcom" && strings.HasPrefix(joined, "get copy_grp") {
				return execx.Result{Stdout: "COPY_GROUP LDEV_GROUP MU# JID# Serial#\nora_tc ora_dg 0 - 560123\napp_tc app_dg 0 - 560123\n"}, nil
			}
			if spec.Name == "pairdisplay" && strings.Contains(joined, "-g ora_tc") {
				return execx.Result{Stdout: "ora_tc vol01(L) (CL1-A,0,0) 560123 1000..P-VOL PAIR NEVER 100 2000 -\n"}, nil
			}
			if spec.Name == "pairdisplay" && strings.Contains(joined, "-g app_tc") {
				return execx.Result{Stdout: "app_tc app01(L) (CL1-A,0,1) 560123 1001..P-VOL PSUS NEVER 100 2001 -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100})
	pairs, err := ListPairs(context.Background(), client, PairListOptions{
		All:          true,
		StatusFilter: "PSUS",
		ConfDir:      t.TempDir(),
	})
	if err != nil {
		t.Fatalf("ListPairs failed: %v", err)
	}
	if len(pairs) != 1 || pairs[0].Group != "app_tc" || pairs[0].Status != "PSUS" {
		t.Fatalf("unexpected filtered pairs: %+v", pairs)
	}
}

func TestRenamePairInDeviceGroupLockstepAndRollback(t *testing.T) {
	// 1. Successful lockstep rename across local (I100) and remote (I200) + --rename-ldev.
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "pairdisplay":
				return execx.Result{Stdout: "ora_tc vol01(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR NEVER 100 200a -\n"}, nil
			case strings.Contains(joined, "get device_grp -device_grp_name ora_dg_p"):
				return execx.Result{Stdout: "LDEV_GROUP LDEV_NAME LDEV# Serial#\nora_dg_p vol01 0x100A 560123\n"}, nil
			case strings.Contains(joined, "get device_grp -device_grp_name ora_dg_s"):
				return execx.Result{Stdout: "LDEV_GROUP LDEV_NAME LDEV# Serial#\nora_dg_s vol01 0x200A 560999\n"}, nil
			case strings.HasPrefix(joined, "modify ldev"):
				return execx.Result{Stdout: "REQID : 00000401\n"}, nil
			case strings.HasPrefix(joined, "get command_status"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000401 - - - 560123 - -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	local := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})
	remote := NewClient(ClientConfig{Runner: mock, Instance: 200, PollInterval: time.Millisecond})

	res, err := RenamePairInDeviceGroup(context.Background(), local, PairRenameOptions{
		DeviceGroup:       "ora_dg_p",
		RemoteDeviceGroup: "ora_dg_s",
		CopyGroup:         "ora_tc",
		OldName:           "vol01",
		NewName:           "prod_db_01",
		RemoteClient:      remote,
		RenameLDEV:        true,
	})
	if err != nil {
		t.Fatalf("RenamePairInDeviceGroup failed: %v", err)
	}
	if res.LocalLDEV != "0x100A" || res.RemoteLDEV != "0x200A" || !res.RemoteRenamed || !res.LDEVRenamed {
		t.Fatalf("unexpected rename result: %+v", res)
	}

	// 2. Rollback check: if remote add fails, local side must be rolled back to old name!
	rollbackMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if strings.Contains(joined, "get device_grp -device_grp_name ora_dg_p") {
				return execx.Result{Stdout: "LDEV_GROUP LDEV_NAME LDEV# Serial#\nora_dg_p vol01 0x100A 560123\n"}, nil
			}
			if strings.Contains(joined, "get device_grp -device_grp_name ora_dg_s") {
				return execx.Result{Stdout: "LDEV_GROUP LDEV_NAME LDEV# Serial#\nora_dg_s vol01 0x200A 560999\n"}, nil
			}
			if strings.Contains(joined, "add device_grp -device_grp_name ora_dg_s prod_db_01") {
				return execx.Result{}, errors.New("simulated remote array error")
			}
			return execx.Result{}, nil
		},
	}
	rbLocal := NewClient(ClientConfig{Runner: rollbackMock, Instance: 100})
	rbRemote := NewClient(ClientConfig{Runner: rollbackMock, Instance: 200})

	_, err = RenamePairInDeviceGroup(context.Background(), rbLocal, PairRenameOptions{
		DeviceGroup:       "ora_dg_p",
		RemoteDeviceGroup: "ora_dg_s",
		OldName:           "vol01",
		NewName:           "prod_db_01",
		RemoteClient:      rbRemote,
		SkipPairCheck:     true,
	})
	if err == nil || !strings.Contains(err.Error(), "rolled back both sides") {
		t.Fatalf("expected rollback error, got: %v", err)
	}
	var sawLocalRestore, sawRemoteRestore bool
	for _, c := range rollbackMock.RecordedCalls() {
		line := strings.Join(c.Args, " ")
		if strings.Contains(line, "add device_grp -device_grp_name ora_dg_p vol01 -ldev_id 0x100A") {
			sawLocalRestore = true
		}
		if strings.Contains(line, "add device_grp -device_grp_name ora_dg_s vol01 -ldev_id 0x200A") {
			sawRemoteRestore = true
		}
	}
	if !sawLocalRestore || !sawRemoteRestore {
		t.Errorf("expected rollback adds on both local (%v) and remote (%v)", sawLocalRestore, sawRemoteRestore)
	}

	// 3. Safety refusal during active COPY state.
	copyMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			if spec.Name == "pairdisplay" {
				return execx.Result{Stdout: "ora_tc vol01(L) (CL1-A,0,0) 560123 100a..P-VOL COPY NEVER 42 200a -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}
	copyClient := NewClient(ClientConfig{Runner: copyMock, Instance: 100})
	_, err = RenamePairInDeviceGroup(context.Background(), copyClient, PairRenameOptions{
		DeviceGroup: "ora_dg_p",
		CopyGroup:   "ora_tc",
		OldName:     "vol01",
		NewName:     "prod_db_01",
	})
	if err == nil || !strings.Contains(err.Error(), "currently in COPY state") {
		t.Errorf("expected COPY state safety error, got: %v", err)
	}
}
