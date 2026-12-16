package horcm

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
)

// InitOptions configures creating a horcm<N>.conf file and starting it as User.
type InitOptions struct {
	Config            Config
	ConfDir           string
	FileMode          os.FileMode
	User              string
	Group             string
	ExecAs            execx.ExecAsMode
	Force             bool
	AllowPortConflict bool
	NoStart           bool
	DryRun            bool
	VerifyStart       bool
	VerifyTimeout     time.Duration
	ProcRoot          string
}

// InitResult reports the outcome of horcm init.
type InitResult struct {
	Instance      int    `json:"instance"`
	ConfigPath    string `json:"config_path"`
	User          string `json:"user"`
	Service       string `json:"service"`
	Written       bool   `json:"written"`
	Started       bool   `json:"started"`
	Verified      bool   `json:"verified"`
	PID           int    `json:"pid,omitempty"`
	DryRun        bool   `json:"dry_run,omitempty"`
	ConfigContent string `json:"config_content,omitempty"`
	StartCommand  string `json:"start_command,omitempty"`
	StartOutput   string `json:"start_output,omitempty"`
}

// InitAndStart validates, writes horcm<N>.conf (owned by User, default dsan001),
// and starts the HORCM daemon as User in a single atomic workflow.
func InitAndStart(ctx context.Context, runner execx.Runner, opts InitOptions) (*InitResult, error) {
	if opts.User == "" {
		opts.User = DefaultUser
	}
	if opts.ConfDir == "" {
		opts.ConfDir = DefaultConfDir
	}
	if opts.FileMode == 0 {
		opts.FileMode = 0o640
	}
	if opts.VerifyTimeout <= 0 {
		opts.VerifyTimeout = 5 * time.Second
	}

	cfg := opts.Config
	if cfg.Mon.IPAddress == "" {
		cfg.Mon.IPAddress = "localhost"
	}
	if cfg.Mon.Service == "" {
		cfg.Mon.Service = strconv.Itoa(DefaultBasePort + cfg.Instance)
	}
	if cfg.Mon.Poll <= 0 {
		cfg.Mon.Poll = DefaultPoll
	}
	if cfg.Mon.Timeout <= 0 {
		cfg.Mon.Timeout = DefaultTimeout
	}

	confPath := cfg.Path
	if confPath == "" {
		confPath = DefaultConfPath(opts.ConfDir, cfg.Instance)
	}
	cfg.Path = confPath

	rendered, err := Render(cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid HORCM config: %w", err)
	}

	// Refuse to overwrite an existing config unless --force was requested.
	if !opts.Force && !opts.DryRun {
		if _, err := os.Stat(confPath); err == nil {
			return nil, fmt.Errorf("config file %s already exists (use --force to overwrite)", confPath)
		}
	}

	// Guard against port/service collisions with sibling horcm*.conf files.
	if !opts.AllowPortConflict {
		if otherInst, otherPath, conflict := FindServiceConflict(opts.ConfDir, cfg.Mon.Service, cfg.Instance); conflict {
			return nil, fmt.Errorf("service/port %q is already used by instance %d (%s); choose another --port or pass --allow-port-conflict",
				cfg.Mon.Service, otherInst, otherPath)
		}
	}

	startSpec := buildStartSpec(cfg.Instance, confPath, opts.User, opts.ExecAs)

	res := &InitResult{
		Instance:      cfg.Instance,
		ConfigPath:    confPath,
		User:          opts.User,
		Service:       cfg.Mon.Service,
		DryRun:        opts.DryRun,
		ConfigContent: rendered,
		StartCommand:  startSpec.FormatCommand(),
	}

	if opts.DryRun {
		return res, nil
	}

	if err := WriteAtomic(confPath, rendered, opts.FileMode, opts.User, opts.Group); err != nil {
		return res, err
	}
	res.Written = true

	if opts.NoStart {
		return res, nil
	}

	runRes, err := runner.Run(ctx, startSpec)
	res.StartOutput = runRes.Stdout
	if err != nil {
		return res, fmt.Errorf("start HORCM instance %d as %s: %w", cfg.Instance, opts.User, err)
	}
	res.Started = true

	if opts.VerifyStart {
		if p, ok := waitForDaemon(ctx, opts.ProcRoot, cfg.Instance, opts.VerifyTimeout); ok {
			res.Verified = true
			res.PID = p.PID
		}
	}

	return res, nil
}

// LifecycleOptions configures horcm start/stop/restart operations.
type LifecycleOptions struct {
	Instances []int
	ConfDir   string
	User      string
	ExecAs    execx.ExecAsMode
	ForceKill bool
	DryRun    bool
	ProcRoot  string
}

// LifecycleResult reports the result for a single HORCM instance action.
type LifecycleResult struct {
	Instance int    `json:"instance"`
	Action   string `json:"action"`
	User     string `json:"user"`
	Command  string `json:"command"`
	Success  bool   `json:"success"`
	DryRun   bool   `json:"dry_run,omitempty"`
	Output   string `json:"output,omitempty"`
	Error    string `json:"error,omitempty"`
}

