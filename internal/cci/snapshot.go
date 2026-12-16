package cci

import (
	"cmp"
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/n8patty/vspctl/internal/ldevid"
)

const (
	// MinRetentionHours is the minimum Hitachi Safe Snap retention period (1 hour).
	MinRetentionHours = 1
	// MaxRetentionHours is the maximum Hitachi Safe Snap retention period (12,288 hours = 512 days).
	MaxRetentionHours = 12288
	// DefaultImmutableRetentionHours is used when --immutable is set without an explicit --retention.
	DefaultImmutableRetentionHours = 24
)

// ParseRetentionHours parses a human-friendly retention period into integer hours.
// Accepted formats: "72", "72h", "7d" (168h), "2w" (336h).
// Validates Hitachi Safe Snap bounds (1..12288 hours).
func ParseRetentionHours(raw string) (int, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, nil
	}

	mult := 1
	switch {
	case strings.HasSuffix(s, "w"):
		mult = 24 * 7
		s = strings.TrimSuffix(s, "w")
	case strings.HasSuffix(s, "d"):
		mult = 24
		s = strings.TrimSuffix(s, "d")
	case strings.HasSuffix(s, "hrs"):
		s = strings.TrimSuffix(s, "hrs")
	case strings.HasSuffix(s, "hr"):
		s = strings.TrimSuffix(s, "hr")
	case strings.HasSuffix(s, "h"):
		s = strings.TrimSuffix(s, "h")
	}

	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid retention period %q (examples: 24h, 7d, 30d, 720)", raw)
	}
	// Guard against int64 multiplication overflow before multiplying n * mult.
	if n > MaxRetentionHours/mult {
		return 0, fmt.Errorf("retention %q exceeds Hitachi Safe Snap maximum (%d hours / 512 days)", raw, MaxRetentionHours)
	}
	hours := n * mult
	if hours < MinRetentionHours || hours > MaxRetentionHours {
		return 0, fmt.Errorf("retention %q (%dh) out of Hitachi Safe Snap range (%d..%d hours / 512 days)",
			raw, hours, MinRetentionHours, MaxRetentionHours)
	}
	return hours, nil
}

// GetSnapshotsDetail queries `raidcom get snapshot -key detail -fx` (preferred for
// Thin Image Advanced retention & type attributes), automatically falling back to
// standard `raidcom get snapshot -fx` if the array/CCI version rejects `-key detail`.
func (c *Client) GetSnapshotsDetail(ctx context.Context, ldev *ldevid.ID, snapshotGroup string) ([]SnapshotPair, error) {
	args := []string{"get", "snapshot"}
	if ldev != nil {
		args = append(args, "-ldev_id", ldev.Hex())
	} else if strings.TrimSpace(snapshotGroup) != "" {
		args = append(args, "-snapshotgroup", strings.TrimSpace(snapshotGroup))
	}

	detailArgs := append(append([]string{}, args...), "-key", "detail", "-fx")
	res, err := c.Raidcom(ctx, detailArgs...)
	if err != nil {
		// Graceful fallback for older CCI versions without `-key detail`.
		fallbackArgs := append(append([]string{}, args...), "-fx")
		fbRes, fbErr := c.Raidcom(ctx, fallbackArgs...)
		if fbErr != nil {
			return nil, fmt.Errorf("get snapshot: %w", err)
		}
		res = fbRes
	}
	if c.DryRun {
		return nil, nil
	}
	return ParseSnapshotOutput(res.Stdout)
}

// SnapshotCreateOptions configures taking a Thin Image Advanced (preferred) or
// standard Thin Image snapshot — optionally immutable with Safe Snap retention.
type SnapshotCreateOptions struct {
	LDEVs          []ldevid.ID // One or more source P-VOL LDEVs
	PoolID         int         // Target pool (-1 = auto-infer P-VOL DP pool for TIA!)
	Group          string      // Snapshot group name (auto-generated if omitted)
	MirrorID       int         // Optional MU# (-1 = array auto)
	SVOL           string      // Optional existing S-VOL LDEV ID (omit for TIA S-VOL-less snapshot!)
	CreateSVOL     bool        // Optional: provision matching S-VOL (with -drs enable when P-VOL is DRS)
	SVOLName       string      // Optional nickname when --create-svol is set
	Cascade        bool        // Enable cascade mode (default true for TIA)
	CTG            bool        // Enable consistency group (auto-enabled when len(LDEVs) > 1)
	Immutable      bool        // Lock snapshot with Safe Snap retention (defaults to 24h if RetentionHours==0)
	RetentionHours int         // Immutable retention hours (1..12288); >0 implies Immutable
	RequireTIA     bool        // Fail if any source P-VOL does not have DRS (Thin Image Advanced) enabled
	Split          bool        // Immediately capture/split point-in-time snapshot (default true)
	Wait           bool        // Poll until PSUS (default true)
	Timeout        time.Duration
	OnProgress     func(stage, status string, pct int)
}

// SnapshotCreateResult summarizes a newly created snapshot (or consistent multi-LDEV snapshot group).
type SnapshotCreateResult struct {
	Engine         string         `json:"engine"` // "thin_image_advanced" or "thin_image"
	Group          string         `json:"group"`
	PVOLs          []string       `json:"pvols"`
	SVOL           string         `json:"svol,omitempty"`
	SVOLless       bool           `json:"svol_less"`
	PoolID         string         `json:"pool_id"`
	MirrorID       string         `json:"mirror_id,omitempty"`
	SnapMode       string         `json:"snap_mode,omitempty"`
	Immutable      bool           `json:"immutable"`
	RetentionHours int            `json:"retention_hours,omitempty"`
	FinalStatus    string         `json:"final_status"`
	Snapshots      []SnapshotPair `json:"snapshots,omitempty"`
	Note           string         `json:"note,omitempty"`
	DurationMs     int64          `json:"duration_ms"`
	DryRun         bool           `json:"dry_run,omitempty"`
	Commands       []string       `json:"commands,omitempty"`
}

