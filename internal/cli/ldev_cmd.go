package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/n8patty/vspctl/internal/cci"
	"github.com/n8patty/vspctl/internal/horcm"
	"github.com/n8patty/vspctl/internal/ldevid"
	"github.com/n8patty/vspctl/internal/output"
)

func (a *App) runLDEV(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printLDEVHelp()
		return nil
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "create", "add":
		return a.runLDEVCreate(ctx, g, rest)
	case "clone":
		return a.runLDEVClone(ctx, g, rest)
	case "get", "show", "inspect":
		return a.runLDEVGet(ctx, g, rest)
	case "modify", "update":
		return a.runLDEVModify(ctx, g, rest)
	case "delete", "rm":
		return a.runLDEVDelete(ctx, g, rest)
	case "map":
		return a.runLDEVMap(ctx, g, true, rest)
	case "unmap":
		return a.runLDEVMap(ctx, g, false, rest)
	default:
		return fmt.Errorf("unknown ldev subcommand %q (valid: create, clone, get, modify, delete, map, unmap)", sub)
	}
}

func (a *App) printLDEVHelp() {
	fmt.Fprint(a.Stdout, `USAGE
  vspctl ldev <subcommand> [flags]

SUBCOMMANDS
  create    Create, name, and enable dedupe/compression in one command [alias: add]
  clone     Clone and split an LDEV (Thin Image or ShadowImage)
  get       Inspect one or more LDEVs concurrently [aliases: show, inspect]
  modify    Rename, update capacity saving, or expand an LDEV [alias: update]
  delete    Safely delete an LDEV [alias: rm]
  map       Map an LDEV to one or more ports / host groups
  unmap     Unmap an LDEV from one or more ports / host groups

Run "vspctl ldev <subcommand> --help" for command flags and examples.
`)
}

