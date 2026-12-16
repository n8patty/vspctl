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

	"github.com/n8patty/vspctl/internal/horcm"
	"github.com/n8patty/vspctl/internal/ldevid"
)

// TrueCopy fence level constants.
const (
	FenceNever  = "never"
	FenceStatus = "status"
	FenceData   = "data"
)

// GetCopyGroups returns all copy groups or filters by a specific copy group name.
func (c *Client) GetCopyGroups(ctx context.Context, copyGroupName string) ([]CopyGroupInfo, error) {
	args := []string{"get", "copy_grp"}
	if name := strings.TrimSpace(copyGroupName); name != "" {
		args = append(args, "-copy_grp_name", name)
	}
	res, err := c.Raidcom(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("get copy_grp: %w", err)
	}
	if c.DryRun {
		return nil, nil
	}
	return ParseCopyGroupOutput(res.Stdout)
}

// AddCopyGroup creates a copy group binding 1 (TrueCopy/UR) or 2 (ShadowImage) device groups.
func (c *Client) AddCopyGroup(ctx context.Context, copyGroup string, deviceGroups []string, mirrorID, journalID int) error {
	if strings.TrimSpace(copyGroup) == "" {
		return fmt.Errorf("copy group name is required")
	}
	if len(deviceGroups) < 1 || len(deviceGroups) > 2 {
		return fmt.Errorf("copy group requires 1 (TrueCopy/UR) or 2 (ShadowImage) device group names, got %d", len(deviceGroups))
	}
	args := []string{"add", "copy_grp", "-copy_grp_name", copyGroup}
	args = append(args, deviceGroups...)
	if mirrorID >= 0 {
		args = append(args, "-mirror_id", strconv.Itoa(mirrorID))
	}
	if journalID >= 0 {
		args = append(args, "-journal_id", strconv.Itoa(journalID))
	}
	if _, err := c.Raidcom(ctx, args...); err != nil {
		return fmt.Errorf("add copy_grp %q: %w", copyGroup, err)
	}
	return nil
}

// DeleteCopyGroup deletes a copy group definition from the storage array.
func (c *Client) DeleteCopyGroup(ctx context.Context, copyGroup string) error {
	if strings.TrimSpace(copyGroup) == "" {
		return fmt.Errorf("copy group name is required")
	}
	if _, err := c.Raidcom(ctx, "delete", "copy_grp", "-copy_grp_name", copyGroup); err != nil {
		return fmt.Errorf("delete copy_grp %q: %w", copyGroup, err)
	}
	return nil
}

// GetDeviceGroups lists all device groups defined on the storage array.
func (c *Client) GetDeviceGroups(ctx context.Context) ([]DeviceGroupSummary, error) {
	res, err := c.Raidcom(ctx, "get", "device_grp")
	if err != nil {
		return nil, fmt.Errorf("get device_grp: %w", err)
	}
	if c.DryRun {
		return nil, nil
	}
	return ParseDeviceGroupListOutput(res.Stdout)
}

// GetDeviceGroupMembers lists all LDEV members inside a specific device group.
func (c *Client) GetDeviceGroupMembers(ctx context.Context, dgName string) ([]DeviceGroupMember, error) {
	if strings.TrimSpace(dgName) == "" {
		return nil, fmt.Errorf("device group name is required")
	}
	res, err := c.Raidcom(ctx, "get", "device_grp", "-device_grp_name", dgName)
	if err != nil {
		return nil, fmt.Errorf("get device_grp %q: %w", dgName, err)
	}
	if c.DryRun {
		return nil, nil
	}
	return ParseDeviceGroupMembersOutput(res.Stdout)
}

