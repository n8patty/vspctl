package cli

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/n8patty/vspctl/internal/cci"
	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/horcm"
	"github.com/n8patty/vspctl/internal/ldevid"
	"github.com/n8patty/vspctl/internal/output"
)

func (a *App) runPair(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printPairHelp()
		return nil
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "create", "add", "truecopy", "tc":
		return a.runPairCreate(ctx, g, rest)
	case "list", "get", "show", "display", "ls":
		return a.runPairList(ctx, g, rest)
	case "rename", "mv":
		return a.runPairRename(ctx, g, rest)
	default:
		return fmt.Errorf("unknown pair subcommand %q (valid: create, list, rename)", sub)
	}
}

func (a *App) printPairHelp() {
	fmt.Fprint(a.Stdout, `USAGE
  vspctl pair <subcommand> [flags]

SUBCOMMANDS
  create    Create a TrueCopy replication pair (existing group or dynamic PVOL/SVOL registration)
  list      View replication pairs for a group, LDEV, or all groups concurrently [aliases: get, show, display, ls]
  rename    Rename a pair in array device group(s) or horcm<N>.conf [alias: mv]

Run "vspctl pair <subcommand> --help" for command flags and examples.
`)
}

func (a *App) runPairCreate(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("pair create", `USAGE
  vspctl pair create -I <instance> --group <copy_or_horcm_group> [flags]
  vspctl pair create -I <local_inst> -R <remote_inst> --group <cg> --dev <name> --pvol <ldev> --svol <ldev> [flags]

DESCRIPTION
  Creates a Hitachi TrueCopy (TC) replication pair.
  - Against an existing HORCM / copy group: executes TrueCopy paircreate with
    chosen fence level (never|status|data), direction (-vl|-vr), optional pace,
    optional CTG consistency group (-fg), optional --wait for PAIR, and verifies
    status with pairdisplay -fcx.
  - With --pvol, --svol, and --remote-instance (-R): automatically registers the
    P-VOL and S-VOL in local/remote device groups (and optionally creates the copy
    group on both arrays via --create-copy-group) before running paircreate.

EXAMPLES
  # Create TrueCopy pair for existing group "ora_tc" with fence=never
  vspctl pair create -I 100 --group ora_tc --dev vol01 --fence never --wait

  # Full end-to-end TrueCopy setup across primary (I100) and secondary (I200) VSP 5600H arrays
  vspctl pair create -I 100 -R 200 --group ora_tc --dev vol01 \
    --pvol 0x1000 --svol 0x2000 --create-copy-group --fence data --pace 5`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag        intFlag
		remoteInstFlag  intFlag
		runUser         string
		group           string
		devName         string
		fence           string
		ctgID           int
		direction       string
		pace            int
		noCopy          bool
		pvol            string
		svol            string
		localDG         string
		remoteDG        string
		createCopyGroup bool
		mirrorID        int
		wait            bool
		waitTimeout     time.Duration
	)

	bindInstanceFlag(fs, &instFlag)
	fs.Var(&remoteInstFlag, "R", "Remote HORCM instance number (required when registering --pvol/--svol)")
	fs.Var(&remoteInstFlag, "remote-instance", "Alias for -R")
	fs.StringVar(&runUser, "user", "", "Optional OS user to run CCI commands as (e.g. dsan001)")
	fs.StringVar(&group, "group", "", "Copy group or HORCM_LDEV group name (required)")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.StringVar(&devName, "dev", "", "Specific pair/device name within --group")
	fs.StringVar(&devName, "d", "", "Alias for --dev")
	fs.StringVar(&fence, "fence", cci.FenceNever, "TrueCopy fence level: never, status, data")
	fs.IntVar(&ctgID, "ctg", -1, "Optional TrueCopy Consistency Group ID (-fg <fence> <ctg>)")
	fs.StringVar(&direction, "direction", "local", "Copy direction: local (-vl) or remote (-vr)")
	fs.IntVar(&pace, "pace", 0, "Copy track pace (-c 1..15; 0 = array default)")
	fs.BoolVar(&noCopy, "nocopy", false, "Pass -m nocopy (skip initial copy if volumes are pre-synced)")
	fs.StringVar(&pvol, "pvol", "", "Primary LDEV ID on local array for dynamic device_grp registration")
	fs.StringVar(&svol, "svol", "", "Secondary LDEV ID on remote array for dynamic device_grp registration")
	fs.StringVar(&localDG, "local-dg", "", "Local device group name (default: <group>_P)")
	fs.StringVar(&remoteDG, "remote-dg", "", "Remote device group name (default: <group>_S)")
	fs.BoolVar(&createCopyGroup, "create-copy-group", false, "Create copy group on both local and remote arrays before paircreate")
	fs.IntVar(&mirrorID, "mu", -1, "Optional MU# when creating copy group (-1 = omit)")
	fs.BoolVar(&wait, "wait", false, "Wait for TrueCopy PAIR synchronization via pairevtwait")
	fs.DurationVar(&waitTimeout, "wait-timeout", 30*time.Minute, "Max time to wait for PAIR when --wait is set")

	if err := fs.Parse(args); err != nil {
		return err
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	localClient := a.newCCIClient(g, inst, runUser)
	var remoteClient *cci.Client
	if remoteInstFlag.set {
		remoteClient = a.newCCIClient(g, remoteInstFlag.val, runUser)
	}

	var ctgPtr *int
	if ctgID >= 0 {
		v := ctgID
		ctgPtr = &v
	}
	var muPtr *int
	if mirrorID >= 0 {
		v := mirrorID
		muPtr = &v
	}

	res, err := cci.CreateTrueCopyPair(ctx, localClient, cci.TrueCopyCreateOptions{
		Group:           group,
		DevName:         devName,
		Fence:           fence,
		CTGID:           ctgPtr,
		Direction:       direction,
		CopyPace:        pace,
		NoCopy:          noCopy,
		PVOL:            pvol,
		SVOL:            svol,
		LocalDG:         localDG,
		RemoteDG:        remoteDG,
		CreateCopyGroup: createCopyGroup,
		MirrorID:        muPtr,
		RemoteClient:    remoteClient,
		Wait:            wait,
		Timeout:         waitTimeout,
	})
	if err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(res)
	}

	if res.DryRun {
		fmt.Fprintf(a.Stdout, "[%s] Planned TrueCopy pair creation commands:\n", p.Badge("DRY-RUN"))
		for _, cmd := range res.Commands {
			fmt.Fprintf(a.Stdout, "  %s\n", cmd)
		}
		return nil
	}

	devOut := res.DevName
	if devOut == "" {
		devOut = "(all)"
	}
	pvolOut := res.PVOL
	if pvolOut == "" {
		pvolOut = "-"
	}
	svolOut := res.SVOL
	if svolOut == "" {
		svolOut = "-"
	}
	return p.WriteTable(
		[]string{"GROUP", "DEV", "FENCE", "DIR", "P-VOL", "S-VOL", "STATUS", "COPY%", "DURATION"},
		[][]string{{
			res.Group,
			devOut,
			strings.ToUpper(res.Fence),
			res.Direction,
			pvolOut,
			svolOut,
			p.Badge(res.FinalStatus),
			fmt.Sprintf("%d%%", res.CopyPct),
			fmt.Sprintf("%dms", res.DurationMs),
		}},
	)
}

