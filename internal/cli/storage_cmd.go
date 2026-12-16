package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/n8patty/vspctl/internal/cci"
	"github.com/n8patty/vspctl/internal/horcm"
	"github.com/n8patty/vspctl/internal/output"
)

func (a *App) runPool(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprint(a.Stdout, "USAGE\n  vspctl pool list -I <instance> [flags]\n")
		return nil
	}
	rest := args
	if len(args) > 0 && (args[0] == "list" || args[0] == "ls" || args[0] == "get") {
		rest = args[1:]
	}

	fs := a.newFlagSet("pool list", `USAGE
  vspctl pool list -I <instance> [flags]

DESCRIPTION
  Lists Hitachi DP / Thin Image pools with utilization, capacity, and volume counts.`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")

	if err := fs.Parse(rest); err != nil {
		return err
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	pools, err := client.GetPools(ctx)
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
		return p.WriteJSON(pools)
	}

	rows := make([][]string, 0, len(pools))
	for _, pool := range pools {
		name := pool.PoolName
		if name == "" {
			name = "-"
		}
		rows = append(rows, []string{
			strconv.Itoa(pool.PoolID),
			name,
			pool.PoolType,
			p.Badge(pool.Status),
			fmt.Sprintf("%d%%", pool.UsedPercent),
			fmt.Sprintf("%.2f TiB", float64(pool.AvailMB)/(1024.0*1024.0)),
			fmt.Sprintf("%.2f TiB", float64(pool.TotalMB)/(1024.0*1024.0)),
			strconv.Itoa(pool.VolCount),
		})
	}
	return p.WriteTable([]string{"PID", "NAME", "TYPE", "STATUS", "USED%", "AVAIL", "TOTAL", "VOLS"}, rows)
}

func (a *App) runHostGroup(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(a.Stdout, `USAGE
  vspctl hostgroup <subcommand> [flags]

SUBCOMMANDS
  list    List host groups on one or more ports
  luns    List LUN mappings for a port and host group
`)
		return nil
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list", "ls", "get":
		return a.runHostGroupList(ctx, g, rest)
	case "luns", "lun":
		return a.runHostGroupLUNs(ctx, g, rest)
	default:
		return fmt.Errorf("unknown hostgroup subcommand %q (valid: list, luns)", sub)
	}
}

func (a *App) runHostGroupList(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("hostgroup list", `USAGE
  vspctl hostgroup list -I <instance> --port <CL1-A[,CL2-A]> [flags]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
		ports    stringSliceFlag
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.Var(&ports, "port", "Port(s) to query (repeatable/comma-separated, e.g., CL1-A,CL2-A)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(ports) == 0 {
		return fmt.Errorf("at least one --port is required (e.g., --port CL1-A)")
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)

	// Query multiple ports concurrently for speed.
	type portResult struct {
		groups []cci.HostGroupInfo
		err    error
	}
	resList := make([]portResult, len(ports))
	var wg sync.WaitGroup
	wg.Add(len(ports))
	for i, port := range ports {
		go func(idx int, portName string) {
			defer wg.Done()
			groups, err := client.GetHostGroups(ctx, portName)
			resList[idx] = portResult{groups: groups, err: err}
		}(i, port)
	}
	wg.Wait()

	var all []cci.HostGroupInfo
	for i, r := range resList {
		if r.err != nil {
			return fmt.Errorf("port %s: %w", ports[i], r.err)
		}
		all = append(all, r.groups...)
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
		return p.WriteJSON(all)
	}

	rows := make([][]string, 0, len(all))
	for _, hg := range all {
		rows = append(rows, []string{hg.Port, hg.GID, hg.GroupName, hg.Serial, hg.HostMode, hg.Options})
	}
	return p.WriteTable([]string{"PORT", "GID", "GROUP_NAME", "SERIAL", "HOST_MODE", "OPTIONS"}, rows)
}

func (a *App) runHostGroupLUNs(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("hostgroup luns", `USAGE
  vspctl hostgroup luns -I <instance> --port <CL1-A> --hg <group_name> [flags]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag  intFlag
		runUser   string
		port      string
		hostGroup string
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")
	fs.StringVar(&port, "port", "", "Port name (e.g., CL1-A)")
	fs.StringVar(&hostGroup, "hg", "", "Host group name")
	fs.StringVar(&hostGroup, "host-group", "", "Alias for --hg")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if port == "" {
		return fmt.Errorf("--port is required")
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	luns, err := client.GetLUNs(ctx, port, hostGroup)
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
		return p.WriteJSON(luns)
	}

	rows := make([][]string, 0, len(luns))
	for _, l := range luns {
		rows = append(rows, []string{l.Port, l.GID, strconv.Itoa(l.LUN), l.LDEV, l.HostMode, l.Serial})
	}
	return p.WriteTable([]string{"PORT", "GID", "LUN", "LDEV", "HOST_MODE", "SERIAL"}, rows)
}

func (a *App) runArray(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(a.Stdout, `USAGE
  vspctl array <subcommand> [flags]

SUBCOMMANDS
  info      Show array serial, microcode, cache, and HORCM version (one or --all running instances)
  login     Authenticate a CCI session (raidcom -login)
  logout    End a CCI session (raidcom -logout)
`)
		return nil
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "info", "status":
		return a.runArrayInfo(ctx, g, rest)
	case "login":
		return a.runArrayLogin(ctx, g, rest)
	case "logout":
		return a.runArrayLogout(ctx, g, rest)
	default:
		return fmt.Errorf("unknown array subcommand %q (valid: info, login, logout)", sub)
	}
}