// CreateSnapshot creates a Thin Image Advanced (preferred, S-VOL-less & DRS-aware)
// or Thin Image snapshot, optionally locking it as an immutable Safe Snap with
// `-retention <hours>`.
func CreateSnapshot(ctx context.Context, client *Client, opts SnapshotCreateOptions) (*SnapshotCreateResult, error) {
	start := time.Now()
	if len(opts.LDEVs) == 0 {
		return nil, fmt.Errorf("at least one --ldev P-VOL is required")
	}
	ldevs := deduplicateLDEVs(opts.LDEVs)
	if len(ldevs) > 1 && (strings.TrimSpace(opts.SVOL) != "" || opts.CreateSVOL) {
		return nil, fmt.Errorf("--svol / --create-svol is only supported for a single P-VOL; omit it for multi-LDEV TIA S-VOL-less snapshots")
	}
	if opts.PoolID < -1 {
		return nil, fmt.Errorf("invalid --pool %d (must be >= 0, or omit to auto-infer for TIA)", opts.PoolID)
	}
	if opts.MirrorID < -1 || opts.MirrorID > 1023 {
		return nil, fmt.Errorf("invalid --mu %d (Thin Image / TIA supports MU# 0..1023)", opts.MirrorID)
	}

	retentionHours := opts.RetentionHours
	immutable := opts.Immutable || retentionHours > 0
	if immutable && retentionHours == 0 {
		retentionHours = DefaultImmutableRetentionHours
	}
	if retentionHours > 0 && (retentionHours < MinRetentionHours || retentionHours > MaxRetentionHours) {
		return nil, fmt.Errorf("retention %dh out of range (%d..%d hours)", retentionHours, MinRetentionHours, MaxRetentionHours)
	}
	if immutable && !opts.Split {
		return nil, fmt.Errorf("immutable Safe Snap retention requires splitting/capturing the snapshot (cannot combine with --no-split)")
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Minute
	}

	group := strings.TrimSpace(opts.Group)
	if group != "" && strings.ContainsAny(group, " \t\r\n") {
		return nil, fmt.Errorf("invalid --group %q (must not contain whitespace)", opts.Group)
	}
	if group == "" {
		prefix := "tia"
		if immutable {
			prefix = "tia_imm"
		}
		group = fmt.Sprintf("%s_%s_%d", prefix, strings.TrimPrefix(ldevs[0].Hex(), "0x"), time.Now().Unix()%100000)
	}

	// Step 1: Inspect source P-VOL(s) to prefer Thin Image Advanced (DRS-VOL + per-P-VOL ADR DP pool).
	var (
		allDRS       = true
		inferredPool string
		perLDEVPool  = make(map[ldevid.ID]string, len(ldevs))
		usedPoolsSet = make(map[string]struct{})
		srcBlocks    uint64
		note         string
	)
	if client.DryRun {
		for _, id := range ldevs {
			_, _ = client.Raidcom(ctx, "get", "ldev", "-ldev_id", id.Hex(), "-fx")
		}
		if opts.PoolID >= 0 {
			inferredPool = strconv.Itoa(opts.PoolID)
		} else {
			inferredPool = "<PVOL_DP_POOL>"
		}
		for _, id := range ldevs {
			perLDEVPool[id] = inferredPool
		}
		usedPoolsSet[inferredPool] = struct{}{}
	} else {
		qRes := client.GetLDEVsConcurrent(ctx, ldevs, min(8, len(ldevs)))
		for _, r := range qRes {
			if r.Err != nil {
				return nil, fmt.Errorf("inspect source P-VOL %s: %w", r.ID.Hex(), r.Err)
			}
			if !r.Info.DRS {
				allDRS = false
			}
			if srcBlocks == 0 {
				srcBlocks = r.Info.CapacityBlocks
			}
			if opts.PoolID >= 0 {
				p := strconv.Itoa(opts.PoolID)
				perLDEVPool[r.ID] = p
				usedPoolsSet[p] = struct{}{}
				if inferredPool == "" {
					inferredPool = p
				}
			} else if r.Info.PoolID != "" && !strings.EqualFold(r.Info.PoolID, "NONE") && r.Info.PoolID != "-" {
				perLDEVPool[r.ID] = r.Info.PoolID
				usedPoolsSet[r.Info.PoolID] = struct{}{}
				if inferredPool == "" {
					inferredPool = r.Info.PoolID
				}
			}
		}
		if !allDRS {
			if opts.RequireTIA {
				return nil, fmt.Errorf("source P-VOL(s) do not have DRS enabled (required for Thin Image Advanced); create with --drs or omit --require-tia")
			}
			note = "source P-VOL is not a DRS volume; falling back to standard Thin Image"
		}
		for _, id := range ldevs {
			if perLDEVPool[id] == "" {
				if inferredPool != "" {
					perLDEVPool[id] = inferredPool
				} else {
					return nil, fmt.Errorf("could not infer pool from source P-VOL %s; specify --pool <pool_id>", id.Hex())
				}
			}
		}
	}
	usedPools := make([]string, 0, len(usedPoolsSet))
	for p := range usedPoolsSet {
		usedPools = append(usedPools, p)
	}
	slices.Sort(usedPools)
	poolSummary := strings.Join(usedPools, ",")

	engine := "thin_image_advanced"
	if !allDRS {
		engine = "thin_image"
	}

	// Step 2 (optional): Provision a matching S-VOL only if explicitly requested.
	// By default, Thin Image Advanced creates an S-VOL-less snapshot to conserve LDEV IDs.
	svolHex := ""
	svolSpec := strings.TrimSpace(opts.SVOL)
	if opts.CreateSVOL || strings.EqualFold(svolSpec, "auto") {
		targetArg := "auto"
		targetIsAuto := true
		if svolSpec != "" && !strings.EqualFold(svolSpec, "auto") {
			tid, err := ldevid.Parse(svolSpec)
			if err != nil {
				return nil, fmt.Errorf("invalid --svol %q: %w", opts.SVOL, err)
			}
			targetArg = tid.Hex()
			targetIsAuto = false
		}
		capArg := "<SRC_CAPACITY_BLK>"
		if srcBlocks > 0 {
			capArg = strconv.FormatUint(srcBlocks, 10)
		}
		svolPoolArg := "snap"
		if allDRS {
			// Thin Image Advanced DRS S-VOL resides in the same DP pool with -drs enable.
			svolPoolArg = inferredPool
		}
		addTargetArgs := []string{"add", "ldev", "-pool", svolPoolArg, "-ldev_id", targetArg, "-capacity", capArg}
		if allDRS {
			addTargetArgs = append(addTargetArgs, "-drs", "enable")
		}
		addTargetArgs = append(addTargetArgs, "-request_id", "auto")

		addRes, err := client.Raidcom(ctx, addTargetArgs...)
		if err != nil {
			return nil, fmt.Errorf("create snapshot S-VOL: %w", err)
		}
		if client.DryRun {
			_, _ = client.WaitCommandStatus(ctx, "<REQID>", 2*time.Minute)
			if targetIsAuto {
				svolHex = "<AUTO_SVOL_LDEV>"
			} else {
				svolHex = targetArg
			}
		} else {
			reqID, err := ParseReqID(addRes.Stdout)
			if err != nil {
				return nil, fmt.Errorf("parse REQID for snapshot S-VOL: %w", err)
			}
			st, err := client.WaitCommandStatus(ctx, reqID, 2*time.Minute)
			if err != nil {
				return nil, fmt.Errorf("wait for snapshot S-VOL: %w", err)
			}
			if targetIsAuto {
				id, err := parseRaidcomLDEVField(st.ObjectID)
				if err != nil {
					return nil, fmt.Errorf("parse auto-assigned S-VOL ID %q: %w", st.ObjectID, err)
				}
				svolHex = id.Hex()
			} else {
				svolHex = targetArg
			}
		}
		if name := strings.TrimSpace(opts.SVOLName); name != "" {
			if err := runAsyncRaidcom(ctx, client, 2*time.Minute, "name snapshot S-VOL",
				"modify", "ldev", "-ldev_id", svolHex, "-ldev_name", name, "-request_id", "auto",
			); err != nil {
				return nil, err
			}
		}
	} else if svolSpec != "" {
		tid, err := ldevid.Parse(svolSpec)
		if err != nil {
			return nil, fmt.Errorf("invalid --svol %q: %w", opts.SVOL, err)
		}
		svolHex = tid.Hex()
	}

	// Build `-snap_mode` flags (prefer cascade for TIA, plus CTG for multi-LDEV consistency).
	useCTG := opts.CTG || len(ldevs) > 1
	var snapModes []string
	if opts.Cascade {
		snapModes = append(snapModes, "cascade")
	}
	if useCTG {
		snapModes = append(snapModes, "CTG")
	}

	// Step 3: Register snapshot pair(s) via `raidcom add snapshot`.
	pvolHexes := make([]string, 0, len(ldevs))
	for _, id := range ldevs {
		pvolHexes = append(pvolHexes, id.Hex())
		addSnapArgs := []string{"add", "snapshot", "-ldev_id", id.Hex()}
		if svolHex != "" {
			addSnapArgs = append(addSnapArgs, svolHex)
		}
		addSnapArgs = append(addSnapArgs, "-pool", perLDEVPool[id], "-snapshotgroup", group)
		if len(snapModes) > 0 {
			addSnapArgs = append(addSnapArgs, "-snap_mode")
			addSnapArgs = append(addSnapArgs, snapModes...)
		}
		if opts.MirrorID >= 0 && len(ldevs) == 1 {
			addSnapArgs = append(addSnapArgs, "-mirror_id", strconv.Itoa(opts.MirrorID))
		}
		if _, err := client.Raidcom(ctx, addSnapArgs...); err != nil {
			return nil, fmt.Errorf("add snapshot for %s in group %q: %w", id.Hex(), group, err)
		}
	}

	// Step 4: Split / capture point-in-time snapshot (and apply immutable `-retention <hours>` if requested).
	finalStatus := "PAIR"
	var snaps []SnapshotPair
	mirrorStr := ""
	if opts.MirrorID >= 0 {
		mirrorStr = strconv.Itoa(opts.MirrorID)
	}

	if opts.Split {
		modArgs := []string{"modify", "snapshot", "-snapshotgroup", group, "-snapshot_data", "split"}
		if immutable {
			modArgs = append(modArgs, "-retention", strconv.Itoa(retentionHours))
		}
		if _, err := client.Raidcom(ctx, modArgs...); err != nil {
			return nil, fmt.Errorf("split/lock snapshot group %q: %w", group, err)
		}
		finalStatus = "PSUS"

		if opts.Wait {
			if client.DryRun {
				_, _ = client.GetSnapshotsDetail(ctx, nil, group)
			} else {
				got, err := waitForSnapshotGroupStatus(ctx, client, group, "PSUS", opts.Timeout, opts.OnProgress)
				if err != nil {
					return nil, err
				}
				snaps = got
				if len(snaps) > 0 {
					finalStatus = snaps[0].Status
					if mirrorStr == "" {
						mirrorStr = snaps[0].MirrorID
					}
				}
			}
		}
	}

	res := &SnapshotCreateResult{
		Engine:         engine,
		Group:          group,
		PVOLs:          pvolHexes,
		SVOL:           svolHex,
		SVOLless:       svolHex == "",
		PoolID:         poolSummary,
		MirrorID:       mirrorStr,
		SnapMode:       strings.Join(snapModes, " "),
		Immutable:      immutable,
		RetentionHours: retentionHours,
		FinalStatus:    finalStatus,
		Snapshots:      snaps,
		Note:           note,
		DurationMs:     time.Since(start).Milliseconds(),
		DryRun:         client.DryRun,
	}
	if client.DryRun {
		res.Commands = client.PlannedCommands()
	}
	return res, nil
}

