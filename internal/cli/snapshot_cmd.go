package cli

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/n8patty/vspctl/internal/cci"
	"github.com/n8patty/vspctl/internal/ldevid"
	"github.com/n8patty/vspctl/internal/output"
)

func (a *App) runSnapshot(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printSnapshotHelp()
		return nil
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "create", "take", "add":
		return a.runSnapshotCreate(ctx, g, rest)
	case "list", "ls", "get", "show":
		return a.runSnapshotList(ctx, g, rest)
	case "groups", "group-list", "sg":
		return a.runSnapshotGroups(ctx, g, rest)
	case "restore":
		return a.runSnapshotRestore(ctx, g, rest)
	case "retain", "lock", "extend-retention", "renew":
		return a.runSnapshotRetain(ctx, g, rest)
	case "resync":
		return a.runSnapshotResync(ctx, g, rest)
	case "map":
		return a.runSnapshotMap(ctx, g, false, rest)
	case "unmap":
		return a.runSnapshotMap(ctx, g, true, rest)
	case "delete", "rm":
		return a.runSnapshotDelete(ctx, g, rest)
	default:
		return fmt.Errorf("unknown snapshot subcommand %q (valid: create, list, groups, restore, retain, resync, map, unmap, delete)", sub)
	}
}

func (a *App) printSnapshotHelp() {
	fmt.Fprint(a.Stdout, `USAGE
  vspctl snapshot <subcommand> [flags]  [aliases: snap, snapshots]

DESCRIPTION
  Manages Hitachi VSP snapshots, preferring Thin Image Advanced (TIA) with
  DRS-VOL detection, ADR DP pool auto-inference, S-VOL-less snapshots, cascade
  + CTG modes, and Safe Snap immutable retention locks (-retention <hours>).

SUBCOMMANDS
  create    Take a snapshot or immutable Safe Snap (prefers Thin Image Advanced) [aliases: take, add]
  list      View/list snapshots with TIA & Safe Snap retention details [aliases: ls, get, show]
  groups    Summarize all snapshot groups (counts, immutability, max retention) [aliases: sg, group-list]
  restore   Restore P-VOL(s) from a split (PSUS) snapshot or snapshot group
  retain    Lock or extend Safe Snap immutable retention period [aliases: lock, renew]
  resync    Resynchronize a non-immutable snapshot back to PAIR
  map       Attach an S-VOL (or auto-create DRS S-VOL) to a TIA S-VOL-less snapshot
  unmap     Detach an S-VOL from a snapshot
  delete    Delete a snapshot or snapshot group (fails fast if immutable) [alias: rm]

Run "vspctl snapshot <subcommand> --help" for command flags and examples.
`)
}

