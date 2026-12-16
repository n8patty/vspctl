package cli

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/horcm"
	"github.com/n8patty/vspctl/internal/output"
)

func (a *App) runHorcm(ctx context.Context, g GlobalFlags, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printHorcmHelp()
		return nil
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "init", "up", "create-start":
		return a.runHorcmInit(ctx, g, rest)
	case "audit", "status", "check":
		return a.runHorcmAudit(ctx, g, rest)
	case "start":
		return a.runHorcmLifecycle(ctx, g, "start", rest)
	case "stop", "shutdown":
		return a.runHorcmLifecycle(ctx, g, "stop", rest)
	case "restart":
		return a.runHorcmLifecycle(ctx, g, "restart", rest)
	default:
		return fmt.Errorf("unknown horcm subcommand %q (valid: init, audit, start, stop, restart)", sub)
	}
}

func (a *App) printHorcmHelp() {
	fmt.Fprint(a.Stdout, `USAGE
  vspctl horcm <subcommand> [flags]

SUBCOMMANDS
  init      Create horcm<N>.conf and start HORCM as user "dsan001" [aliases: up, create-start]
  audit     Audit horcm*.conf files and live /proc horcmd_* daemons [aliases: status, check]
  start     Start one or more HORCM instances as "dsan001"
  stop      Stop one or more HORCM instances as "dsan001" [alias: shutdown]
  restart   Restart one or more HORCM instances as "dsan001"

Run "vspctl horcm <subcommand> --help" for command flags and examples.
`)
}