// SnapshotListOptions configures listing Thin Image / TIA snapshots.
type SnapshotListOptions struct {
	Group         string
	LDEVs         []ldevid.ID
	ImmutableOnly bool
	StatusFilter  string
	Concurrency   int
}

// ListSnapshots queries snapshots by group, one or more LDEVs (concurrently), or all snapshots on the array.
func ListSnapshots(ctx context.Context, client *Client, opts SnapshotListOptions) ([]SnapshotPair, error) {
	var all []SnapshotPair

	switch {
	case len(opts.LDEVs) > 0:
		ldevs := deduplicateLDEVs(opts.LDEVs)
		if client.DryRun {
			for _, id := range ldevs {
				_, _ = client.GetSnapshotsDetail(ctx, &id, "")
			}
			return nil, nil
		}
		conc := opts.Concurrency
		if conc <= 0 {
			conc = min(8, max(2, runtime.NumCPU()))
		}
		type qOut struct {
			items []SnapshotPair
			err   error
		}
		outs := make([]qOut, len(ldevs))
		workers := min(conc, len(ldevs))
		jobs := make(chan int, len(ldevs))
		for i := range ldevs {
			jobs <- i
		}
		close(jobs)

		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for i := range jobs {
					id := ldevs[i]
					items, err := client.GetSnapshotsDetail(ctx, &id, "")
					outs[i] = qOut{items: items, err: err}
				}
			}()
		}
		wg.Wait()

		for i, o := range outs {
			if o.err != nil {
				return nil, fmt.Errorf("ldev %s: %w", ldevs[i].Hex(), o.err)
			}
			all = append(all, o.items...)
		}

	default:
		items, err := client.GetSnapshotsDetail(ctx, nil, opts.Group)
		if err != nil {
			return nil, err
		}
		all = items
	}

	// Apply filters.
	var statusSet map[string]struct{}
	if f := strings.TrimSpace(opts.StatusFilter); f != "" {
		statusSet = make(map[string]struct{})
		for _, tok := range strings.Split(f, ",") {
			if s := strings.ToUpper(strings.TrimSpace(tok)); s != "" {
				statusSet[s] = struct{}{}
			}
		}
	}

	filtered := make([]SnapshotPair, 0, len(all))
	for _, s := range all {
		if opts.Group != "" && len(opts.LDEVs) > 0 && s.Group != opts.Group {
			continue
		}
		if opts.ImmutableOnly && !s.Immutable {
			continue
		}
		if len(statusSet) > 0 {
			if _, ok := statusSet[strings.ToUpper(s.Status)]; !ok {
				continue
			}
		}
		filtered = append(filtered, s)
	}

	slices.SortFunc(filtered, func(a, b SnapshotPair) int {
		if c := cmp.Compare(a.Group, b.Group); c != 0 {
			return c
		}
		if c := cmp.Compare(a.LDEV, b.LDEV); c != 0 {
			return c
		}
		return cmp.Compare(a.MirrorID, b.MirrorID)
	})
	return filtered, nil
}