// GetAllDeviceGroupMembersConcurrent enumerates every device group on the array
// and fetches all member LDEVs concurrently using a bounded worker pool.
func (c *Client) GetAllDeviceGroupMembersConcurrent(ctx context.Context, concurrency int) ([]DeviceGroupMember, error) {
	groups, err := c.GetDeviceGroups(ctx)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}
	if concurrency <= 0 {
		concurrency = min(8, max(2, runtime.NumCPU()))
	}

	type dgResult struct {
		members []DeviceGroupMember
		err     error
	}
	results := make([]dgResult, len(groups))
	workers := min(concurrency, len(groups))
	jobs := make(chan int, len(groups))
	for i := range groups {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for i := range jobs {
				m, err := c.GetDeviceGroupMembers(ctx, groups[i].DeviceGroup)
				results[i] = dgResult{members: m, err: err}
			}
		}()
	}
	wg.Wait()

	var all []DeviceGroupMember
	for _, r := range results {
		if r.err != nil {
			return all, r.err
		}
		all = append(all, r.members...)
	}
	return all, nil
}

// AddDeviceGroupMember registers an LDEV under a device name inside a device group.
func (c *Client) AddDeviceGroupMember(ctx context.Context, dgName, devName string, id ldevid.ID, count int) error {
	if strings.TrimSpace(dgName) == "" || strings.TrimSpace(devName) == "" {
		return fmt.Errorf("device group name and device name are required")
	}
	args := []string{"add", "device_grp", "-device_grp_name", dgName, devName, "-ldev_id", id.Hex()}
	if count > 1 {
		args = append(args, "-cnt", strconv.Itoa(count))
	}
	if _, err := c.Raidcom(ctx, args...); err != nil {
		return fmt.Errorf("add device_grp %s/%s (%s): %w", dgName, devName, id.Hex(), err)
	}
	return nil
}

// DeleteDeviceGroupMember removes an LDEV from a device group.
func (c *Client) DeleteDeviceGroupMember(ctx context.Context, dgName string, id ldevid.ID, count int) error {
	if strings.TrimSpace(dgName) == "" {
		return fmt.Errorf("device group name is required")
	}
	args := []string{"delete", "device_grp", "-device_grp_name", dgName, "-ldev_id", id.Hex()}
	if count > 1 {
		args = append(args, "-cnt", strconv.Itoa(count))
	}
	if _, err := c.Raidcom(ctx, args...); err != nil {
		return fmt.Errorf("delete device_grp %s (%s): %w", dgName, id.Hex(), err)
	}
	return nil
}

// PairListOptions configures querying replication pairs via pairdisplay.
type PairListOptions struct {
	Group        string // Specific group / copy group name
	DevName      string // Optional specific device name within Group
	Serial       string // Optional array serial for direct -d <serial> <ldev> query
	LDEV         string // Optional LDEV ID for direct -d <serial> <ldev> query
	All          bool   // Auto-discover groups from copy_grp and horcm<I>.conf and query concurrently
	LocalOnly    bool   // Pass -l (local array view without remote handshake)
	MRCF         bool   // Export HORCC_MRCF=1 (for ShadowImage pairs)
	StatusFilter string // Optional comma-separated statuses (e.g., "PSUS,PSUE")
	ConfDir      string // Directory for horcm<I>.conf when discovering groups with --all
	Concurrency  int
}

