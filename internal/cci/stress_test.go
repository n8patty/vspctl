package cci

import (
	"context"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/ldevid"
)

// TestStressParseHexLDEVAndPairDisplay targets parser edge cases that commonly
// break on Hitachi VSP 5600H arrays.
func TestStressParseHexLDEVAndPairDisplay(t *testing.T) {
	// Bug check: `raidcom get ldev -fx` outputs 4-digit hex WITHOUT `0x`.
	// "1000" MUST parse as hex 0x1000 (4096), NOT decimal 1000 (0x03E8)!
	hexOut := `Serial# : 560123
LDEV : 1000
VOL_TYPE : OPEN-V-CVS
VOL_Capacity(BLK) : 209715200
B_POOLID : 0
LDEV_NAMING : prod:ora:01
STS : NML
`
	ldevs, err := ParseLDEVOutput(hexOut)
	if err != nil || len(ldevs) != 1 {
		t.Fatalf("ParseLDEVOutput failed: %v", err)
	}
	if ldevs[0].LDEVID != 0x1000 || ldevs[0].LDEVHex != "0x1000" {
		t.Errorf("hex LDEV 1000 misparsed as %s (%d), want 0x1000 (4096)", ldevs[0].LDEVHex, ldevs[0].LDEVID)
	}
	if ldevs[0].Name != "prod:ora:01" {
		t.Errorf("colon inside LDEV_NAMING broken: got %q", ldevs[0].Name)
	}

	// Bug check: `pairdisplay -fx` (without %) with small P-LDEV# (e.g., "42" or "100")
	// MUST NOT swallow P-LDEV# as CopyPct!
	pairCases := []struct {
		name       string
		line       string
		wantFence  string
		wantPct    int
		wantRSeq   string
		wantPaired string
	}{
		{
			name:       "fx_no_pct_small_pldev",
			line:       "ora_tc vol01(L) (CL1-A , 0, 0) 560123 1000..P-VOL PAIR NEVER , 560999 42 -",
			wantFence:  "NEVER",
			wantPct:    0,
			wantRSeq:   "560999",
			wantPaired: "42",
		},
		{
			name:       "fcx_dash_pct_small_pldev",
			line:       "ora_tc vol01(L) (CL1-A,0,0) 560123 1000..P-VOL PSUS NEVER - 42 -",
			wantFence:  "NEVER",
			wantPct:    0,
			wantRSeq:   "",
			wantPaired: "42",
		},
		{
			name:       "fcx_dash_pct_with_rseq_small_pldev",
			line:       "ora_tc vol01(L) (CL1-A,0,0) 560123 1000..P-VOL PSUS DATA - 560999 100 -",
			wantFence:  "DATA",
			wantPct:    0,
			wantRSeq:   "560999",
			wantPaired: "100",
		},
		{
			name:       "fcx_pct_and_rseq_and_small_pldev",
			line:       "ora_tc vol01(L) (CL1-A,0,0) 560123 1000..P-VOL COPY STATUS 88 560999 12 -",
			wantFence:  "STATUS",
			wantPct:    88,
			wantRSeq:   "560999",
			wantPaired: "12",
		},
		{
			name:       "fcx_100pct_no_rseq_small_pldev",
			line:       "ora_tc vol01(L) (CL1-A,0,0) 560123 1000..P-VOL PAIR NEVER 100 10 -",
			wantFence:  "NEVER",
			wantPct:    100,
			wantRSeq:   "",
			wantPaired: "10",
		},
	}

	for _, tc := range pairCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePairDisplayOutput(tc.line)
			if err != nil || len(got) != 1 {
				t.Fatalf("ParsePairDisplayOutput(%q) = (%+v, %v)", tc.line, got, err)
			}
			p := got[0]
			if p.Fence != tc.wantFence || p.CopyPct != tc.wantPct || p.RemoteSerial != tc.wantRSeq || p.PairedLDEV != tc.wantPaired {
				t.Errorf("got (Fence=%q, Pct=%d, RSeq=%q, Paired=%q), want (%q, %d, %q, %q)",
					p.Fence, p.CopyPct, p.RemoteSerial, p.PairedLDEV,
					tc.wantFence, tc.wantPct, tc.wantRSeq, tc.wantPaired)
			}
		})
	}

	// Bug check: `raidcom get device_grp` (without -fx) returns DECIMAL LDEV# ("1000" == 0x03E8, NOT 0x1000).
	dgOut := "LDEV_GROUP LDEV_NAME LDEV# Serial#\nora_dg vol01 1000 560123\n"
	members, err := ParseDeviceGroupMembersOutput(dgOut)
	if err != nil || len(members) != 1 {
		t.Fatalf("ParseDeviceGroupMembersOutput failed: %v", err)
	}
	if members[0].LDEVID != 1000 || members[0].LDEVHex != "0x03E8" {
		t.Errorf("decimal device_grp LDEV 1000 misparsed as %s (%d), want 0x03E8 (1000)", members[0].LDEVHex, members[0].LDEVID)
	}
}