// ListSnapshotGroups summarizes all snapshots grouped by SnapShot_name.
func ListSnapshotGroups(ctx context.Context, client *Client, immutableOnly bool) ([]SnapshotGroupSummary, error) {
	snaps, err := ListSnapshots(ctx, client, SnapshotListOptions{ImmutableOnly: immutableOnly})
	if err != nil || client.DryRun {
		return nil, err
	}

	type acc struct {
		summary SnapshotGroupSummary
		pvols   map[string]struct{}
		pools   map[string]struct{}
	}
	byGrp := make(map[string]*acc)
	for _, s := range snaps {
		a, ok := byGrp[s.Group]
		if !ok {
			a = &acc{
				summary: SnapshotGroupSummary{
					Group:    s.Group,
					Statuses: make(map[string]int),
				},
				pvols: make(map[string]struct{}),
				pools: make(map[string]struct{}),
			}
			byGrp[s.Group] = a
		}
		a.summary.SnapshotCount++
		a.pvols[s.LDEV] = struct{}{}
		if s.PoolID != "" && s.PoolID != "-" {
			a.pools[s.PoolID] = struct{}{}
		}
		a.summary.Statuses[s.Status]++
		if s.Immutable {
			a.summary.ImmutableCount++
		}
		if s.RetentionHours > a.summary.MaxRetentionHours {
			a.summary.MaxRetentionHours = s.RetentionHours
		}
		if s.SplitTime != "" && strings.Trim(s.SplitTime, "-") != "" && s.SplitTime > a.summary.LatestSplitTime {
			a.summary.LatestSplitTime = s.SplitTime
		}
	}

	out := make([]SnapshotGroupSummary, 0, len(byGrp))
	for _, a := range byGrp {
		a.summary.PVOLCount = len(a.pvols)
		for p := range a.pools {
			a.summary.Pools = append(a.summary.Pools, p)
		}
		slices.Sort(a.summary.Pools)
		out = append(out, a.summary)
	}
	slices.SortFunc(out, func(a, b SnapshotGroupSummary) int {
		return cmp.Compare(a.Group, b.Group)
	})
	return out, nil
}