// ListPairs retrieves replication pair status via `pairdisplay -fcx`.
func ListPairs(ctx context.Context, client *Client, opts PairListOptions) ([]PairInfo, error) {
	var allPairs []PairInfo

	switch {
	case strings.TrimSpace(opts.Group) != "":
		pairs, err := pairDisplayGroup(ctx, client, opts.Group, opts.DevName, opts.LocalOnly, opts.MRCF)
		if err != nil {
			return nil, err
		}
		allPairs = pairs

	case strings.TrimSpace(opts.LDEV) != "":
		id, err := ldevid.Parse(opts.LDEV)
		if err != nil {
			return nil, fmt.Errorf("invalid --ldev %q: %w", opts.LDEV, err)
		}
		serial := strings.TrimSpace(opts.Serial)
		if serial == "" && !client.DryRun {
			sys, err := client.GetSystemInfo(ctx)
			if err != nil {
				return nil, fmt.Errorf("determine array serial (or pass --serial): %w", err)
			}
			serial = sys.Serial
		}
		if serial == "" {
			serial = "<SERIAL>"
		}
		args := []string{"-d", serial, id.Hex(), "-fcx"}
		if opts.LocalOnly {
			args = append(args, "-l")
		}
		res, err := client.PairCmd(ctx, "pairdisplay", opts.MRCF, args...)
		if err != nil {
			return nil, fmt.Errorf("pairdisplay -d %s %s: %w", serial, id.Hex(), err)
		}
		if !client.DryRun {
			pairs, err := ParsePairDisplayOutput(res.Stdout)
			if err != nil {
				return nil, err
			}
			allPairs = pairs
		}

	default:
		// Discover groups from `raidcom get copy_grp` + local horcm<I>.conf, then query in parallel.
		groupNames := discoverPairGroups(ctx, client, opts.ConfDir)
		if len(groupNames) == 0 {
			if client.DryRun {
				return nil, nil
			}
			return nil, fmt.Errorf("no copy groups or HORCM_LDEV groups found for instance %d (pass --group <name> or --ldev <id>)", client.Instance)
		}
		concurrency := opts.Concurrency
		if concurrency <= 0 {
			concurrency = min(8, max(2, runtime.NumCPU()))
		}
		type grpOut struct {
			pairs []PairInfo
			err   error
		}
		resList := make([]grpOut, len(groupNames))
		workers := min(concurrency, len(groupNames))
		jobs := make(chan int, len(groupNames))
		for i := range groupNames {
			jobs <- i
		}
		close(jobs)

		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for i := range jobs {
					pairs, err := pairDisplayGroup(ctx, client, groupNames[i], "", opts.LocalOnly, opts.MRCF)
					resList[i] = grpOut{pairs: pairs, err: err}
				}
			}()
		}
		wg.Wait()

		var firstErr error
		for _, r := range resList {
			if r.err != nil {
				if firstErr == nil {
					firstErr = r.err
				}
				continue
			}
			allPairs = append(allPairs, r.pairs...)
		}
		if len(allPairs) == 0 && firstErr != nil {
			return nil, firstErr
		}
	}

	if filter := strings.TrimSpace(opts.StatusFilter); filter != "" {
		want := make(map[string]struct{})
		for _, tok := range strings.Split(filter, ",") {
			if s := strings.ToUpper(strings.TrimSpace(tok)); s != "" {
				want[s] = struct{}{}
			}
		}
		filtered := make([]PairInfo, 0, len(allPairs))
		for _, p := range allPairs {
			if _, ok := want[strings.ToUpper(p.Status)]; ok {
				filtered = append(filtered, p)
			}
		}
		allPairs = filtered
	}

	slices.SortFunc(allPairs, func(a, b PairInfo) int {
		if c := cmp.Compare(a.Group, b.Group); c != 0 {
			return c
		}
		if c := cmp.Compare(a.PairVol, b.PairVol); c != 0 {
			return c
		}
		return cmp.Compare(a.Location, b.Location)
	})
	return allPairs, nil
}

func pairDisplayGroup(ctx context.Context, client *Client, group, devName string, localOnly, mrcf bool) ([]PairInfo, error) {
	args := []string{"-g", group}
	if d := strings.TrimSpace(devName); d != "" {
		args = append(args, "-d", d)
	}
	args = append(args, "-fcx")
	if localOnly {
		args = append(args, "-l")
	}
	res, err := client.PairCmd(ctx, "pairdisplay", mrcf, args...)
	if err != nil {
		return nil, fmt.Errorf("pairdisplay -g %s: %w", group, err)
	}
	if client.DryRun {
		return nil, nil
	}
	return ParsePairDisplayOutput(res.Stdout)
}

