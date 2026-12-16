package cci

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/ldevid"
)

func TestStressParseRetentionHoursOverflowAndBoundaries(t *testing.T) {
	overflowInputs := []string{
		"110004849861731568w", // n * 168 wraps int64 modulo 2^64 into valid range (1344)!
		"768614336404564651d", // n * 24 wraps int64!
		"9223372036854775807w",
		"999999999999999999999h",
		"-1",
		"-24h",
		"0h",
		"0d",
		"12289",
		"12289h",
		"513d",
		"74w", // 74 * 168 = 12432 > 12288
	}
	for _, in := range overflowInputs {
		got, err := ParseRetentionHours(in)
		if err == nil {
			t.Errorf("ParseRetentionHours(%q) = %d, nil; MUST return error (overflow/out-of-bounds)", in, got)
		}
	}

	validBoundaries := []struct {
		in   string
		want int
	}{
		{"1", 1},
		{"1h", 1},
		{"512d", 12288},
		{"73w", 73 * 168}, // 12264 <= 12288
		{"12288h", 12288},
	}
	for _, tc := range validBoundaries {
		got, err := ParseRetentionHours(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseRetentionHours(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
		}
	}
}

func TestStressParseSnapshotOutputAdversarial(t *testing.T) {
	raw := `SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)
expired_0h     P-VOL PSUS 560123 1000 0 - 0 100 C  2026-12-15 23:00:00 TI_ADV 0h
expired_zero   P-VOL PSUS 560123 1001 0 - 0 100 C  2026-12-15 23:00:00 TI_ADV 0
na_ret         P-VOL PSUS 560123 1002 0 - 0 100 C  2026-12-15 23:00:00 TI_ADV N/A
disabled_ret   P-VOL PSUS 560123 1003 0 - 0 100 C  2026-12-15 23:00:00 TI_ADV DISABLED
active_168h    P-VOL PSUS 560123 1004 0 - 0 100 CS 2026-12-15 23:00:00 TI_ADV 168h
dashes_splt    P-VOL PAIR 560123 1005 0 - 0 0   C  ----                TI_ADV --
`
	pairs, err := ParseSnapshotOutput(raw)
	if err != nil {
		t.Fatalf("ParseSnapshotOutput failed: %v", err)
	}
	if len(pairs) != 6 {
		t.Fatalf("got %d pairs, want 6", len(pairs))
	}

	for _, idx := range []int{0, 1, 2, 3, 5} {
		if pairs[idx].Immutable {
			t.Errorf("pair %q (ret=%q) falsely marked Immutable=true: %+v", pairs[idx].Group, pairs[idx].RetentionRaw, pairs[idx])
		}
	}
	if !pairs[4].Immutable || pairs[4].RetentionHours != 168 {
		t.Errorf("active_168h expected Immutable=true, 168h; got %+v", pairs[4])
	}
}

func TestStressSnapshotNegativeBoundsAndDangerousTargetScope(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			return execx.Result{Stdout: sampleDRSLDEVOutput}, nil
		},
	}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100, DryRun: true})

	// Negative MU# below -1 must be rejected.
	if _, err := CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:    []ldevid.ID{0x1000},
		PoolID:   -1,
		MirrorID: -5,
		Split:    true,
	}); err == nil {
		t.Errorf("expected error for invalid negative --mu -5 in CreateSnapshot")
	}

	// Negative PoolID below -1 must be rejected.
	if _, err := CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:    []ldevid.ID{0x1000},
		PoolID:   -3,
		MirrorID: -1,
		Split:    true,
	}); err == nil {
		t.Errorf("expected error for invalid negative --pool -3 in CreateSnapshot")
	}

	// Whitespace in group name must be rejected.
	if _, err := CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:    []ldevid.ID{0x1000},
		PoolID:   0,
		Group:    "bad group name",
		MirrorID: -1,
		Split:    true,
	}); err == nil {
		t.Errorf("expected error for whitespace in snapshot group name")
	}

	// Passing --ldev WITHOUT --mu alongside --group on delete/restore MUST NOT silently broaden to whole -snapshotgroup!
	if _, err := DeleteSnapshot(context.Background(), client, SnapshotTarget{
		Group:    "prod_grp",
		LDEV:     "0x1000",
		MirrorID: -1,
	}, true); err == nil {
		t.Errorf("DeleteSnapshot with --ldev + --group and no --mu MUST fail instead of silently deleting entire --group")
	}
	if _, err := RestoreSnapshot(context.Background(), client, SnapshotTarget{
		Group:    "prod_grp",
		LDEV:     "0x1000",
		MirrorID: -1,
	}, true, false, time.Second, nil); err == nil {
		t.Errorf("RestoreSnapshot with --ldev + --group and no --mu MUST fail instead of silently restoring entire --group")
	}
}