// SnapshotTarget identifies either a snapshot group OR a specific P-VOL + MU#.
type SnapshotTarget struct {
	Group    string
	LDEV     string
	MirrorID int // -1 if unset
}

func (t SnapshotTarget) validate(allowLDEVWithGroup bool) (targetArgs []string, parsedLDEV *ldevid.ID, desc string, err error) {
	grp := strings.TrimSpace(t.Group)
	ldevStr := strings.TrimSpace(t.LDEV)
	if grp != "" && strings.ContainsAny(grp, " \t\r\n") {
		return nil, nil, "", fmt.Errorf("invalid --group %q (must not contain whitespace)", t.Group)
	}
	if t.MirrorID < -1 || t.MirrorID > 1023 {
		return nil, nil, "", fmt.Errorf("invalid --mu %d (Thin Image / TIA supports MU# 0..1023)", t.MirrorID)
	}
	if grp == "" && ldevStr == "" {
		return nil, nil, "", fmt.Errorf("specify --group <snapshot_group> or --ldev <pvol> --mu <mirror_id>")
	}
	if ldevStr != "" {
		id, err := ldevid.Parse(ldevStr)
		if err != nil {
			return nil, nil, "", fmt.Errorf("invalid --ldev %q: %w", ldevStr, err)
		}
		if t.MirrorID >= 0 {
			args := []string{"-ldev_id", id.Hex(), "-mirror_id", strconv.Itoa(t.MirrorID)}
			return args, &id, fmt.Sprintf("%s (MU# %d)", id.Hex(), t.MirrorID), nil
		}
		if allowLDEVWithGroup && grp != "" {
			return []string{"-snapshotgroup", grp}, &id, fmt.Sprintf("%s (%s)", id.Hex(), grp), nil
		}
		return nil, nil, "", fmt.Errorf("--mu <mirror_id> is required when targeting a snapshot by --ldev (to avoid affecting the entire snapshot group)")
	}
	return []string{"-snapshotgroup", grp}, nil, grp, nil
}

// SnapshotActionResult summarizes restore, retain, resync, map, unmap, and delete operations.
type SnapshotActionResult struct {
	Action         string         `json:"action"`
	Target         string         `json:"target"`
	SVOL           string         `json:"svol,omitempty"`
	RetentionHours int            `json:"retention_hours,omitempty"`
	FinalStatus    string         `json:"final_status"`
	Snapshots      []SnapshotPair `json:"snapshots,omitempty"`
	DurationMs     int64          `json:"duration_ms"`
	DryRun         bool           `json:"dry_run,omitempty"`
	Commands       []string       `json:"commands,omitempty"`
}

// RestoreSnapshot restores a P-VOL or entire snapshot group from a split (`PSUS`) snapshot.
func RestoreSnapshot(ctx context.Context, client *Client, target SnapshotTarget, force, wait bool, timeout time.Duration, onProgress func(stage, status string, pct int)) (*SnapshotActionResult, error) {
	start := time.Now()
	tArgs, ldevPtr, desc, err := target.validate(false)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}

	// Pre-flight check: verify snapshot exists and is in split (PSUS) state before overwriting P-VOL!
	if !client.DryRun && !force {
		snaps, err := inspectTargetSnapshots(ctx, client, ldevPtr, target.Group, target.MirrorID)
		if err != nil {
			return nil, fmt.Errorf("pre-flight check before restore of %s: %w", desc, err)
		}
		if len(snaps) == 0 {
			return nil, fmt.Errorf("snapshot %s not found on array", desc)
		}
		for _, s := range snaps {
			if !strings.EqualFold(s.Status, "PSUS") {
				return nil, fmt.Errorf("snapshot %s (LDEV %s MU# %s) is in %s state (must be PSUS to restore; pass --force to override)",
					s.Group, s.LDEV, s.MirrorID, s.Status)
			}
		}
	}

	modArgs := append([]string{"modify", "snapshot"}, tArgs...)
	modArgs = append(modArgs, "-snapshot_data", "restore")
	if _, err := client.Raidcom(ctx, modArgs...); err != nil {
		return nil, fmt.Errorf("restore snapshot %s: %w", desc, err)
	}

	finalStatus := "RESTORE_STARTED"
	var finalSnaps []SnapshotPair
	if wait {
		if client.DryRun {
			_, _ = client.GetSnapshotsDetail(ctx, ldevPtr, target.Group)
			finalStatus = "PSUS"
		} else {
			got, err := waitForTargetSnapshots(ctx, client, ldevPtr, target.Group, target.MirrorID, "PSUS", timeout, onProgress)
			if err != nil {
				return nil, err
			}
			finalSnaps = got
			finalStatus = "PSUS"
			if len(got) > 0 {
				finalStatus = got[0].Status
			}
		}
	}

	res := &SnapshotActionResult{
		Action:      "restore",
		Target:      desc,
		FinalStatus: finalStatus,
		Snapshots:   finalSnaps,
		DurationMs:  time.Since(start).Milliseconds(),
		DryRun:      client.DryRun,
	}
	if client.DryRun {
		res.Commands = client.PlannedCommands()
	}
	return res, nil
}