func discoverPairGroups(ctx context.Context, client *Client, confDir string) []string {
	seen := make(map[string]struct{})
	var names []string
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" {
			return
		}
		if _, ok := seen[n]; !ok {
			seen[n] = struct{}{}
			names = append(names, n)
		}
	}

	if cgs, err := client.GetCopyGroups(ctx, ""); err == nil {
		for _, cg := range cgs {
			add(cg.CopyGroup)
		}
	}
	confPath := horcm.DefaultConfPath(confDir, client.Instance)
	if cfg, err := horcm.ParseFile(confPath); err == nil {
		for _, e := range cfg.LDEVs {
			add(e.DevGroup)
		}
		for _, g := range cfg.LDEVGs {
			add(g.DevGroup)
		}
	}
	slices.Sort(names)
	return names
}

// TrueCopyCreateOptions configures creating a TrueCopy replication pair.
type TrueCopyCreateOptions struct {
	Group     string // Copy group or HORCM device group name (required)
	DevName   string // Specific pair/device name within Group (optional for existing groups; required when registering PVOL/SVOL)
	Fence     string // never | status | data (default: never)
	CTGID     *int   // Optional TC Consistency Group ID (nil = disabled; non-nil passes -fg <fence> <ctg>)
	Direction string // local (-vl, default) | remote (-vr)
	CopyPace  int    // Copy track size pace (-c 1..15; 0 = array default)
	NoCopy    bool   // Pass -m nocopy (skip initial copy if volumes are pre-synced)

	// Optional dynamic raidcom registration prior to paircreate:
	PVOL            string  // Primary LDEV ID (local array)
	SVOL            string  // Secondary LDEV ID (remote array)
	LocalDG         string  // Local device group name (defaults to <Group>_P if PVOL set)
	RemoteDG        string  // Remote device group name (defaults to <Group>_S if SVOL set)
	CreateCopyGroup bool    // Also run `raidcom add copy_grp` on local and remote arrays
	MirrorID        *int    // Optional MU# for copy group creation (nil = omit)
	RemoteClient    *Client // Remote array HORCM client (required when registering SVOL)

	Wait    bool          // Wait for PAIR synchronization via pairevtwait
	Timeout time.Duration // Wait timeout
}

// TrueCopyCreateResult summarizes a completed TrueCopy pair creation.
type TrueCopyCreateResult struct {
	Group           string     `json:"group"`
	DevName         string     `json:"dev_name,omitempty"`
	Fence           string     `json:"fence"`
	Direction       string     `json:"direction"`
	PVOL            string     `json:"pvol,omitempty"`
	SVOL            string     `json:"svol,omitempty"`
	RegisteredDGs   bool       `json:"registered_dgs,omitempty"`
	CreatedCopyGrp  bool       `json:"created_copy_group,omitempty"`
	FinalStatus     string     `json:"final_status"`
	CopyPct         int        `json:"copy_pct,omitempty"`
	Pairs           []PairInfo `json:"pairs,omitempty"`
	DurationMs      int64      `json:"duration_ms"`
	DryRun          bool       `json:"dry_run,omitempty"`
	Commands        []string   `json:"commands,omitempty"`
}

// ValidateFence checks a TrueCopy fence level string.
func ValidateFence(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "" {
		return FenceNever, nil
	}
	switch f {
	case FenceNever, FenceStatus, FenceData:
		return f, nil
	default:
		return "", fmt.Errorf("invalid TrueCopy --fence %q (valid: never, status, data)", raw)
	}
}