func (a *App) runLDEVCreate(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("ldev create", `USAGE
  vspctl ldev create -I <instance> --pool <pool_id> --size <cap> [flags]

DESCRIPTION
  Creates one or more DP-VOL LDEVs, assigns a nickname (--name), enables
  deduplication and/or compression if requested, optionally sets DRS, resource
  group, and LUN mappings, waits for asynchronous REQID completion, and verifies
  the final state on the Hitachi VSP array.

EXAMPLES
  # Create 500G LDEV 0x1000 named prod_ora_01 with dedupe + compression (inline)
  vspctl ldev create -I 100 --pool 0 --ldev 0x1000 --size 500G \
    --name prod_ora_01 --dedupe --compression --saving-mode inline

  # Auto-assign 4 consecutive LDEVs with compression only and dual-fabric LUN mapping
  vspctl ldev create -I 100 --pool 0 --ldev auto --count 4 --size 1T \
    --name app_vol --compression --port CL1-A,CL2-A --hg prod_cluster`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag        intFlag
		runUser         string
		ldevSpec        string
		poolID          int
		capacity        string
		name            string
		dedupe          bool
		compression     bool
		explicitSaving  string
		savingMode      string
		applySavingPost bool
		drs             bool
		fullAlloc       bool
		emulation       string
		resourceGroup   string
		ports           stringSliceFlag
		hostGroup       string
		lunID           int
		count           int
		concurrency     int
		verify          bool
		asyncTimeout    time.Duration
	)

	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as (e.g. dsan001)")
	fs.StringVar(&ldevSpec, "ldev", "auto", "LDEV ID (0x1000, 10:00, 4096, range 0x1000-0x1003, or auto)")
	fs.IntVar(&poolID, "pool", -1, "Target DP pool ID (required)")
	fs.StringVar(&capacity, "size", "", "Volume capacity (e.g. 500G, 2T, 512M, or block count; required)")
	fs.StringVar(&capacity, "capacity", "", "Alias for --size")
	fs.StringVar(&name, "name", "", "LDEV nickname (for batch creation, supports {i} or appends _01, _02...)")
	fs.BoolVar(&dedupe, "dedupe", false, "Enable deduplication (enables deduplication_compression on VSP)")
	fs.BoolVar(&compression, "compression", false, "Enable compression")
	fs.BoolVar(&compression, "compress", false, "Alias for --compression")
	fs.StringVar(&explicitSaving, "saving", "", "Explicit -capacity_saving override (disable|compression|deduplication_compression)")
	fs.StringVar(&savingMode, "saving-mode", "", "Capacity saving mode (inline|post_process)")
	fs.BoolVar(&applySavingPost, "apply-saving-post", false, "Apply capacity saving via follow-up raidcom modify ldev")
	fs.BoolVar(&drs, "drs", false, "Enable Data Reduction Shared Volume (-drs enable)")
	fs.BoolVar(&fullAlloc, "full-alloc", false, "Enable full allocation (-full_allocation enable)")
	fs.StringVar(&emulation, "emulation", "", "Optional emulation type (e.g., OPEN-V)")
	fs.StringVar(&resourceGroup, "rg", "", "Optional resource group name to add LDEV to")
	fs.Var(&ports, "port", "Optional port(s) for immediate LUN mapping (repeatable/comma-separated)")
	fs.StringVar(&hostGroup, "hg", "", "Host group name (required when --port is set)")
	fs.StringVar(&hostGroup, "host-group", "", "Alias for --hg")
	fs.IntVar(&lunID, "lun", -1, "Optional explicit LUN ID when mapping (-1 = auto)")
	fs.IntVar(&count, "count", 1, "Number of LDEVs to create when --ldev auto (or starting from a single LDEV ID)")
	fs.IntVar(&concurrency, "concurrency", 1, "Parallel worker count for batch LDEV creation (default: 1)")
	fs.BoolVar(&verify, "verify", true, "Query raidcom get ldev -fx after creation to verify")
	fs.DurationVar(&asyncTimeout, "async-timeout", 2*time.Minute, "Max wait for each async REQID")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if poolID < 0 {
		return fmt.Errorf("--pool is required (must be >= 0)")
	}
	if strings.TrimSpace(capacity) == "" {
		return fmt.Errorf("--size / --capacity is required (e.g., --size 500G)")
	}
	if count < 1 {
		return fmt.Errorf("--count must be >= 1")
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	// Expand target LDEV specs for single, range/list, or --count batch creation.
	var targets []string
	trimmedSpec := strings.TrimSpace(ldevSpec)
	if strings.EqualFold(trimmedSpec, "auto") || trimmedSpec == "" {
		for range count {
			targets = append(targets, "auto")
		}
	} else if strings.ContainsAny(trimmedSpec, ",-") {
		ids, err := ldevid.ParseList(trimmedSpec)
		if err != nil {
			return err
		}
		for _, id := range ids {
			targets = append(targets, id.Hex())
		}
	} else {
		baseID, err := ldevid.Parse(trimmedSpec)
		if err != nil {
			return err
		}
		for i := range count {
			if int(baseID)+i > ldevid.MaxID {
				return fmt.Errorf("LDEV batch exceeds 0xFFFF starting at %s with count %d", baseID.Hex(), count)
			}
			targets = append(targets, ldevid.ID(int(baseID)+i).Hex())
		}
	}

	if concurrency < 1 {
		concurrency = 1
	}

	type batchOut struct {
		res *cci.CreateLDEVResult
		err error
	}
	batch := make([]batchOut, len(targets))
	workers := min(concurrency, len(targets))
	jobs := make(chan int, len(targets))
	for i := range targets {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for i := range jobs {
				client := a.newCCIClient(g, inst, runUser)
				ldevName := formatBatchName(name, i, len(targets))
				res, err := cci.CreateAndConfigureLDEV(ctx, client, cci.CreateLDEVOptions{
					LDEVSpec:        targets[i],
					PoolID:          poolID,
					Capacity:        capacity,
					Name:            ldevName,
					Dedupe:          dedupe,
					Compression:     compression,
					ExplicitSaving:  explicitSaving,
					SavingMode:      savingMode,
					ApplySavingPost: applySavingPost,
					DRS:             drs,
					FullAllocation:  fullAlloc,
					Emulation:       emulation,
					ResourceGroup:   resourceGroup,
					Ports:           ports,
					HostGroup:       hostGroup,
					LUNID:           lunID,
					Verify:          verify,
					AsyncTimeout:    asyncTimeout,
				})
				batch[i] = batchOut{res: res, err: err}
			}
		}()
	}
	wg.Wait()

	results := make([]*cci.CreateLDEVResult, 0, len(targets))
	var batchErrs []error
	for _, b := range batch {
		if b.err != nil {
			batchErrs = append(batchErrs, b.err)
			continue
		}
		results = append(results, b.res)
	}
	if len(batchErrs) > 0 {
		if len(results) > 0 {
			created := make([]string, 0, len(results))
			for _, r := range results {
				created = append(created, r.LDEVHex)
			}
			fmt.Fprintf(a.Stderr, "warn: %d/%d LDEV(s) succeeded before batch errors (%s)\n",
				len(results), len(targets), strings.Join(created, ", "))
		}
		return errors.Join(batchErrs...)
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		if len(results) == 1 {
			return p.WriteJSON(results[0])
		}
		return p.WriteJSON(results)
	}

	if g.DryRun {
		for _, r := range results {
			if r.Note != "" {
				fmt.Fprintf(a.Stderr, "note: %s\n", r.Note)
			}
			fmt.Fprintf(a.Stdout, "[%s] Planned commands for LDEV %s:\n", p.Badge("DRY-RUN"), r.RequestedLDEV)
			for _, cmd := range r.Commands {
				fmt.Fprintf(a.Stdout, "  %s\n", cmd)
			}
		}
		return nil
	}

	rows := make([][]string, 0, len(results))
	for _, r := range results {
		if r.Note != "" {
			fmt.Fprintf(a.Stderr, "note: %s\n", r.Note)
		}
		saving := r.CapacitySaving
		if saving == "" {
			saving = "disable"
		}
		if r.SavingMode != "" {
			saving += " (" + r.SavingMode + ")"
		}
		nameOut := r.Name
		if nameOut == "" {
			nameOut = "-"
		}
		portsOut := "-"
		if len(r.MappedPorts) > 0 {
			portsOut = strings.Join(r.MappedPorts, ",")
		}
		status := "CREATED"
		if r.Verified != nil && r.Verified.Status != "" {
			status = r.Verified.Status
		}
		rows = append(rows, []string{
			r.LDEVHex,
			r.LDEVColon,
			nameOut,
			strconv.Itoa(r.PoolID),
			r.Capacity,
			saving,
			portsOut,
			p.Badge(status),
		})
	}
	return p.WriteTable([]string{"LDEV", "CU:LDEV", "NAME", "POOL", "CAPACITY", "SAVING", "PORTS", "STATUS"}, rows)
}