// ExtendSnapshotRetention locks or extends Safe Snap immutable retention hours on an existing split snapshot.
func ExtendSnapshotRetention(ctx context.Context, client *Client, target SnapshotTarget, retentionHours int) (*SnapshotActionResult, error) {
	start := time.Now()
	tArgs, ldevPtr, desc, err := target.validate(false)
	if err != nil {
		return nil, err
	}
	if retentionHours < MinRetentionHours || retentionHours > MaxRetentionHours {
		return nil, fmt.Errorf("retention %dh out of Hitachi Safe Snap range (%d..%d hours)", retentionHours, MinRetentionHours, MaxRetentionHours)
	}

	// Pre-flight check: Hitachi Safe Snap never allows shortening an active retention period.
	if !client.DryRun {
		snaps, err := inspectTargetSnapshots(ctx, client, ldevPtr, target.Group, target.MirrorID)
		if err == nil {
			for _, s := range snaps {
				if s.RetentionHours > retentionHours {
					return nil, fmt.Errorf("cannot shorten Safe Snap immutable retention on %s (LDEV %s MU# %s): current=%dh, requested=%dh",
						s.Group, s.LDEV, s.MirrorID, s.RetentionHours, retentionHours)
				}
			}
		}
	}

	modArgs := append([]string{"modify", "snapshot"}, tArgs...)
	modArgs = append(modArgs, "-snapshot_data", "renew_retention", "-retention", strconv.Itoa(retentionHours))
	if _, err := client.Raidcom(ctx, modArgs...); err != nil {
		return nil, fmt.Errorf("renew retention on %s: %w", desc, err)
	}

	res := &SnapshotActionResult{
		Action:         "retain",
		Target:         desc,
		RetentionHours: retentionHours,
		FinalStatus:    "IMMUTABLE",
		DurationMs:     time.Since(start).Milliseconds(),
		DryRun:         client.DryRun,
	}
	if client.DryRun {
		res.Commands = client.PlannedCommands()
	}
	return res, nil
}

// ResyncSnapshot refreshes a non-immutable snapshot (`-snapshot_data resync`).
func ResyncSnapshot(ctx context.Context, client *Client, target SnapshotTarget) (*SnapshotActionResult, error) {
	start := time.Now()
	tArgs, ldevPtr, desc, err := target.validate(false)
	if err != nil {
		return nil, err
	}

	if !client.DryRun {
		if snaps, err := inspectTargetSnapshots(ctx, client, ldevPtr, target.Group, target.MirrorID); err == nil {
			for _, s := range snaps {
				if s.Immutable {
					return nil, fmt.Errorf("cannot resync immutable snapshot %s (LDEV %s MU# %s): %s",
						s.Group, s.LDEV, s.MirrorID, describeImmutableLock(s))
				}
			}
		}
	}

	modArgs := append([]string{"modify", "snapshot"}, tArgs...)
	modArgs = append(modArgs, "-snapshot_data", "resync")
	if _, err := client.Raidcom(ctx, modArgs...); err != nil {
		return nil, fmt.Errorf("resync snapshot %s: %w", desc, err)
	}

	res := &SnapshotActionResult{
		Action:      "resync",
		Target:      desc,
		FinalStatus: "PAIR",
		DurationMs:  time.Since(start).Milliseconds(),
		DryRun:      client.DryRun,
	}
	if client.DryRun {
		res.Commands = client.PlannedCommands()
	}
	return res, nil
}

// SnapshotMapOptions configures attaching (mapping) or detaching (unmapping)
// a host-accessible S-VOL to/from a Thin Image Advanced S-VOL-less snapshot.
type SnapshotMapOptions struct {
	Target     SnapshotTarget
	SVOL       string // Existing S-VOL LDEV ID or "auto"
	CreateSVOL bool   // Auto-provision a matching S-VOL (DRS-enabled if P-VOL is DRS)
	SVOLName   string // Optional nickname when auto-creating the S-VOL
	Unmap      bool   // True to unmap/detach instead of map/attach
}