func (a *App) runSnapshotCreate(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("snapshot create", `USAGE
  vspctl snapshot create -I <instance> --ldev <id_or_range> [flags]

DESCRIPTION
  Takes a point-in-time snapshot of one or more P-VOL LDEVs, preferring
  Hitachi Thin Image Advanced (TIA):
  - Inspects source P-VOL(s) for DRS (Data Reduction Shared Volume) and
    automatically infers the ADR DP pool when --pool is omitted.
  - Creates S-VOL-less snapshots by default to conserve LDEV IDs (or attach
    an S-VOL with --svol / --create-svol).
  - Enables -snap_mode cascade by default and automatically adds CTG when
    snapshotting multiple LDEVs for crash consistency.
  - With --immutable or --retention <dur>, locks the split snapshot using
    Hitachi Safe Snap (-retention <hours>, 1h..512d) so it cannot be deleted,
    overwritten, or shortened until expiration.

EXAMPLES
  # Take a 7-day immutable Thin Image Advanced (S-VOL-less) snapshot of 0x1000
  vspctl snapshot create -I 100 --ldev 0x1000 --group prod_imm_daily --immutable --retention 7d

  # Crash-consistent multi-LDEV immutable snapshot (auto-enables cascade + CTG)
  vspctl snapshot create -I 100 --ldev 0x1000-0x1003 --group ora_consistent \
    --retention 30d --require-tia

  # Snapshot with an auto-created matching DRS S-VOL ready for host mapping
  vspctl snapshot create -I 100 --ldev 0x1000 --group dev_refresh \
    --create-svol --svol-name dev_snap_01`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag    intFlag
		runUser     string
		ldevSpec    string
		poolID      int
		group       string
		mirrorID    int
		svol        string
		createSVOL  bool
		svolName    string
		cascade     bool
		ctg         bool
		immutable   bool
		retention   string
		requireTIA  bool
		noSplit     bool
		wait        bool
		waitTimeout time.Duration
	)

	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as (e.g. dsan001)")
	fs.StringVar(&ldevSpec, "ldev", "", "Source P-VOL LDEV ID, comma-list, or range (e.g. 0x1000 or 0x1000-0x1003; required)")
	fs.IntVar(&poolID, "pool", -1, "Target pool ID (-1 = auto-infer P-VOL DP pool for Thin Image Advanced)")
	fs.StringVar(&group, "group", "", "Snapshot group name (auto-generated if omitted)")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.IntVar(&mirrorID, "mu", -1, "Optional explicit MU# 0..1023 (-1 = array auto)")
	fs.StringVar(&svol, "svol", "", "Optional existing S-VOL LDEV ID or 'auto' (omit for TIA S-VOL-less snapshot)")
	fs.BoolVar(&createSVOL, "create-svol", false, "Auto-create a matching S-VOL (with -drs enable for TIA DRS P-VOL)")
	fs.StringVar(&svolName, "svol-name", "", "Optional LDEV nickname when --create-svol is set")
	fs.BoolVar(&cascade, "cascade", true, "Enable -snap_mode cascade (recommended for Thin Image Advanced)")
	fs.BoolVar(&ctg, "ctg", false, "Enable consistency group (CTG; auto-enabled when >1 LDEV)")
	fs.BoolVar(&immutable, "immutable", false, "Lock snapshot with Safe Snap retention (defaults to 24h if --retention omitted)")
	fs.StringVar(&retention, "retention", "", "Safe Snap immutable retention duration (e.g. 24h, 7d, 30d, 2w, or hours 1..12288)")
	fs.BoolVar(&requireTIA, "require-tia", false, "Fail if any source P-VOL does not have DRS enabled for Thin Image Advanced")
	fs.BoolVar(&noSplit, "no-split", false, "Create snapshot pair without immediately splitting/capturing")
	fs.BoolVar(&wait, "wait", true, "Wait for snapshot group to reach PSUS")
	fs.DurationVar(&waitTimeout, "wait-timeout", 10*time.Minute, "Max wait duration for split completion")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(ldevSpec) == "" {
		return fmt.Errorf("--ldev is required (e.g., --ldev 0x1000 or --ldev 0x1000-0x1003)")
	}
	ids, err := ldevid.ParseList(ldevSpec)
	if err != nil {
		return fmt.Errorf("invalid --ldev %q: %w", ldevSpec, err)
	}
	retHours, err := cci.ParseRetentionHours(retention)
	if err != nil {
		return err
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	var progressFn func(stage, status string, pct int)
	if !g.JSON && !g.DryRun {
		progressFn = func(stage, status string, pct int) {
			fmt.Fprintf(a.Stderr, "  [%s] status=%s progress=%d%%\n", stage, status, pct)
		}
	}

	res, err := cci.CreateSnapshot(ctx, client, cci.SnapshotCreateOptions{
		LDEVs:          ids,
		PoolID:         poolID,
		Group:          group,
		MirrorID:       mirrorID,
		SVOL:           svol,
		CreateSVOL:     createSVOL,
		SVOLName:       svolName,
		Cascade:        cascade,
		CTG:            ctg,
		Immutable:      immutable,
		RetentionHours: retHours,
		RequireTIA:     requireTIA,
		Split:          !noSplit,
		Wait:           wait,
		Timeout:        waitTimeout,
		OnProgress:     progressFn,
	})
	if err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(res)
	}

	svolDisplay := res.SVOL
	if res.SVOLless {
		svolDisplay = "<S-VOL-less>"
	}
	immDisplay := "no"
	if res.Immutable {
		immDisplay = p.Badge("IMMUTABLE") + " (Safe Snap)"
	}
	retDisplay := "-"
	if res.RetentionHours > 0 {
		retDisplay = formatRetentionHours(res.RetentionHours, "")
	}
	modeDisplay := res.SnapMode
	if modeDisplay == "" {
		modeDisplay = "-"
	}
	muDisplay := res.MirrorID
	if muDisplay == "" {
		muDisplay = "auto"
	}

	rows := [][]string{
		{"ENGINE", res.Engine},
		{"GROUP", res.Group},
		{"P-VOL(S)", strings.Join(res.PVOLs, ", ")},
		{"S-VOL", svolDisplay},
		{"POOL", res.PoolID},
		{"MU#", muDisplay},
		{"SNAP_MODE", modeDisplay},
		{"IMMUTABLE", immDisplay},
		{"RETENTION", retDisplay},
		{"STATUS", p.Badge(res.FinalStatus)},
		{"DURATION", fmt.Sprintf("%dms", res.DurationMs)},
	}
	if res.Note != "" {
		rows = append(rows, []string{"NOTE", res.Note})
	}
	if err := p.WriteTable([]string{"FIELD", "VALUE"}, rows); err != nil {
		return err
	}

	if res.DryRun && len(res.Commands) > 0 {
		fmt.Fprintln(a.Stdout, "\n# Planned CCI commands:")
		for _, c := range res.Commands {
			fmt.Fprintf(a.Stdout, "  %s\n", c)
		}
	}
	return nil
}