// TestStressCloneHexTargetMatchAndAutoSimplex verifies Thin Image snapshot
// matching with all-digit hex LDEVs (e.g. 0x2000) and ShadowImage quick-split flags.
func TestStressCloneHexTargetMatchAndAutoSimplex(t *testing.T) {
	var sawDeleteSnap atomic.Bool
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case strings.HasPrefix(joined, "get snapshot"):
				// Two pairs in same group; target is 0x2000 (all-digit hex "2000", MU# 5).
				return execx.Result{Stdout: strings.Join([]string{
					"SnapShot_name P/S STAT Serial# LDEV# MU# P-LDEV# PID % MODE SPLT-TIME",
					"grp1 P-VOL PAIR 560123 1000 2 1999 1 100 G--- -",
					"grp1 P-VOL SMPL 560123 1000 5 2000 1 100 G--- -",
				}, "\n") + "\n"}, nil
			case strings.HasPrefix(joined, "delete snapshot"):
				sawDeleteSnap.Store(true)
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100, PollInterval: time.Millisecond})
	res, err := CloneAndSplit(context.Background(), client, CloneOptions{
		Method:        CloneMethodTI,
		SourceLDEV:    "0x1000",
		TargetLDEV:    "0x2000",
		SnapPoolID:    1,
		SnapshotGroup: "grp1",
		MirrorID:      -1,
		FullClone:     true,
		Simplex:       true,
		Wait:          true,
		Timeout:       2 * time.Second,
	})
	if err != nil {
		t.Fatalf("CloneAndSplit TI failed: %v", err)
	}
	if res.MirrorID != "5" {
		t.Errorf("expected MU# 5 matching hex target 0x2000 (not MU# 2!), got %q", res.MirrorID)
	}
	if sawDeleteSnap.Load() {
		t.Error("delete snapshot should NOT be called when TI full clone already transitioned to SMPL")
	}

	// Verify ShadowImage QuickSplit uses `-fq quick` (not invalid `-q` or `-m nocopy`) and `-fcx`.
	siMock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			if spec.Name == "pairdisplay" {
				return execx.Result{Stdout: "sigrp vol01(L) (CL1-A,0,0) 560123 1000..P-VOL PSUS NEVER 100 2000 -\n"}, nil
			}
			return execx.Result{}, nil
		},
	}
	siClient := NewClient(ClientConfig{Runner: siMock, Instance: 100})
	_, err = CloneAndSplit(context.Background(), siClient, CloneOptions{
		Method:     CloneMethodSI,
		Group:      "sigrp",
		QuickSplit: true,
		Wait:       true,
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ShadowImage QuickSplit failed: %v", err)
	}
	for _, c := range siMock.RecordedCalls() {
		args := strings.Join(c.Args, " ")
		if c.Name == "paircreate" && strings.Contains(args, "nocopy") {
			t.Errorf("ShadowImage QuickSplit must NOT pass -m nocopy to paircreate: %s", args)
		}
		if c.Name == "pairsplit" && !strings.Contains(args, "-fq quick") {
			t.Errorf("ShadowImage QuickSplit must pass -fq quick to pairsplit, got: %s", args)
		}
		if c.Name == "pairdisplay" && !strings.Contains(args, "-fcx") {
			t.Errorf("ShadowImage pairdisplay should use -fcx for copy percentage, got: %s", args)
		}
	}
}

