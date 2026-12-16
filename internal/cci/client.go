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
	"sync/atomic"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
	"github.com/n8patty/vspctl/internal/horcm"
	"github.com/n8patty/vspctl/internal/ldevid"
)

var globalPlanSeq atomic.Uint64

type plannedEntry struct {
	seq uint64
	cmd string
}

// Client wraps Hitachi CCI (raidcom, pair*, raidqry) commands for a single HORCM instance.
type Client struct {
	Runner       execx.Runner
	Instance     int
	User         string
	ExecAs       execx.ExecAsMode
	Timeout      time.Duration
	PollInterval time.Duration
	DryRun       bool

	mu              sync.Mutex
	plannedCommands []plannedEntry
}

// ClientConfig holds options for constructing a CCI Client.
type ClientConfig struct {
	Runner       execx.Runner
	Instance     int
	User         string
	ExecAs       execx.ExecAsMode
	Timeout      time.Duration
	PollInterval time.Duration
	DryRun       bool
}

// NewClient constructs a Client with safe defaults.
func NewClient(cfg ClientConfig) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	return &Client{
		Runner:       cfg.Runner,
		Instance:     cfg.Instance,
		User:         cfg.User,
		ExecAs:       cfg.ExecAs,
		Timeout:      timeout,
		PollInterval: poll,
		DryRun:       cfg.DryRun,
	}
}

// PlannedCommands returns all commands recorded during a DryRun session.
func (c *Client) PlannedCommands() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.plannedCommands))
	for i, e := range c.plannedCommands {
		out[i] = e.cmd
	}
	return out
}

// MergePlannedCommands returns commands across multiple clients in exact chronological execution order.
func MergePlannedCommands(clients ...*Client) []string {
	var entries []plannedEntry
	for _, c := range clients {
		if c == nil {
			continue
		}
		c.mu.Lock()
		entries = append(entries, c.plannedCommands...)
		c.mu.Unlock()
	}
	slices.SortFunc(entries, func(a, b plannedEntry) int {
		return cmp.Compare(a.seq, b.seq)
	})
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.cmd
	}
	return out
}

func (c *Client) recordPlanned(spec execx.CommandSpec) {
	c.RecordDryRunNote(spec.FormatCommand())
}

// RecordDryRunNote appends a chronological preview line (e.g. a horcm.conf edit
// or HORCM restart command) into the client's dry-run command log.
func (c *Client) RecordDryRunNote(line string) {
	c.mu.Lock()
	seq := globalPlanSeq.Add(1)
	c.plannedCommands = append(c.plannedCommands, plannedEntry{seq: seq, cmd: line})
	c.mu.Unlock()
}

func (c *Client) instanceFlag() string {
	return fmt.Sprintf("-I%d", c.Instance)
}

func (c *Client) baseEnv(mrcf bool) []string {
	env := []string{fmt.Sprintf("HORCMINST=%d", c.Instance)}
	if mrcf {
		env = append(env, "HORCC_MRCF=1")
	}
	return env
}

// Raidcom runs a `raidcom` command targeting the client's HORCM instance.
func (c *Client) Raidcom(ctx context.Context, args ...string) (execx.Result, error) {
	fullArgs := make([]string, 0, len(args)+1)
	fullArgs = append(fullArgs, args...)
	fullArgs = append(fullArgs, c.instanceFlag())

	spec := execx.CommandSpec{
		Name:   "raidcom",
		Args:   fullArgs,
		Env:    c.baseEnv(false),
		User:   c.User,
		ExecAs: c.ExecAs,
	}
	return c.exec(ctx, spec)
}

// PairCmd runs a HORCM pair command (paircreate, pairsplit, pairevtwait, pairdisplay).
// When mrcf is true, HORCC_MRCF=1 is exported (required for ShadowImage in-system replication).
// When mrcf is false, HORCC_MRCF is explicitly unset so an ambient shell variable cannot hijack TrueCopy/UR commands.
func (c *Client) PairCmd(ctx context.Context, bin string, mrcf bool, args ...string) (execx.Result, error) {
	fullArgs := make([]string, 0, len(args)+1)
	fullArgs = append(fullArgs, args...)
	fullArgs = append(fullArgs, c.instanceFlag())

	var unset []string
	if !mrcf {
		unset = []string{"HORCC_MRCF"}
	}

	spec := execx.CommandSpec{
		Name:     bin,
		Args:     fullArgs,
		Env:      c.baseEnv(mrcf),
		UnsetEnv: unset,
		User:     c.User,
		ExecAs:   c.ExecAs,
	}
	return c.exec(ctx, spec)
}