func formatBatchName(template string, index, total int) string {
	t := strings.TrimSpace(template)
	if t == "" || total <= 1 {
		return t
	}
	seq := fmt.Sprintf("%02d", index+1)
	if strings.Contains(t, "{i}") {
		return strings.ReplaceAll(t, "{i}", seq)
	}
	return t + "_" + seq
}

func (a *App) runLDEVClone(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("ldev clone", `USAGE
  vspctl ldev clone -I <instance> --source <ldev> --snap-pool <pool> (--target <ldev> | --create-target) [flags]
  vspctl ldev clone -I <instance> --method si --source <ldev> --create-target [--target-pool <pool>] [flags]
  vspctl ldev clone -I <instance> --method si --group <horcm_group> [flags]

DESCRIPTION
  Clones and splits a Hitachi VSP LDEV in a single command.
  Supports both:
    - Thin Image / TI Clone (--method ti, default): dynamic raidcom workflow,
      optionally auto-provisioning a matching S-VOL of identical block capacity,
      creating the snapshot/clone pair, splitting or full-cloning, polling until
      complete, and optionally unpairing (--simplex).
    - ShadowImage (--method si): supports both pre-defined HORCM/copy groups
      (--group) and fully dynamic mode (--source + --create-target/--target),
      which auto-provisions a matching DP-VOL S-VOL (inheriting source pool if
      --target-pool is omitted), creates device & copy groups, runs paircreate
      -> pairevtwait -> pairsplit with HORCC_MRCF=1, and cleans up temporary
      groups when --simplex is used.

EXAMPLES
  # Thin Image clone + split with auto-created matching target volume
  vspctl ldev clone -I 100 --source 0x1000 --create-target --snap-pool 1 \
    --target-name prod_db_clone

  # Full independent Thin Image Clone (copies all blocks & unpairs to SMPL)
  vspctl ldev clone -I 100 --source 0x1000 --target 0x2000 --snap-pool 1 \
    --full-clone --simplex

  # ShadowImage dynamic clone: auto-create matching S-VOL, pair, sync, split to SMPL
  vspctl ldev clone -I 100 --method si --source 0x1000 --create-target \
    --target-name prod_db_si_clone --simplex

  # ShadowImage against an existing HORCM / copy group
  vspctl ldev clone -I 100 --method si --group si_db_grp --simplex`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag      intFlag
		runUser       string
		method        string
		sourceLDEV    string
		targetLDEV    string
		createTarget  bool
		targetPool    int
		targetName    string
		targetDRS     bool
		snapPool      int
		snapGroup     string
		mirrorID      int
		copySize      int
		fullClone     bool
		siGroup       string
		siDev         string
		copyPace      int
		quickSplit    bool
		cleanupGroups bool
		updateHorcm   bool
		horcmMode     string
		confDir       string
		horcmConf     string
		horcmUser     string
		noRestart     bool
		simplex       bool
		wait          bool
		cloneTimeout  time.Duration
	)

	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run CCI commands as (e.g. dsan001)")
	fs.StringVar(&method, "method", string(cci.CloneMethodTI), "Replication method: ti (Thin Image) or si (ShadowImage)")
	fs.StringVar(&sourceLDEV, "source", "", "Source P-VOL LDEV ID (0x1000, 10:00, 4096)")
	fs.StringVar(&sourceLDEV, "ldev", "", "Alias for --source")
	fs.StringVar(&targetLDEV, "target", "", "Target S-VOL LDEV ID or 'auto'")
	fs.StringVar(&targetLDEV, "svol", "", "Alias for --target")
	fs.BoolVar(&createTarget, "create-target", false, "Auto-create target S-VOL sized to match source LDEV blocks (TI and SI)")
	fs.IntVar(&targetPool, "target-pool", -1, "DP pool for auto-created target S-VOL (-1 = snap/snap-pool for TI, source pool for SI)")
	fs.StringVar(&targetName, "target-name", "", "Nickname to assign to the target clone LDEV")
	fs.BoolVar(&targetDRS, "target-drs", false, "Enable DRS on auto-created target LDEV")
	fs.IntVar(&snapPool, "snap-pool", -1, "Snapshot / HTI pool ID [TI]")
	fs.StringVar(&snapGroup, "snapshot-group", "", "Snapshot group name (auto-generated if omitted) [TI]")
	fs.IntVar(&mirrorID, "mu", -1, "Optional mirror unit ID (-1 = array auto)")
	fs.IntVar(&copySize, "copy-size", 0, "Optional TI copy size/pace [TI]")
	fs.BoolVar(&fullClone, "full-clone", false, "Run -snapshot_data clone (full background copy) instead of split-only [TI]")
	fs.StringVar(&siGroup, "group", "", "HORCM_LDEV / copy group name (optional when using --source with SI) [SI]")
	fs.StringVar(&siDev, "dev", "", "Optional specific pair device name within --group [SI]")
	fs.IntVar(&copyPace, "pace", 3, "ShadowImage copy pace (-c 1..15) [SI]")
	fs.BoolVar(&quickSplit, "quick-split", false, "ShadowImage quick split (-fq quick) without waiting for full PAIR sync [SI]")
	fs.BoolVar(&cleanupGroups, "cleanup-groups", false, "Delete temporary copy/device groups after --simplex unpair [SI]")
	fs.BoolVar(&updateHorcm, "update-horcm", false, "Update horcm<I>.conf and restart HORCM as dsan001 before paircreate (and clean up on --simplex) [SI]")
	fs.StringVar(&horcmMode, "horcm-mode", cci.HorcmModeLDEVG, "HORCM config section mode when --update-horcm is set: ldevg or ldev [SI]")
	fs.StringVar(&confDir, "conf-dir", horcm.DefaultConfDir, "Directory containing horcm<I>.conf (when --update-horcm is set) [SI]")
	fs.StringVar(&horcmConf, "horcm-conf", "", "Explicit path to horcm<I>.conf (when --update-horcm is set) [SI]")
	fs.StringVar(&horcmUser, "horcm-user", horcm.DefaultUser, "OS user owning horcm.conf and running HORCM restart [SI]")
	fs.BoolVar(&noRestart, "no-restart", false, "With --update-horcm, edit horcm.conf without restarting HORCM daemon [SI]")
	fs.BoolVar(&simplex, "simplex", false, "Unpair/delete pair after split so target is an independent SMPL volume")
	fs.BoolVar(&simplex, "unpair", false, "Alias for --simplex")
	fs.BoolVar(&wait, "wait", true, "Wait until split/clone reaches steady state")
	fs.DurationVar(&cloneTimeout, "wait-timeout", 30*time.Minute, "Maximum time to wait for clone/split completion")

	if err := fs.Parse(args); err != nil {
		return err
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	lastStage := ""
	var progressFn func(stage, status string, pct int)
	if !g.JSON {
		progressFn = func(stage, status string, pct int) {
			key := fmt.Sprintf("%s:%s:%d", stage, status, pct)
			if key != lastStage {
				lastStage = key
				fmt.Fprintf(a.Stderr, "  [%s] status=%s progress=%d%%\n", stage, status, pct)
			}
		}
	}

	res, err := cci.CloneAndSplit(ctx, client, cci.CloneOptions{
		Method:        cci.CloneMethod(strings.ToLower(strings.TrimSpace(method))),
		SourceLDEV:    sourceLDEV,
		TargetLDEV:    targetLDEV,
		CreateTarget:  createTarget,
		TargetPoolID:  targetPool,
		TargetName:    targetName,
		TargetDRS:     targetDRS,
		SnapPoolID:    snapPool,
		SnapshotGroup: snapGroup,
		MirrorID:      mirrorID,
		CopySize:      copySize,
		FullClone:     fullClone,
		Group:         siGroup,
		DevName:       siDev,
		CopyPace:      copyPace,
		QuickSplit:    quickSplit,
		CleanupGroups: cleanupGroups,
		HorcmSync: cci.HorcmSyncOptions{
			Enabled:   updateHorcm,
			Mode:      horcmMode,
			ConfDir:   confDir,
			LocalConf: horcmConf,
			User:      horcmUser,
			NoRestart: noRestart,
			ProcRoot:  a.ProcRoot,
		},
		Simplex:    simplex,
		Wait:       wait,
		Timeout:    cloneTimeout,
		OnProgress: progressFn,
	})
	if err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(res)
	}

	if res.DryRun {
		fmt.Fprintf(a.Stdout, "[%s] Planned %s clone & split commands:\n", p.Badge("DRY-RUN"), strings.ToUpper(string(res.Method)))
		for _, cmd := range res.Commands {
			fmt.Fprintf(a.Stdout, "  %s\n", cmd)
		}
		return nil
	}

	muStr := res.MirrorID
	if muStr == "" {
		muStr = "-"
	}
	srcStr := res.SourceLDEV
	if srcStr == "" {
		srcStr = "-"
	}
	tgtStr := res.TargetLDEV
	if tgtStr == "" {
		tgtStr = "-"
	}
	return p.WriteTable(
		[]string{"METHOD", "SOURCE", "TARGET", "GROUP", "MU#", "STATUS", "COPY%", "DURATION"},
		[][]string{{
			strings.ToUpper(string(res.Method)),
			srcStr,
			tgtStr,
			res.Group,
			muStr,
			p.Badge(res.FinalStatus),
			fmt.Sprintf("%d%%", res.CopyPct),
			fmt.Sprintf("%dms", res.DurationMs),
		}},
	)
}

