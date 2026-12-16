package cci

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/ldevid"
)

const sampleGetLDEVOutput = `Serial# : 560123
LDEV : 100a
SL : 0
CL : 0
VOL_TYPE : OPEN-V-CVS
VOL_Capacity(BLK) : 1048576000
NUM_LDEV : 1
LDEVs : 100a
NUM_PORT : 2
PORTs : CL1-A-3-0 CL2-A-3-0
F_POOLID : NONE
VOL_ATTR : CVS : HDP : DRS
B_POOLID : 0
LDEV_NAMING : prod_ora_01
STS : NML
OP_SEQ# : 0
AL_STATUS : DEDUPLICATION_COMPRESSION
COM_STATUS : ENABLED
SAVING_MODE : INLINE
RSGID : 0
CLPR : 0
MP# : 0
`

const sampleGetPoolOutput = `PID  POLS  U(%)  AV_CAP(MB)  TP_CAP(MB)  W(%)  H(%)  LC  VCNT  PT   POOL_NAME
0    POLN  42    12000000    20000000    70    80    -   512   HDP  Tier0_NVMe
1    POLN  18    4100000     5000000     70    80    -   128   HTI  Snap_Pool_01
`

func TestParsers(t *testing.T) {
	reqID, err := ParseReqID("REQID : 0000010a\n")
	if err != nil || reqID != "0000010a" {
		t.Fatalf("ParseReqID = (%q, %v), want 0000010a", reqID, err)
	}

	st, err := ParseCommandStatus("REQID    R  SSB1  SSB2  Serial#  ID      Description\n0000010a -  -     -     560123   0x100a  -\n")
	if err != nil || !st.IsDone() || !st.IsSuccess() || st.ObjectID != "0x100a" {
		t.Fatalf("ParseCommandStatus unexpected: %+v, err=%v", st, err)
	}

	ldevs, err := ParseLDEVOutput(sampleGetLDEVOutput)
	if err != nil || len(ldevs) != 1 {
		t.Fatalf("ParseLDEVOutput = (%+v, %v)", ldevs, err)
	}
	l := ldevs[0]
	if l.LDEVHex != "0x100A" || l.LDEVColon != "10:0A" || l.Name != "prod_ora_01" || !l.DRS || l.CapacityBlocks != 1048576000 || l.NumPorts != 2 {
		t.Errorf("unexpected parsed LDEV: %+v", l)
	}

	pools, err := ParsePoolOutput(sampleGetPoolOutput)
	if err != nil || len(pools) != 2 {
		t.Fatalf("ParsePoolOutput = (%+v, %v)", pools, err)
	}
	if pools[0].PoolName != "Tier0_NVMe" || pools[1].PoolType != "HTI" || pools[1].UsedPercent != 18 {
		t.Errorf("unexpected parsed pools: %+v", pools)
	}

	snaps, err := ParseSnapshotOutput("SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME\ncln_grp P-VOL PSUS 560123 100a 3 200a 1 100 G--- 2026-12-15\n")
	if err != nil || len(snaps) != 1 || snaps[0].Status != "PSUS" || snaps[0].CopyPct != 100 || snaps[0].MirrorID != "3" {
		t.Errorf("unexpected parsed snapshots: %+v, err=%v", snaps, err)
	}

	pairs, err := ParsePairDisplayOutput("Group PairVol L/R Port# TID LU Seq# LDEV# P/S Status % Seq# P-LDEV# M\nsigrp vol01 L CL1-A 0 1 560123 100a P-VOL PSUS 100 560123 200a -\n")
	if err != nil || len(pairs) != 1 || pairs[0].Status != "PSUS" || pairs[0].PairedLDEV != "200a" {
		t.Errorf("unexpected parsed pairdisplay: %+v, err=%v", pairs, err)
	}
}

