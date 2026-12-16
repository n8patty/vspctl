package cci

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/n8patty/vspctl/internal/ldevid"
)

// CloneMethod selects the Hitachi replication engine used to clone and split an LDEV.
type CloneMethod string

const (
	// CloneMethodTI uses Hitachi Thin Image / Thin Image Clone via `raidcom` (dynamic, no horcm.conf pairs needed).
	CloneMethodTI CloneMethod = "ti"
	// CloneMethodSI uses Hitachi ShadowImage via `paircreate` / `pairevtwait` / `pairsplit` (HORCC_MRCF=1).
	CloneMethodSI CloneMethod = "si"
)

// CloneOptions configures the single-command clone-and-split workflow.
type CloneOptions struct {
	Method CloneMethod

	// Thin Image / TI Clone parameters:
	SourceLDEV    string // Source P-VOL LDEV ID ("0x1000", "10:00", "4096")
	TargetLDEV    string // Target S-VOL LDEV ID or "auto"
	CreateTarget  bool   // Automatically create a matching S-VOL of identical block capacity
	TargetPoolID  int    // DP pool for target S-VOL if creating (-1 = use SnapPoolID or "snap")
	TargetName    string // Optional nickname for the target clone LDEV
	TargetDRS     bool   // Enable DRS on auto-created target volume
	SnapPoolID    int    // Snapshot / HTI pool ID (required for Thin Image)
	SnapshotGroup string // Snapshot group name (auto-generated if omitted)
	MirrorID      int    // Optional MU# (-1 = array auto)
	CopySize      int    // Optional copy pace/size (1..15)
	FullClone     bool   // Use `-snapshot_data clone` (background copy to independent clone) instead of split-only

	// ShadowImage parameters:
	Group      string // HORCM_LDEV device group name
	DevName    string // Optional specific device name in group
	CopyPace   int    // ShadowImage copy pace (-c 1..15, default 3)
	QuickSplit bool   // Split immediately (SI Quick Split) instead of waiting for 100% PAIR first

	// Shared options:
	Simplex    bool          // Delete/unpair after split/clone so target becomes independent SMPL
	Wait       bool          // Wait for target state (default true)
	Timeout    time.Duration // Maximum wait for sync/split completion
	OnProgress func(stage string, status string, pct int)
}

// CloneResult summarizes the executed clone-and-split operation.
type CloneResult struct {
	Method         CloneMethod `json:"method"`
	SourceLDEV     string      `json:"source_ldev,omitempty"`
	TargetLDEV     string      `json:"target_ldev,omitempty"`
	TargetCreated  bool        `json:"target_created,omitempty"`
	TargetName     string      `json:"target_name,omitempty"`
	Group          string      `json:"group,omitempty"`
	MirrorID       string      `json:"mirror_id,omitempty"`
	FinalStatus    string      `json:"final_status"`
	CopyPct        int         `json:"copy_pct,omitempty"`
	Simplex        bool        `json:"simplex,omitempty"`
	DurationMs     int64       `json:"duration_ms"`
	DryRun         bool        `json:"dry_run,omitempty"`
	Commands       []string    `json:"commands,omitempty"`
}

// CloneAndSplit executes an end-to-end clone and split workflow in one operation.
func CloneAndSplit(ctx context.Context, client *Client, opts CloneOptions) (*CloneResult, error) {
	if opts.Method == "" {
		opts.Method = CloneMethodTI
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Minute
	}

	switch opts.Method {
	case CloneMethodTI:
		return cloneAndSplitTI(ctx, client, opts)
	case CloneMethodSI:
		return cloneAndSplitSI(ctx, client, opts)
	default:
		return nil, fmt.Errorf("unsupported clone method %q (valid: ti, si)", opts.Method)
	}
}