func (a *App) runArrayInfo(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("array info", `USAGE
  vspctl array info -I <instance> [flags]
  vspctl array info --all [flags]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
		all      bool
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidqry as")
	fs.BoolVar(&all, "all", false, "Query all currently running HORCM instances concurrently")

	if err := fs.Parse(args); err != nil {
		return err
	}

	var instances []int
	if all {
		procs, err := horcm.ScanProcesses(a.ProcRoot)
		if err != nil {
			return err
		}
		seen := make(map[int]struct{}, len(procs))
		for _, pr := range procs {
			if _, ok := seen[pr.Instance]; !ok {
				seen[pr.Instance] = struct{}{}
				instances = append(instances, pr.Instance)
			}
		}
		if len(instances) == 0 {
			return fmt.Errorf("no running horcmd_* daemons found in %s", a.ProcRoot)
		}
	} else {
		inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
		if err != nil {
			return err
		}
		instances = []int{inst}
	}

	type infoRes struct {
		info cci.SystemInfo
		err  error
	}
	out := make([]infoRes, len(instances))
	var wg sync.WaitGroup
	wg.Add(len(instances))
	for i, inst := range instances {
		go func(idx, id int) {
			defer wg.Done()
			c := a.newCCIClient(g, id, runUser)
			info, err := c.GetSystemInfo(ctx)
			out[idx] = infoRes{info: info, err: err}
		}(i, inst)
	}
	wg.Wait()

	var infos []cci.SystemInfo
	for _, r := range out {
		if r.err != nil {
			if len(instances) == 1 {
				return r.err
			}
			fmt.Fprintf(a.Stderr, "warn: instance %d: %v\n", r.info.Instance, r.err)
			continue
		}
		infos = append(infos, r.info)
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(infos)
	}

	rows := make([][]string, 0, len(infos))
	for _, info := range infos {
		rows = append(rows, []string{
			strconv.Itoa(info.Instance),
			info.Serial,
			info.MicroVersion,
			info.HORCMVersion,
			fmt.Sprintf("%d GB", info.CacheMB/1024),
			info.Hostname,
		})
	}
	return p.WriteTable([]string{"INST", "SERIAL#", "MICRO_VER", "HORCM_VER", "CACHE", "HOST"}, rows)
}

func (a *App) runArrayLogin(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("array login", `USAGE
  vspctl array login -I <instance> --array-user <username> [--password-env VSP_PASSWORD]`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag    intFlag
		runUser     string
		arrayUser   string
		passwordEnv string
		password    string
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as (e.g. dsan001)")
	fs.StringVar(&arrayUser, "array-user", "", "Hitachi VSP storage administrator username (required)")
	fs.StringVar(&passwordEnv, "password-env", "VSP_PASSWORD", "Environment variable containing the array password")
	fs.StringVar(&password, "password", "", "Array password (prefer --password-env to avoid shell history exposure)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(arrayUser) == "" {
		return fmt.Errorf("--array-user is required")
	}
	if password == "" && passwordEnv != "" {
		password = a.envLookup(passwordEnv)
	}

	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	if err := client.Login(ctx, arrayUser, password); err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{"instance": inst, "array_user": arrayUser, "logged_in": !g.DryRun, "dry_run": g.DryRun})
	}
	fmt.Fprintf(a.Stdout, "[%s] Authenticated instance %d as %s\n", p.Badge("OK"), inst, arrayUser)
	return nil
}

func (a *App) runArrayLogout(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("array logout", `USAGE
  vspctl array logout -I <instance>`)
	bindGlobalFlags(fs, &g)

	var (
		instFlag intFlag
		runUser  string
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&runUser, "user", "", "Optional OS user to run raidcom as")

	if err := fs.Parse(args); err != nil {
		return err
	}
	inst, err := cci.ResolveInstance(instFlag.val, instFlag.set, a.envLookup)
	if err != nil {
		return err
	}

	client := a.newCCIClient(g, inst, runUser)
	if err := client.Logout(ctx); err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{"instance": inst, "logged_out": !g.DryRun, "dry_run": g.DryRun})
	}
	fmt.Fprintf(a.Stdout, "[%s] Logged out instance %d\n", p.Badge("OK"), inst)
	return nil
}