// CreateTrueCopyPair optionally registers P-VOL/S-VOL device groups & copy groups
// across primary/secondary arrays, executes TrueCopy `paircreate`, optionally waits
// for `PAIR`, and verifies pair state with `pairdisplay -fcx`.
func CreateTrueCopyPair(ctx context.Context, localClient *Client, opts TrueCopyCreateOptions) (*TrueCopyCreateResult, error) {
	start := time.Now()

	group := strings.TrimSpace(opts.Group)
	if group == "" {
		return nil, fmt.Errorf("--group (copy group or HORCM_LDEV group) is required")
	}
	fence, err := ValidateFence(opts.Fence)
	if err != nil {
		return nil, err
	}
	dir := strings.ToLower(strings.TrimSpace(opts.Direction))
	if dir == "" {
		dir = "local"
	}
	dirFlag := "-vl"
	switch dir {
	case "local", "vl":
		dir = "local"
		dirFlag = "-vl"
	case "remote", "vr":
		dir = "remote"
		dirFlag = "-vr"
	default:
		return nil, fmt.Errorf("invalid --direction %q (valid: local, remote)", opts.Direction)
	}
	if opts.CopyPace < 0 || opts.CopyPace > 15 {
		return nil, fmt.Errorf("--pace must be between 1 and 15 (got %d)", opts.CopyPace)
	}

	res := &TrueCopyCreateResult{
		Group:     group,
		DevName:   strings.TrimSpace(opts.DevName),
		Fence:     fence,
		Direction: dir,
		DryRun:    localClient.DryRun,
	}

	// Step 1 (optional): Dynamic device_grp & copy_grp registration on primary & secondary arrays.
	hasPVOL := strings.TrimSpace(opts.PVOL) != ""
	hasSVOL := strings.TrimSpace(opts.SVOL) != ""
	if hasPVOL || hasSVOL {
		if !hasPVOL || !hasSVOL {
			return nil, fmt.Errorf("both --pvol and --svol must be specified for dynamic TrueCopy registration")
		}
		if opts.RemoteClient == nil {
			return nil, fmt.Errorf("--remote-instance is required when registering --pvol/--svol")
		}
		if res.DevName == "" {
			return nil, fmt.Errorf("--dev (pair device name) is required when registering --pvol/--svol")
		}

		pvolID, err := ldevid.Parse(opts.PVOL)
		if err != nil {
			return nil, fmt.Errorf("invalid --pvol %q: %w", opts.PVOL, err)
		}
		svolID, err := ldevid.Parse(opts.SVOL)
		if err != nil {
			return nil, fmt.Errorf("invalid --svol %q: %w", opts.SVOL, err)
		}
		res.PVOL = pvolID.Hex()
		res.SVOL = svolID.Hex()

		localDG := strings.TrimSpace(opts.LocalDG)
		if localDG == "" {
			localDG = group + "_P"
		}
		remoteDG := strings.TrimSpace(opts.RemoteDG)
		if remoteDG == "" {
			remoteDG = group + "_S"
		}

		if err := localClient.AddDeviceGroupMember(ctx, localDG, res.DevName, pvolID, 1); err != nil {
			return nil, fmt.Errorf("register local P-VOL: %w", err)
		}
		if err := opts.RemoteClient.AddDeviceGroupMember(ctx, remoteDG, res.DevName, svolID, 1); err != nil {
			return nil, fmt.Errorf("register remote S-VOL: %w", err)
		}
		res.RegisteredDGs = true

		if opts.CreateCopyGroup {
			mu := -1
			if opts.MirrorID != nil {
				mu = *opts.MirrorID
			}
			if err := localClient.AddCopyGroup(ctx, group, []string{localDG}, mu, -1); err != nil {
				return nil, fmt.Errorf("create local copy group: %w", err)
			}
			if err := opts.RemoteClient.AddCopyGroup(ctx, group, []string{remoteDG}, mu, -1); err != nil {
				return nil, fmt.Errorf("create remote copy group: %w", err)
			}
			res.CreatedCopyGrp = true
		}
	}

	// Step 2: Execute TrueCopy `paircreate` (mrcf=false -> HORCC_MRCF not set).
	targetArgs := []string{"-g", group}
	if res.DevName != "" {
		targetArgs = append(targetArgs, "-d", res.DevName)
	}

	createArgs := append([]string{}, targetArgs...)
	if opts.CTGID != nil {
		if *opts.CTGID < 0 {
			return nil, fmt.Errorf("--ctg must be >= 0 (got %d)", *opts.CTGID)
		}
		createArgs = append(createArgs, "-fg", fence, strconv.Itoa(*opts.CTGID))
	} else {
		createArgs = append(createArgs, "-f", fence)
	}
	createArgs = append(createArgs, dirFlag)
	if opts.CopyPace > 0 {
		createArgs = append(createArgs, "-c", strconv.Itoa(opts.CopyPace))
	}
	if opts.NoCopy {
		createArgs = append(createArgs, "-m", "nocopy")
	}

	if _, err := localClient.PairCmd(ctx, "paircreate", false, createArgs...); err != nil {
		return nil, fmt.Errorf("TrueCopy paircreate -g %s: %w", group, err)
	}

	// Step 3 (optional): Wait for PAIR synchronization.
	if opts.Wait {
		timeoutSec := int(opts.Timeout.Seconds())
		if timeoutSec <= 0 {
			timeoutSec = 1800
		}
		waitArgs := append([]string{}, targetArgs...)
		waitArgs = append(waitArgs, "-s", "pair", "-t", strconv.Itoa(timeoutSec))
		if _, err := localClient.PairCmd(ctx, "pairevtwait", false, waitArgs...); err != nil {
			return nil, fmt.Errorf("wait for TrueCopy PAIR on %s: %w", group, err)
		}
	}

	// Step 4: Verify pair status via `pairdisplay -fcx`.
	pairs, dispErr := pairDisplayGroup(ctx, localClient, group, res.DevName, false, false)
	if !localClient.DryRun && dispErr == nil && len(pairs) > 0 {
		res.Pairs = pairs
		res.FinalStatus = pairs[0].Status
		res.CopyPct = pairs[0].CopyPct
		if res.PVOL == "" {
			res.PVOL = pairs[0].LDEV
		}
		if res.SVOL == "" {
			res.SVOL = pairs[0].PairedLDEV
		}
	} else if localClient.DryRun {
		res.FinalStatus = "PAIR"
		if !opts.Wait {
			res.FinalStatus = "COPY"
		}
	} else {
		res.FinalStatus = "CREATED"
	}

	res.DurationMs = time.Since(start).Milliseconds()
	if localClient.DryRun {
		res.Commands = MergePlannedCommands(localClient, opts.RemoteClient)
	}
	return res, nil
}

