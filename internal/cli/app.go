package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/n8patty/vspctl/internal/cci"
	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/horcm"
	"github.com/n8patty/vspctl/internal/output"
)

// Build metadata injected via -ldflags at build time.
var (
	Version = "1.0.0"
	Commit  = "dev"
)

// ExitCodeError carries an explicit CLI exit code without printing duplicate messages.
type ExitCodeError struct {
	Code int
	Err  error
}

func (e *ExitCodeError) Error() string {
	if e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *ExitCodeError) Unwrap() error {
	return e.Err
}

// GlobalFlags holds flags accepted across commands.
type GlobalFlags struct {
	JSON    bool
	DryRun  bool
	Verbose bool
	NoColor bool
	Timeout time.Duration
	ExecAs  string
}

// App encapsulates dependencies for testable CLI execution.
type App struct {
	Stdout   io.Writer
	Stderr   io.Writer
	Runner   execx.Runner
	Env      func(string) string
	ProcRoot string // Defaults to /proc; overridable in tests.
	UDSDir   string // Defaults to /HORCM/.uds; overridable in tests.
}

// NewApp returns an App wired to real OS I/O and command execution.
func NewApp() *App {
	return &App{
		Stdout:   os.Stdout,
		Stderr:   os.Stderr,
		Env:      os.Getenv,
		ProcRoot: horcm.DefaultProcRoot,
		UDSDir:   horcm.DefaultUDSDir,
	}
}

func (a *App) runner(g GlobalFlags) execx.Runner {
	if a.Runner != nil {
		return a.Runner
	}
	return execx.NewOSRunner(g.Verbose, a.Stderr)
}

func (a *App) printer(g GlobalFlags) *output.Printer {
	return output.NewPrinter(a.Stdout, a.Stderr, g.JSON, g.NoColor)
}

func (a *App) envLookup(key string) string {
	if a.Env != nil {
		return a.Env(key)
	}
	return os.Getenv(key)
}

func (a *App) newCCIClient(g GlobalFlags, instance int, runUser string) *cci.Client {
	return cci.NewClient(cci.ClientConfig{
		Runner:   a.runner(g),
		Instance: instance,
		User:     runUser,
		ExecAs:   execx.ExecAsMode(g.ExecAs),
		Timeout:  g.Timeout,
		DryRun:   g.DryRun,
	})
}

// Run parses top-level arguments and dispatches to the matching command handler.
func (a *App) Run(ctx context.Context, args []string) int {
	g := GlobalFlags{
		Timeout: 60 * time.Second,
		ExecAs:  string(execx.ExecAsAuto),
	}

	// Parse leading global flags before the first subcommand.
	rest, helpRequested, err := parseLeadingGlobalFlags(args, &g)
	if err != nil {
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 2
	}
	if helpRequested || len(rest) == 0 {
		a.printRootHelp()
		return 0
	}

	cmd := rest[0]
	subArgs := rest[1:]

	var runErr error
	switch cmd {
	case "horcm":
		runErr = a.runHorcm(ctx, g, subArgs)
	case "ldev":
		runErr = a.runLDEV(ctx, g, subArgs)
	case "clone":
		// Convenient top-level alias for `vspctl ldev clone`.
		runErr = a.runLDEVClone(ctx, g, subArgs)
	case "snapshot", "snap", "snapshots":
		runErr = a.runSnapshot(ctx, g, subArgs)
	case "pair", "pairs", "tc":
		runErr = a.runPair(ctx, g, subArgs)
	case "copygroup", "copy-group", "copy_grp", "cg":
		runErr = a.runCopyGroup(ctx, g, subArgs)
	case "devicegroup", "device-group", "device_grp", "dg":
		runErr = a.runDeviceGroup(ctx, g, subArgs)
	case "pool", "pools":
		runErr = a.runPool(ctx, g, subArgs)
	case "hostgroup", "hg":
		runErr = a.runHostGroup(ctx, g, subArgs)
	case "array":
		runErr = a.runArray(ctx, g, subArgs)
	case "version", "-v", "--version":
		runErr = a.runVersion(g)
	case "help", "-h", "--help":
		a.printRootHelp()
		return 0
	default:
		fmt.Fprintf(a.Stderr, "error: unknown command %q\n\n", cmd)
		a.printRootHelp()
		return 2
	}

	if runErr != nil {
		if errors.Is(runErr, flag.ErrHelp) {
			return 0
		}
		var codeErr *ExitCodeError
		if errors.As(runErr, &codeErr) {
			if codeErr.Err != nil {
				fmt.Fprintf(a.Stderr, "error: %v\n", codeErr.Err)
			}
			return codeErr.Code
		}
		fmt.Fprintf(a.Stderr, "error: %v\n", runErr)
		return 1
	}
	return 0
}