func (a *App) runLDEVGet(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("ldev get", `USAGE
  vspctl ldev get -I <instance> --ldev <id[,id2,start-end]> [flags]

DESCRIPTION
  Queries one or more LDEVs concurrently using raidcom get ldev -fx and prints
  parsed capacity, naming, pool, capacity saving, and port mapping details.`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag    intFlag
		runUser     string
		ldevSpec    string
		concurrency int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&ldevSpec, "ldev", "", "LDEV ID, comma list, or range (e.g., 0x1000-0x1007,10:0A)")
	fs.IntVar(&concurrency, "concurrency", 0, "Parallel raidcom worker count")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if ldevSpec == "" && fs.NArg() > 0 {
		ldevSpec = strings.Join(fs.Args(), ",")
	}
	if ldevSpec == "" {
		return fmt.Errorf("--ldev is required (e.g., --ldev 0x1000 or 0x1000-0x1007)")
	}

	ids, err := ldevid.ParseList(ldevSpec)
	if err != nil {
		return err
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	results := client.GetLDEVsConcurrent(ctx, ids, concurrency)

	p := a.printer(g)
	if g.DryRun {
		if p.Format == output.FormatJSON {
			return p.WriteJSON(map[string]any{"dry_run": true, "commands": client.PlannedCommands()})
		}
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}

	var infos []cci.LDEVInfo
	var failed int
	for _, r := range results {
		if r.Err != nil {
			failed++
			fmt.Fprintf(a.Stderr, "warn: %s: %v\n", r.ID.Hex(), r.Err)
			continue
		}
		infos = append(infos, r.Info)
	}

	if p.Format == output.FormatJSON {
		if err := p.WriteJSON(infos); err != nil {
			return err
		}
	} else {
		rows := make([][]string, 0, len(infos))
		for _, info := range infos {
			name := info.Name
			if name == "" {
				name = "-"
			}
			pool := info.PoolID
			if pool == "" {
				pool = "-"
			}
			saving := info.CapacitySaving
			if saving == "" {
				saving = "-"
			}
			ports := "-"
			if len(info.Ports) > 0 {
				ports = strings.Join(info.Ports, ",")
			}
			rows = append(rows, []string{
				info.LDEVHex,
				info.LDEVColon,
				name,
				pool,
				info.CapacityHuman,
				info.VolType,
				saving,
				p.Badge(info.Status),
				ports,
			})
		}
		if err := p.WriteTable([]string{"LDEV", "CU:LDEV", "NAME", "POOL", "CAPACITY", "TYPE", "SAVING", "STATUS", "PORTS"}, rows); err != nil {
			return err
		}
	}

	if failed > 0 && len(infos) == 0 {
		return &ExitCodeError{Code: 1}
	}
	return nil
}

func (a *App) runLDEVModify(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("ldev modify", `USAGE
  vspctl ldev modify -I <instance> --ldev <id> [flags]

DESCRIPTION
  Modifies an existing LDEV's name, capacity saving (dedupe/compression),
  saving mode, and/or expands its capacity.`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag       intFlag
		runUser        string
		ldevSpec       string
		name           string
		dedupe         bool
		compression    bool
		explicitSaving string
		savingMode     string
		expandBy       string
		asyncTimeout   time.Duration
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&ldevSpec, "ldev", "", "Target LDEV ID (0x1000, 10:00, 4096)")
	fs.StringVar(&name, "name", "", "New LDEV nickname")
	fs.BoolVar(&dedupe, "dedupe", false, "Enable deduplication + compression")
	fs.BoolVar(&compression, "compression", false, "Enable compression")
	fs.StringVar(&explicitSaving, "saving", "", "Explicit capacity saving (disable|compression|deduplication_compression)")
	fs.StringVar(&savingMode, "saving-mode", "", "Capacity saving mode (inline|post_process)")
	fs.StringVar(&expandBy, "expand", "", "Additional capacity to add via raidcom extend ldev (e.g., 100G)")
	fs.DurationVar(&asyncTimeout, "async-timeout", 2*time.Minute, "Max wait for each async REQID")

	if err := fs.Parse(args); err != nil {
		return err
	}
	id, err := ldevid.Parse(ldevSpec)
	if err != nil {
		return fmt.Errorf("invalid --ldev: %w", err)
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	actions, err := cci.ModifyLDEV(ctx, client, cci.ModifyLDEVOptions{
		ID:             id,
		Name:           name,
		Dedupe:         dedupe,
		Compression:    compression,
		ExplicitSaving: explicitSaving,
		SavingMode:     savingMode,
		ExpandBy:       expandBy,
		AsyncTimeout:   asyncTimeout,
	})
	if err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{
			"ldev":     id.Hex(),
			"actions":  actions,
			"dry_run":  g.DryRun,
			"commands": client.PlannedCommands(),
		})
	}
	if g.DryRun {
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}
	return p.WriteTable(
		[]string{"LDEV", "STATUS", "CHANGES"},
		[][]string{{id.Hex(), p.Badge("OK"), strings.Join(actions, ", ")}},
	)
}