func TestCreateAndConfigureLDEV(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case strings.HasPrefix(joined, "add ldev"):
				return execx.Result{Stdout: "REQID : 00000101\n"}, nil
			case strings.HasPrefix(joined, "modify ldev"):
				return execx.Result{Stdout: "REQID : 00000102\n"}, nil
			case strings.HasPrefix(joined, "get command_status -request_id 00000101"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000101 - - - 560123 0x100A -\n"}, nil
			case strings.HasPrefix(joined, "get command_status -request_id 00000102"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000102 - - - 560123 - -\n"}, nil
			case strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			case strings.HasPrefix(joined, "add lun"):
				return execx.Result{Stdout: "LUN 0\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{
		Runner:       mock,
		Instance:     100,
		PollInterval: 5 * time.Millisecond,
	})

	res, err := CreateAndConfigureLDEV(context.Background(), client, CreateLDEVOptions{
		LDEVSpec:    "auto",
		PoolID:      0,
		Capacity:    "500GB",
		Name:        "prod_ora_01",
		Dedupe:      true,
		Compression: true,
		SavingMode:  "inline",
		DRS:         true,
		Ports:       []string{"CL1-A", "CL2-A"},
		HostGroup:   "prod_ora",
		LUNID:       -1,
		Verify:      true,
	})
	if err != nil {
		t.Fatalf("CreateAndConfigureLDEV failed: %v", err)
	}
	if res.LDEVHex != "0x100A" || res.Capacity != "500G" || res.CapacitySaving != SavingDedupeAndCompression || res.Verified == nil {
		t.Fatalf("unexpected result: %+v", res)
	}

	calls := mock.RecordedCalls()
	if len(calls) < 7 {
		t.Fatalf("expected >= 7 raidcom calls, got %d", len(calls))
	}
	// Verify add ldev passed exact capacity_saving, saving_mode, and drs flags.
	addArgs := strings.Join(calls[0].Args, " ")
	for _, needle := range []string{
		"-pool 0",
		"-ldev_id auto",
		"-capacity 500G",
		"-capacity_saving deduplication_compression",
		"-capacity_saving_mode inline",
		"-drs enable",
		"-request_id auto",
		"-I100",
	} {
		if !strings.Contains(addArgs, needle) {
			t.Errorf("add ldev args %q missing %q", addArgs, needle)
		}
	}
	// Verify naming ran against the auto-assigned LDEV 0x100A.
	modArgs := strings.Join(calls[2].Args, " ")
	if !strings.Contains(modArgs, "modify ldev -ldev_id 0x100A -ldev_name prod_ora_01") {
		t.Errorf("unexpected modify ldev args: %s", modArgs)
	}
}

func TestCloneAndSplitThinImage(t *testing.T) {
	var snapPolls atomic.Int32
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			case strings.HasPrefix(joined, "add ldev"):
				return execx.Result{Stdout: "REQID : 00000201\n"}, nil
			case strings.HasPrefix(joined, "modify ldev"):
				return execx.Result{Stdout: "REQID : 00000202\n"}, nil
			case strings.HasPrefix(joined, "get command_status -request_id 00000201"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000201 - - - 560123 0x200A -\n"}, nil
			case strings.HasPrefix(joined, "get command_status -request_id 00000202"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000202 - - - 560123 - -\n"}, nil
			case strings.HasPrefix(joined, "add snapshot"):
				return execx.Result{Stdout: ""}, nil
			case strings.HasPrefix(joined, "modify snapshot"):
				return execx.Result{Stdout: ""}, nil
			case strings.HasPrefix(joined, "delete snapshot"):
				return execx.Result{Stdout: ""}, nil
			case strings.HasPrefix(joined, "get snapshot"):
				n := snapPolls.Add(1)
				if n == 1 {
					return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME\ndb_cln P-VOL PAIR 560123 100a 3 200a 1 0 G--- -\n"}, nil
				}
				if n == 2 {
					return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME\ndb_cln P-VOL COPY 560123 100a 3 200a 1 55 G--- -\n"}, nil
				}
				return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME\ndb_cln P-VOL PSUS 560123 100a 3 200a 1 100 G--- 2026-12-15\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{
		Runner:       mock,
		Instance:     100,
		PollInterval: 5 * time.Millisecond,
	})

	res, err := CloneAndSplit(context.Background(), client, CloneOptions{
		Method:        CloneMethodTI,
		SourceLDEV:    "0x100A",
		CreateTarget:  true,
		TargetPoolID:  -1,
		TargetName:    "prod_ora_01_clone",
		SnapPoolID:    1,
		SnapshotGroup: "db_cln",
		MirrorID:      -1,
		FullClone:     true,
		Simplex:       true,
		Wait:          true,
		Timeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("CloneAndSplit TI failed: %v", err)
	}
	if !res.TargetCreated || res.TargetLDEV != "0x200A" || res.FinalStatus != "SMPL" || res.MirrorID != "3" {
		t.Fatalf("unexpected TI clone result: %+v", res)
	}

	// Ensure `raidcom add ldev` matched source block count 1048576000 and `modify snapshot -snapshot_data clone` + `delete snapshot` ran.
	var sawCapacity, sawClone, sawDelete bool
	for _, c := range mock.RecordedCalls() {
		line := strings.Join(c.Args, " ")
		if strings.Contains(line, "add ldev") && strings.Contains(line, "-capacity 1048576000") {
			sawCapacity = true
		}
		if strings.Contains(line, "modify snapshot -ldev_id 0x100A -mirror_id 3 -snapshot_data clone") {
			sawClone = true
		}
		if strings.Contains(line, "delete snapshot -ldev_id 0x100A -mirror_id 3") {
			sawDelete = true
		}
	}
	if !sawCapacity || !sawClone || !sawDelete {
		t.Errorf("missing expected TI calls: sawCapacity=%v sawClone=%v sawDelete=%v", sawCapacity, sawClone, sawDelete)
	}
}

func TestCloneAndSplitShadowImage(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			if spec.Name == "pairdisplay" {
				return execx.Result{
					Stdout: "Group PairVol L/R Port# TID LU Seq# LDEV# P/S Status % Seq# P-LDEV# M\nsigrp vol01 L CL1-A 0 1 560123 100a P-VOL PSUS 100 560123 200a -\n",
				}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100})
	res, err := CloneAndSplit(context.Background(), client, CloneOptions{
		Method:   CloneMethodSI,
		Group:    "sigrp",
		DevName:  "vol01",
		CopyPace: 5,
		Wait:     true,
		Timeout:  60 * time.Second,
	})
	if err != nil {
		t.Fatalf("CloneAndSplit SI failed: %v", err)
	}
	if res.FinalStatus != "PSUS" || res.CopyPct != 100 {
		t.Errorf("unexpected SI result: %+v", res)
	}

	calls := mock.RecordedCalls()
	wantBins := []string{"paircreate", "pairevtwait", "pairsplit", "pairevtwait", "pairdisplay"}
	if len(calls) != len(wantBins) {
		t.Fatalf("got %d calls, want %d", len(calls), len(wantBins))
	}
	for i, bin := range wantBins {
		if calls[i].Name != bin {
			t.Errorf("call[%d] = %s, want %s", i, calls[i].Name, bin)
		}
		hasMRCF := false
		for _, kv := range calls[i].Env {
			if kv == "HORCC_MRCF=1" {
				hasMRCF = true
			}
		}
		if !hasMRCF {
			t.Errorf("call[%d] (%s) missing HORCC_MRCF=1", i, bin)
		}
	}
}

func TestCloneAndSplitShadowImageAutoCreateTarget(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "add ldev"):
				return execx.Result{Stdout: "REQID : 00000501\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "modify ldev"):
				return execx.Result{Stdout: "REQID : 00000502\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get command_status -request_id 00000501"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000501 - - - 560123 0x200A -\n"}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get command_status -request_id 00000502"):
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000502 - - - 560123 - -\n"}, nil
			case spec.Name == "pairdisplay":
				return execx.Result{
					Stdout: "vspctl_si_100A_1 cln_100A(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n",
				}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})
	res, err := CloneAndSplit(context.Background(), client, CloneOptions{
		Method:       CloneMethodSI,
		SourceLDEV:   "0x100A",
		CreateTarget: true,
		TargetPoolID: -1, // Should inherit source B_POOLID : 0!
		TargetName:   "prod_ora_01_si",
		MirrorID:     -1,
		CopyPace:     5,
		Simplex:      true,
		Wait:         true,
		Timeout:      60 * time.Second,
	})
	if err != nil {
		t.Fatalf("CloneAndSplit SI auto-create failed: %v", err)
	}
	if !res.TargetCreated || res.SourceLDEV != "0x100A" || res.TargetLDEV != "0x200A" ||
		res.TargetName != "prod_ora_01_si" || !res.GroupsCleaned || res.FinalStatus != "SMPL" {
		t.Fatalf("unexpected dynamic SI clone result: %+v", res)
	}

	var sawAddTargetPool0, sawCopyGrp, sawPairCreate, sawDelCopyGrp bool
	for _, c := range mock.RecordedCalls() {
		line := strings.Join(c.Args, " ")
		if c.Name == "raidcom" && strings.Contains(line, "add ldev -pool 0 -ldev_id auto -capacity 1048576000") {
			sawAddTargetPool0 = true
		}
		if c.Name == "raidcom" && strings.HasPrefix(line, "add copy_grp -copy_grp_name ") && strings.Contains(line, "_P ") && strings.Contains(line, "_S") {
			sawCopyGrp = true
		}
		if c.Name == "paircreate" && strings.Contains(line, "-vl -c 5") {
			sawPairCreate = true
		}
		if c.Name == "raidcom" && strings.HasPrefix(line, "delete copy_grp -copy_grp_name ") {
			sawDelCopyGrp = true
		}
	}
	if !sawAddTargetPool0 || !sawCopyGrp || !sawPairCreate || !sawDelCopyGrp {
		t.Errorf("missing expected dynamic SI calls: addTarget=%v copyGrp=%v paircreate=%v delCopyGrp=%v",
			sawAddTargetPool0, sawCopyGrp, sawPairCreate, sawDelCopyGrp)
	}
	if res.MirrorID != "0" {
		t.Errorf("expected auto-selected MirrorID 0, got %q", res.MirrorID)
	}
}

