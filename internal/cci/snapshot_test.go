package cci

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/ldevid"
)

const sampleDRSLDEVOutput = `Serial#  : 560123
LDEV : 1000
SL : 0
CL : 0
VOL_TYPE : OPEN-V-CVS
VOL_Capacity(BLK) : 209715200
NUM_LDEV : 1
LDEV_NAMING : prod_ora_01
VOL_ATTR : CVS : HDP : DRS
B_POOLID : 0
STS : NML
`

const sampleNonDRSLDEVOutput = `Serial#  : 560123
LDEV : 1005
SL : 0
CL : 0
VOL_TYPE : OPEN-V-CVS
VOL_Capacity(BLK) : 209715200
NUM_LDEV : 1
LDEV_NAMING : legacy_vol
VOL_ATTR : CVS : HDP
B_POOLID : 2
STS : NML
`

const sampleSnapshotDetailOutput = `SnapShot_name    P/S    STAT  Serial#  LDEV#  MU#  P-LDEV#  PID  %    MODE  SPLT-TIME            TYPE    RETENTION(H)
prod_imm_daily   P-VOL  PSUS  560123   1000   0    -        0    100  CS    2026-12-15 23:00:00  TI_ADV  168
prod_imm_daily   P-VOL  PSUS  560123   1001   0    -        0    100  CS    2026-12-15 23:05:00  TI_ADV  168
dev_daily        P-VOL  PSUS  560123   1000   1    2000     1    100  C     2026-12-15 18:00:00  TI      -
dev_daily        P-VOL  PAIR  560123   1002   0    -        0    100  C     -                    TI_ADV  -
`

func TestParseRetentionHours(t *testing.T) {
	tests := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"", 0, false},
		{"1", 1, false},
		{"24h", 24, false},
		{"48hr", 48, false},
		{"72hrs", 72, false},
		{"7d", 168, false},
		{"2w", 336, false},
		{"30d", 720, false},
		{"12288h", 12288, false},
		{"0", 0, true},
		{"-10h", 0, true},
		{"12289h", 0, true},
		{"513d", 0, true},
		{"abc", 0, true},
	}
	for _, tc := range tests {
		got, err := ParseRetentionHours(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseRetentionHours(%q) = %d, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ParseRetentionHours(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
		}
	}
}

func TestParseSnapshotOutputDetailAndTwoTokenSplitTime(t *testing.T) {
	pairs, err := ParseSnapshotOutput(sampleSnapshotDetailOutput)
	if err != nil {
		t.Fatalf("ParseSnapshotOutput failed: %v", err)
	}
	if len(pairs) != 4 {
		t.Fatalf("got %d pairs, want 4: %+v", len(pairs), pairs)
	}

	p0 := pairs[0]
	if p0.Group != "prod_imm_daily" || p0.LDEV != "1000" || p0.MirrorID != "0" {
		t.Errorf("p0 identity mismatch: %+v", p0)
	}
	if !p0.SVOLless || p0.PairedLDEV != "-" {
		t.Errorf("expected p0 to be S-VOL-less, got %+v", p0)
	}
	if p0.SplitTime != "2026-12-15 23:00:00" {
		t.Errorf("p0 SplitTime = %q, want %q", p0.SplitTime, "2026-12-15 23:00:00")
	}
	if p0.Type != "TI_ADV" {
		t.Errorf("p0 Type = %q, want TI_ADV", p0.Type)
	}
	if !p0.Immutable || p0.RetentionHours != 168 {
		t.Errorf("p0 immutability mismatch: immutable=%v retention=%dh", p0.Immutable, p0.RetentionHours)
	}

	p2 := pairs[2]
	if p2.SVOLless || p2.PairedLDEV != "2000" {
		t.Errorf("p2 expected mapped S-VOL 2000, got %+v", p2)
	}
	if p2.Immutable || p2.RetentionHours != 0 {
		t.Errorf("p2 should not be immutable, got %+v", p2)
	}
	if p2.SplitTime != "2026-12-15 18:00:00" || p2.Type != "TI" {
		t.Errorf("p2 split/type mismatch: %+v", p2)
	}

	p3 := pairs[3]
	if !p3.SVOLless || p3.Status != "PAIR" || p3.Type != "TI_ADV" || p3.Immutable {
		t.Errorf("p3 mismatch: %+v", p3)
	}
}