func (a *App) runHorcmInit(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("horcm init", `USAGE
  vspctl horcm init -I <instance> (--cmd <dev> | --ipcmd <ip[:port]>) [flags]

DESCRIPTION
  Creates /etc/horcm<instance>.conf atomically with ownership set to "dsan001"
  (configurable via --user) and starts the HORCM daemon as "dsan001" in one command.
  Multiple --cmd or --ipcmd values are written on the same HORCM_CMD line as
  redundant alternate paths to the same VSP array (e.g., CTL1 + CTL2 on 5600H).

EXAMPLES
  vspctl horcm init -I 100 --ipcmd 10.20.30.40 --ipcmd 10.20.30.41
  vspctl horcm init -I 10 --cmd /dev/sdc --cmd /dev/sdd --port 11010
  vspctl horcm init -I 200 --ipcmd 10.20.30.50:31001 --dry-run`)

	bindGlobalFlags(fs, &g)

	var (
		instFlag          intFlag
		confDir           string
		monIP             string
		service           string
		poll              int
		monTimeout        int
		cmdDevs           stringSliceFlag
		ipCmds            stringSliceFlag
		ldevSpecs         stringSliceFlag
		instSpecs         stringSliceFlag
		runUser           string
		runGroup          string
		modeStr           string
		force             bool
		allowPortConflict bool
		noStart           bool
		verifyStart       bool
		verifyTimeout     time.Duration
	)

	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&confDir, "conf-dir", horcm.DefaultConfDir, "Directory for horcm<N>.conf")
	fs.StringVar(&monIP, "mon-ip", "localhost", "HORCM_MON IP address or hostname")
	fs.StringVar(&service, "port", "", "HORCM_MON UDP port or /etc/services name (default: 11000 + instance)")
	fs.StringVar(&service, "service", "", "Alias for --port")
	fs.IntVar(&poll, "poll", horcm.DefaultPoll, "HORCM_MON poll interval (10ms units)")
	fs.IntVar(&monTimeout, "mon-timeout", horcm.DefaultTimeout, "HORCM_MON timeout (10ms units)")
	fs.Var(&cmdDevs, "cmd", "In-band or raw HORCM_CMD device path (repeatable/comma-separated)")
	fs.Var(&ipCmds, "ipcmd", "Virtual IP command device host[:port] (auto-formats \\\\.\\IPCMD-<host>-31001; repeatable)")
	fs.Var(&ldevSpecs, "ldev", "Optional HORCM_LDEV entry: group:dev_name:serial:ldev_id[:mu] (repeatable)")
	fs.Var(&instSpecs, "peer", "Optional HORCM_INST peer entry: group:ip:service (repeatable)")
	fs.StringVar(&runUser, "user", horcm.DefaultUser, "OS user that owns horcm.conf and runs horcmstart.sh")
	fs.StringVar(&runGroup, "group", "", "Optional OS group for horcm.conf (defaults to user's primary group)")
	fs.StringVar(&modeStr, "mode", "0640", "Octal file permissions for horcm<N>.conf")
	fs.BoolVar(&force, "force", false, "Overwrite existing horcm<N>.conf if present")
	fs.BoolVar(&allowPortConflict, "allow-port-conflict", false, "Skip port/service collision check against other horcm files")
	fs.BoolVar(&noStart, "no-start", false, "Create horcm<N>.conf only; do not run horcmstart.sh")
	fs.BoolVar(&verifyStart, "verify", true, "Verify horcmd_<N> appears in /proc after startup")
	fs.DurationVar(&verifyTimeout, "verify-timeout", 5*time.Second, "Time to wait for horcmd_<N> verification")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if !instFlag.set {
		return fmt.Errorf("-I / --instance is required")
	}

	modeVal, err := strconv.ParseUint(modeStr, 8, 32)
	if err != nil {
		return fmt.Errorf("invalid octal --mode %q: %w", modeStr, err)
	}

	// Build HORCM_CMD paths: combine explicit --cmd and formatted --ipcmd into one HA unit line.
	unitPaths := make([]string, 0, len(cmdDevs)+len(ipCmds))
	unitPaths = append(unitPaths, cmdDevs...)
	for _, rawIP := range ipCmds {
		formatted, err := horcm.FormatIPCMD(rawIP)
		if err != nil {
			return err
		}
		unitPaths = append(unitPaths, formatted)
	}
	if len(unitPaths) == 0 {
		return fmt.Errorf("at least one --cmd or --ipcmd command device is required")
	}

	ldevs := make([]horcm.LDEVEntry, 0, len(ldevSpecs))
	for _, spec := range ldevSpecs {
		e, err := horcm.ParseLDEVSpec(spec)
		if err != nil {
			return err
		}
		ldevs = append(ldevs, e)
	}
	peers := make([]horcm.InstEntry, 0, len(instSpecs))
	for _, spec := range instSpecs {
		e, err := horcm.ParseInstSpec(spec)
		if err != nil {
			return err
		}
		peers = append(peers, e)
	}

	opts := horcm.InitOptions{
		Config: horcm.Config{
			Instance: instFlag.val,
			Mon: horcm.MonitorConfig{
				IPAddress: monIP,
				Service:   service,
				Poll:      poll,
				Timeout:   monTimeout,
			},
			CmdUnits: [][]string{unitPaths},
			LDEVs:    ldevs,
			Insts:    peers,
		},
		ConfDir:           confDir,
		FileMode:          os.FileMode(modeVal),
		User:              runUser,
		Group:             runGroup,
		ExecAs:            execx.ExecAsMode(g.ExecAs),
		Force:             force,
		AllowPortConflict: allowPortConflict,
		NoStart:           noStart,
		DryRun:            g.DryRun,
		VerifyStart:       verifyStart,
		VerifyTimeout:     verifyTimeout,
		ProcRoot:          a.ProcRoot,
	}

	res, err := horcm.InitAndStart(ctx, a.runner(g), opts)
	if err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(res)
	}

	if res.DryRun {
		fmt.Fprintf(a.Stdout, "[%s] Would write %s (owner=%s, mode=%s):\n", p.Badge("DRY-RUN"), res.ConfigPath, res.User, modeStr)
		fmt.Fprintln(a.Stdout, "------------------------------------------------------------")
		fmt.Fprint(a.Stdout, res.ConfigContent)
		fmt.Fprintln(a.Stdout, "------------------------------------------------------------")
		if !noStart {
			fmt.Fprintf(a.Stdout, "[%s] Would execute: %s\n", p.Badge("DRY-RUN"), res.StartCommand)
		}
		return nil
	}

	status := "CREATED"
	if res.Started {
		status = "RUNNING"
	}
	pidStr := "-"
	if res.PID > 0 {
		pidStr = strconv.Itoa(res.PID)
	}
	return p.WriteTable(
		[]string{"INSTANCE", "STATE", "CONFIG", "SERVICE", "USER", "PID"},
		[][]string{{
			strconv.Itoa(res.Instance),
			p.Badge(status),
			res.ConfigPath,
			res.Service,
			res.User,
			pidStr,
		}},
	)
}