func TestStressSnapshotMultiPoolInferenceAndDedup(t *testing.T) {
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case strings.Contains(joined, "get ldev -ldev_id 0x1000"):
				return execx.Result{Stdout: "Serial# : 560123\nLDEV : 1000\nVOL_Capacity(BLK) : 209715200\nVOL_ATTR : CVS : HDP : DRS\nB_POOLID : 0\nSTS : NML\n"}, nil
			case strings.Contains(joined, "get ldev -ldev_id 0x1001"):
				return execx.Result{Stdout: "Serial# : 560123\nLDEV : 1001\nVOL_Capacity(BLK) : 209715200\nVOL_ATTR : CVS : HDP : DRS\nB_POOLID : 3\nSTS : NML\n"}, nil
			case strings.HasPrefix(joined, "get snapshot"):
				return execx.Result{Stdout: "SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)\nmulti_pool P-VOL PSUS 560123 1000 0 - 0 100 CS 2026-12-15 23:00:00 TI_ADV 24\nmulti_pool P-VOL PSUS 560123 1001 0 - 3 100 CS 2026-12-15 23:00:00 TI_ADV 24\n"}, nil
			}
			return execx.Result{}, nil
		},
	}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})

	// Pass duplicate 0x1000 and two LDEVs in different DP pools (0 and 3).
	res, err := CreateSnapshot(context.Background(), client, SnapshotCreateOptions{
		LDEVs:     []ldevid.ID{0x1000, 0x1001, 0x1000},
		PoolID:    -1,
		Group:     "multi_pool",
		MirrorID:  -1,
		Cascade:   true,
		Immutable: true,
		Split:     true,
		Wait:      true,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("multi-pool CreateSnapshot failed: %v", err)
	}
	if len(res.PVOLs) != 2 {
		t.Errorf("expected deduplicated 2 PVOLs, got %v", res.PVOLs)
	}

	var add1000Count, add1001Pool3 int
	for _, c := range mock.Calls {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "add snapshot -ldev_id 0x1000 -pool 0 ") {
			add1000Count++
		}
		if strings.Contains(joined, "add snapshot -ldev_id 0x1001 -pool 3 ") {
			add1001Pool3++
		}
	}
	if add1000Count != 1 || add1001Pool3 != 1 {
		t.Fatalf("expected 1 add for 0x1000 in pool 0 and 1 add for 0x1001 in pool 3; got 0x1000=%d 0x1001=%d calls=%+v",
			add1000Count, add1001Pool3, mock.Calls)
	}
}