// MapSnapshot attaches a host-accessible S-VOL to a Thin Image Advanced S-VOL-less
// snapshot (optionally auto-creating a matching DRS S-VOL), or unmaps it when Unmap=true.
func MapSnapshot(ctx context.Context, client *Client, opts SnapshotMapOptions) (*SnapshotActionResult, error) {
	start := time.Now()
	target := opts.Target
	tArgs, ldevPtr, desc, err := target.validate(true)
	if err != nil {
		return nil, err
	}

	action := "map"
	if opts.Unmap {
		action = "unmap"
	}

	svolSpec := strings.TrimSpace(opts.SVOL)
	svolHex := ""

	if !opts.Unmap {
		// Resolve P-VOL if user targeted a single-LDEV snapshot by --group only.
		pvolHex := ""
		if ldevPtr != nil {
			pvolHex = ldevPtr.Hex()
		} else if !client.DryRun && strings.TrimSpace(target.Group) != "" {
			snaps, err := client.GetSnapshotsDetail(ctx, nil, target.Group)
			if err != nil {
				return nil, fmt.Errorf("inspect snapshot group %q before map: %w", target.Group, err)
			}
			if len(snaps) == 0 {
				return nil, fmt.Errorf("snapshot group %q not found", target.Group)
			}
			if len(snaps) > 1 {
				return nil, fmt.Errorf("snapshot group %q contains %d snapshots; specify --ldev <pvol> (and optionally --mu <mu>) to map a specific snapshot", target.Group, len(snaps))
			}
			pid, err := parseHexLDEVField(snaps[0].LDEV)
			if err != nil {
				return nil, fmt.Errorf("parse P-VOL LDEV %q from snapshot group %q: %w", snaps[0].LDEV, target.Group, err)
			}
			ldevPtr = &pid
			pvolHex = pid.Hex()
		}

		if opts.CreateSVOL || strings.EqualFold(svolSpec, "auto") {
			if ldevPtr == nil && !client.DryRun {
				return nil, fmt.Errorf("--ldev <pvol> is required with --create-svol to size the matching S-VOL")
			}
			targetArg := "auto"
			targetIsAuto := true
			if svolSpec != "" && !strings.EqualFold(svolSpec, "auto") {
				tid, err := ldevid.Parse(svolSpec)
				if err != nil {
					return nil, fmt.Errorf("invalid --svol %q: %w", opts.SVOL, err)
				}
				targetArg = tid.Hex()
				targetIsAuto = false
			}

			var (
				svolPoolArg = "snap"
				isDRS       = true
				capArg      = "<PVOL_CAPACITY_BLK>"
			)
			if client.DryRun {
				if ldevPtr != nil {
					_, _ = client.Raidcom(ctx, "get", "ldev", "-ldev_id", ldevPtr.Hex(), "-fx")
				}
				svolPoolArg = "<PVOL_DP_POOL>"
			} else {
				srcInfo, err := client.GetLDEV(ctx, *ldevPtr)
				if err != nil {
					return nil, fmt.Errorf("inspect P-VOL %s for S-VOL creation: %w", ldevPtr.Hex(), err)
				}
				if srcInfo.CapacityBlocks == 0 {
					return nil, fmt.Errorf("P-VOL %s reported 0 capacity blocks", ldevPtr.Hex())
				}
				capArg = strconv.FormatUint(srcInfo.CapacityBlocks, 10)
				isDRS = srcInfo.DRS
				if isDRS && srcInfo.PoolID != "" && !strings.EqualFold(srcInfo.PoolID, "NONE") && srcInfo.PoolID != "-" {
					svolPoolArg = srcInfo.PoolID
				}
			}

			addTargetArgs := []string{"add", "ldev", "-pool", svolPoolArg, "-ldev_id", targetArg, "-capacity", capArg}
			if isDRS {
				addTargetArgs = append(addTargetArgs, "-drs", "enable")
			}
			addTargetArgs = append(addTargetArgs, "-request_id", "auto")

			addRes, err := client.Raidcom(ctx, addTargetArgs...)
			if err != nil {
				return nil, fmt.Errorf("create S-VOL for snapshot map: %w", err)
			}
			if client.DryRun {
				_, _ = client.WaitCommandStatus(ctx, "<REQID>", 2*time.Minute)
				if targetIsAuto {
					svolHex = "<AUTO_SVOL_LDEV>"
				} else {
					svolHex = targetArg
				}
			} else {
				reqID, err := ParseReqID(addRes.Stdout)
				if err != nil {
					return nil, fmt.Errorf("parse REQID for snapshot map S-VOL: %w", err)
				}
				st, err := client.WaitCommandStatus(ctx, reqID, 2*time.Minute)
				if err != nil {
					return nil, fmt.Errorf("wait for snapshot map S-VOL: %w", err)
				}
				if targetIsAuto {
					id, err := parseRaidcomLDEVField(st.ObjectID)
					if err != nil {
						return nil, fmt.Errorf("parse auto-assigned S-VOL ID %q: %w", st.ObjectID, err)
					}
					svolHex = id.Hex()
				} else {
					svolHex = targetArg
				}
			}
			if name := strings.TrimSpace(opts.SVOLName); name != "" {
				if err := runAsyncRaidcom(ctx, client, 2*time.Minute, "name snapshot S-VOL",
					"modify", "ldev", "-ldev_id", svolHex, "-ldev_name", name, "-request_id", "auto",
				); err != nil {
					return nil, err
				}
			}
		} else {
			if svolSpec == "" {
				return nil, fmt.Errorf("specify --svol <ldev_id> or --create-svol to map a snapshot")
			}
			sid, err := ldevid.Parse(svolSpec)
			if err != nil {
				return nil, fmt.Errorf("invalid --svol %q: %w", opts.SVOL, err)
			}
			svolHex = sid.Hex()
		}

		args := []string{"map", "snapshot"}
		if pvolHex != "" {
			args = append(args, "-ldev_id", pvolHex, svolHex)
			if target.MirrorID >= 0 {
				args = append(args, "-mirror_id", strconv.Itoa(target.MirrorID))
			} else {
				args = append(args, "-snapshotgroup", strings.TrimSpace(target.Group))
			}
		} else {
			args = append(args, "-ldev_id", svolHex, "-snapshotgroup", strings.TrimSpace(target.Group))
		}
		if _, err := client.Raidcom(ctx, args...); err != nil {
			return nil, fmt.Errorf("map snapshot %s: %w", desc, err)
		}
	} else {
		args := []string{"unmap", "snapshot"}
		if svolSpec != "" {
			sid, err := ldevid.Parse(svolSpec)
			if err != nil {
				return nil, fmt.Errorf("invalid --svol %q: %w", opts.SVOL, err)
			}
			svolHex = sid.Hex()
			args = append(args, "-ldev_id", svolHex)
			if strings.TrimSpace(target.Group) != "" {
				args = append(args, "-snapshotgroup", strings.TrimSpace(target.Group))
			} else if target.MirrorID >= 0 {
				args = append(args, "-mirror_id", strconv.Itoa(target.MirrorID))
			}
		} else {
			args = append(args, tArgs...)
		}
		if _, err := client.Raidcom(ctx, args...); err != nil {
			return nil, fmt.Errorf("unmap snapshot %s: %w", desc, err)
		}
	}

	res := &SnapshotActionResult{
		Action:      action,
		Target:      desc,
		SVOL:        svolHex,
		FinalStatus: "OK",
		DurationMs:  time.Since(start).Milliseconds(),
		DryRun:      client.DryRun,
	}
	if client.DryRun {
		res.Commands = client.PlannedCommands()
	}
	return res, nil
}