func (a *App) runVersion(g GlobalFlags) error {
	r := a.runner(g)
	bins := []string{"raidcom", "horcmstart.sh", "horcmshutdown.sh", "paircreate", "pairsplit", "pairresync", "pairevtwait", "pairdisplay", "raidqry"}
	found := make(map[string]string, len(bins))
	for _, b := range bins {
		if p, err := r.LookPath(b); err == nil {
			found[b] = p
		} else {
			found[b] = "not found"
		}
	}

	p := a.printer(g)
	if p.Format == output.FormatJSON {
		return p.WriteJSON(map[string]any{
			"version":   Version,
			"commit":    Commit,
			"go":        runtime.Version(),
			"os_arch":   runtime.GOOS + "/" + runtime.GOARCH,
			"cci_tools": found,
		})
	}

	fmt.Fprintf(a.Stdout, "vspctl %s (%s) built with %s (%s/%s)\n\n", Version, Commit, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	rows := make([][]string, 0, len(bins))
	for _, b := range bins {
		rows = append(rows, []string{b, found[b]})
	}
	return p.WriteTable([]string{"CCI_BINARY", "PATH"}, rows)
}

func (a *App) printRootHelp() {
	fmt.Fprint(a.Stdout, `vspctl — High-performance CLI for Hitachi VSP Block Storage (5600H / CCI / HORCM)

USAGE
  vspctl [global flags] <command> <subcommand> [flags]

COMMANDS
  horcm       Manage and audit HORCM configurations and daemons
    init        Create horcm<N>.conf and start HORCM as user "dsan001"
    audit       Audit horcm*.conf files vs live /proc horcmd_* daemons
    start       Start one or more HORCM instances as "dsan001"
    stop        Stop one or more HORCM instances as "dsan001"
    restart     Restart one or more HORCM instances as "dsan001"

  ldev        Provision, modify, inspect, map, and clone LDEVs
    create      Create, name, and enable dedupe/compression in one command
    clone       Clone and split an LDEV (Thin Image or ShadowImage)
    get         Inspect one or more LDEVs concurrently
    modify      Rename, adjust capacity saving, or expand an LDEV
    delete      Safely delete an LDEV (with optional LUN unmap)
    map         Map an LDEV to one or more ports / host groups
    unmap       Unmap an LDEV from one or more ports / host groups

  clone       Shortcut for "vspctl ldev clone"

  snapshot    Manage Thin Image Advanced & immutable Safe Snap snapshots [aliases: snap, snapshots]
    create      Take a TIA S-VOL-less or immutable Safe Snap snapshot (--immutable / --retention)
    list        List snapshots with TIA & Safe Snap retention details (concurrent multi-LDEV)
    groups      Summarize all snapshot groups (counts, immutability, max retention)
    restore     Restore P-VOL(s) from a split (PSUS) snapshot or snapshot group
    retain      Lock or extend Safe Snap immutable retention period (hours/days/weeks)
    resync      Resynchronize a non-immutable snapshot back to PAIR
    map         Attach an S-VOL (or auto-create DRS S-VOL) to a TIA S-VOL-less snapshot
    unmap       Detach an S-VOL from a snapshot
    delete      Delete a snapshot or snapshot group (fails fast if immutable)

  pair        Manage TrueCopy & replication pairs [aliases: pairs, tc]
    create      Create a TrueCopy pair (auto-create remote S-VOL, MU# checks, optional --split)
    list        View pairs for a group, LDEV, or all groups concurrently
    split       Suspend/split a pair to PSUS (or --simplex to SMPL)
    resync      Resynchronize a suspended pair back to PAIR (supports --swaps)
    delete      Delete/unpair a replication pair to SMPL
    rename      Rename a pair in array device group(s) (lockstep) or horcm.conf

  copygroup   Manage array copy groups [aliases: cg, copy-group]
    list        List copy groups (optionally enriched with live pair status)
    create      Create a copy group binding 1 (TC/UR) or 2 (SI) device groups
    delete      Delete a copy group

  devicegroup Manage array device groups [aliases: dg, device-group]
    list        List device groups or members (supports --expand concurrently)
    add         Add an LDEV to a device group under a device name
    remove      Remove an LDEV from a device group

  pool        Inspect DP/HTI pools (list)
  hostgroup   Inspect host groups and LUN mappings (list, luns) [alias: hg]
  array       Inspect storage arrays and manage CCI sessions (info, login, logout)
  version     Show build info and verify Hitachi CCI binary paths

GLOBAL FLAGS
  --json               Output machine-readable JSON
  --dry-run            Preview generated configs and exact CCI commands without executing
  --verbose            Log every executed command to stderr
  --no-color           Disable ANSI color badges
  --timeout <dur>      Per-command timeout (default: 60s)
  --exec-as <mode>     Privilege switch mode: auto, direct, cred, sudo, su (default: auto)

EXAMPLES
  # Create /etc/horcm100.conf for VSP 5600H IP command devices and start as dsan001
  vspctl horcm init -I 100 --ipcmd 10.20.30.40 --ipcmd 10.20.30.41

  # Audit all HORCM configs and running daemons (plus optional array probe)
  vspctl horcm audit --probe

  # Create a 500G LDEV, name it, and enable dedupe + compression inline
  vspctl ldev create -I 100 --pool 0 --ldev 0x1000 --size 500G \
    --name prod_db_01 --dedupe --compression --saving-mode inline

  # Clone and split LDEV 0x1000 onto an auto-created matching target volume
  vspctl ldev clone -I 100 --source 0x1000 --create-target --snap-pool 1 \
    --target-name prod_db_01_clone --full-clone

  # Take a 7-day immutable Thin Image Advanced (S-VOL-less) snapshot of 0x1000
  vspctl snapshot create -I 100 --ldev 0x1000 --group prod_imm_daily --immutable --retention 7d

Run "vspctl <command> --help" or "vspctl <command> <subcommand> --help" for details.
`)
}

// parseLeadingGlobalFlags consumes global flags appearing before the subcommand.
func parseLeadingGlobalFlags(args []string, g *GlobalFlags) ([]string, bool, error) {
	i := 0
	for i < len(args) {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}
		if arg == "--" {
			i++
			break
		}
		switch {
		case arg == "-h" || arg == "--help":
			return nil, true, nil
		case arg == "--json":
			g.JSON = true
			i++
		case arg == "--dry-run":
			g.DryRun = true
			i++
		case arg == "--verbose" || arg == "-v":
			if i == 0 && arg == "-v" && len(args) == 1 {
				return args, false, nil
			}
			g.Verbose = true
			i++
		case arg == "--no-color":
			g.NoColor = true
			i++
		case arg == "--timeout" || strings.HasPrefix(arg, "--timeout="):
			val, next, err := consumeFlagValue(args, i, "--timeout")
			if err != nil {
				return nil, false, err
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				return nil, false, fmt.Errorf("invalid --timeout %q (must be a positive duration, e.g. 60s)", val)
			}
			g.Timeout = d
			i = next
		case arg == "--exec-as" || strings.HasPrefix(arg, "--exec-as="):
			val, next, err := consumeFlagValue(args, i, "--exec-as")
			if err != nil {
				return nil, false, err
			}
			g.ExecAs = val
			i = next
		default:
			// Unknown leading flag: let subcommand or version handle if applicable.
			if arg == "--version" {
				return args[i:], false, nil
			}
			return nil, false, fmt.Errorf("unknown global flag %q", arg)
		}
	}
	return args[i:], false, nil
}