func (a *App) runPairList(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("pair list", `USAGE
  vspctl pair list -I <instance> [--group <name> | --ldev <id> | --all] [flags]

DESCRIPTION
  Views replication pairs via pairdisplay -fcx. When neither --group nor --ldev
  is specified (or --all is passed), automatically discovers all copy groups and
  HORCM_LDEV groups and queries them concurrently.

EXAMPLES
  vspctl pair list -I 100 --group ora_tc
  vspctl pair list -I 100 --all --status PSUS,PSUE
  vspctl pair list -I 100 --ldev 0x1000 --local`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag     intFlag
		runUser      string
		group        string
		devName      string
		serial       string
		ldevSpec     string
		all          bool
		localOnly    bool
		mrcf         bool
		statusFilter string
		confDir      string
		concurrency  int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run CCI commands as")
	fs.StringVar(&group, "group", "", "Copy group or HORCM_LDEV group name")
	fs.StringVar(&group, "g", "", "Alias for --group")
	fs.StringVar(&devName, "dev", "", "Specific pair/device name within --group")
	fs.StringVar(&devName, "d", "", "Alias for --dev")
	fs.StringVar(&ldevSpec, "ldev", "", "Query pair status for a specific LDEV ID")
	fs.StringVar(&serial, "serial", "", "Array serial number for --ldev query (auto-detected via raidqry if omitted)")
	fs.BoolVar(&all, "all", false, "Discover all copy groups and HORCM groups and query concurrently")
	fs.BoolVar(&localOnly, "local", false, "Pass -l (local array view without remote handshake)")
	fs.BoolVar(&mrcf, "mrcf", false, "Export HORCC_MRCF=1 (query ShadowImage pairs instead of TrueCopy/UR)")
	fs.StringVar(&statusFilter, "status", "", "Filter by pair status (comma-separated, e.g., PAIR,COPY,PSUS,PSUE)")
	fs.StringVar(&confDir, "conf-dir", horcm.DefaultConfDir, "Directory containing horcm<N>.conf for group discovery")
	fs.IntVar(&concurrency, "concurrency", 0, "Parallel worker count for --all queries")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if group == "" && ldevSpec == "" && fs.NArg() > 0 {
		group = fs.Arg(0)
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	pairs, err := cci.ListPairs(ctx, client, cci.PairListOptions{
		Group:        group,
		DevName:      devName,
		Serial:       serial,
		LDEV:         ldevSpec,
		All:          all || (group == "" && ldevSpec == ""),
		LocalOnly:    localOnly,
		MRCF:         mrcf,
		StatusFilter: statusFilter,
		ConfDir:      confDir,
		Concurrency:  concurrency,
	})
	if err != nil {
		return err
	}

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
	if p.Format == output.FormatJSON {
		return p.WriteJSON(pairs)
	}
	if len(pairs) == 0 {
		fmt.Fprintln(a.Stdout, "No replication pairs matched.")
		return nil
	}

	rows := make([][]string, 0, len(pairs))
	for _, pair := range pairs {
		loc := pair.Location
		if loc == "" {
			loc = "-"
		}
		fence := pair.Fence
		if fence == "" {
			fence = "-"
		}
		paired := pair.PairedLDEV
		if paired == "" {
			paired = "-"
		}
		rows = append(rows, []string{
			pair.Group,
			pair.PairVol,
			loc,
			pair.Serial,
			pair.LDEV,
			pair.Role,
			p.Badge(pair.Status),
			fence,
			fmt.Sprintf("%d%%", pair.CopyPct),
			paired,
		})
	}
	return p.WriteTable([]string{"GROUP", "PAIRVOL", "L/R", "SERIAL#", "LDEV#", "ROLE", "STATUS", "FENCE", "COPY%", "P-LDEV#"}, rows)
}

func (a *App) runPairRename(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("pair rename", `USAGE
  # Rename inside array device group(s) (default; supports lockstep local + remote arrays)
  vspctl pair rename -I <inst> [-R <remote_inst>] --dg <local_dg> [--remote-dg <remote_dg>] --old <old_name> --new <new_name> [flags]

  # Rename inside HORCM_LDEV / HORCM_DEV section of horcm<N>.conf file(s)
  vspctl pair rename --mode horcm-conf -I <inst> [-R <remote_inst>] --group <dev_group> --old <old_name> --new <new_name> [flags]

DESCRIPTION
  Renames a replication pair's device name cleanly:
  - device-grp mode (default): resolves the LDEV via raidcom get device_grp,
    validates no name collision or active COPY state, replaces the device_grp
    entry (delete + add with automatic rollback on failure) on the local array
    and optionally on the remote array (-R) in lockstep, and can optionally
    update the LDEV nickname (--rename-ldev).
  - horcm-conf mode: atomically updates the matching dev_name inside HORCM_LDEV
    or HORCM_DEV while preserving comments, permissions, and dsan001 ownership,
    and optionally restarts affected HORCM instances (--restart).`)

	bindGlobalFlags(fs, &g)

	var (
		mode           string
		instFlag       intFlag
		remoteInstFlag intFlag
		runUser        string
		dg             string
		remoteDG       string
		group          string
		oldName        string
		newName        string
		ldevSpec       string
		remoteLDEV     string
		renameLDEV     bool
		skipPairCheck  bool
		mrcf           bool
		confPaths      stringSliceFlag
		confDir        string
		restartHorcm   bool
		asyncTimeout   time.Duration
	)

	fs.StringVar(&mode, "mode", string(cci.RenameModeDeviceGrp), "Rename target: device-grp (array raidcom) or horcm-conf (horcm<N>.conf)")
	bindInstanceFlag(fs, &instFlag)
	fs.Var(&remoteInstFlag, "R", "Optional remote HORCM instance to rename both sides in lockstep")
	fs.Var(&remoteInstFlag, "remote-instance", "Alias for -R")
	fs.StringVar(&runUser, "user", "", "OS user for CCI commands (or owner/restart user in horcm-conf mode, default dsan001)")
	fs.StringVar(&dg, "dg", "", "Local device group name [device-grp mode]")
	fs.StringVar(&dg, "device-group", "", "Alias for --dg")
	fs.StringVar(&remoteDG, "remote-dg", "", "Remote device group name [device-grp mode; defaults to --dg]")
	fs.StringVar(&group, "group", "", "Copy group (for COPY-state safety check) or HORCM_LDEV group [horcm-conf mode]")
	fs.StringVar(&group, "copy-group", "", "Alias for --group")
	fs.StringVar(&oldName, "old", "", "Existing pair/device name (required)")
	fs.StringVar(&newName, "new", "", "New pair/device name (required)")
	fs.StringVar(&ldevSpec, "ldev", "", "Optional local LDEV ID (auto-resolved from device_grp if omitted)")
	fs.StringVar(&remoteLDEV, "remote-ldev", "", "Optional remote LDEV ID (auto-resolved from remote device_grp if omitted)")
	fs.BoolVar(&renameLDEV, "rename-ldev", false, "Also rename the underlying LDEV nickname via raidcom modify ldev -ldev_name")
	fs.BoolVar(&skipPairCheck, "skip-pair-check", false, "Skip checking whether the pair is currently in COPY state")
	fs.BoolVar(&mrcf, "mrcf", false, "Use HORCC_MRCF=1 for pair status check (ShadowImage)")
	fs.Var(&confPaths, "conf", "Explicit horcm*.conf path(s) to update [horcm-conf mode; repeatable]")
	fs.StringVar(&confDir, "conf-dir", horcm.DefaultConfDir, "Directory for horcm<N>.conf when using -I/-R [horcm-conf mode]")
	fs.BoolVar(&restartHorcm, "restart", false, "Restart affected HORCM instance(s) after updating horcm.conf [horcm-conf mode]")
	fs.DurationVar(&asyncTimeout, "async-timeout", 2*time.Minute, "Max wait for async REQID when --rename-ldev is set")

	if err := fs.Parse(args); err != nil {
		return err
	}

	switch cci.PairRenameMode(strings.ToLower(strings.TrimSpace(mode))) {
	case cci.RenameModeDeviceGrp:
		inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
		if err != nil {
			return err
		}
		localClient := a.newCCIClient(g, inst, runUser)
		var remoteClient *cci.Client
		if remoteInstFlag.set {
			remoteClient = a.newCCIClient(g, remoteInstFlag.val, runUser)
		}

		res, err := cci.RenamePairInDeviceGroup(ctx, localClient, cci.PairRenameOptions{
			Mode:              cci.RenameModeDeviceGrp,
			DeviceGroup:       dg,
			RemoteDeviceGroup: remoteDG,
			CopyGroup:         group,
			OldName:           oldName,
			NewName:           newName,
			LDEV:              ldevSpec,
			RemoteLDEV:        remoteLDEV,
			RemoteClient:      remoteClient,
			RenameLDEV:        renameLDEV,
			SkipPairCheck:     skipPairCheck,
			MRCF:              mrcf,
			AsyncTimeout:      asyncTimeout,
		})
		if err != nil {
			return err
		}
		return a.renderPairRenameResult(g, res)

	case cci.RenameModeHorcmConf:
		if strings.TrimSpace(group) == "" {
			return fmt.Errorf("--group is required in horcm-conf mode")
		}
		var targets []string
		var instancesToRestart []int
		if len(confPaths) > 0 {
			targets = append(targets, confPaths...)
			for _, pth := range targets {
				if inst, ok := horcm.InstanceFromFilename(pth); ok {
					instancesToRestart = append(instancesToRestart, inst)
				}
			}
		} else {
			inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
			if err != nil {
				return err
			}
			targets = append(targets, horcm.DefaultConfPath(confDir, inst))
			instancesToRestart = append(instancesToRestart, inst)
			if remoteInstFlag.set {
				targets = append(targets, horcm.DefaultConfPath(confDir, remoteInstFlag.val))
				instancesToRestart = append(instancesToRestart, remoteInstFlag.val)
			}
		}

		owner := runUser
		if owner == "" {
			owner = horcm.DefaultUser
		}

		// Validate all target files first (dry-run pass) so multi-file renames fail before partial writes.
		matchedLDEVs := make([]string, len(targets))
		for i, pth := range targets {
			ldevStr, _, err := horcm.RenamePairInFile(pth, group, oldName, newName, owner, true)
			if err != nil {
				return err
			}
			matchedLDEVs[i] = ldevStr
		}

		if !g.DryRun {
			for _, pth := range targets {
				if _, _, err := horcm.RenamePairInFile(pth, group, oldName, newName, owner, false); err != nil {
					return err
				}
			}
			if restartHorcm && len(instancesToRestart) > 0 {
				lopts := horcm.LifecycleOptions{
					Instances: instancesToRestart,
					ConfDir:   confDir,
					User:      owner,
					ExecAs:    execx.ExecAsMode(g.ExecAs),
					ProcRoot:  a.ProcRoot,
				}
				_ = horcm.Stop(ctx, a.runner(g), lopts)
				startRes := horcm.Start(ctx, a.runner(g), lopts)
				for _, sr := range startRes {
					if !sr.Success {
						return fmt.Errorf("config updated, but failed to restart HORCM %d: %s", sr.Instance, sr.Error)
					}
				}
			}
		}

		res := &cci.PairRenameResult{
			Mode:        cci.RenameModeHorcmConf,
			DeviceGroup: group,
			OldName:     oldName,
			NewName:     newName,
			LocalLDEV:   matchedLDEVs[0],
			ConfigPaths: targets,
			DryRun:      g.DryRun,
		}
		if len(matchedLDEVs) > 1 {
			res.RemoteLDEV = matchedLDEVs[1]
			res.RemoteRenamed = true
		}
		return a.renderPairRenameResult(g, res)

	default:
		return fmt.Errorf("invalid --mode %q (valid: device-grp, horcm-conf)", mode)
	}
}

func (a *App) renderPairRenameResult(g GlobalFlags, res *cci.PairRenameResult) error {
	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(res)
	}
	if res.DryRun {
		fmt.Fprintf(a.Stdout, "[%s] Planned pair rename (%s: %s -> %s):\n",
			p.Badge("DRY-RUN"), res.Mode, res.OldName, res.NewName)
		for _, cmd := range res.Commands {
			fmt.Fprintf(a.Stdout, "  %s\n", cmd)
		}
		for _, path := range res.ConfigPaths {
			fmt.Fprintf(a.Stdout, "  update %s: %s/%s -> %s/%s\n", path, res.DeviceGroup, res.OldName, res.DeviceGroup, res.NewName)
		}
		return nil
	}
	remoteOut := "-"
	if res.RemoteRenamed {
		remoteOut = res.RemoteLDEV
		if res.RemoteDeviceGroup != "" {
			remoteOut = res.RemoteDeviceGroup + ":" + res.RemoteLDEV
		}
	}
	return p.WriteTable(
		[]string{"MODE", "GROUP", "OLD_NAME", "NEW_NAME", "LOCAL_LDEV", "REMOTE", "STATUS"},
		[][]string{{
			string(res.Mode),
			res.DeviceGroup,
			res.OldName,
			res.NewName,
			res.LocalLDEV,
			remoteOut,
			p.Badge("OK"),
		}},
	)
}

func (a *App) runCopyGroup(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(a.Stdout, `USAGE
  vspctl copygroup <subcommand> [flags]

SUBCOMMANDS
  list      List copy groups (optionally enriched with live pair counts/statuses) [aliases: get, ls]
  create    Create a copy group binding 1 (TrueCopy/UR) or 2 (ShadowImage) device groups [alias: add]
  delete    Delete a copy group [alias: rm]
`)
		return nil
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list", "get", "ls":
		return a.runCopyGroupList(ctx, g, rest)
	case "create", "add":
		return a.runCopyGroupCreate(ctx, g, rest)
	case "delete", "rm":
		return a.runCopyGroupDelete(ctx, g, rest)
	default:
		return fmt.Errorf("unknown copygroup subcommand %q (valid: list, create, delete)", sub)
	}
}