func (a *App) runHorcmAudit(ctx context.Context, g GlobalFlags, args []string) error {
	fs := a.newFlagSet("horcm audit", `USAGE
  vspctl horcm audit [flags]

DESCRIPTION
  Audits all horcm*.conf files concurrently and cross-references live horcmd_*
  daemons directly from Linux /proc. Identifies running, stopped, orphaned, and
  invalid instances, user mismatches (expected "dsan001"), port collisions,
  missing /dev command devices, and stale sockets.

EXAMPLES
  vspctl horcm audit
  vspctl horcm audit --only stopped
  vspctl horcm audit --probe --json
  vspctl horcm audit --strict`)

	bindGlobalFlags(fs, &g)

	var (
		confDirs     stringSliceFlag
		expectedUser string
		only         string
		probe        bool
		probeTimeout time.Duration
		checkDevs    bool
		concurrency  int
		strict       bool
	)

	fs.Var(&confDirs, "conf-dir", "Directory containing horcm*.conf files (repeatable/comma-separated; default /etc)")
	fs.StringVar(&expectedUser, "user", horcm.DefaultUser, "Expected owner/runtime user (empty string disables user check)")
	fs.StringVar(&only, "only", "all", "Filter results: all, running, stopped, orphaned, issues")
	fs.BoolVar(&probe, "probe", false, "Run concurrent raidqry connectivity probes on running instances")
	fs.DurationVar(&probeTimeout, "probe-timeout", 5*time.Second, "Timeout per array connectivity probe")
	fs.BoolVar(&checkDevs, "check-devices", true, "Verify local /dev/* command device paths exist on host")
	fs.IntVar(&concurrency, "concurrency", 0, "Worker pool size (default: 2x CPU cores)")
	fs.BoolVar(&strict, "strict", false, "Exit with code 1 if any instance is stopped, orphaned, invalid, or has issues")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(confDirs) == 0 {
		confDirs = []string{horcm.DefaultConfDir}
	}

	report, err := horcm.Audit(ctx, horcm.AuditOptions{
		ConfDirs:     confDirs,
		ProcRoot:     a.ProcRoot,
		UDSDir:       a.UDSDir,
		ExpectedUser: expectedUser,
		ExecAs:       execx.ExecAsMode(g.ExecAs),
		CheckDevices: checkDevs,
		Probe:        probe,
		ProbeTimeout: probeTimeout,
		Concurrency:  concurrency,
		Only:         only,
		Runner:       a.runner(g),
	})
	if err != nil {
		return err
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		if err := p.WriteJSON(report); err != nil {
			return err
		}
	} else {
		headers := []string{"INST", "STATE", "PID", "USER", "SERVICE", "CMD_DEVS", "CONFIG", "ISSUES"}
		if probe {
			headers = []string{"INST", "STATE", "PID", "USER", "SERVICE", "ARRAY_SERIAL", "CMD_DEVS", "ISSUES"}
		}

		rows := make([][]string, 0, len(report.Entries))
		for _, e := range report.Entries {
			pidStr := "-"
			if e.PID > 0 {
				pidStr = strconv.Itoa(e.PID)
			}
			userStr := e.RunUser
			if userStr == "" {
				userStr = e.ConfigOwner
			}
			if userStr == "" {
				userStr = "-"
			}
			svc := e.Service
			if svc == "" {
				svc = "-"
			}
			cmdSummary := "-"
			if len(e.CmdDevices) == 1 {
				cmdSummary = e.CmdDevices[0]
			} else if len(e.CmdDevices) > 1 {
				cmdSummary = fmt.Sprintf("%s (+%d)", e.CmdDevices[0], len(e.CmdDevices)-1)
			}
			issuesStr := "-"
			if len(e.Issues) > 0 {
				issuesStr = strings.Join(e.Issues, "; ")
			}

			if probe {
				serial := "-"
				if e.ArraySerial != "" {
					serial = e.ArraySerial
				} else if e.ProbeOK != nil && !*e.ProbeOK {
					serial = p.Badge("FAILED")
				}
				rows = append(rows, []string{
					strconv.Itoa(e.Instance),
					p.Badge(e.State),
					pidStr,
					userStr,
					svc,
					serial,
					cmdSummary,
					issuesStr,
				})
			} else {
				cfgPath := e.ConfigPath
				if cfgPath == "" {
					cfgPath = "-"
				}
				rows = append(rows, []string{
					strconv.Itoa(e.Instance),
					p.Badge(e.State),
					pidStr,
					userStr,
					svc,
					cmdSummary,
					cfgPath,
					issuesStr,
				})
			}
		}

		if len(rows) == 0 {
			fmt.Fprintf(a.Stdout, "No HORCM instances matched filter %q in %s\n", only, strings.Join(report.ConfDirs, ", "))
		} else {
			if err := p.WriteTable(headers, rows); err != nil {
				return err
			}
		}

		fmt.Fprintf(a.Stdout, "\nSummary: total=%d running=%d stopped=%d orphaned=%d invalid=%d issues=%d port_conflicts=%d (scanned in %.2fms)\n",
			report.Summary.Total,
			report.Summary.Running,
			report.Summary.Stopped,
			report.Summary.Orphaned,
			report.Summary.Invalid,
			report.Summary.WithIssues,
			report.Summary.PortConflicts,
			report.ScanDurationMs,
		)
	}

	if strict && (report.Summary.Stopped > 0 || report.Summary.Orphaned > 0 || report.Summary.Invalid > 0 || report.Summary.WithIssues > 0) {
		return &ExitCodeError{Code: 1}
	}
	return nil
}