func TestParseSnapshotOutputModeSImpliesImmutable(t *testing.T) {
	raw := `SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME
safe_grp P-VOL PSUS 560123 1000 0 - 0 100 S 2026-12-15 23:00:00
`
	pairs, err := ParseSnapshotOutput(raw)
	if err != nil || len(pairs) != 1 {
		t.Fatalf("ParseSnapshotOutput = (%+v, %v)", pairs, err)
	}
	if !pairs[0].Immutable {
		t.Errorf("expected MODE=S to set Immutable=true: %+v", pairs[0])
	}
	if pairs[0].SplitTime != "2026-12-15 23:00:00" {
		t.Errorf("SplitTime = %q", pairs[0].SplitTime)
	}
}

func TestCreateSnapshotTIAImmutableAndMultiLDEVCTG(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleDRSLDEVOutput}, nil
			case strings.HasPrefix(joined, "get snapshot"):
				return execx.Result{Stdout: sampleSnapshotDetailOutput}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{
		Runner:       mock,
		Instance:     100,
		PollInterval: time.Millisecond,
	})

	res, err := CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:          []ldevid.ID{0x1000, 0x1001},
		PoolID:         -1, // auto-infer ADR DP pool from DRS P-VOL
		Group:          "prod_imm_daily",
		MirrorID:       -1,
		Cascade:        true,
		Immutable:      true,
		RetentionHours: 168,
		RequireTIA:     true,
		Split:          true,
		Wait:           true,
		Timeout:        5 * time.Second,
	})
	if err != nil {
		t.Fatalf("CreateSnapshot failed: %v", err)
	}
	if res.Engine != "thin_image_advanced" {
		t.Errorf("Engine = %q, want thin_image_advanced", res.Engine)
	}
	if !res.SVOLless {
		t.Errorf("expected S-VOL-less TIA snapshot")
	}
	if res.PoolID != "0" {
		t.Errorf("PoolID = %q, want auto-inferred 0", res.PoolID)
	}
	if !res.Immutable || res.RetentionHours != 168 {
		t.Errorf("immutability mismatch: %+v", res)
	}
	if res.SnapMode != "cascade CTG" {
		t.Errorf("SnapMode = %q, want 'cascade CTG' (auto-enabled for multi-LDEV)", res.SnapMode)
	}

	// Verify exact CCI commands issued: S-VOL-less add snapshot with cascade CTG + split -retention 168.
	var sawAdd1000, sawAdd1001, sawSplitRet bool
	for _, c := range mock.Calls {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "add snapshot -ldev_id 0x1000 -pool 0 -snapshotgroup prod_imm_daily -snap_mode cascade CTG") {
			sawAdd1000 = true
		}
		if strings.Contains(joined, "add snapshot -ldev_id 0x1001 -pool 0 -snapshotgroup prod_imm_daily -snap_mode cascade CTG") {
			sawAdd1001 = true
		}
		if strings.Contains(joined, "modify snapshot -snapshotgroup prod_imm_daily -snapshot_data split -retention 168") {
			sawSplitRet = true
		}
	}
	if !sawAdd1000 || !sawAdd1001 || !sawSplitRet {
		t.Fatalf("missing expected TIA CCI commands: add1000=%v add1001=%v splitRet=%v calls=%+v",
			sawAdd1000, sawAdd1001, sawSplitRet, mock.Calls)
	}
}