func consumeFlagValue(args []string, idx int, name string) (string, int, error) {
	if strings.HasPrefix(args[idx], name+"=") {
		return strings.TrimPrefix(args[idx], name+"="), idx + 1, nil
	}
	if idx+1 >= len(args) {
		return "", idx, fmt.Errorf("flag %s requires a value", name)
	}
	return args[idx+1], idx + 2, nil
}

func bindGlobalFlags(fs *flag.FlagSet, g *GlobalFlags) {
	fs.BoolVar(&g.JSON, "json", g.JSON, "Output machine-readable JSON")
	fs.BoolVar(&g.DryRun, "dry-run", g.DryRun, "Preview actions and CCI commands without executing")
	fs.BoolVar(&g.Verbose, "verbose", g.Verbose, "Log executed commands to stderr")
	fs.BoolVar(&g.NoColor, "no-color", g.NoColor, "Disable ANSI color output")
	fs.DurationVar(&g.Timeout, "timeout", g.Timeout, "Per-command timeout")
	fs.StringVar(&g.ExecAs, "exec-as", g.ExecAs, "Privilege switch mode (auto|direct|cred|sudo|su)")
}

// newFlagSet builds a FlagSet that outputs help to App.Stderr and does not os.Exit.
func (a *App) newFlagSet(name string, usageHeader string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.Usage = func() {
		fmt.Fprintf(a.Stderr, "%s\n\nFLAGS:\n", usageHeader)
		fs.PrintDefaults()
	}
	return fs
}

// stringSliceFlag collects repeatable or comma-separated string flag values.
type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	for _, part := range strings.Split(val, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

// intFlag tracks whether an integer flag was explicitly provided on the command line.
type intFlag struct {
	val int
	set bool
}

func (f *intFlag) String() string {
	if !f.set {
		return ""
	}
	return fmt.Sprintf("%d", f.val)
}

func (f *intFlag) Set(s string) error {
	trimmed := strings.TrimSpace(s)
	v, err := strconv.Atoi(trimmed)
	if err != nil {
		return fmt.Errorf("invalid integer %q", s)
	}
	if v < 0 || v > horcm.MaxInstance {
		return fmt.Errorf("instance %d out of valid range (0..%d)", v, horcm.MaxInstance)
	}
	f.val = v
	f.set = true
	return nil
}

func bindInstanceFlag(fs *flag.FlagSet, inst *intFlag) {
	fs.Var(inst, "I", "HORCM instance number (or HORCMINST env var)")
	fs.Var(inst, "instance", "HORCM instance number (alias for -I)")
}