// Raidqry runs `raidqry -l` against the HORCM instance.
func (c *Client) Raidqry(ctx context.Context) (execx.Result, error) {
	spec := execx.CommandSpec{
		Name:   "raidqry",
		Args:   []string{"-l", c.instanceFlag()},
		Env:    c.baseEnv(false),
		User:   c.User,
		ExecAs: c.ExecAs,
	}
	return c.exec(ctx, spec)
}

func (c *Client) exec(ctx context.Context, spec execx.CommandSpec) (execx.Result, error) {
	if c.DryRun {
		c.recordPlanned(spec)
		return execx.Result{CommandLine: spec.FormatCommand()}, nil
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && c.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	return c.Runner.Run(runCtx, spec)
}

// WaitCommandStatus checks and waits for an asynchronous `-request_id auto`
// raidcom operation to finish, returning parsed status (including auto-assigned IDs).
func (c *Client) WaitCommandStatus(ctx context.Context, reqID string, timeout time.Duration) (CommandStatus, error) {
	if c.DryRun {
		_, _ = c.Raidcom(ctx, "get", "command_status", "-request_id", reqID)
		return CommandStatus{ReqID: reqID, Result: "-"}, nil
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	interval := c.PollInterval

	for {
		res, err := c.Raidcom(ctx, "get", "command_status", "-request_id", reqID)
		if err == nil {
			st, parseErr := ParseCommandStatus(res.Stdout)
			if parseErr == nil {
				if st.IsDone() {
					if !st.IsSuccess() {
						return st, fmt.Errorf("raidcom async request %s failed (R=%s SSB1=%s SSB2=%s): %s",
							reqID, st.Result, st.SSB1, st.SSB2, st.Description)
					}
					return st, nil
				}
			}
		} else if time.Now().After(deadline) {
			return CommandStatus{}, fmt.Errorf("raidcom get command_status %s: %w", reqID, err)
		}

		if time.Now().After(deadline) {
			return CommandStatus{}, fmt.Errorf("timed out waiting for raidcom request %s after %s", reqID, timeout)
		}
		select {
		case <-ctx.Done():
			return CommandStatus{}, ctx.Err()
		case <-time.After(interval):
			// Gently back off polling interval up to 2s to reduce command-device load.
			if interval < 2*time.Second {
				interval = min(interval+250*time.Millisecond, 2*time.Second)
			}
		}
	}
}

// GetLDEV queries a single LDEV with full extended attributes (`-fx`).
func (c *Client) GetLDEV(ctx context.Context, id ldevid.ID) (LDEVInfo, error) {
	res, err := c.Raidcom(ctx, "get", "ldev", "-ldev_id", id.Hex(), "-fx")
	if err != nil {
		return LDEVInfo{}, fmt.Errorf("get ldev %s: %w", id.Hex(), err)
	}
	if c.DryRun {
		return LDEVInfo{LDEVID: id, LDEVHex: id.Hex(), LDEVColon: id.Colon()}, nil
	}
	items, err := ParseLDEVOutput(res.Stdout)
	if err != nil {
		return LDEVInfo{}, fmt.Errorf("parse ldev %s: %w", id.Hex(), err)
	}
	if len(items) == 0 {
		return LDEVInfo{}, fmt.Errorf("ldev %s not found in raidcom output", id.Hex())
	}
	return items[0], nil
}

// LDEVQueryResult pairs an LDEV query result with its target ID and any error.
type LDEVQueryResult struct {
	ID   ldevid.ID `json:"-"`
	Info LDEVInfo  `json:"info,omitempty"`
	Err  error     `json:"-"`
}

// GetLDEVsConcurrent queries multiple LDEVs concurrently using a bounded worker pool.
func (c *Client) GetLDEVsConcurrent(ctx context.Context, ids []ldevid.ID, concurrency int) []LDEVQueryResult {
	if concurrency <= 0 {
		concurrency = min(8, max(2, runtime.NumCPU()))
	}
	results := make([]LDEVQueryResult, len(ids))
	if len(ids) == 0 {
		return results
	}

	workers := min(concurrency, len(ids))
	jobs := make(chan int, len(ids))
	for i := range ids {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for i := range jobs {
				info, err := c.GetLDEV(ctx, ids[i])
				results[i] = LDEVQueryResult{ID: ids[i], Info: info, Err: err}
			}
		}()
	}
	wg.Wait()
	return results
}

// GetPools returns all DP/HTI pools visible on the array.
func (c *Client) GetPools(ctx context.Context) ([]PoolInfo, error) {
	res, err := c.Raidcom(ctx, "get", "pool", "-key", "opt")
	if err != nil {
		return nil, fmt.Errorf("get pool: %w", err)
	}
	if c.DryRun {
		return nil, nil
	}
	return ParsePoolOutput(res.Stdout)
}

// GetHostGroups returns all host groups on a specific Fibre Channel / iSCSI port.
func (c *Client) GetHostGroups(ctx context.Context, port string) ([]HostGroupInfo, error) {
	res, err := c.Raidcom(ctx, "get", "host_grp", "-port", port)
	if err != nil {
		return nil, fmt.Errorf("get host_grp -port %s: %w", port, err)
	}
	if c.DryRun {
		return nil, nil
	}
	return ParseHostGroupOutput(res.Stdout)
}

// GetLUNs returns all LUN mappings for a port and host group.
func (c *Client) GetLUNs(ctx context.Context, port, hostGroup string) ([]LUNMapping, error) {
	args := []string{"get", "lun", "-port", port}
	if hostGroup != "" {
		args = append(args, hostGroup)
	}
	args = append(args, "-fx")
	res, err := c.Raidcom(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("get lun -port %s %s: %w", port, hostGroup, err)
	}
	if c.DryRun {
		return nil, nil
	}
	return ParseLUNOutput(res.Stdout)
}

// GetSnapshots returns Thin Image snapshot pairs for a given P-VOL or snapshot group.
func (c *Client) GetSnapshots(ctx context.Context, ldev *ldevid.ID, snapshotGroup string) ([]SnapshotPair, error) {
	args := []string{"get", "snapshot", "-fx"}
	if ldev != nil {
		args = append(args, "-ldev_id", ldev.Hex())
	} else if snapshotGroup != "" {
		args = append(args, "-snapshotgroup", snapshotGroup)
	}
	res, err := c.Raidcom(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("get snapshot: %w", err)
	}
	if c.DryRun {
		return nil, nil
	}
	return ParseSnapshotOutput(res.Stdout)
}

// GetSystemInfo retrieves array serial, microcode version, and cache metadata via raidqry.
func (c *Client) GetSystemInfo(ctx context.Context) (SystemInfo, error) {
	res, err := c.Raidqry(ctx)
	if err != nil {
		return SystemInfo{Instance: c.Instance}, fmt.Errorf("raidqry -l: %w", err)
	}
	if c.DryRun {
		return SystemInfo{Instance: c.Instance}, nil
	}
	info, err := ParseRaidqryOutput(res.Stdout)
	info.Instance = c.Instance
	return info, err
}

// Login authenticates the CCI HORCM session (`raidcom -login`).
func (c *Client) Login(ctx context.Context, username, password string) error {
	if username == "" {
		return fmt.Errorf("username is required for raidcom -login")
	}
	args := []string{"-login", username}
	if password != "" {
		args = append(args, password)
	}
	_, err := c.Raidcom(ctx, args...)
	return err
}

// Logout closes the authenticated CCI session (`raidcom -logout`).
func (c *Client) Logout(ctx context.Context) error {
	_, err := c.Raidcom(ctx, "-logout")
	return err
}

// ResolveInstance resolves the HORCM instance from an explicit flag value
// or falls back to the HORCMINST environment variable.
func ResolveInstance(flagVal int, flagSet bool, envLookup func(string) string) (int, error) {
	if flagSet {
		if flagVal < 0 || flagVal > horcm.MaxInstance {
			return 0, fmt.Errorf("invalid HORCM instance %d (valid range: 0..%d)", flagVal, horcm.MaxInstance)
		}
		return flagVal, nil
	}
	if envLookup == nil {
		return 0, fmt.Errorf("HORCM instance required: pass -I / --instance or set HORCMINST")
	}
	raw := strings.TrimSpace(envLookup("HORCMINST"))
	if raw == "" {
		return 0, fmt.Errorf("HORCM instance required: pass -I / --instance or set HORCMINST")
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 || v > horcm.MaxInstance {
		return 0, fmt.Errorf("invalid HORCMINST=%q (valid range: 0..%d)", raw, horcm.MaxInstance)
	}
	return v, nil
}