func (a *App) runLDEVDelete(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("ldev delete", `USAGE
  vspctl ldev delete -I <instance> --ldev <id> [--unmap] [--force]`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag     intFlag
		runUser      string
		ldevSpec     string
		unmap        bool
		force        bool
		asyncTimeout time.Duration
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&ldevSpec, "ldev", "", "Target LDEV ID (0x1000, 10:00, 4096)")
	fs.BoolVar(&unmap, "unmap", false, "Automatically unmap active LUN paths before deleting")
	fs.BoolVar(&force, "force", false, "Skip pre-delete port mapping inspection")
	fs.DurationVar(&asyncTimeout, "async-timeout", 2*time.Minute, "Max wait for async REQID")

	if err := fs.Parse(args); err != nil {
		return err
	}
	id, err := ldevid.Parse(ldevSpec)
	if err != nil {
		return fmt.Errorf("invalid --ldev: %w", err)
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	if err := cci.DeleteLDEV(ctx, client, id, unmap, force, asyncTimeout); err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{
			"ldev":     id.Hex(),
			"deleted":  !g.DryRun,
			"dry_run":  g.DryRun,
			"commands": client.PlannedCommands(),
		})
	}
	if g.DryRun {
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}
	return p.WriteTable([]string{"LDEV", "STATUS"}, [][]string{{id.Hex(), p.Badge("OK")}})
}

