package cci

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/n8patty/vspctl/internal/ldevid"
)

// MaxShadowImageMUs is the maximum number of L1 ShadowImage mirror units per P-VOL (MU# 0, 1, 2).
const MaxShadowImageMUs = 3

// MaxTrueCopyMUs is the maximum number of TrueCopy/remote mirror units per LDEV (MU# 0..3).
const MaxTrueCopyMUs = 4

// ShadowImageMUStatus represents the occupancy state of a single mirror unit on an LDEV.
type ShadowImageMUStatus struct {
	MU         int    `json:"mu"`
	InUse      bool   `json:"in_use"`
	Role       string `json:"role,omitempty"`
	Status     string `json:"status,omitempty"`
	PairedLDEV string `json:"paired_ldev,omitempty"`
}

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
	Group         string           // HORCM_LDEV / copy group name (auto-generated if --source is set without --group)
	DevName       string           // Optional specific device name in group
	CopyPace      int              // ShadowImage copy pace (-c 1..15, default 3)
	QuickSplit    bool             // Split immediately (SI Quick Split via -fq quick) instead of waiting for 100% PAIR first
	CleanupGroups bool             // Delete temporary copy_grp/device_grp entries after --simplex unpair
	HorcmSync     HorcmSyncOptions // Optional: edit horcm<I>.conf and restart HORCM as dsan001

	// Shared options:
	Simplex    bool          // Delete/unpair after split/clone so target becomes independent SMPL
	Wait       bool          // Wait for target state (default true)
	Timeout    time.Duration // Maximum wait for sync/split completion
	OnProgress func(stage string, status string, pct int)
}