func (a *App) runHorcmLifecycle(ctx context.Context, g GlobalFlags, action string, args []string) error {
	fs := a.newFlagSet("horcm "+action, fmt.Sprintf(`USAGE
  vspctl horcm %s [flags] <instance> [instance ...]

DESCRIPTION
  %s one or more HORCM instances as user "dsan001" (configurable via --user).`, action, strings.ToUpper(action[:1])+action[1:]))

	bindGlobalFlags(fs, &g)

	var (
		confDir   string
		runUser   string
		forceKill bool
		instFlag  intFlag
	)
	bindInstanceFlag(fs, &instFlag)
	fs.StringVar(&confDir, "conf-dir", horcm.DefaultConfDir, "Directory containing horcm<N>.conf files")
	fs.StringVar(&runUser, "user", horcm.DefaultUser, "OS user to execute horcmstart.sh / horcmshutdown.sh")
	fs.BoolVar(&forceKill, "force-kill", false, "Send SIGTERM to hung horcmd if horcmshutdown.sh fails (stop/restart)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	var instances []int
	if instFlag.set {
		instances = append(instances, instFlag.val)
	}
	for _, tok := range fs.Args() {
		for _, part := range strings.Split(tok, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			v, err := strconv.Atoi(part)
			if err != nil || v < 0 || v > horcm.MaxInstance {
				return fmt.Errorf("invalid HORCM instance %q", part)
			}
			instances = append(instances, v)
		}
	}
	if len(instances) == 0 {
		return fmt.Errorf("specify at least one HORCM instance number (e.g., vspctl horcm %s 100)", action)
	}

	opts := horcm.LifecycleOptions{
		Instances: instances,
		ConfDir:   confDir,
		User:      runUser,
		ExecAs:    execx.ExecAsMode(g.ExecAs),
		ForceKill: forceKill,
		DryRun:    g.DryRun,
		ProcRoot:  a.ProcRoot,
	}

	var results []horcm.LifecycleResult
	switch action {
	case "start":
		results = horcm.Start(ctx, a.runner(g), opts)
	case "stop":
		results = horcm.Stop(ctx, a.runner(g), opts)
	case "restart":
		stopRes := horcm.Stop(ctx, a.runner(g), opts)
		startRes := horcm.Start(ctx, a.runner(g), opts)
		results = append(stopRes, startRes...)
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		if err := p.WriteJSON(results); err != nil {
			return err
		}
	} else {
		rows := make([][]string, 0, len(results))
		for _, r := range results {
			st := "OK"
			if r.DryRun {
				st = "DRY-RUN"
			} else if !r.Success {
				st = "FAILED"
			}
			detail := r.Command
			if r.Error != "" {
				detail = r.Error
			}
			rows = append(rows, []string{
				strconv.Itoa(r.Instance),
				r.Action,
				r.User,
				p.Badge(st),
				detail,
			})
		}
		if err := p.WriteTable([]string{"INST", "ACTION", "USER", "STATUS", "DETAIL"}, rows); err != nil {
			return err
		}
	}

	for _, r := range results {
		if !r.Success {
			// On restart, an initial stop failure is expected if the instance was already stopped;
			// only fail the command if the start phase failed.
			if action == "restart" && r.Action == "stop" {
				continue
			}
			return &ExitCodeError{Code: 1}
		}
	}
	return nil
}