func (a *App) runCopyGroupList(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("copygroup list", `USAGE
  vspctl copygroup list -I <instance> [--name <copy_group>] [--with-pairs] [flags]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag    intFlag
		runUser     string
		name        string
		withPairs   bool
		localOnly   bool
		mrcf        bool
		concurrency int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&name, "name", "", "Optional copy group name filter")
	fs.BoolVar(&withPairs, "with-pairs", false, "Concurrently query pairdisplay per copy group for live pair counts/status")
	fs.BoolVar(&localOnly, "local", false, "Pass -l when using --with-pairs")
	fs.BoolVar(&mrcf, "mrcf", false, "Export HORCC_MRCF=1 when using --with-pairs")
	fs.IntVar(&concurrency, "concurrency", 0, "Worker pool size for --with-pairs")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	groups, err := client.GetCopyGroups(ctx, name)
	if err != nil {
		return err
	}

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

	if !withPairs {
		if p.Format == output.FormatJSON {
			return p.WriteJSON(groups)
		}
		if len(groups) == 0 {
			fmt.Fprintln(a.Stdout, "No copy groups found.")
			return nil
		}
		rows := make([][]string, 0, len(groups))
		for _, cg := range groups {
			rows = append(rows, []string{cg.CopyGroup, cg.DeviceGroup, dashIfEmpty(cg.MirrorID), dashIfEmpty(cg.JournalID), dashIfEmpty(cg.Serial)})
		}
		return p.WriteTable([]string{"COPY_GROUP", "DEVICE_GROUP", "MU#", "JID#", "SERIAL#"}, rows)
	}

	// Enrich distinct copy groups with live pair status concurrently.
	type cgStatus struct {
		cci.CopyGroupInfo
		PairCount int            `json:"pair_count"`
		Statuses  map[string]int `json:"statuses,omitempty"`
		PairError string         `json:"pair_error,omitempty"`
	}
	uniqueNames := make([]string, 0, len(groups))
	seen := make(map[string]struct{}, len(groups))
	for _, cg := range groups {
		if _, ok := seen[cg.CopyGroup]; !ok {
			seen[cg.CopyGroup] = struct{}{}
			uniqueNames = append(uniqueNames, cg.CopyGroup)
		}
	}

	type pairStat struct {
		count    int
		statuses map[string]int
		err      string
	}
	statsMap := make(map[string]pairStat, len(uniqueNames))
	if len(uniqueNames) > 0 {
		var mu sync.Mutex
		limit := concurrency
		if limit <= 0 {
			limit = min(8, max(2, runtime.NumCPU()))
		}
		workers := min(limit, len(uniqueNames))
		jobs := make(chan string, len(uniqueNames))
		for _, n := range uniqueNames {
			jobs <- n
		}
		close(jobs)

		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for cgName := range jobs {
					pairs, pErr := cci.ListPairs(ctx, client, cci.PairListOptions{
						Group:     cgName,
						LocalOnly: localOnly,
						MRCF:      mrcf,
					})
					st := pairStat{statuses: make(map[string]int)}
					if pErr != nil {
						st.err = pErr.Error()
					} else {
						st.count = len(pairs)
						for _, pr := range pairs {
							st.statuses[pr.Status]++
						}
					}
					mu.Lock()
					statsMap[cgName] = st
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
	}

	enriched := make([]cgStatus, 0, len(groups))
	for _, cg := range groups {
		st := statsMap[cg.CopyGroup]
		enriched = append(enriched, cgStatus{
			CopyGroupInfo: cg,
			PairCount:     st.count,
			Statuses:      st.statuses,
			PairError:     st.err,
		})
	}

	if p.Format == output.FormatJSON {
		return p.WriteJSON(enriched)
	}
	rows := make([][]string, 0, len(enriched))
	for _, e := range enriched {
		summary := "-"
		if e.PairError != "" {
			summary = p.Badge("ERROR")
		} else if len(e.Statuses) > 0 {
			parts := make([]string, 0, len(e.Statuses))
			for k, v := range e.Statuses {
				parts = append(parts, fmt.Sprintf("%s:%d", k, v))
			}
			slices.Sort(parts)
			summary = strings.Join(parts, " ")
		}
		rows = append(rows, []string{
			e.CopyGroup,
			e.DeviceGroup,
			dashIfEmpty(e.MirrorID),
			dashIfEmpty(e.JournalID),
			dashIfEmpty(e.Serial),
			strconv.Itoa(e.PairCount),
			summary,
		})
	}
	return p.WriteTable([]string{"COPY_GROUP", "DEVICE_GROUP", "MU#", "JID#", "SERIAL#", "PAIRS", "PAIR_STATUS"}, rows)
}

func (a *App) runCopyGroupCreate(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("copygroup create", `USAGE
  vspctl copygroup create -I <instance> --name <copy_group> --dg <dg1[,dg2]> [--mu <id>] [--jid <id>]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag  intFlag
		runUser   string
		name      string
		dgs       stringSliceFlag
		mirrorID  int
		journalID int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&name, "name", "", "Copy group name (required)")
	fs.Var(&dgs, "dg", "Device group name(s): 1 for TrueCopy/UR, 2 for ShadowImage (repeatable/comma-separated)")
	fs.IntVar(&mirrorID, "mu", -1, "Optional Mirror ID (-1 = omit)")
	fs.IntVar(&journalID, "jid", -1, "Optional Journal ID for UR (-1 = omit)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	if err := client.AddCopyGroup(ctx, name, dgs, mirrorID, journalID); err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{
			"copy_group":    name,
			"device_groups": dgs,
			"dry_run":       g.DryRun,
			"commands":      client.PlannedCommands(),
		})
	}
	if g.DryRun {
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}
	return p.WriteTable([]string{"COPY_GROUP", "DEVICE_GROUPS", "STATUS"}, [][]string{{name, strings.Join(dgs, ","), p.Badge("CREATED")}})
}