// TestStressDeleteLDEVSafetyOnGetFailure ensures DeleteLDEV never silently skips
// port-mapping safety checks when GetLDEV fails.
func TestStressDeleteLDEVSafetyOnGetFailure(t *testing.T) {
	var deleted atomic.Bool
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			joined := strings.Join(spec.Args, " ")
			if strings.HasPrefix(joined, "get ldev") {
				return execx.Result{}, fmt.Errorf("command device timeout")
			}
			if strings.HasPrefix(joined, "delete ldev") {
				deleted.Store(true)
			}
			return execx.Result{}, nil
		},
	}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100})
	err := DeleteLDEV(context.Background(), client, 0x1000, false, false, time.Second)
	if err == nil {
		t.Fatal("DeleteLDEV MUST fail when pre-delete GetLDEV inspection fails without --force")
	}
	if deleted.Load() {
		t.Fatal("DeleteLDEV executed `delete ldev` despite failed pre-delete inspection!")
	}
}

// TestStressTrueCopyUnsetsAmbientMRCF ensures TrueCopy commands explicitly unset
// HORCC_MRCF so an admin's shell `export HORCC_MRCF=1` cannot hijack TrueCopy.
func TestStressTrueCopyUnsetsAmbientMRCF(t *testing.T) {
	mock := &execx.MockRunner{}
	client := NewClient(ClientConfig{Runner: mock, Instance: 100})
	_, _ = client.PairCmd(context.Background(), "paircreate", false, "-g", "tc_grp", "-f", "never", "-vl")

	calls := mock.RecordedCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	foundUnset := false
	for _, k := range calls[0].UnsetEnv {
		if k == "HORCC_MRCF" {
			foundUnset = true
		}
	}
	if !foundUnset {
		t.Errorf("TrueCopy PairCmd must include HORCC_MRCF in UnsetEnv, got %v", calls[0].UnsetEnv)
	}
}

// TestStressConcurrentCCIQueriesAndCancellation hammers all concurrent CCI fan-out
// functions under -race with randomized latency, injected errors, and cancellation.
func TestStressConcurrentCCIQueriesAndCancellation(t *testing.T) {
	var callCount atomic.Int64
	mock := &execx.MockRunner{
		Handler: func(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
			n := callCount.Add(1)
			// Introduce tiny jitter to maximize goroutine interleaving under -race.
			delay := time.Duration(n%5) * time.Millisecond
			select {
			case <-ctx.Done():
				return execx.Result{}, ctx.Err()
			case <-time.After(delay):
			}

			joined := strings.Join(spec.Args, " ")
			switch {
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get ldev"):
				if n%11 == 0 {
					return execx.Result{}, fmt.Errorf("transient SSB error on call %d", n)
				}
				return execx.Result{Stdout: sampleGetLDEVOutput}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get copy_grp"):
				var b strings.Builder
				b.WriteString("COPY_GROUP LDEV_GROUP MU# JID# Serial#\n")
				for i := range 40 {
					fmt.Fprintf(&b, "cg_%02d dg_%02d 0 - 560123\n", i, i)
				}
				return execx.Result{Stdout: b.String()}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get device_grp -device_grp_name"):
				dg := spec.Args[3]
				return execx.Result{Stdout: fmt.Sprintf("LDEV_GROUP LDEV_NAME LDEV# Serial#\n%s vol_a %d 560123\n%s vol_b %d 560123\n", dg, 4096+n%500, dg, 5096+n%500)}, nil
			case spec.Name == "raidcom" && strings.HasPrefix(joined, "get device_grp"):
				var b strings.Builder
				b.WriteString("LDEV_GROUP Serial#\n")
				for i := range 40 {
					fmt.Fprintf(&b, "dg_%02d 560123\n", i)
				}
				return execx.Result{Stdout: b.String()}, nil
			case spec.Name == "pairdisplay":
				grp := spec.Args[1]
				return execx.Result{Stdout: fmt.Sprintf("%s vol01(L) (CL1-A,0,0) 560123 1000..P-VOL PAIR NEVER 100 2000 -\n", grp)}, nil
			}
			return execx.Result{}, nil
		},
	}

	client := NewClient(ClientConfig{Runner: mock, Instance: 100})

	// Fan out 8 parallel callers hammering GetLDEVsConcurrent, ListPairs --all, and GetAllDeviceGroupMembersConcurrent simultaneously.
	var wg sync.WaitGroup
	ids := make([]ldevid.ID, 64)
	for i := range ids {
		ids[i] = ldevid.ID(0x1000 + i)
	}

	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			ctx := context.Background()
			switch worker % 3 {
			case 0:
				res := client.GetLDEVsConcurrent(ctx, ids, 12)
				if len(res) != len(ids) {
					t.Errorf("GetLDEVsConcurrent len=%d, want %d", len(res), len(ids))
				}
			case 1:
				pairs, err := ListPairs(ctx, client, PairListOptions{All: true, Concurrency: 10, ConfDir: "/nonexistent"})
				if err != nil {
					t.Errorf("ListPairs failed: %v", err)
				}
				if len(pairs) != 40 {
					t.Errorf("ListPairs len=%d, want 40", len(pairs))
				}
			case 2:
				members, err := client.GetAllDeviceGroupMembersConcurrent(ctx, 10)
				if err != nil {
					t.Errorf("GetAllDeviceGroupMembersConcurrent failed: %v", err)
				}
				if len(members) != 80 {
					t.Errorf("members len=%d, want 80", len(members))
				}
			}
		}(g)
	}
	wg.Wait()

	// Test aggressive mid-flight context cancellation causes clean, prompt return without hang/panic.
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Millisecond)
	defer cancel()
	_ = client.GetLDEVsConcurrent(cctx, ids, 8)
}