func TestCreateSnapshotNonDRSFallbackAndRequireTIA(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if strings.HasPrefix(joined, "get ldev") {
				return execx.Result{Stdout: sampleNonDRSLDEVOutput}, nil
			}
			if strings.HasPrefix(joined, "get snapshot") && strings.Contains(joined, "-key detail") {
				// Simulate older CCI version rejecting `-key detail` to verify fallback!
				return execx.Result{ExitCode: 255}, errors.New("unsupported -key detail")
			}
			if strings.HasPrefix(joined, "get snapshot") {
				return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME\nlegacy_snap P-VOL PSUS 560123 1005 0 - 2 100 C 2026-12-15 23:00:00\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})

	// 1. With RequireTIA: true -> must fail fast.
	_, err := CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:      []ldevid.ID{0x1005},
		PoolID:     -1,
		Group:      "legacy_snap",
		MirrorID:   -1,
		Cascade:    true,
		RequireTIA: true,
		Split:      true,
		Wait:       true,
	})
	if err == nil || !strings.Contains(err.Error(), "DRS") {
		t.Fatalf("expected RequireTIA DRS error, got %v", err)
	}

	// 2. Without RequireTIA -> gracefully falls back to thin_image with Note AND `-key detail` falls back to `-fx`.
	res, err := CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:    []ldevid.ID{0x1005},
		PoolID:   -1,
		Group:    "legacy_snap",
		MirrorID: -1,
		Cascade:  true,
		Split:    true,
		Wait:     true,
	})
	if err != nil {
		t.Fatalf("fallback CreateSnapshot failed: %v", err)
	}
	if res.Engine != "thin_image" || !strings.Contains(res.Note, "falling back") {
		t.Errorf("expected thin_image fallback note, got %+v", res)
	}
	if res.FinalStatus != "PSUS" {
		t.Errorf("FinalStatus = %q, want PSUS", res.FinalStatus)
	}

	// 3. Immutable + --no-split must be rejected.
	_, err = CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:     []ldevid.ID{0x1005},
		PoolID:    2,
		MirrorID:  -1,
		Immutable: true,
		Split:     false,
	})
	if err == nil || !strings.Contains(err.Error(), "cannot combine with --no-split") {
		t.Fatalf("expected --no-split immutable guard error, got %v", err)
	}
}

func TestCreateSnapshotWithAutoCreateDRSSVOL(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleDRSLDEVOutput}, nil
			case strings.HasPrefix(joined, "add ldev"):
				return execx.Result{Stdout: "REQID : 42\n"}, nil
			case strings.HasPrefix(joined, "get command_status"):
				return execx.Result{Stdout: "REQID    R  SSB1  SSB2  Serial#  ID      Description\n00000042 -  -     -     560123   0x200a  -\n"}, nil
			case strings.HasPrefix(joined, "modify ldev"):
				return execx.Result{Stdout: "REQID : 43\n"}, nil
			case strings.HasPrefix(joined, "get snapshot"):
				return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)\ndev_mount P-VOL PSUS 560123 1000 0 200a 0 100 C 2026-12-15 23:00:00 TI_ADV -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})
	res, err := CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:      []ldevid.ID{0x1000},
		PoolID:     -1,
		Group:      "dev_mount",
		MirrorID:   -1,
		CreateSVOL: true,
		SVOLName:   "dev_snap_01",
		Cascade:    true,
		Split:      true,
		Wait:       true,
	})
	if err != nil {
		t.Fatalf("CreateSnapshot with CreateSVOL failed: %v", err)
	}
	if res.SVOLless || res.SVOL != "0x200A" {
		t.Errorf("expected SVOL=0x200A, got %+v", res)
	}

	var sawDRSSVOL, sawName, sawAddPair bool
	for _, c := range mock.Calls {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "add ldev -pool 0 -ldev_id auto -capacity 209715200 -drs enable -request_id auto") {
			sawDRSSVOL = true
		}
		if strings.Contains(joined, "modify ldev -ldev_id 0x200A -ldev_name dev_snap_01") {
			sawName = true
		}
		if strings.Contains(joined, "add snapshot -ldev_id 0x1000 0x200A -pool 0 -snapshotgroup dev_mount") {
			sawAddPair = true
		}
	}
	if !sawDRSSVOL || !sawName || !sawAddPair {
		t.Fatalf("missing expected CreateSVOL commands: drs=%v name=%v pair=%v", sawDRSSVOL, sawName, sawAddPair)
	}
}