func (a *App) runSnapshotList(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("snapshot list", `USAGE
  vspctl snapshot list -I <instance> [flags]

DESCRIPTION
  Views Thin Image Advanced / Thin Image snapshots using "raidcom get snapshot
  -key detail -fx" (falling back to "-fx" on older CCI), showing S-VOL-less
  indicators, Safe Snap immutability, remaining retention hours, and split times.

EXAMPLES
  # List all snapshots on instance 100
  vspctl snapshot list -I 100

  # List only immutable Safe Snap snapshots
  vspctl snapshot list -I 100 --immutable-only

  # List snapshots for a specific group or LDEV range concurrently
  vspctl snapshot list -I 100 --group prod_imm_daily
  vspctl snapshot list -I 100 --ldev 0x1000-0x1007 --concurrency 8`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag      intFlag
		runUser       string
		group         string
		ldevSpec      string
		immutableOnly bool
		statusFilter  string
		concurrency   int
	)

	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&group, "group", "", "Filter by snapshot group name")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.StringVar(&ldevSpec, "ldev", "", "Optional P-VOL LDEV ID, comma-list, or range to query concurrently")
	fs.BoolVar(&immutableOnly, "immutable-only", false, "Show only Safe Snap immutable snapshots")
	fs.BoolVar(&immutableOnly, "immutable", false, "Alias for --immutable-only")
	fs.StringVar(&statusFilter, "status", "", "Filter by status (comma-separated, e.g. PSUS,PAIR)")
	fs.IntVar(&concurrency, "concurrency", 8, "Parallel workers when querying multiple LDEVs")

	if err := fs.Parse(args); err != nil {
		return err
	}

	var ldevs []ldevid.ID
	if strings.TrimSpace(ldevSpec) != "" {
		var err error
		ldevs, err = ldevid.ParseList(ldevSpec)
		if err != nil {
			return fmt.Errorf("invalid --ldev %q: %w", ldevSpec, err)
		}
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	snaps, err := cci.ListSnapshots(ctx, client, cci.SnapshotListOptions{
		Group:         group,
		LDEVs:         ldevs,
		ImmutableOnly: immutableOnly,
		StatusFilter:  statusFilter,
		Concurrency:   concurrency,
	})
	if err != nil {
		return err
	}

	p := a.printer(g)
	if g.DryRun {
		cmds := client.PlannedCommands()
		if p.Format == output.FormatJSON {
			return p.WriteJSON(map[string]any{"dry_run": true, "commands": cmds})
		}
		fmt.Fprintln(a.Stdout, "# Planned CCI commands:")
		for _, c := range cmds {
			fmt.Fprintf(a.Stdout, "  %s\n", c)
		}
		return nil
	}

	if p.Format == output.FormatJSON {
		return p.WriteJSON(snaps)
	}
	if len(snaps) == 0 {
		fmt.Fprintln(a.Stdout, "No snapshots found.")
		return nil
	}

	rows := make([][]string, 0, len(snaps))
	for _, s := range snaps {
		svol := s.PairedLDEV
		if s.SVOLless {
			svol = "<S-VOL-less>"
		}
		imm := "-"
		if s.Immutable {
			imm = p.Badge("IMMUTABLE")
		}
		ret := formatRetentionHours(s.RetentionHours, s.RetentionRaw)
		mode := s.Mode
		if mode == "" {
			mode = "-"
		}
		splitTime := s.SplitTime
		if splitTime == "" {
			splitTime = "-"
		}
		rows = append(rows, []string{
			s.Group,
			s.LDEV,
			s.MirrorID,
			svol,
			s.PoolID,
			p.Badge(s.Status),
			fmt.Sprintf("%d%%", s.CopyPct),
			mode,
			imm,
			ret,
			splitTime,
		})
	}
	return p.WriteTable(
		[]string{"GROUP", "P-VOL", "MU#", "S-VOL", "POOL", "STATUS", "COPY%", "MODE", "IMMUTABLE", "RETENTION", "SPLIT_TIME"},
		rows,
	)
}