func cloneAndSplitTI(ctx context.Context, client *Client, opts CloneOptions) (*CloneResult, error) {
	start := time.Now()

	srcID, err := ldevid.Parse(opts.SourceLDEV)
	if err != nil {
		return nil, fmt.Errorf("invalid --source LDEV %q: %w", opts.SourceLDEV, err)
	}
	if opts.SnapPoolID < 0 {
		return nil, fmt.Errorf("--snap-pool is required for Thin Image clone/split")
	}

	group := strings.TrimSpace(opts.SnapshotGroup)
	if group == "" {
		group = fmt.Sprintf("vspctl_%s_%d", strings.TrimPrefix(srcID.Hex(), "0x"), time.Now().Unix()%100000)
	}

	targetSpec := strings.TrimSpace(opts.TargetLDEV)
	if targetSpec == "" {
		if opts.CreateTarget {
			targetSpec = "auto"
		} else {
			return nil, fmt.Errorf("--target LDEV is required (or pass --create-target to auto-provision a matching S-VOL)")
		}
	}

	var targetID ldevid.ID
	targetHex := targetSpec
	targetIsAuto := strings.EqualFold(targetSpec, "auto")
	if !targetIsAuto {
		targetID, err = ldevid.Parse(targetSpec)
		if err != nil {
			return nil, fmt.Errorf("invalid --target LDEV %q: %w", opts.TargetLDEV, err)
		}
		targetHex = targetID.Hex()
	}

	result := &CloneResult{
		Method:     CloneMethodTI,
		SourceLDEV: srcID.Hex(),
		TargetLDEV: targetHex,
		Group:      group,
		Simplex:    opts.Simplex,
		DryRun:     client.DryRun,
	}

	// Step 1: Optionally auto-create matching S-VOL sized identically to the source P-VOL.
	if opts.CreateTarget || targetIsAuto {
		var srcBlocks uint64
		if client.DryRun {
			_, _ = client.Raidcom(ctx, "get", "ldev", "-ldev_id", srcID.Hex(), "-fx")
			srcBlocks = 0
		} else {
			srcInfo, err := client.GetLDEV(ctx, srcID)
			if err != nil {
				return nil, fmt.Errorf("inspect source LDEV %s before creating clone target: %w", srcID.Hex(), err)
			}
			if srcInfo.CapacityBlocks == 0 {
				return nil, fmt.Errorf("could not determine block capacity of source LDEV %s", srcID.Hex())
			}
			srcBlocks = srcInfo.CapacityBlocks
		}

		capArg := "<SRC_CAPACITY_BLK>"
		if srcBlocks > 0 {
			capArg = strconv.FormatUint(srcBlocks, 10)
		}

		// For Thin Image S-VOLs: `-pool snap` creates a V-VOL without DP pool binding,
		// or use an explicit DP pool when doing TI Clone / full data copy.
		poolArg := "snap"
		if opts.TargetPoolID >= 0 {
			poolArg = strconv.Itoa(opts.TargetPoolID)
		} else if opts.FullClone {
			poolArg = strconv.Itoa(opts.SnapPoolID)
		}

		addTargetArgs := []string{
			"add", "ldev",
			"-pool", poolArg,
			"-ldev_id", targetHex,
			"-capacity", capArg,
		}
		if opts.TargetDRS {
			addTargetArgs = append(addTargetArgs, "-drs", "enable")
		}
		addTargetArgs = append(addTargetArgs, "-request_id", "auto")

		addRes, err := client.Raidcom(ctx, addTargetArgs...)
		if err != nil {
			return nil, fmt.Errorf("create clone target LDEV: %w", err)
		}

		if client.DryRun {
			_, _ = client.WaitCommandStatus(ctx, "<REQID>", 2*time.Minute)
			if targetIsAuto {
				targetHex = "<AUTO_TARGET_LDEV>"
			}
		} else {
			reqID, err := ParseReqID(addRes.Stdout)
			if err != nil {
				return nil, fmt.Errorf("parse REQID for target LDEV creation: %w", err)
			}
			st, err := client.WaitCommandStatus(ctx, reqID, 2*time.Minute)
			if err != nil {
				return nil, fmt.Errorf("wait for target LDEV creation: %w", err)
			}
			if targetIsAuto {
				id, err := parseRaidcomLDEVField(st.ObjectID)
				if err != nil {
					return nil, fmt.Errorf("parse auto-assigned target LDEV %q: %w", st.ObjectID, err)
				}
				targetID = id
				targetHex = id.Hex()
			}
		}

		result.TargetCreated = true
		result.TargetLDEV = targetHex

		if name := strings.TrimSpace(opts.TargetName); name != "" {
			if err := runAsyncRaidcom(ctx, client, 2*time.Minute, "name clone target",
				"modify", "ldev",
				"-ldev_id", targetHex,
				"-ldev_name", name,
				"-request_id", "auto",
			); err != nil {
				return nil, err
			}
			result.TargetName = name
		}
	} else if name := strings.TrimSpace(opts.TargetName); name != "" {
		if err := runAsyncRaidcom(ctx, client, 2*time.Minute, "name clone target",
			"modify", "ldev",
			"-ldev_id", targetHex,
			"-ldev_name", name,
			"-request_id", "auto",
		); err != nil {
			return nil, err
		}
		result.TargetName = name
	}

	// Step 2: Create the Thin Image snapshot/clone pair.
	addSnapArgs := []string{
		"add", "snapshot",
		"-ldev_id", srcID.Hex(), targetHex,
		"-pool", strconv.Itoa(opts.SnapPoolID),
		"-snapshotgroup", group,
	}
	if opts.MirrorID >= 0 {
		addSnapArgs = append(addSnapArgs, "-mirror_id", strconv.Itoa(opts.MirrorID))
	}
	if opts.CopySize > 0 {
		addSnapArgs = append(addSnapArgs, "-copy_size", strconv.Itoa(opts.CopySize))
	}

	if _, err := client.Raidcom(ctx, addSnapArgs...); err != nil {
		return nil, fmt.Errorf("create Thin Image pair (%s -> %s): %w", srcID.Hex(), targetHex, err)
	}

	// Discover assigned MU# if not explicitly provided.
	mirrorArg := ""
	if opts.MirrorID >= 0 {
		mirrorArg = strconv.Itoa(opts.MirrorID)
	} else if !client.DryRun {
		if pairs, err := client.GetSnapshots(ctx, &srcID, ""); err == nil {
			if p, ok := findMatchingSnapshotPair(pairs, group, targetID); ok {
				mirrorArg = p.MirrorID
			}
		}
	}
	result.MirrorID = mirrorArg

	// Step 3: Split (or full clone) the snapshot pair.
	action := "split"
	if opts.FullClone {
		action = "clone"
	}
	modArgs := []string{"modify", "snapshot", "-ldev_id", srcID.Hex()}
	if mirrorArg != "" {
		modArgs = append(modArgs, "-mirror_id", mirrorArg)
	} else if group != "" {
		// Target the group if MU# was not pinned (e.g. dry-run without explicit --mu).
		modArgs = []string{"modify", "snapshot", "-snapshotgroup", group}
	}
	modArgs = append(modArgs, "-snapshot_data", action)

	if _, err := client.Raidcom(ctx, modArgs...); err != nil {
		return nil, fmt.Errorf("%s Thin Image pair (%s -> %s): %w", action, srcID.Hex(), targetHex, err)
	}

	// Step 4: Poll until split/clone reaches desired steady state.
	if opts.Wait {
		if client.DryRun {
			_, _ = client.Raidcom(ctx, "get", "snapshot", "-ldev_id", srcID.Hex(), "-fx")
			result.FinalStatus = "PSUS"
			if opts.Simplex {
				result.FinalStatus = "SMPL"
			}
		} else {
			pair, err := waitForSnapshotState(ctx, client, srcID, targetID, group, mirrorArg, opts.FullClone, opts.Timeout, opts.OnProgress)
			if err != nil {
				return nil, err
			}
			result.FinalStatus = pair.Status
			result.CopyPct = pair.CopyPct
			if result.MirrorID == "" {
				result.MirrorID = pair.MirrorID
			}
		}
	} else {
		result.FinalStatus = strings.ToUpper(action) + "_REQUESTED"
	}

	// Step 5 (optional): Unpair / return to SMPL so the cloned LDEV is completely independent.
	// Skip delete if a full TI Clone already transitioned directly to SMPL.
	if opts.Simplex && (client.DryRun || !strings.EqualFold(result.FinalStatus, "SMPL")) {
		delArgs := []string{"delete", "snapshot", "-ldev_id", srcID.Hex()}
		if result.MirrorID != "" {
			delArgs = append(delArgs, "-mirror_id", result.MirrorID)
		} else {
			delArgs = []string{"delete", "snapshot", "-snapshotgroup", group}
		}
		if _, err := client.Raidcom(ctx, delArgs...); err != nil {
			return nil, fmt.Errorf("delete snapshot pair for simplex clone: %w", err)
		}
		result.FinalStatus = "SMPL"
	}

	result.DurationMs = time.Since(start).Milliseconds()
	if client.DryRun {
		result.Commands = client.PlannedCommands()
	}
	return result, nil
}