func TestStressConcurrentListSnapshots200LDEVsAndFallback(t *testing.T) {
	var detailCalls, fallbackCalls atomic.Int64
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			// Extract LDEV arg
			var ldevHex string
			for i := 0; i < len(spec.Args)-1; i++ {
				if spec.Args[i] == "-ldev_id" {
					ldevHex = spec.Args[i+1]
					break
				}
			}
			// Fail `-key detail` on every 3rd call to stress concurrent fallback path!
			if strings.Contains(joined, "-key detail") {
				n := detailCalls.Add(1)
				if n%3 == 0 {
					return execx.Result{ExitCode: 255}, errors.New("simulated detail unsupported")
				}
				return execx.Result{
					Stdout: fmt.Sprintf("SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID %% MODE SPLT-TIME TYPE RETENTION(H)\ngrp_%s P-VOL PSUS 560123 %s 0 - 0 100 CS 2026-12-15 23:00:00 TI_ADV 72\n",
						ldevHex, strings.TrimPrefix(ldevHex, "0x")),
				}, nil
			}
			fallbackCalls.Add(1)
			return execx.Result{
				Stdout: fmt.Sprintf("SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID %% MODE SPLT-TIME\ngrp_%s P-VOL PSUS 560123 %s 0 - 0 100 S 2026-12-15 23:00:00\n",
					ldevHex, strings.TrimPrefix(ldevHex, "0x")),
			}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100})
	ids := make([]ldevid.ID, 200)
	for i := range 200 {
		ids[i] = ldevid.ID(0x1000 + i)
	}
	// Also append duplicates to verify deduplication.
	ids = append(ids, 0x1000, 0x1001, 0x1002)

	snaps, err := ListSnapshots(context.Background(), client, SnapshotListOptions{
		LDEVs:       ids,
		Concurrency: 32,
	})
	if err != nil {
		t.Fatalf("concurrent ListSnapshots failed: %v", err)
	}
	if len(snaps) != 200 {
		t.Fatalf("got %d snapshots, want 200 (deduplicated)", len(snaps))
	}
	if fallbackCalls.Load() == 0 {
		t.Errorf("expected some fallback calls to execute")
	}
	for _, s := range snaps {
		if !s.Immutable {
			t.Errorf("expected all 200 snapshots to be marked Immutable (via RETENTION(H) or MODE=S): %+v", s)
		}
	}

	// Deterministic DryRun ordering under multi-LDEV ListSnapshots.
	dryClient := NewClient(ClientConfig{Runner: mock, Instance: 100, DryRun: true})
	_, err = ListSnapshots(context.Background(), dryClient, SnapshotListOptions{
		LDEVs:       []ldevid.ID{0x1000, 0x1001, 0x1002, 0x1003, 0x1004},
		Concurrency: 8,
	})
	if err != nil {
		t.Fatalf("dry-run ListSnapshots failed: %v", err)
	}
	cmds := dryClient.PlannedCommands()
	if len(cmds) != 5 {
		t.Fatalf("expected 5 dry-run commands, got %d", len(cmds))
	}
	for i, wantHex := range []string{"0x1000", "0x1001", "0x1002", "0x1003", "0x1004"} {
		if !strings.Contains(cmds[i], wantHex) {
			t.Errorf("dry-run cmd[%d] = %q, want %s in deterministic order", i, cmds[i], wantHex)
		}
	}
}

func FuzzParseSnapshotOutput(f *testing.F) {
	f.Add(sampleSnapshotDetailOutput)
	f.Add("SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME\ng1 P-VOL PSUS 560123 1000 0 - 0 100 S 2026-12-15 23:00:00\n")
	f.Add("")
	f.Add("SnapShot_name P/S\nshort row\n")
	f.Add("SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME TYPE RETENTION(H)\na b c d e f g h i j k l m n o p\n")

	f.Fuzz(func(t *testing.T, input string) {
		pairs, err := ParseSnapshotOutput(input)
		if err != nil {
			return
		}
		for _, p := range pairs {
			if p.RetentionHours < 0 {
				t.Fatalf("negative RetentionHours %d from %q", p.RetentionHours, input)
			}
		}
	})
}

func FuzzParseRetentionHours(f *testing.F) {
	f.Add("24h")
	f.Add("7d")
	f.Add("2w")
	f.Add("12288")
	f.Add("110004849861731568w")
	f.Add("-1h")
	f.Add("0d")

	f.Fuzz(func(t *testing.T, raw string) {
		hrs, err := ParseRetentionHours(raw)
		if err == nil && raw != "" && strings.TrimSpace(raw) != "" {
			if hrs < MinRetentionHours || hrs > MaxRetentionHours {
				t.Fatalf("ParseRetentionHours(%q) = %d out of [%d..%d]", raw, hrs, MinRetentionHours, MaxRetentionHours)
			}
		}
	})
}