func (a *App) runLDEVMap(ctx context.Context, g GlobalFlags, isAdd bool, args []string) error {
	verb := "map"
	raidAction := "add"
	if !isAdd {
		verb = "unmap"
		raidAction = "delete"
	}
	fs := a.newFlagSet("ldev "+verb, fmt.Sprintf(`USAGE
  vspctl ldev %s -I <instance> --ldev <id> --port <CL1-A[,CL2-A]> --hg <host_group> [--lun <id>]`, verb))

	bindGlobalFlags(fs, &g)

	var (
		instFlag  intFlag
		runUser   string
		ldevSpec  string
		ports     stringSliceFlag
		hostGroup string
		lunID     int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&ldevSpec, "ldev", "", "Target LDEV ID (0x1000, 10:00, 4096)")
	fs.Var(&ports, "port", "Port(s) to "+verb+" (repeatable/comma-separated, e.g., CL1-A,CL2-A)")
	fs.StringVar(&hostGroup, "hg", "", "Host group name")
	fs.StringVar(&hostGroup, "host-group", "", "Alias for --hg")
	fs.IntVar(&lunID, "lun", -1, "Optional explicit LUN ID (-1 = auto)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	id, err := ldevid.Parse(ldevSpec)
	if err != nil {
		return fmt.Errorf("invalid --ldev: %w", err)
	}
	if len(ports) == 0 {
		return fmt.Errorf("at least one --port is required")
	}
	if strings.TrimSpace(hostGroup) == "" {
		return fmt.Errorf("--hg / --host-group is required")
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	for _, port := range ports {
		cmdArgs := []string{raidAction, "lun", "-port", port, hostGroup, "-ldev_id", id.Hex()}
		if lunID >= 0 {
			cmdArgs = append(cmdArgs, "-lun_id", strconv.Itoa(lunID))
		}
		if _, err := client.Raidcom(ctx, cmdArgs...); err != nil {
			return fmt.Errorf("%s LDEV %s on %s/%s: %w", verb, id.Hex(), port, hostGroup, err)
		}
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{
			"ldev":       id.Hex(),
			"action":     verb,
			"ports":      ports,
			"host_group": hostGroup,
			"dry_run":    g.DryRun,
			"commands":   client.PlannedCommands(),
		})
	}
	if g.DryRun {
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}
	return p.WriteTable(
		[]string{"LDEV", "ACTION", "HOST_GROUP", "PORTS", "STATUS"},
		[][]string{{id.Hex(), verb, hostGroup, strings.Join(ports, ","), p.Badge("OK")}},
	)
}