func cloneAndSplitSI(ctx context.Context, client *Client, opts CloneOptions) (*CloneResult, error) {
	start := time.Now()
	group := strings.TrimSpace(opts.Group)
	if group == "" {
		return nil, fmt.Errorf("--group (HORCM_LDEV device group) is required for ShadowImage (--method si)")
	}

	targetArgs := []string{"-g", group}
	if dev := strings.TrimSpace(opts.DevName); dev != "" {
		targetArgs = append(targetArgs, "-d", dev)
	}

	// Step 1: paircreate (ShadowImage requires HORCC_MRCF=1).
	// QuickSplit starts a normal ShadowImage copy and then splits immediately via `-fq quick`.
	createArgs := append([]string{}, targetArgs...)
	createArgs = append(createArgs, "-vl")
	if opts.CopyPace > 0 {
		createArgs = append(createArgs, "-c", strconv.Itoa(opts.CopyPace))
	}

	if _, err := client.PairCmd(ctx, "paircreate", true, createArgs...); err != nil {
		return nil, fmt.Errorf("ShadowImage paircreate -g %s: %w", group, err)
	}

	timeoutSec := int(opts.Timeout.Seconds())
	if timeoutSec <= 0 {
		timeoutSec = 1800
	}

	// Step 2: Wait for initial copy synchronization (PAIR) unless QuickSplit requested.
	if opts.Wait && !opts.QuickSplit {
		if opts.OnProgress != nil && !client.DryRun {
			opts.OnProgress("sync", "COPY", 0)
		}
		waitArgs := append([]string{}, targetArgs...)
		waitArgs = append(waitArgs, "-s", "pair", "-t", strconv.Itoa(timeoutSec))
		if _, err := client.PairCmd(ctx, "pairevtwait", true, waitArgs...); err != nil {
			return nil, fmt.Errorf("wait for ShadowImage PAIR on group %s: %w", group, err)
		}
		if opts.OnProgress != nil && !client.DryRun {
			opts.OnProgress("sync", "PAIR", 100)
		}
	}

	// Step 3: Split the pair (Quick Split uses `-fq quick`; Simplex delete uses `-S`).
	splitArgs := append([]string{}, targetArgs...)
	desiredState := "psus"
	if opts.Simplex {
		splitArgs = append(splitArgs, "-S")
		desiredState = "smpl"
	} else if opts.QuickSplit {
		splitArgs = append(splitArgs, "-fq", "quick")
	}

	if _, err := client.PairCmd(ctx, "pairsplit", true, splitArgs...); err != nil {
		return nil, fmt.Errorf("ShadowImage pairsplit -g %s: %w", group, err)
	}

	// Step 4: Wait for split completion (PSUS or SMPL).
	if opts.Wait {
		waitSplitArgs := append([]string{}, targetArgs...)
		waitSplitArgs = append(waitSplitArgs, "-s", desiredState, "-t", strconv.Itoa(timeoutSec))
		if _, err := client.PairCmd(ctx, "pairevtwait", true, waitSplitArgs...); err != nil {
			return nil, fmt.Errorf("wait for ShadowImage %s on group %s: %w", strings.ToUpper(desiredState), group, err)
		}
	}

	// Step 5: Read final pair status via pairdisplay -fcx.
	dispArgs := append([]string{}, targetArgs...)
	dispArgs = append(dispArgs, "-fcx")
	dispRes, err := client.PairCmd(ctx, "pairdisplay", true, dispArgs...)

	res := &CloneResult{
		Method:      CloneMethodSI,
		Group:       group,
		FinalStatus: strings.ToUpper(desiredState),
		Simplex:     opts.Simplex,
		DurationMs:  time.Since(start).Milliseconds(),
		DryRun:      client.DryRun,
	}

	if !client.DryRun && err == nil {
		if pairs, parseErr := ParsePairDisplayOutput(dispRes.Stdout); parseErr == nil && len(pairs) > 0 {
			res.FinalStatus = pairs[0].Status
			res.CopyPct = pairs[0].CopyPct
			res.SourceLDEV = pairs[0].LDEV
			res.TargetLDEV = pairs[0].PairedLDEV
		}
	}
	if client.DryRun {
		res.Commands = client.PlannedCommands()
	}

	return res, nil
}