// CloneResult summarizes the executed clone-and-split operation.
type CloneResult struct {
	Method        CloneMethod       `json:"method"`
	SourceLDEV    string            `json:"source_ldev,omitempty"`
	TargetLDEV    string            `json:"target_ldev,omitempty"`
	TargetCreated bool              `json:"target_created,omitempty"`
	TargetName    string            `json:"target_name,omitempty"`
	Group         string            `json:"group,omitempty"`
	MirrorID      string            `json:"mirror_id,omitempty"`
	FinalStatus   string            `json:"final_status"`
	CopyPct       int               `json:"copy_pct,omitempty"`
	Simplex       bool              `json:"simplex,omitempty"`
	GroupsCleaned bool              `json:"groups_cleaned,omitempty"`
	HorcmSync     *HorcmSyncSummary `json:"horcm_sync,omitempty"`
	DurationMs    int64             `json:"duration_ms"`
	DryRun        bool              `json:"dry_run,omitempty"`
	Commands      []string          `json:"commands,omitempty"`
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
	if opts.MirrorID < -1 || opts.MirrorID > 1023 {
		return nil, fmt.Errorf("Thin Image --mu %d out of range (valid: 0..1023)", opts.MirrorID)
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
	devName := strings.TrimSpace(opts.DevName)

	// Dynamic mode: when --source is provided (with --create-target or --target),
	// auto-provision a matching S-VOL if requested and register array device_grp + copy_grp.
	dynamicSI := strings.TrimSpace(opts.SourceLDEV) != "" || opts.CreateTarget
	if !dynamicSI && group == "" {
		return nil, fmt.Errorf("--group (or --source with --create-target/--target) is required for ShadowImage (--method si)")
	}
	if opts.QuickSplit && opts.Simplex {
		return nil, fmt.Errorf("--quick-split cannot be combined with --simplex: unpairing before 100%% PAIR sync would leave an incomplete S-VOL")
	}

	var (
		srcID            ldevid.ID
		srcHex           string
		targetID         ldevid.ID
		targetHex        string
		targetCreated    bool
		targetName       string
		autoGeneratedGrp bool
		dgPrimary        string
		dgSecondary      string
		selectedMU       = opts.MirrorID
		selectedMUStr    string
		horcmSummary     *HorcmSyncSummary
	)

	if dynamicSI {
		if strings.TrimSpace(opts.SourceLDEV) == "" {
			return nil, fmt.Errorf("--source LDEV is required when using --create-target with ShadowImage")
		}
		if opts.MirrorID < -1 || opts.MirrorID >= MaxShadowImageMUs {
			return nil, fmt.Errorf("ShadowImage --mu %d out of range (valid L1 mirror units: 0, 1, 2)", opts.MirrorID)
		}

		var err error
		srcID, err = ldevid.Parse(opts.SourceLDEV)
		if err != nil {
			return nil, fmt.Errorf("invalid --source LDEV %q: %w", opts.SourceLDEV, err)
		}
		srcHex = srcID.Hex()

		targetSpec := strings.TrimSpace(opts.TargetLDEV)
		if targetSpec == "" {
			if opts.CreateTarget {
				targetSpec = "auto"
			} else {
				return nil, fmt.Errorf("--target LDEV is required (or pass --create-target to auto-provision a matching ShadowImage S-VOL)")
			}
		}

		targetIsAuto := strings.EqualFold(targetSpec, "auto")
		targetHex = targetSpec
		if !targetIsAuto {
			targetID, err = ldevid.Parse(targetSpec)
			if err != nil {
				return nil, fmt.Errorf("invalid --target LDEV %q: %w", opts.TargetLDEV, err)
			}
			targetHex = targetID.Hex()
		}

		// Validate group length early before touching the array.
		if group != "" && len(group) > 30 {
			return nil, fmt.Errorf("--group %q is %d chars (max 30 for dynamic ShadowImage to accommodate _P/_S device group suffixes)", group, len(group))
		}

		// Step 0a: Inspect source LDEV first (needed for Serial#, capacity, pool, and MU# pre-flight check).
		var (
			srcBlocks uint64
			srcPool   string
			srcSerial string
		)
		if client.DryRun {
			_, _ = client.Raidcom(ctx, "get", "ldev", "-ldev_id", srcHex, "-fx")
			srcSerial = "<SERIAL>"
		} else {
			srcInfo, err := client.GetLDEV(ctx, srcID)
			if err != nil {
				return nil, fmt.Errorf("inspect source LDEV %s before ShadowImage clone: %w", srcHex, err)
			}
			srcBlocks = srcInfo.CapacityBlocks
			srcPool = strings.TrimSpace(srcInfo.PoolID)
			srcSerial = strings.TrimSpace(srcInfo.Serial)
			if srcSerial == "" {
				if sys, sysErr := client.GetSystemInfo(ctx); sysErr == nil {
					srcSerial = strings.TrimSpace(sys.Serial)
				}
			}
			if srcSerial == "" {
				return nil, fmt.Errorf("could not determine array serial for source LDEV %s", srcHex)
			}
		}

		// Step 0b: Pre-flight ShadowImage MU# check BEFORE allocating any target LDEV!
		// Prevents wasting/orphaning a new LDEV if all 3 MUs (0, 1, 2) or the requested --mu are already occupied,
		// and automatically selects the first free MU# when --mu is omitted.
		if client.DryRun {
			if opts.MirrorID >= 0 {
				_, _ = InspectShadowImageMUs(ctx, client, srcSerial, srcID, []int{opts.MirrorID})
				selectedMU = opts.MirrorID
				selectedMUStr = strconv.Itoa(opts.MirrorID)
			} else {
				_, _ = InspectShadowImageMUs(ctx, client, srcSerial, srcID, []int{0, 1, 2})
				selectedMU = -1
				selectedMUStr = "<AUTO_MU>"
			}
		} else {
			pickedMU, err := selectFreeShadowImageMU(ctx, client, srcSerial, srcID, opts.MirrorID)
			if err != nil {
				return nil, err
			}
			selectedMU = pickedMU
			selectedMUStr = strconv.Itoa(pickedMU)
		}

		// If targeting an existing S-VOL, verify it is not already an active ShadowImage S-VOL on any MU# 0..2.
		if !opts.CreateTarget && !targetIsAuto && !client.DryRun {
			tgtStatuses, err := InspectShadowImageMUs(ctx, client, srcSerial, targetID, []int{0, 1, 2})
			if err != nil {
				return nil, fmt.Errorf("pre-flight check target LDEV %s: %w", targetHex, err)
			}
			for _, st := range tgtStatuses {
				if st.InUse && strings.EqualFold(st.Role, "S-VOL") {
					return nil, fmt.Errorf("target LDEV %s is already an active ShadowImage S-VOL on MU# %d (status=%s paired_ldev=%s)",
						targetHex, st.MU, st.Status, st.PairedLDEV)
				}
			}
		}

		// Step 0c: Optionally auto-create a matching DP-VOL S-VOL sized identically to source P-VOL.
		if opts.CreateTarget || targetIsAuto {
			if !client.DryRun && srcBlocks == 0 {
				return nil, fmt.Errorf("could not determine block capacity of source LDEV %s", srcHex)
			}

			capArg := "<SRC_CAPACITY_BLK>"
			if srcBlocks > 0 {
				capArg = strconv.FormatUint(srcBlocks, 10)
			}

			var poolArg string
			if opts.TargetPoolID >= 0 {
				poolArg = strconv.Itoa(opts.TargetPoolID)
			} else if srcPool != "" && !strings.EqualFold(srcPool, "NONE") && srcPool != "-" {
				poolArg = srcPool
			} else if client.DryRun {
				poolArg = "<SRC_POOL_ID>"
			} else {
				return nil, fmt.Errorf("could not infer DP pool from source LDEV %s; specify --target-pool <pool_id>", srcHex)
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
				return nil, fmt.Errorf("create ShadowImage target LDEV: %w", err)
			}

			if client.DryRun {
				_, _ = client.WaitCommandStatus(ctx, "<REQID>", 2*time.Minute)
				if targetIsAuto {
					targetHex = "<AUTO_TARGET_LDEV>"
				}
			} else {
				reqID, err := ParseReqID(addRes.Stdout)
				if err != nil {
					return nil, fmt.Errorf("parse REQID for ShadowImage target LDEV creation: %w", err)
				}
				st, err := client.WaitCommandStatus(ctx, reqID, 2*time.Minute)
				if err != nil {
					return nil, fmt.Errorf("wait for ShadowImage target LDEV creation: %w", err)
				}
				if targetIsAuto {
					id, err := parseRaidcomLDEVField(st.ObjectID)
					if err != nil {
						return nil, fmt.Errorf("parse auto-assigned target LDEV %q: %w", st.ObjectID, err)
					}
					targetHex = id.Hex()
				}
			}
			targetCreated = true
		}

		if name := strings.TrimSpace(opts.TargetName); name != "" {
			if err := runAsyncRaidcom(ctx, client, 2*time.Minute, "name ShadowImage clone target",
				"modify", "ldev",
				"-ldev_id", targetHex,
				"-ldev_name", name,
				"-request_id", "auto",
			); err != nil {
				return nil, err
			}
			targetName = name
		}

		// Step 0d: Register primary/secondary device groups and ShadowImage copy group on array with selected MU#.
		if group == "" {
			autoGeneratedGrp = true
			group = fmt.Sprintf("vspctl_si_%s_%d", strings.TrimPrefix(srcHex, "0x"), time.Now().Unix()%100000)
		}
		if devName == "" {
			devName = "cln_" + strings.TrimPrefix(srcHex, "0x")
		}
		dgPrimary = group + "_P"
		dgSecondary = group + "_S"

		if err := addDeviceGroupByHex(ctx, client, dgPrimary, devName, srcHex); err != nil {
			return nil, fmt.Errorf("register ShadowImage P-VOL in device group %q: %w", dgPrimary, err)
		}
		if err := addDeviceGroupByHex(ctx, client, dgSecondary, devName, targetHex); err != nil {
			_ = deleteDeviceGroupByHex(ctx, client, dgPrimary, srcHex)
			return nil, fmt.Errorf("register ShadowImage S-VOL in device group %q: %w", dgSecondary, err)
		}

		cgArgs := []string{"add", "copy_grp", "-copy_grp_name", group, dgPrimary, dgSecondary}
		if selectedMUStr != "" {
			cgArgs = append(cgArgs, "-mirror_id", selectedMUStr)
		}
		if _, err := client.Raidcom(ctx, cgArgs...); err != nil {
			_ = deleteDeviceGroupByHex(ctx, client, dgSecondary, targetHex)
			_ = deleteDeviceGroupByHex(ctx, client, dgPrimary, srcHex)
			return nil, fmt.Errorf("create ShadowImage copy group %q (MU# %s): %w", group, selectedMUStr, err)
		}

		// Step 0e (optional): Update local horcm<I>.conf and restart HORCM as dsan001 before paircreate.
		if opts.HorcmSync.Enabled {
			hs, err := syncHorcmConfigs(ctx, horcmSyncParams{
				Group:       group,
				DevName:     devName,
				LocalDG:     dgPrimary,
				LocalSerial: srcSerial,
				PVOLHex:     srcHex,
				MirrorID:    selectedMUStr,
				LocalClient: client,
				Opts:        opts.HorcmSync,
			})
			if err != nil {
				if autoGeneratedGrp && !client.DryRun {
					cleanupSIGroups(ctx, client, group, dgPrimary, dgSecondary, srcHex, targetHex)
				}
				return nil, err
			}
			horcmSummary = hs
		}
	}

	targetArgs := []string{"-g", group}
	if devName != "" {
		targetArgs = append(targetArgs, "-d", devName)
	}

	// Step 1: paircreate (ShadowImage requires HORCC_MRCF=1).
	// QuickSplit starts a normal ShadowImage copy and then splits immediately via `-fq quick`.
	createArgs := append([]string{}, targetArgs...)
	createArgs = append(createArgs, "-vl")
	if opts.CopyPace > 0 {
		createArgs = append(createArgs, "-c", strconv.Itoa(opts.CopyPace))
	}

	if _, err := client.PairCmd(ctx, "paircreate", true, createArgs...); err != nil {
		if dynamicSI && autoGeneratedGrp && !client.DryRun {
			cleanupSIGroups(ctx, client, group, dgPrimary, dgSecondary, srcHex, targetHex)
			if opts.HorcmSync.Enabled {
				cleanupHorcmGroup(ctx, client, group, opts.HorcmSync)
			}
		}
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

	// Step 6 (optional): Clean up temporary dynamic copy/device groups (and horcm.conf entries) when unpaired to SMPL.
	cleaned := false
	if dynamicSI && opts.Simplex && (opts.Wait || client.DryRun) && (opts.CleanupGroups || autoGeneratedGrp) {
		cleanupSIGroups(ctx, client, group, dgPrimary, dgSecondary, srcHex, targetHex)
		if opts.HorcmSync.Enabled {
			cleanupHorcmGroup(ctx, client, group, opts.HorcmSync)
		}
		cleaned = true
	}

	res := &CloneResult{
		Method:        CloneMethodSI,
		SourceLDEV:    srcHex,
		TargetLDEV:    targetHex,
		TargetCreated: targetCreated,
		TargetName:    targetName,
		Group:         group,
		FinalStatus:   strings.ToUpper(desiredState),
		Simplex:       opts.Simplex,
		GroupsCleaned: cleaned,
		HorcmSync:     horcmSummary,
		DurationMs:    time.Since(start).Milliseconds(),
		DryRun:        client.DryRun,
	}
	if selectedMU >= 0 {
		res.MirrorID = strconv.Itoa(selectedMU)
	} else if selectedMUStr != "" {
		res.MirrorID = selectedMUStr
	}

	if !client.DryRun && err == nil {
		if pairs, parseErr := ParsePairDisplayOutput(dispRes.Stdout); parseErr == nil && len(pairs) > 0 {
			res.FinalStatus = pairs[0].Status
			res.CopyPct = pairs[0].CopyPct
			if res.SourceLDEV == "" {
				res.SourceLDEV = pairs[0].LDEV
			}
			if res.TargetLDEV == "" {
				res.TargetLDEV = pairs[0].PairedLDEV
			}
		}
	}
	if client.DryRun {
		res.Commands = client.PlannedCommands()
	}

	return res, nil
}

// InspectShadowImageMUs queries the occupancy state of the given ShadowImage
// mirror units (typically 0, 1, 2) on an LDEV concurrently via `pairdisplay -d`.
func InspectShadowImageMUs(ctx context.Context, client *Client, serial string, id ldevid.ID, mus []int) ([]ShadowImageMUStatus, error) {
	return InspectLDEVMUs(ctx, client, serial, id, true, mus)
}

// InspectLDEVMUs queries the occupancy state of the given mirror units on an LDEV
// concurrently via `pairdisplay -d <serial> <ldev> <mu> -fcx -l`.
// Set mrcf=true for ShadowImage (HORCC_MRCF=1) or mrcf=false for TrueCopy/UR.
func InspectLDEVMUs(ctx context.Context, client *Client, serial string, id ldevid.ID, mrcf bool, mus []int) ([]ShadowImageMUStatus, error) {
	statuses := make([]ShadowImageMUStatus, len(mus))
	if len(mus) == 0 {
		return statuses, nil
	}

	label := "TrueCopy"
	if mrcf {
		label = "ShadowImage"
	}

	// Keep dry-run command ordering deterministic.
	if client.DryRun {
		for i, mu := range mus {
			_, _ = client.PairCmd(ctx, "pairdisplay", mrcf, "-d", serial, id.Hex(), strconv.Itoa(mu), "-fcx", "-l")
			statuses[i] = ShadowImageMUStatus{MU: mu, InUse: false, Status: "SMPL"}
		}
		return statuses, nil
	}

	errs := make([]error, len(mus))
	var wg sync.WaitGroup
	wg.Add(len(mus))
	for i, mu := range mus {
		go func(idx, mirror int) {
			defer wg.Done()
			res, err := client.PairCmd(ctx, "pairdisplay", mrcf, "-d", serial, id.Hex(), strconv.Itoa(mirror), "-fcx", "-l")
			if err != nil {
				errs[idx] = fmt.Errorf("check %s MU# %d on %s: %w", label, mirror, id.Hex(), err)
				return
			}
			pairs, err := ParsePairDisplayOutput(res.Stdout)
			if err != nil {
				errs[idx] = fmt.Errorf("parse pairdisplay for %s MU# %d on %s: %w", label, mirror, id.Hex(), err)
				return
			}
			st := ShadowImageMUStatus{MU: mirror, InUse: false, Status: "SMPL"}
			for _, p := range pairs {
				role := strings.ToUpper(strings.TrimSpace(p.Role))
				status := strings.ToUpper(strings.TrimSpace(p.Status))
				if role == "SMPL" || status == "SMPL" || strings.Trim(status, "-") == "" {
					continue
				}
				st.InUse = true
				st.Role = p.Role
				st.Status = p.Status
				st.PairedLDEV = p.PairedLDEV
				break
			}
			statuses[idx] = st
		}(i, mu)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return statuses, nil
}

func selectFreeShadowImageMU(ctx context.Context, client *Client, serial string, srcID ldevid.ID, requestedMU int) (int, error) {
	return selectFreeMU(ctx, client, serial, srcID, true, MaxShadowImageMUs, requestedMU)
}

func selectFreeTrueCopyMU(ctx context.Context, client *Client, serial string, srcID ldevid.ID, requestedMU int) (int, error) {
	return selectFreeMU(ctx, client, serial, srcID, false, MaxTrueCopyMUs, requestedMU)
}

func selectFreeMU(ctx context.Context, client *Client, serial string, srcID ldevid.ID, mrcf bool, maxMUs, requestedMU int) (int, error) {
	label := "TrueCopy"
	rangeDesc := "0..3"
	if mrcf {
		label = "ShadowImage"
		rangeDesc = "0, 1, 2"
	}

	if requestedMU >= 0 {
		if requestedMU >= maxMUs {
			return -1, fmt.Errorf("%s --mu %d out of range (valid mirror units: %s)", label, requestedMU, rangeDesc)
		}
		statuses, err := InspectLDEVMUs(ctx, client, serial, srcID, mrcf, []int{requestedMU})
		if err != nil {
			return -1, err
		}
		if statuses[0].InUse {
			return -1, fmt.Errorf("%s MU# %d is already in use on LDEV %s (role=%s status=%s paired_ldev=%s); choose another --mu or omit --mu to auto-select a free mirror unit",
				label, requestedMU, srcID.Hex(), statuses[0].Role, statuses[0].Status, statuses[0].PairedLDEV)
		}
		return requestedMU, nil
	}

	mus := make([]int, maxMUs)
	for i := range maxMUs {
		mus[i] = i
	}
	statuses, err := InspectLDEVMUs(ctx, client, serial, srcID, mrcf, mus)
	if err != nil {
		return -1, err
	}
	for _, st := range statuses {
		if !st.InUse {
			return st.MU, nil
		}
	}

	parts := make([]string, 0, len(statuses))
	for _, st := range statuses {
		paired := st.PairedLDEV
		if paired == "" {
			paired = "?"
		}
		parts = append(parts, fmt.Sprintf("MU#%d=%s(->%s)", st.MU, st.Status, paired))
	}
	return -1, fmt.Errorf("all %d %s mirror units (MU# %s) are already in use on LDEV %s: %s",
		maxMUs, label, rangeDesc, srcID.Hex(), strings.Join(parts, ", "))
}

func cleanupSIGroups(ctx context.Context, client *Client, cg, dgP, dgS, srcHex, targetHex string) {
	_ = client.DeleteCopyGroup(ctx, cg)
	_ = deleteDeviceGroupByHex(ctx, client, dgP, srcHex)
	_ = deleteDeviceGroupByHex(ctx, client, dgS, targetHex)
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