func TestCloneAndSplitShadowImageMUGuards(t *testing.T) {
	// 1. Auto-select skips occupied MU# 0 and MU# 1 and picks free MU# 2.
	t.Run("auto_select_skips_occupied_picks_mu2", func(t *testing.T) {
		mock := &execx.MockRunner{
			Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
					return execx.Result{Stdout: sampleGetLDEVOutput}, nil
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "add ldev"):
					return execx.Result{Stdout: "REQID : 00000601\n"}, nil
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "get command_status"):
					return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000601 - - - 560123 0x200C -\n"}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 0"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR NEVER 100 560123 200a -\n"}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 1"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL PSUS NEVER 100 560123 200b -\n"}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 2"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n"}, nil
				case spec.Name == "pairdisplay":
					return execx.Result{Stdout: "cg cln(L) (CL1-A,0,0) 560123 100a..P-VOL PSUS NEVER 100 560123 200c -\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})
		res, err := CloneAndSplit(context.Background(), client, CloneOptions{
			Method:       CloneMethodSI,
			SourceLDEV:   "0x100A",
			CreateTarget: true,
			TargetPoolID: -1,
			MirrorID:     -1,
			Wait:         true,
			Timeout:      10 * time.Second,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.MirrorID != "2" {
			t.Errorf("expected auto-selected MU# 2, got %q", res.MirrorID)
		}
		sawMU2CopyGrp := false
		for _, c := range mock.RecordedCalls() {
			if c.Name == "raidcom" && strings.Contains(strings.Join(c.Args, " "), "add copy_grp") &&
				strings.Contains(strings.Join(c.Args, " "), "-mirror_id 2") {
				sawMU2CopyGrp = true
			}
		}
		if !sawMU2CopyGrp {
			t.Error("expected `raidcom add copy_grp ... -mirror_id 2`")
		}
	})

	// 2. All 3 MU#s (0, 1, 2) occupied -> fail fast BEFORE calling `raidcom add ldev`!
	t.Run("all_3_mus_occupied_fails_before_allocating_target", func(t *testing.T) {
		var allocatedTarget atomic.Bool
		mock := &execx.MockRunner{
			Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
					return execx.Result{Stdout: sampleGetLDEVOutput}, nil
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "add ldev"):
					allocatedTarget.Store(true)
					return execx.Result{Stdout: "REQID : 00000602\n"}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 0"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR NEVER 100 560123 2000 -\n"}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 1"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL PSUS NEVER 100 560123 2001 -\n"}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 2"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL COPY NEVER 55 560123 2002 -\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		client := NewClient(ClientConfig{Runner: mock, Instance: 100})
		_, err := CloneAndSplit(context.Background(), client, CloneOptions{
			Method:       CloneMethodSI,
			SourceLDEV:   "0x100A",
			CreateTarget: true,
			TargetPoolID: 0,
			MirrorID:     -1,
			Wait:         true,
		})
		if err == nil {
			t.Fatal("expected error when all 3 MU#s are occupied")
		}
		for _, want := range []string{"all 3 ShadowImage mirror units", "MU#0=PAIR(->2000)", "MU#1=PSUS(->2001)", "MU#2=COPY(->2002)"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q missing %q", err.Error(), want)
			}
		}
		if allocatedTarget.Load() {
			t.Fatal("MUST NOT allocate target LDEV when all 3 MU#s are occupied!")
		}
	})

	// 3. Explicit --mu 1 already occupied -> fail fast BEFORE allocating target LDEV!
	t.Run("explicit_mu_occupied_fails_fast", func(t *testing.T) {
		var allocatedTarget atomic.Bool
		mock := &execx.MockRunner{
			Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
					return execx.Result{Stdout: sampleGetLDEVOutput}, nil
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "add ldev"):
					allocatedTarget.Store(true)
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A 1"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR NEVER 100 560123 2001 -\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		client := NewClient(ClientConfig{Runner: mock, Instance: 100})
		_, err := CloneAndSplit(context.Background(), client, CloneOptions{
			Method:       CloneMethodSI,
			SourceLDEV:   "0x100A",
			CreateTarget: true,
			TargetPoolID: 0,
			MirrorID:     1,
			Wait:         true,
		})
		if err == nil || !strings.Contains(err.Error(), "MU# 1 is already in use") {
			t.Fatalf("expected occupied MU# 1 error, got: %v", err)
		}
		if allocatedTarget.Load() {
			t.Fatal("MUST NOT allocate target LDEV when explicit --mu is occupied!")
		}
	})

	// 4. Out-of-range --mu 3 fails immediately.
	t.Run("invalid_mu_out_of_range", func(t *testing.T) {
		client := NewClient(ClientConfig{Runner: &execx.MockRunner{}, Instance: 100})
		_, err := CloneAndSplit(context.Background(), client, CloneOptions{
			Method:       CloneMethodSI,
			SourceLDEV:   "0x100A",
			CreateTarget: true,
			TargetPoolID: 0,
			MirrorID:     3,
		})
		if err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Fatalf("expected out-of-range error for --mu 3, got: %v", err)
		}
	})

	// 5. Existing target LDEV already an active S-VOL -> fail fast before creating groups.
	t.Run("existing_target_already_svol", func(t *testing.T) {
		var addedGroup atomic.Bool
		mock := &execx.MockRunner{
			Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
					return execx.Result{Stdout: sampleGetLDEVOutput}, nil
				case spec.Name == "raidcom" && strings.HasPrefix(joined, "add device_grp"):
					addedGroup.Store(true)
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x100A"):
					return execx.Result{Stdout: "LDEV 100a(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -\n"}, nil
				case spec.Name == "pairdisplay" && strings.Contains(joined, "-d 560123 0x2000 0"):
					return execx.Result{Stdout: "LDEV 2000(L) (CL1-A,0,1) 560123 2000..S-VOL PAIR NEVER 100 560123 0999 -\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		client := NewClient(ClientConfig{Runner: mock, Instance: 100})
		_, err := CloneAndSplit(context.Background(), client, CloneOptions{
			Method:       CloneMethodSI,
			SourceLDEV:   "0x100A",
			TargetLDEV:   "0x2000",
			CreateTarget: false,
			MirrorID:     -1,
		})
		if err == nil || !strings.Contains(err.Error(), "already an active ShadowImage S-VOL") {
			t.Fatalf("expected active S-VOL error, got: %v", err)
		}
		if addedGroup.Load() {
			t.Fatal("MUST NOT add device_grp when target LDEV is already an active S-VOL!")
		}
	})
}

func TestGetLDEVsConcurrentAndDeleteSafety(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if strings.HasPrefix(joined, "get ldev") {
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			}
			if strings.HasPrefix(joined, "delete ldev") {
				return execx.Result{Stdout: "REQID : 00000301\n"}, nil
			}
			if strings.HasPrefix(joined, "get command_status") {
				return execx.Result{Stdout: "REQID R SSB1 SSB2 Serial# ID Description\n00000301 - - - 560123 - -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: 5 * time.Millisecond})
	ids := []ldevid.ID{0x1000, 0x1001, 0x1002, 0x1003}
	got := client.GetLDEVsConcurrent(context.Background(), ids, 4)
	if len(got) != 4 {
		t.Fatalf("expected 4 results, got %d", len(got))
	}
	for _, r := range got {
		if r.Err != nil {
			t.Errorf("unexpected error for %s: %v", r.ID, r.Err)
		}
	}

	// Delete without --unmap should fail because sampleGetLDEVOutput has NUM_PORT : 2.
	if err := DeleteLDEV(context.Background(), client, 0x100A, false, false, time.Second); err == nil {
		t.Error("expected DeleteLDEV safety refusal for mapped LDEV")
	}

	// Delete with --unmap should unmap both ports and then delete LDEV.
	if err := DeleteLDEV(context.Background(), client, 0x100A, true, false, time.Second); err != nil {
		t.Fatalf("DeleteLDEV --unmap failed: %v", err)
	}
}