func TestListSnapshotsAndGroups(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			return execx.Result{Stdout: sampleSnapshotDetailOutput}, nil
		},
	}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100})

	imm, err := ListSnapshots(context.Background(), client, SnapshotListOptions{ImmutableOnly: true})
	if err != nil {
		t.Fatalf("ListSnapshots(ImmutableOnly) failed: %v", err)
	}
	if len(imm) != 2 {
		t.Fatalf("got %d immutable snapshots, want 2: %+v", len(imm), imm)
	}

	pairOnly, err := ListSnapshots(context.Background(), client, SnapshotListOptions{StatusFilter: "PAIR"})
	if err != nil || len(pairOnly) != 1 || pairOnly[0].LDEV != "1002" {
		t.Fatalf("StatusFilter=PAIR got (%+v, %v)", pairOnly, err)
	}

	groups, err := ListSnapshotGroups(context.Background(), client, false)
	if err != nil {
		t.Fatalf("ListSnapshotGroups failed: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2: %+v", len(groups), groups)
	}
	// Sorted alphabetically: dev_daily, prod_imm_daily
	if groups[0].Group != "dev_daily" || groups[0].SnapshotCount != 2 || groups[0].ImmutableCount != 0 {
		t.Errorf("unexpected groups[0]: %+v", groups[0])
	}
	if groups[1].Group != "prod_imm_daily" || groups[1].SnapshotCount != 2 || groups[1].PVOLCount != 2 ||
		groups[1].ImmutableCount != 2 || groups[1].MaxRetentionHours != 168 || groups[1].LatestSplitTime != "2026-12-15 23:05:00" {
		t.Errorf("unexpected groups[1]: %+v", groups[1])
	}
}

func TestRestoreSnapshotGuardsAndPolling(t *testing.T) {
	// 1. Refuse PAIR state without force.
	pairMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)\ndev_daily P-VOL PAIR 560123 1002 0 - 0 100 C - TI_ADV -\n"}, nil
		},
	}
	c1 := NewClient(ClientConfig{Runner: pairMock, Instance: 100, PollInterval: time.Millisecond})
	_, err := RestoreSnapshot(context.Background(), c1, SnapshotTarget{Group: "dev_daily", MirrorID: -1}, false, true, time.Second, nil)
	if err == nil || !strings.Contains(err.Error(), "must be PSUS") {
		t.Fatalf("expected PSUS guard error, got %v", err)
	}

	// 2. PSUS -> restore -> polls SMPP -> PSUS.
	var pollCount atomic.Int32
	restoreMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if strings.HasPrefix(joined, "get snapshot") {
				n := pollCount.Add(1)
				if n == 2 {
					// Transient restoring state right after restore command.
					return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)\nprod_imm_daily P-VOL SMPP 560123 1000 0 - 0 50 CS 2026-12-15 23:00:00 TI_ADV 168\n"}, nil
				}
				return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)\nprod_imm_daily P-VOL PSUS 560123 1000 0 - 0 100 CS 2026-12-15 23:00:00 TI_ADV 168\n"}, nil
			}
			return execx.Result{}, nil
		},
	}
	c2 := NewClient(ClientConfig{Runner: restoreMock, Instance: 100, PollInterval: time.Millisecond})
	res, err := RestoreSnapshot(context.Background(), c2, SnapshotTarget{Group: "prod_imm_daily", MirrorID: -1}, false, true, 5*time.Second, nil)
	if err != nil {
		t.Fatalf("RestoreSnapshot failed: %v", err)
	}
	if res.FinalStatus != "PSUS" || pollCount.Load() < 3 {
		t.Errorf("expected PSUS after polling SMPP->PSUS, got status=%s polls=%d", res.FinalStatus, pollCount.Load())
	}
}