// PairRenameMode selects where the pair name is updated.
type PairRenameMode string

const (
	RenameModeDeviceGrp PairRenameMode = "device-grp"
	RenameModeHorcmConf PairRenameMode = "horcm-conf"
)

// PairRenameOptions configures renaming a replication pair device name.
type PairRenameOptions struct {
	Mode              PairRenameMode
	DeviceGroup       string
	RemoteDeviceGroup string
	CopyGroup         string // Optional copy group / HORCM group for pair state check or horcm.conf lookup
	OldName           string
	NewName           string
	LDEV              string  // Optional explicit local LDEV ID
	RemoteLDEV        string  // Optional explicit remote LDEV ID
	RemoteClient      *Client // Optional remote array client to rename both sides in lockstep
	RenameLDEV        bool    // Also update LDEV nickname (`raidcom modify ldev -ldev_name`)
	SkipPairCheck     bool    // Skip checking whether pair is currently in COPY state
	MRCF              bool    // Pair check uses HORCC_MRCF=1 (ShadowImage)
	AsyncTimeout      time.Duration
}

// PairRenameResult summarizes a completed pair rename operation.
type PairRenameResult struct {
	Mode              PairRenameMode `json:"mode"`
	DeviceGroup       string         `json:"device_group,omitempty"`
	RemoteDeviceGroup string         `json:"remote_device_group,omitempty"`
	OldName           string         `json:"old_name"`
	NewName           string         `json:"new_name"`
	LocalLDEV         string         `json:"local_ldev,omitempty"`
	RemoteLDEV        string         `json:"remote_ldev,omitempty"`
	RemoteRenamed     bool           `json:"remote_renamed,omitempty"`
	LDEVRenamed       bool           `json:"ldev_renamed,omitempty"`
	ConfigPaths       []string       `json:"config_paths,omitempty"`
	DryRun            bool           `json:"dry_run,omitempty"`
	Commands          []string       `json:"commands,omitempty"`
}