func (a *App) runSnapshotGroups(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("snapshot groups", `USAGE
  vspctl snapshot groups -I <instance> [flags]

DESCRIPTION
  Summarizes all snapshot groups on the array, aggregating snapshot counts,
  unique P-VOL counts, Safe Snap immutability counts, maximum retention hours,
  pools, status breakdown, and latest split timestamp.

EXAMPLES
  vspctl snapshot groups -I 100
  vspctl snapshot groups -I 100 --immutable-only --json`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag      intFlag
		runUser       string
		immutableOnly bool
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.BoolVar(&immutableOnly, "immutable-only", false, "Include only immutable Safe Snap snapshots in group summaries")
	fs.BoolVar(&immutableOnly, "immutable", false, "Alias for --immutable-only")

	if err := fs.Parse(args); err != nil {
		return err
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	groups, err := cci.ListSnapshotGroups(ctx, client, immutableOnly)
	if err != nil {
		return err
	}

	p := a.printer(g)
	if g.DryRun {
		cmds := client.PlannedCommands()
		if p.Format == output.FormatJSON {
			return p.WriteJSON(map[string]any{"dry_run": true, "commands": cmds})
		}
		fmt.Fprintln(a.Stdout, "# Planned CCI commands:")
		for _, c := range cmds {
			fmt.Fprintf(a.Stdout, "  %s\n", c)
		}
		return nil
	}

	if p.Format == output.FormatJSON {
		return p.WriteJSON(groups)
	}
	if len(groups) == 0 {
		fmt.Fprintln(a.Stdout, "No snapshot groups found.")
		return nil
	}

	rows := make([][]string, 0, len(groups))
	for _, grp := range groups {
		imm := fmt.Sprintf("%d/%d", grp.ImmutableCount, grp.SnapshotCount)
		if grp.ImmutableCount > 0 {
			imm = p.Badge("IMMUTABLE") + " (" + imm + ")"
		}
		maxRet := formatRetentionHours(grp.MaxRetentionHours, "")
		pools := strings.Join(grp.Pools, ",")
		if pools == "" {
			pools = "-"
		}
		latest := grp.LatestSplitTime
		if latest == "" {
			latest = "-"
		}
		rows = append(rows, []string{
			grp.Group,
			strconv.Itoa(grp.SnapshotCount),
			strconv.Itoa(grp.PVOLCount),
			imm,
			maxRet,
			pools,
			formatStatusCounts(grp.Statuses),
			latest,
		})
	}
	return p.WriteTable(
		[]string{"GROUP", "SNAPSHOTS", "PVOLS", "IMMUTABLE", "MAX_RETENTION", "POOLS", "STATUSES", "LATEST_SPLIT"},
		rows,
	)
}

func (a *App) runSnapshotRestore(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("snapshot restore", `USAGE
  vspctl snapshot restore -I <instance> (--group <name> | --ldev <pvol> --mu <mu#>) [flags]

DESCRIPTION
  Restores a P-VOL or an entire snapshot group back to a split (PSUS) snapshot
  point-in-time image. Performs a pre-flight check verifying the snapshot exists
  and is in PSUS state before overwriting P-VOL data.

EXAMPLES
  # Restore entire snapshot group and wait until restore finishes
  vspctl snapshot restore -I 100 --group prod_imm_daily --wait

  # Restore a single P-VOL from MU# 0
  vspctl snapshot restore -I 100 --ldev 0x1000 --mu 0`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag    intFlag
		runUser     string
		group       string
		ldev        string
		mirrorID    int
		force       bool
		wait        bool
		waitTimeout time.Duration
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&group, "group", "", "Snapshot group name to restore")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.StringVar(&ldev, "ldev", "", "Source P-VOL LDEV ID (requires --mu)")
	fs.IntVar(&mirrorID, "mu", -1, "Snapshot MU# (required with --ldev)")
	fs.BoolVar(&force, "force", false, "Skip pre-flight PSUS verification before restore")
	fs.BoolVar(&wait, "wait", true, "Poll until snapshot returns to PSUS after restore")
	fs.DurationVar(&waitTimeout, "wait-timeout", 30*time.Minute, "Max wait duration for restore completion")

	if err := fs.Parse(args); err != nil {
		return err
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	var progressFn func(stage, status string, pct int)
	if !g.JSON && !g.DryRun {
		progressFn = func(stage, status string, pct int) {
			fmt.Fprintf(a.Stderr, "  [restore] status=%s progress=%d%%\n", status, pct)
		}
	}

	res, err := cci.RestoreSnapshot(ctx, client, cci.SnapshotTarget{
		Group:    group,
		LDEV:     ldev,
		MirrorID: mirrorID,
	}, force, wait, waitTimeout, progressFn)
	if err != nil {
		return err
	}

	return a.renderSnapshotActionResult(g, res)
}

func (a *App) runSnapshotRetain(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("snapshot retain", `USAGE
  vspctl snapshot retain -I <instance> (--group <name> | --ldev <pvol> --mu <mu#>) --retention <dur>

DESCRIPTION
  Sets or extends the Hitachi Safe Snap immutable retention period on an
  existing split snapshot (-snapshot_data renew_retention -retention <hours>).
  Hitachi Safe Snap enforces immutability: active retention can only be
  extended, never shortened or removed.

EXAMPLES
  # Extend immutable retention on prod_imm_daily to 30 days (720h)
  vspctl snapshot retain -I 100 --group prod_imm_daily --retention 30d

  # Lock a specific LDEV snapshot for 14 days
  vspctl snapshot retain -I 100 --ldev 0x1000 --mu 0 --retention 14d`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag  intFlag
		runUser   string
		group     string
		ldev      string
		mirrorID  int
		retention string
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&group, "group", "", "Snapshot group name")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.StringVar(&ldev, "ldev", "", "Source P-VOL LDEV ID (requires --mu)")
	fs.IntVar(&mirrorID, "mu", -1, "Snapshot MU# (required with --ldev)")
	fs.StringVar(&retention, "retention", "", "Target retention duration (e.g. 24h, 7d, 30d, 2w, or hours 1..12288; required)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(retention) == "" {
		return fmt.Errorf("--retention is required (e.g., --retention 7d or --retention 168h)")
	}
	retHours, err := cci.ParseRetentionHours(retention)
	if err != nil {
		return err
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	res, err := cci.ExtendSnapshotRetention(ctx, client, cci.SnapshotTarget{
		Group:    group,
		LDEV:     ldev,
		MirrorID: mirrorID,
	}, retHours)
	if err != nil {
		return err
	}

	return a.renderSnapshotActionResult(g, res)
}

func (a *App) runSnapshotResync(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("snapshot resync", `USAGE
  vspctl snapshot resync -I <instance> (--group <name> | --ldev <pvol> --mu <mu#>)

DESCRIPTION
  Resynchronizes a non-immutable snapshot pair or group back to PAIR.
  Fails fast if active Safe Snap immutable retention is present.`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
		group    string
		ldev     string
		mirrorID int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&group, "group", "", "Snapshot group name")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.StringVar(&ldev, "ldev", "", "Source P-VOL LDEV ID (requires --mu)")
	fs.IntVar(&mirrorID, "mu", -1, "Snapshot MU# (required with --ldev)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	res, err := cci.ResyncSnapshot(ctx, client, cci.SnapshotTarget{
		Group:    group,
		LDEV:     ldev,
		MirrorID: mirrorID,
	})
	if err != nil {
		return err
	}

	return a.renderSnapshotActionResult(g, res)
}

func (a *App) runSnapshotMap(ctx context.Context, g GlobalFlags, unmap bool, args []string) error {
	name := "snapshot map"
	header := `USAGE
  vspctl snapshot map -I <instance> (--group <name> | --ldev <pvol> --mu <mu#>) (--svol <id> | --create-svol)

DESCRIPTION
  Attaches a host-accessible S-VOL to a Thin Image Advanced S-VOL-less snapshot
  via "raidcom map snapshot". Optionally auto-provisions an exact-size matching
  DRS S-VOL with --create-svol.

EXAMPLES
  # Map existing S-VOL 0x2000 to TIA snapshot (0x1000, MU# 0)
  vspctl snapshot map -I 100 --ldev 0x1000 --mu 0 --svol 0x2000

  # Auto-create matching DRS S-VOL and attach to TIA snapshot for host recovery
  vspctl snapshot map -I 100 --ldev 0x1000 --mu 0 --create-svol --svol-name recovery_mount_01`
	if unmap {
		name = "snapshot unmap"
		header = `USAGE
  vspctl snapshot unmap -I <instance> (--group <name> | --ldev <pvol> --mu <mu#>) [--svol <id>]

DESCRIPTION
  Detaches an S-VOL from a Thin Image Advanced snapshot via "raidcom unmap snapshot"
  while keeping the underlying snapshot data intact.`
	}

	fs := a.newFlagSet(name, header)
	bindGlobalFlags(fs, &g)

	var (
		instFlag   intFlag
		runUser    string
		group      string
		ldev       string
		mirrorID   int
		svol       string
		createSVOL bool
		svolName   string
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&group, "group", "", "Snapshot group name")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.StringVar(&ldev, "ldev", "", "Source P-VOL LDEV ID")
	fs.IntVar(&mirrorID, "mu", -1, "Snapshot MU#")
	fs.StringVar(&svol, "svol", "", "S-VOL LDEV ID (or 'auto' with map)")
	if !unmap {
		fs.BoolVar(&createSVOL, "create-svol", false, "Auto-create a matching DRS S-VOL before mapping")
		fs.StringVar(&svolName, "svol-name", "", "Optional LDEV nickname when --create-svol is set")
	}

	if err := fs.Parse(args); err != nil {
		return err
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	res, err := cci.MapSnapshot(ctx, client, cci.SnapshotMapOptions{
		Target: cci.SnapshotTarget{
			Group:    group,
			LDEV:     ldev,
			MirrorID: mirrorID,
		},
		SVOL:       svol,
		CreateSVOL: createSVOL,
		SVOLName:   svolName,
		Unmap:      unmap,
	})
	if err != nil {
		return err
	}

	return a.renderSnapshotActionResult(g, res)
}

func (a *App) runSnapshotDelete(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("snapshot delete", `USAGE
  vspctl snapshot delete -I <instance> (--group <name> | --ldev <pvol> --mu <mu#>) [flags]

DESCRIPTION
  Deletes a snapshot or snapshot group via "raidcom delete snapshot".
  Performs a pre-flight immutability check and fails fast with the remaining
  Safe Snap retention hours if the snapshot is still locked.`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
		group    string
		ldev     string
		mirrorID int
		force    bool
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&group, "group", "", "Snapshot group name")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.StringVar(&ldev, "ldev", "", "Source P-VOL LDEV ID (requires --mu)")
	fs.IntVar(&mirrorID, "mu", -1, "Snapshot MU# (required with --ldev)")
	fs.BoolVar(&force, "force", false, "Skip pre-flight Safe Snap immutability inspection")

	if err := fs.Parse(args); err != nil {
		return err
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	res, err := cci.DeleteSnapshot(ctx, client, cci.SnapshotTarget{
		Group:    group,
		LDEV:     ldev,
		MirrorID: mirrorID,
	}, force)
	if err != nil {
		return err
	}

	return a.renderSnapshotActionResult(g, res)
}

func (a *App) renderSnapshotActionResult(g GlobalFlags, res *cci.SnapshotActionResult) error {
	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(res)
	}

	rows := [][]string{
		{"ACTION", res.Action},
		{"TARGET", res.Target},
	}
	if res.SVOL != "" {
		rows = append(rows, []string{"S-VOL", res.SVOL})
	}
	if res.RetentionHours > 0 {
		rows = append(rows, []string{"RETENTION", formatRetentionHours(res.RetentionHours, "")})
	}
	rows = append(rows,
		[]string{"STATUS", p.Badge(res.FinalStatus)},
		[]string{"DURATION", fmt.Sprintf("%dms", res.DurationMs)},
	)
	if err := p.WriteTable([]string{"FIELD", "VALUE"}, rows); err != nil {
		return err
	}
	if res.DryRun && len(res.Commands) > 0 {
		fmt.Fprintln(a.Stdout, "\n# Planned CCI commands:")
		for _, c := range res.Commands {
			fmt.Fprintf(a.Stdout, "  %s\n", c)
		}
	}
	return nil
}

func formatRetentionHours(hours int, raw string) string {
	if hours <= 0 {
		if strings.TrimSpace(raw) != "" {
			return raw
		}
		return "-"
	}
	if hours >= 24 && hours%24 == 0 {
		return fmt.Sprintf("%dh (%dd)", hours, hours/24)
	}
	return fmt.Sprintf("%dh", hours)
}

func formatStatusCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, counts[k]))
	}
	return strings.Join(parts, ", ")
}