func waitForSnapshotState(
	ctx context.Context,
	client *Client,
	srcID, targetID ldevid.ID,
	group, mirrorID string,
	fullClone bool,
	timeout time.Duration,
	onProgress func(stage, status string, pct int),
) (SnapshotPair, error) {
	deadline := time.Now().Add(timeout)
	interval := client.PollInterval
	sawPair := false
	missingPolls := 0

	for {
		pairs, err := client.GetSnapshots(ctx, &srcID, "")
		if err == nil {
			pair, found := findMatchingSnapshotPairByMUOrTarget(pairs, group, mirrorID, targetID)
			if found {
				sawPair = true
				missingPolls = 0
				st := strings.ToUpper(pair.Status)
				if onProgress != nil {
					stage := "split"
					if fullClone {
						stage = "clone"
					}
					onProgress(stage, st, pair.CopyPct)
				}
				switch st {
				case "PSUE":
					return pair, fmt.Errorf("snapshot pair entered error state PSUE (group=%s mu=%s)", pair.Group, pair.MirrorID)
				case "PSUS":
					if !fullClone || pair.CopyPct >= 100 {
						return pair, nil
					}
				case "SMPL":
					return pair, nil
				}
			} else if fullClone {
				missingPolls++
				// Full TI Clone automatically transitions to SMPL / disappears from active snapshot table upon 100% completion.
				// Confirm disappearance across 2 polls if we never previously saw the pair to avoid transient empty-read false positives.
				if sawPair || missingPolls >= 2 {
					return SnapshotPair{
						Group:    group,
						Status:   "SMPL",
						MirrorID: mirrorID,
						CopyPct:  100,
					}, nil
				}
			}
		}

		if time.Now().After(deadline) {
			return SnapshotPair{}, fmt.Errorf("timed out waiting for Thin Image pair (%s -> %s) to reach split/clone state after %s",
				srcID.Hex(), targetID.Hex(), timeout)
		}
		select {
		case <-ctx.Done():
			return SnapshotPair{}, ctx.Err()
		case <-time.After(interval):
			if interval < 3*time.Second {
				interval = min(interval+500*time.Millisecond, 3*time.Second)
			}
		}
	}
}

func findMatchingSnapshotPair(pairs []SnapshotPair, group string, targetID ldevid.ID) (SnapshotPair, bool) {
	return findMatchingSnapshotPairByMUOrTarget(pairs, group, "", targetID)
}

func findMatchingSnapshotPairByMUOrTarget(pairs []SnapshotPair, group, mirrorID string, targetID ldevid.ID) (SnapshotPair, bool) {
	for _, p := range pairs {
		if mirrorID != "" && p.MirrorID == mirrorID {
			return p, true
		}
		if group != "" && p.Group == group {
			if targetID == 0 {
				return p, true
			}
			if parsed, err := parseHexLDEVField(p.PairedLDEV); err == nil && parsed == targetID {
				return p, true
			}
			if parsed, err := parseHexLDEVField(p.LDEV); err == nil && parsed == targetID {
				return p, true
			}
		}
	}
	// Fallback: match by group alone if P-LDEV# formatting varied.
	for _, p := range pairs {
		if group != "" && p.Group == group {
			return p, true
		}
	}
	return SnapshotPair{}, false
}