func TestSafeSnapImmutabilityGuards(t *testing.T) {
	immMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)\nprod_imm_daily P-VOL PSUS 560123 1000 0 - 0 100 CS 2026-12-15 23:00:00 TI_ADV 168\n"}, nil
		},
	}
	client := NewClient(ClientConfig{Runner: immMock, Instance: 100})
	target := SnapshotTarget{Group: "prod_imm_daily", MirrorID: -1}

	// 1. Refuse shortening retention (168h -> 72h).
	if _, err := ExtendSnapshotRetention(context.Background(), client, target, 72); err == nil || !strings.Contains(err.Error(), "cannot shorten") {
		t.Fatalf("expected shortening refusal, got %v", err)
	}
	// 2. Allow extending retention (168h -> 720h).
	retRes, err := ExtendSnapshotRetention(context.Background(), client, target, 720)
	if err != nil || retRes.RetentionHours != 720 {
		t.Fatalf("ExtendSnapshotRetention(720) = (%+v, %v)", retRes, err)
	}
	// 3. Refuse resync on immutable snapshot.
	if _, err := ResyncSnapshot(context.Background(), client, target); err == nil || !strings.Contains(err.Error(), "cannot resync immutable") {
		t.Fatalf("expected immutable resync refusal, got %v", err)
	}
	// 4. Refuse delete on immutable snapshot without force.
	if _, err := DeleteSnapshot(context.Background(), client, target, false); err == nil || !strings.Contains(err.Error(), "168h remaining") {
		t.Fatalf("expected immutable delete refusal with remaining hours, got %v", err)
	}
	// 5. Force delete skips pre-flight check and executes raidcom delete snapshot.
	delRes, err := DeleteSnapshot(context.Background(), client, target, true)
	if err != nil || delRes.FinalStatus != "SMPL" {
		t.Fatalf("force DeleteSnapshot = (%+v, %v)", delRes, err)
	}
}

func TestMapAndUnmapSnapshot(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case strings.HasPrefix(joined, "get ldev"):
				return execx.Result{Stdout: sampleDRSLDEVOutput}, nil
			case strings.HasPrefix(joined, "add ldev"):
				return execx.Result{Stdout: "REQID : 99\n"}, nil
			case strings.HasPrefix(joined, "get command_status"):
				return execx.Result{Stdout: "REQID    R  SSB1  SSB2  Serial#  ID      Description\n00000099 -  -     -     560123   0x2010  -\n"}, nil
			case strings.HasPrefix(joined, "modify ldev"):
				return execx.Result{Stdout: "REQID : 100\n"}, nil
			}
			return execx.Result{}, nil
		},
	}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})

	// Map with auto-created DRS S-VOL.
	mapRes, err := MapSnapshot(context.Background(), client, SnapshotMapOptions{
		Target:     SnapshotTarget{LDEV: "0x1000", MirrorID: 0},
		CreateSVOL: true,
		SVOLName:   "recovery_mount",
	})
	if err != nil {
		t.Fatalf("MapSnapshot failed: %v", err)
	}
	if mapRes.SVOL != "0x2010" {
		t.Errorf("expected SVOL 0x2010, got %+v", mapRes)
	}

	// Unmap.
	unmapRes, err := MapSnapshot(context.Background(), client, SnapshotMapOptions{
		Target: SnapshotTarget{LDEV: "0x1000", MirrorID: 0},
		Unmap:  true,
	})
	if err != nil || unmapRes.Action != "unmap" {
		t.Fatalf("UnmapSnapshot = (%+v, %v)", unmapRes, err)
	}

	var sawMap, sawUnmap bool
	for _, c := range mock.Calls {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "map snapshot -ldev_id 0x1000 0x2010 -mirror_id 0") {
			sawMap = true
		}
		if strings.Contains(joined, "unmap snapshot -ldev_id 0x1000 -mirror_id 0") {
			sawUnmap = true
		}
	}
	if !sawMap || !sawUnmap {
		t.Fatalf("expected map & unmap commands: sawMap=%v sawUnmap=%v", sawMap, sawUnmap)
	}
}