func (a *App) runCopyGroupDelete(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("copygroup delete", `USAGE
  vspctl copygroup delete -I <instance> --name <copy_group>`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
		name     string
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&name, "name", "", "Copy group name to delete (required)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	if err := client.DeleteCopyGroup(ctx, name); err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{"copy_group": name, "deleted": !g.DryRun, "dry_run": g.DryRun, "commands": client.PlannedCommands()})
	}
	if g.DryRun {
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}
	return p.WriteTable([]string{"COPY_GROUP", "STATUS"}, [][]string{{name, p.Badge("OK")}})
}

func (a *App) runDeviceGroup(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(a.Stdout, `USAGE
  vspctl devicegroup <subcommand> [flags]

SUBCOMMANDS
  list      List device groups or expand all member LDEVs concurrently [aliases: get, ls]
  add       Add an LDEV to a device group under a device name
  remove    Remove an LDEV from a device group [aliases: delete, rm]
`)
		return nil
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list", "get", "ls":
		return a.runDeviceGroupList(ctx, g, rest)
	case "add":
		return a.runDeviceGroupAdd(ctx, g, rest)
	case "remove", "delete", "rm":
		return a.runDeviceGroupRemove(ctx, g, rest)
	default:
		return fmt.Errorf("unknown devicegroup subcommand %q (valid: list, add, remove)", sub)
	}
}