// RenamePairInDeviceGroup renames a pair's device_name inside an array device group
// (and optionally the remote array's device group in lockstep) via safe
// lookup -> validate -> delete -> re-add (with automatic rollback on failure).
func RenamePairInDeviceGroup(ctx context.Context, localClient *Client, opts PairRenameOptions) (*PairRenameResult, error) {
	dg := strings.TrimSpace(opts.DeviceGroup)
	oldName := strings.TrimSpace(opts.OldName)
	newName := strings.TrimSpace(opts.NewName)
	if dg == "" {
		return nil, fmt.Errorf("--dg / --device-group is required for device-grp rename mode")
	}
	if oldName == "" || newName == "" {
		return nil, fmt.Errorf("--old and --new pair names are required")
	}
	if oldName == newName {
		return nil, fmt.Errorf("--old and --new pair names are identical (%q)", oldName)
	}

	remoteDG := strings.TrimSpace(opts.RemoteDeviceGroup)
	if remoteDG == "" && opts.RemoteClient != nil {
		remoteDG = dg
	}
	timeout := opts.AsyncTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}

	// Safety check: refuse renaming while an active copy/resync is mid-flight unless skipped.
	if !opts.SkipPairCheck && !localClient.DryRun && strings.TrimSpace(opts.CopyGroup) != "" {
		if pairs, err := pairDisplayGroup(ctx, localClient, opts.CopyGroup, oldName, true, opts.MRCF); err == nil {
			for _, p := range pairs {
				if strings.EqualFold(p.Status, "COPY") || strings.EqualFold(p.Status, "RCPY") {
					return nil, fmt.Errorf("pair %s/%s is currently in %s state; wait for completion or pass --skip-pair-check",
						opts.CopyGroup, oldName, p.Status)
				}
			}
		}
	}

	// Resolve local LDEV ID and validate names.
	localHex, localID, err := resolveRenameTargetLDEV(ctx, localClient, dg, oldName, newName, opts.LDEV)
	if err != nil {
		return nil, fmt.Errorf("local device group %q: %w", dg, err)
	}

	// Resolve remote LDEV ID before mutating anything so errors fail fast before any change.
	var (
		remoteHex string
		remoteID  ldevid.ID
	)
	if opts.RemoteClient != nil {
		remoteHex, remoteID, err = resolveRenameTargetLDEV(ctx, opts.RemoteClient, remoteDG, oldName, newName, opts.RemoteLDEV)
		if err != nil {
			return nil, fmt.Errorf("remote device group %q: %w", remoteDG, err)
		}
	}

	// Mutate local device group: delete old entry, add with new name (with rollback).
	if err := deleteDeviceGroupByHex(ctx, localClient, dg, localHex); err != nil {
		return nil, fmt.Errorf("remove old local device_grp entry %s/%s: %w", dg, oldName, err)
	}
	if err := addDeviceGroupByHex(ctx, localClient, dg, newName, localHex); err != nil {
		// Roll back local device group entry on failure.
		_ = addDeviceGroupByHex(ctx, localClient, dg, oldName, localHex)
		return nil, fmt.Errorf("re-add local device_grp entry %s/%s (rolled back to %q): %w", dg, newName, oldName, err)
	}

	remoteRenamed := false
	if opts.RemoteClient != nil {
		if err := deleteDeviceGroupByHex(ctx, opts.RemoteClient, remoteDG, remoteHex); err != nil {
			// Roll back local side to maintain pair name parity.
			_ = deleteDeviceGroupByHex(ctx, localClient, dg, localHex)
			_ = addDeviceGroupByHex(ctx, localClient, dg, oldName, localHex)
			return nil, fmt.Errorf("remove old remote device_grp entry %s/%s (rolled back local side): %w", remoteDG, oldName, err)
		}
		if err := addDeviceGroupByHex(ctx, opts.RemoteClient, remoteDG, newName, remoteHex); err != nil {
			// Roll back both remote and local sides.
			_ = addDeviceGroupByHex(ctx, opts.RemoteClient, remoteDG, oldName, remoteHex)
			_ = deleteDeviceGroupByHex(ctx, localClient, dg, localHex)
			_ = addDeviceGroupByHex(ctx, localClient, dg, oldName, localHex)
			return nil, fmt.Errorf("re-add remote device_grp entry %s/%s (rolled back both sides): %w", remoteDG, newName, err)
		}
		remoteRenamed = true
	}

	// Optionally also update the LDEV nicknames to match the new pair name.
	if opts.RenameLDEV {
		if err := runAsyncRaidcom(ctx, localClient, timeout, "rename local LDEV",
			"modify", "ldev", "-ldev_id", localHex, "-ldev_name", newName, "-request_id", "auto",
		); err != nil {
			return nil, err
		}
		if opts.RemoteClient != nil {
			if err := runAsyncRaidcom(ctx, opts.RemoteClient, timeout, "rename remote LDEV",
				"modify", "ldev", "-ldev_id", remoteHex, "-ldev_name", newName, "-request_id", "auto",
			); err != nil {
				return nil, err
			}
		}
	}

	res := &PairRenameResult{
		Mode:              RenameModeDeviceGrp,
		DeviceGroup:       dg,
		RemoteDeviceGroup: remoteDG,
		OldName:           oldName,
		NewName:           newName,
		LocalLDEV:         localHex,
		RemoteRenamed:     remoteRenamed,
		LDEVRenamed:       opts.RenameLDEV,
		DryRun:            localClient.DryRun,
	}
	if opts.RemoteClient != nil {
		res.RemoteLDEV = remoteHex
	}
	_ = localID
	_ = remoteID
	if localClient.DryRun {
		res.Commands = MergePlannedCommands(localClient, opts.RemoteClient)
	}
	return res, nil
}