// Start launches one or more HORCM instances as User (default dsan001).
func Start(ctx context.Context, runner execx.Runner, opts LifecycleOptions) []LifecycleResult {
	if opts.User == "" {
		opts.User = DefaultUser
	}
	if opts.ConfDir == "" {
		opts.ConfDir = DefaultConfDir
	}

	results := make([]LifecycleResult, 0, len(opts.Instances))
	for _, inst := range opts.Instances {
		confPath := DefaultConfPath(opts.ConfDir, inst)
		spec := buildStartSpec(inst, confPath, opts.User, opts.ExecAs)
		lr := LifecycleResult{
			Instance: inst,
			Action:   "start",
			User:     opts.User,
			Command:  spec.FormatCommand(),
			DryRun:   opts.DryRun,
		}
		if opts.DryRun {
			lr.Success = true
			results = append(results, lr)
			continue
		}
		out, err := runner.Run(ctx, spec)
		lr.Output = out.Stdout
		if err != nil {
			lr.Error = err.Error()
		} else {
			lr.Success = true
		}
		results = append(results, lr)
	}
	return results
}

// Stop gracefully shuts down one or more HORCM instances using horcmshutdown.sh,
// optionally falling back to SIGTERM/SIGKILL if ForceKill is true.
func Stop(ctx context.Context, runner execx.Runner, opts LifecycleOptions) []LifecycleResult {
	if opts.User == "" {
		opts.User = DefaultUser
	}
	if opts.ConfDir == "" {
		opts.ConfDir = DefaultConfDir
	}

	results := make([]LifecycleResult, 0, len(opts.Instances))
	for _, inst := range opts.Instances {
		confPath := DefaultConfPath(opts.ConfDir, inst)
		spec := buildStopSpec(inst, confPath, opts.User, opts.ExecAs)
		lr := LifecycleResult{
			Instance: inst,
			Action:   "stop",
			User:     opts.User,
			Command:  spec.FormatCommand(),
			DryRun:   opts.DryRun,
		}
		if opts.DryRun {
			lr.Success = true
			results = append(results, lr)
			continue
		}
		out, err := runner.Run(ctx, spec)
		lr.Output = out.Stdout
		if err != nil {
			if opts.ForceKill {
				if killErr := forceKillInstance(opts.ProcRoot, inst); killErr == nil {
					lr.Success = true
					lr.Output = "killed hung horcmd process after shutdown error"
					results = append(results, lr)
					continue
				}
			}
			lr.Error = err.Error()
		} else {
			lr.Success = true
		}
		results = append(results, lr)
	}
	return results
}

// Restart stops and starts one or more HORCM instances as User (default dsan001).
// Stop errors on already-stopped instances are tolerated; start errors are returned.
func Restart(ctx context.Context, runner execx.Runner, opts LifecycleOptions) ([]LifecycleResult, error) {
	stopRes := Stop(ctx, runner, opts)
	startRes := Start(ctx, runner, opts)
	all := make([]LifecycleResult, 0, len(stopRes)+len(startRes))
	all = append(all, stopRes...)
	all = append(all, startRes...)
	for _, sr := range startRes {
		if !sr.Success {
			return all, fmt.Errorf("failed to restart HORCM instance %d as %s: %s", sr.Instance, sr.User, sr.Error)
		}
	}
	return all, nil
}

func buildStartSpec(instance int, confPath, runUser string, execAs execx.ExecAsMode) execx.CommandSpec {
	return execx.CommandSpec{
		Name:   "horcmstart.sh",
		Args:   []string{strconv.Itoa(instance)},
		Env:    []string{fmt.Sprintf("HORCMINST=%d", instance), "HORCM_CONF=" + confPath},
		User:   runUser,
		ExecAs: execAs,
	}
}

func buildStopSpec(instance int, confPath, runUser string, execAs execx.ExecAsMode) execx.CommandSpec {
	return execx.CommandSpec{
		Name:   "horcmshutdown.sh",
		Args:   []string{strconv.Itoa(instance)},
		Env:    []string{fmt.Sprintf("HORCMINST=%d", instance), "HORCM_CONF=" + confPath},
		User:   runUser,
		ExecAs: execAs,
	}
}

func waitForDaemon(ctx context.Context, procRoot string, instance int, timeout time.Duration) (ProcessInfo, bool) {
	deadline := time.Now().Add(timeout)
	for {
		if procs, err := ScanProcesses(procRoot); err == nil {
			for _, p := range procs {
				if p.Instance == instance {
					return p, true
				}
			}
		}
		if time.Now().After(deadline) {
			return ProcessInfo{}, false
		}
		select {
		case <-ctx.Done():
			return ProcessInfo{}, false
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func forceKillInstance(procRoot string, instance int) error {
	procs, err := ScanProcesses(procRoot)
	if err != nil {
		return err
	}
	killed := 0
	for _, p := range procs {
		if p.Instance == instance && p.PID > 1 {
			if err := syscall.Kill(p.PID, syscall.SIGTERM); err == nil {
				killed++
			}
		}
	}
	if killed == 0 {
		return fmt.Errorf("no running horcmd process found for instance %d", instance)
	}
	return nil
}