// DeleteSnapshot deletes a snapshot or snapshot group, failing fast if Safe Snap
// immutability retention is still active.
func DeleteSnapshot(ctx context.Context, client *Client, target SnapshotTarget, force bool) (*SnapshotActionResult, error) {
	start := time.Now()
	tArgs, ldevPtr, desc, err := target.validate(false)
	if err != nil {
		return nil, err
	}

	if !client.DryRun && !force {
		snaps, err := inspectTargetSnapshots(ctx, client, ldevPtr, target.Group, target.MirrorID)
		if err != nil {
			return nil, fmt.Errorf("pre-delete inspection of snapshot %s (pass --force to skip): %w", desc, err)
		}
		for _, s := range snaps {
			if s.Immutable {
				return nil, fmt.Errorf("cannot delete immutable snapshot %s (LDEV %s MU# %s): %s",
					s.Group, s.LDEV, s.MirrorID, describeImmutableLock(s))
			}
		}
	}

	delArgs := append([]string{"delete", "snapshot"}, tArgs...)
	if _, err := client.Raidcom(ctx, delArgs...); err != nil {
		return nil, fmt.Errorf("delete snapshot %s: %w", desc, err)
	}

	res := &SnapshotActionResult{
		Action:      "delete",
		Target:      desc,
		FinalStatus: "SMPL",
		DurationMs:  time.Since(start).Milliseconds(),
		DryRun:      client.DryRun,
	}
	if client.DryRun {
		res.Commands = client.PlannedCommands()
	}
	return res, nil
}

func inspectTargetSnapshots(ctx context.Context, client *Client, ldevPtr *ldevid.ID, group string, mirrorID int) ([]SnapshotPair, error) {
	grp := strings.TrimSpace(group)
	snaps, err := client.GetSnapshotsDetail(ctx, ldevPtr, grp)
	if err != nil {
		return nil, err
	}
	if grp == "" && mirrorID < 0 {
		return snaps, nil
	}
	muStr := strconv.Itoa(mirrorID)
	var out []SnapshotPair
	for _, s := range snaps {
		if grp != "" && s.Group != grp {
			continue
		}
		if mirrorID >= 0 && s.MirrorID != muStr {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func waitForSnapshotGroupStatus(ctx context.Context, client *Client, group, wantStatus string, timeout time.Duration, onProgress func(stage, status string, pct int)) ([]SnapshotPair, error) {
	return waitForTargetSnapshots(ctx, client, nil, group, -1, wantStatus, timeout, onProgress)
}

func waitForTargetSnapshots(ctx context.Context, client *Client, ldevPtr *ldevid.ID, group string, mirrorID int, wantStatus string, timeout time.Duration, onProgress func(stage, status string, pct int)) ([]SnapshotPair, error) {
	deadline := time.Now().Add(timeout)
	interval := client.PollInterval

	for {
		snaps, err := inspectTargetSnapshots(ctx, client, ldevPtr, group, mirrorID)
		if err == nil && len(snaps) > 0 {
			allReady := true
			minPct := 100
			curStatus := snaps[0].Status
			for _, s := range snaps {
				st := strings.ToUpper(s.Status)
				if st == "PSUE" {
					return snaps, fmt.Errorf("snapshot %s (LDEV %s MU# %s) entered error state PSUE", s.Group, s.LDEV, s.MirrorID)
				}
				if s.CopyPct < minPct {
					minPct = s.CopyPct
				}
				if st != strings.ToUpper(wantStatus) {
					allReady = false
					curStatus = st
				}
			}
			if onProgress != nil {
				onProgress("snapshot", curStatus, minPct)
			}
			if allReady {
				return snaps, nil
			}
		}

		if time.Now().After(deadline) {
			desc := group
			if desc == "" && ldevPtr != nil {
				if mirrorID >= 0 {
					desc = fmt.Sprintf("%s (MU# %d)", ldevPtr.Hex(), mirrorID)
				} else {
					desc = ldevPtr.Hex()
				}
			}
			return nil, fmt.Errorf("timed out waiting for snapshot %s to reach %s after %s", desc, wantStatus, timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
			if interval < 3*time.Second {
				interval = min(interval+500*time.Millisecond, 3*time.Second)
			}
		}
	}
}

func deduplicateLDEVs(ids []ldevid.ID) []ldevid.ID {
	seen := make(map[ldevid.ID]struct{}, len(ids))
	out := make([]ldevid.ID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func describeImmutableLock(s SnapshotPair) string {
	if s.RetentionHours > 0 {
		return fmt.Sprintf("Safe Snap retention active (%dh remaining)", s.RetentionHours)
	}
	if s.RetentionRaw != "" {
		return fmt.Sprintf("Safe Snap retention active (%s)", s.RetentionRaw)
	}
	return "Safe Snap retention active (MODE=S)"
}