func deleteDeviceGroupByHex(ctx context.Context, client *Client, dgName, ldevHex string) error {
	_, err := client.Raidcom(ctx, "delete", "device_grp", "-device_grp_name", dgName, "-ldev_id", ldevHex)
	return err
}

func addDeviceGroupByHex(ctx context.Context, client *Client, dgName, devName, ldevHex string) error {
	_, err := client.Raidcom(ctx, "add", "device_grp", "-device_grp_name", dgName, devName, "-ldev_id", ldevHex)
	return err
}

func resolveRenameTargetLDEV(ctx context.Context, client *Client, dg, oldName, newName, explicitLDEV string) (string, ldevid.ID, error) {
	if client.DryRun {
		if explicitLDEV != "" {
			id, err := ldevid.Parse(explicitLDEV)
			if err != nil {
				return "", 0, fmt.Errorf("invalid LDEV ID %q: %w", explicitLDEV, err)
			}
			return id.Hex(), id, nil
		}
		_, _ = client.GetDeviceGroupMembers(ctx, dg)
		return "<RESOLVED_LDEV>", 0, nil
	}

	members, err := client.GetDeviceGroupMembers(ctx, dg)
	if err != nil {
		return "", 0, err
	}

	var matched []DeviceGroupMember
	for _, m := range members {
		if m.DeviceName == newName {
			return "", 0, fmt.Errorf("device name %q already exists in device group %q (LDEV %s)", newName, dg, m.LDEVHex)
		}
		if m.DeviceName == oldName {
			matched = append(matched, m)
		}
	}
	if len(matched) == 0 {
		return "", 0, fmt.Errorf("device name %q not found in device group %q", oldName, dg)
	}
	if explicitLDEV != "" {
		wantID, err := ldevid.Parse(explicitLDEV)
		if err != nil {
			return "", 0, fmt.Errorf("invalid LDEV ID %q: %w", explicitLDEV, err)
		}
		for _, m := range matched {
			if m.LDEVID == wantID {
				return wantID.Hex(), wantID, nil
			}
		}
		return "", 0, fmt.Errorf("device %q with LDEV %s not found in device group %q", oldName, wantID.Hex(), dg)
	}
	if len(matched) > 1 {
		return "", 0, fmt.Errorf("multiple LDEVs share name %q in device group %q; pass --ldev to disambiguate", oldName, dg)
	}
	return matched[0].LDEVID.Hex(), matched[0].LDEVID, nil
}