// TestStressFuzzParsers feeds thousands of malformed, truncated, binary, and huge
// strings into every parser to verify zero panics and bounded behavior.
func TestStressFuzzParsers(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	tokens := []string{
		"Serial#", "LDEV", ":", "..", "P-VOL", "S-VOL", "SMPL", "PAIR", "PSUS", "PSUE", "COPY",
		"NEVER", "DATA", "STATUS", "100", "0", "-", "----", "------", "(L)", "(R)", "560123",
		"0x1000", "10:0A", "REQID", "PID", "COPY_GROUP", "LDEV_GROUP", "PORT", "Group", "\t", "\r",
		strings.Repeat("A", 4096), "\x00\xff\xfe", "9999999999999999999999999", "-999",
	}

	for iter := range 500 {
		var b strings.Builder
		lines := 1 + rng.Intn(8)
		for range lines {
			cols := rng.Intn(16)
			for c := range cols {
				if c > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(tokens[rng.Intn(len(tokens))])
			}
			b.WriteByte('\n')
		}
		payload := b.String()
		_, _ = ParseReqID(payload)
		_, _ = ParseCommandStatus(payload)
		_, _ = ParseLDEVOutput(payload)
		_, _ = ParsePoolOutput(payload)
		_, _ = ParseSnapshotOutput(payload)
		_, _ = ParsePairDisplayOutput(payload)
		_, _ = ParseHostGroupOutput(payload)
		_, _ = ParseLUNOutput(payload)
		_, _ = ParseRaidqryOutput(payload)
		_, _ = ParseCopyGroupOutput(payload)
		_, _ = ParseDeviceGroupListOutput(payload)
		_, _ = ParseDeviceGroupMembersOutput(payload)
		_ = strconv.Itoa(iter)
	}
}

func BenchmarkParsePairDisplay1000Rows(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("Group PairVol(L/R) (Port#,TID,LU),Seq#,LDEV#.P/S,Status,Fence,%,P-LDEV# M\n")
	for i := range 1000 {
		fmt.Fprintf(&sb, "ora_tc vol_%04d(L) (CL1-A,0,%d) 560123 %04x..P-VOL PAIR NEVER 100 560999 %04x -\n", i, i%256, 0x1000+i, 0x2000+i)
	}
	payload := sb.String()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pairs, err := ParsePairDisplayOutput(payload)
		if err != nil || len(pairs) != 1000 {
			b.Fatalf("unexpected result: len=%d err=%v", len(pairs), err)
		}
	}
}