func (a *App) runDeviceGroupList(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("devicegroup list", `USAGE
  vspctl devicegroup list -I <instance> [--name <device_group> | --expand] [flags]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag    intFlag
		runUser     string
		name        string
		expand      bool
		concurrency int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&name, "name", "", "Device group name to display member LDEVs for")
	fs.BoolVar(&expand, "expand", false, "Fetch member LDEVs for every device group concurrently")
	fs.IntVar(&concurrency, "concurrency", 0, "Parallel worker count when --expand is set")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	p := a.printer(g)

	if name != "" || expand {
		var members []cci.DeviceGroupMember
		if name != "" {
			members, err = client.GetDeviceGroupMembers(ctx, name)
		} else {
			members, err = client.GetAllDeviceGroupMembersConcurrent(ctx, concurrency)
		}
		if err != nil {
			return err
		}
		if g.DryRun {
			if p.Format == output.FormatJSON {
				return p.WriteJSON(map[string]any{"dry_run": true, "commands": client.PlannedCommands()})
			}
			for _, cmd := range client.PlannedCommands() {
				fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
			}
			return nil
		}
		if p.Format == output.FormatJSON {
			return p.WriteJSON(members)
		}
		if len(members) == 0 {
			fmt.Fprintln(a.Stdout, "No device group members found.")
			return nil
		}
		rows := make([][]string, 0, len(members))
		for _, m := range members {
			rows = append(rows, []string{m.DeviceGroup, m.DeviceName, m.LDEVHex, dashIfEmpty(m.LDEVColon), m.Serial})
		}
		return p.WriteTable([]string{"DEVICE_GROUP", "DEVICE_NAME", "LDEV", "CU:LDEV", "SERIAL#"}, rows)
	}

	groups, err := client.GetDeviceGroups(ctx)
	if err != nil {
		return err
	}
	if g.DryRun {
		if p.Format == output.FormatJSON {
			return p.WriteJSON(map[string]any{"dry_run": true, "commands": client.PlannedCommands()})
		}
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}
	if p.Format == output.FormatJSON {
		return p.WriteJSON(groups)
	}
	if len(groups) == 0 {
		fmt.Fprintln(a.Stdout, "No device groups found.")
		return nil
	}
	rows := make([][]string, 0, len(groups))
	for _, dg := range groups {
		rows = append(rows, []string{dg.DeviceGroup, dg.Serial})
	}
	return p.WriteTable([]string{"DEVICE_GROUP", "SERIAL#"}, rows)
}

func (a *App) runDeviceGroupAdd(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("devicegroup add", `USAGE
  vspctl devicegroup add -I <instance> --name <device_group> --dev <device_name> --ldev <id> [--count <n>]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
		dgName   string
		devName  string
		ldevSpec string
		count    int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&dgName, "name", "", "Device group name (required)")
	fs.StringVar(&devName, "dev", "", "Device / pair name to assign to the LDEV (required)")
	fs.StringVar(&ldevSpec, "ldev", "", "Target LDEV ID (0x1000, 10:00, 4096; required)")
	fs.IntVar(&count, "count", 1, "Number of consecutive LDEVs to add (-cnt)")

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
	if err := client.AddDeviceGroupMember(ctx, dgName, devName, id, count); err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{
			"device_group": dgName,
			"device_name":  devName,
			"ldev":         id.Hex(),
			"count":        count,
			"dry_run":      g.DryRun,
			"commands":     client.PlannedCommands(),
		})
	}
	if g.DryRun {
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}
	return p.WriteTable([]string{"DEVICE_GROUP", "DEVICE_NAME", "LDEV", "STATUS"}, [][]string{{dgName, devName, id.Hex(), p.Badge("OK")}})
}

func (a *App) runDeviceGroupRemove(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("devicegroup remove", `USAGE
  vspctl devicegroup remove -I <instance> --name <device_group> --ldev <id> [--count <n>]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
		dgName   string
		ldevSpec string
		count    int
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&dgName, "name", "", "Device group name (required)")
	fs.StringVar(&ldevSpec, "ldev", "", "Target LDEV ID to remove (0x1000, 10:00, 4096; required)")
	fs.IntVar(&count, "count", 1, "Number of consecutive LDEVs to remove (-cnt)")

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
	if err := client.DeleteDeviceGroupMember(ctx, dgName, id, count); err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{
			"device_group": dgName,
			"ldev":         id.Hex(),
			"removed":      !g.DryRun,
			"dry_run":      g.DryRun,
			"commands":     client.PlannedCommands(),
		})
	}
	if g.DryRun {
		for _, cmd := range client.PlannedCommands() {
			fmt.Fprintf(a.Stdout, "[%s] %s\n", p.Badge("DRY-RUN"), cmd)
		}
		return nil
	}
	return p.WriteTable([]string{"DEVICE_GROUP", "LDEV", "STATUS"}, [][]string{{dgName, id.Hex(), p.Badge("OK")}})
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
