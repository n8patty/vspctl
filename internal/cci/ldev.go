package cci

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/n8patty/vspctl/internal/ldevid"
	"github.com/n8patty/vspctl/internal/output"
)

// Capacity saving constants recognized by Hitachi VSP 5600H `raidcom`.
const (
	SavingDisable                = "disable"
	SavingCompression            = "compression"
	SavingDedupeAndCompression   = "deduplication_compression"
	SavingModeInline             = "inline"
	SavingModePostProcess        = "post_process"
)

// ResolveCapacitySaving translates --dedupe, --compression, and --saving flags
// into the exact Hitachi VSP 5600H `-capacity_saving` value.
func ResolveCapacitySaving(explicit string, dedupe, compression bool) (value string, note string, err error) {
	if explicit != "" {
		switch strings.ToLower(strings.TrimSpace(explicit)) {
		case SavingDisable, "off", "none":
			return SavingDisable, "", nil
		case SavingCompression, "comp":
			return SavingCompression, "", nil
		case SavingDedupeAndCompression, "dedup", "dedupe", "dedupe_compression":
			return SavingDedupeAndCompression, "", nil
		default:
			return "", "", fmt.Errorf("invalid --saving value %q (valid: disable, compression, deduplication_compression)", explicit)
		}
	}
	if dedupe && !compression {
		return SavingDedupeAndCompression,
			"Hitachi VSP requires compression alongside deduplication; using deduplication_compression",
			nil
	}
	if dedupe && compression {
		return SavingDedupeAndCompression, "", nil
	}
	if compression {
		return SavingCompression, "", nil
	}
	return "", "", nil
}

// ValidateSavingMode validates --saving-mode values.
func ValidateSavingMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		return "", nil
	}
	switch m {
	case SavingModeInline, SavingModePostProcess:
		return m, nil
	default:
		return "", fmt.Errorf("invalid --saving-mode %q (valid: inline, post_process)", mode)
	}
}

// CreateLDEVOptions configures the single-command create + name + dedupe/compression
// (+ optional LUN mapping & verification) workflow.
type CreateLDEVOptions struct {
	LDEVSpec        string   // Explicit LDEV ID ("0x1000", "10:00", "4096") or "auto"
	PoolID          int      // Required DP pool ID
	Capacity        string   // e.g. "100G", "2T", "512M", or block count
	Name            string   // Optional LDEV nickname
	Dedupe          bool     // Enable deduplication (+ compression)
	Compression     bool     // Enable compression
	ExplicitSaving  string   // Explicit override for -capacity_saving
	SavingMode      string   // Optional: inline | post_process
	ApplySavingPost bool     // Apply capacity saving via follow-up modify instead of at add time
	DRS             bool     // Enable Data Reduction Shared Volume (-drs enable)
	FullAllocation  bool     // Enable full allocation (-full_allocation enable)
	Emulation       string   // Optional emulation type (e.g., OPEN-V)
	ResourceGroup   string   // Optional resource group name to assign LDEV to
	Ports           []string // Optional FC/iSCSI ports for immediate LUN mapping
	HostGroup       string   // Optional host group name for immediate LUN mapping
	LUNID           int      // Optional explicit LUN ID (-1 = auto)
	Verify          bool     // Read back final LDEV properties after creation
	AsyncTimeout    time.Duration
}

// CreateLDEVResult summarizes everything executed for a created LDEV.
type CreateLDEVResult struct {
	RequestedLDEV  string    `json:"requested_ldev"`
	LDEVHex        string    `json:"ldev_hex"`
	LDEVColon      string    `json:"ldev_colon,omitempty"`
	PoolID         int       `json:"pool_id"`
	Capacity       string    `json:"capacity"`
	Name           string    `json:"name,omitempty"`
	CapacitySaving string    `json:"capacity_saving,omitempty"`
	SavingMode     string    `json:"saving_mode,omitempty"`
	DRS            bool      `json:"drs,omitempty"`
	MappedPorts    []string  `json:"mapped_ports,omitempty"`
	Note           string    `json:"note,omitempty"`
	DryRun         bool      `json:"dry_run,omitempty"`
	Commands       []string  `json:"commands,omitempty"`
	Verified       *LDEVInfo `json:"verified,omitempty"`
}

// CreateAndConfigureLDEV creates an LDEV, names it, enables deduplication and/or
// compression if requested, optionally maps it to host groups, and verifies the result.
func CreateAndConfigureLDEV(ctx context.Context, client *Client, opts CreateLDEVOptions) (*CreateLDEVResult, error) {
	if opts.PoolID < 0 {
		return nil, fmt.Errorf("--pool must be >= 0")
	}
	normCap, err := output.NormalizeCapacity(opts.Capacity)
	if err != nil {
		return nil, err
	}

	savingVal, note, err := ResolveCapacitySaving(opts.ExplicitSaving, opts.Dedupe, opts.Compression)
	if err != nil {
		return nil, err
	}
	savingMode, err := ValidateSavingMode(opts.SavingMode)
	if err != nil {
		return nil, err
	}
	if savingMode != "" && (savingVal == "" || savingVal == SavingDisable) {
		return nil, fmt.Errorf("--saving-mode requires --compression or --dedupe to be enabled")
	}
	if len(opts.Ports) > 0 && strings.TrimSpace(opts.HostGroup) == "" {
		return nil, fmt.Errorf("--host-group is required when --port is specified")
	}

	ldevArg := strings.TrimSpace(opts.LDEVSpec)
	var parsedID ldevid.ID
	isAuto := false
	if ldevArg == "" || strings.EqualFold(ldevArg, "auto") {
		ldevArg = "auto"
		isAuto = true
	} else {
		parsedID, err = ldevid.Parse(ldevArg)
		if err != nil {
			return nil, fmt.Errorf("invalid --ldev %q: %w", opts.LDEVSpec, err)
		}
		ldevArg = parsedID.Hex()
	}

	asyncTimeout := opts.AsyncTimeout
	if asyncTimeout <= 0 {
		asyncTimeout = 2 * time.Minute
	}

	// Step 1: `raidcom add ldev`
	addArgs := []string{
		"add", "ldev",
		"-pool", fmt.Sprintf("%d", opts.PoolID),
		"-ldev_id", ldevArg,
		"-capacity", normCap,
	}
	if savingVal != "" && !opts.ApplySavingPost {
		addArgs = append(addArgs, "-capacity_saving", savingVal)
		if savingMode != "" {
			addArgs = append(addArgs, "-capacity_saving_mode", savingMode)
		}
	}
	if opts.DRS {
		addArgs = append(addArgs, "-drs", "enable")
	}
	if opts.FullAllocation {
		addArgs = append(addArgs, "-full_allocation", "enable")
	}
	if opts.Emulation != "" {
		addArgs = append(addArgs, "-emulation", opts.Emulation)
	}
	addArgs = append(addArgs, "-request_id", "auto")

	addRes, err := client.Raidcom(ctx, addArgs...)
	if err != nil {
		return nil, fmt.Errorf("create LDEV (%s): %w", ldevArg, err)
	}

	assignedHex := ldevArg
	var assignedID ldevid.ID
	if !isAuto {
		assignedID = parsedID
		assignedHex = parsedID.Hex()
	}

	if client.DryRun {
		_, _ = client.WaitCommandStatus(ctx, "<REQID>", asyncTimeout)
		if isAuto {
			assignedHex = "<AUTO_LDEV_ID>"
		}
	} else {
		reqID, err := ParseReqID(addRes.Stdout)
		if err != nil {
			return nil, fmt.Errorf("create LDEV succeeded but could not read REQID: %w", err)
		}
		st, err := client.WaitCommandStatus(ctx, reqID, asyncTimeout)
		if err != nil {
			return nil, fmt.Errorf("wait for LDEV creation: %w", err)
		}
		if isAuto {
			if st.ObjectID == "" || st.ObjectID == "-" {
				return nil, fmt.Errorf("raidcom did not return auto-assigned LDEV ID in command_status (REQID %s)", reqID)
			}
			id, err := parseRaidcomLDEVField(st.ObjectID)
			if err != nil {
				return nil, fmt.Errorf("parse auto-assigned LDEV ID %q: %w", st.ObjectID, err)
			}
			assignedID = id
			assignedHex = id.Hex()
		}
	}

	// Step 2 (optional): Post-creation capacity saving modification.
	if savingVal != "" && opts.ApplySavingPost {
		modArgs := []string{
			"modify", "ldev",
			"-ldev_id", assignedHex,
			"-capacity_saving", savingVal,
		}
		if savingMode != "" {
			modArgs = append(modArgs, "-capacity_saving_mode", savingMode)
		}
		modArgs = append(modArgs, "-request_id", "auto")
		if err := runAsyncRaidcom(ctx, client, asyncTimeout, "enable capacity saving", modArgs...); err != nil {
			return nil, err
		}
	}

	// Step 3 (optional): Assign LDEV nickname (`-ldev_name`).
	if name := strings.TrimSpace(opts.Name); name != "" {
		if err := runAsyncRaidcom(ctx, client, asyncTimeout, "name LDEV",
			"modify", "ldev",
			"-ldev_id", assignedHex,
			"-ldev_name", name,
			"-request_id", "auto",
		); err != nil {
			return nil, err
		}
	}

	// Step 4 (optional): Assign to resource group.
	if rg := strings.TrimSpace(opts.ResourceGroup); rg != "" {
		if _, err := client.Raidcom(ctx, "add", "resource", "-resource_name", rg, "-ldev_id", assignedHex); err != nil {
			return nil, fmt.Errorf("assign LDEV %s to resource group %q: %w", assignedHex, rg, err)
		}
	}

	// Step 5 (optional): Map LUN to one or more ports / host group.
	mappedPorts := make([]string, 0, len(opts.Ports))
	for _, port := range opts.Ports {
		p := strings.TrimSpace(port)
		if p == "" {
			continue
		}
		mapArgs := []string{"add", "lun", "-port", p, opts.HostGroup, "-ldev_id", assignedHex}
		if opts.LUNID >= 0 {
			mapArgs = append(mapArgs, "-lun_id", fmt.Sprintf("%d", opts.LUNID))
		}
		if _, err := client.Raidcom(ctx, mapArgs...); err != nil {
			return nil, fmt.Errorf("map LDEV %s on port %s/%s: %w", assignedHex, p, opts.HostGroup, err)
		}
		mappedPorts = append(mappedPorts, p)
	}

	result := &CreateLDEVResult{
		RequestedLDEV:  ldevArg,
		LDEVHex:        assignedHex,
		PoolID:         opts.PoolID,
		Capacity:       normCap,
		Name:           opts.Name,
		CapacitySaving: savingVal,
		SavingMode:     savingMode,
		DRS:            opts.DRS,
		MappedPorts:    mappedPorts,
		Note:           note,
		DryRun:         client.DryRun,
	}
	if !isAuto || !client.DryRun {
		result.LDEVColon = assignedID.Colon()
	}

	// Step 6 (optional): Verify final LDEV state from the array.
	if opts.Verify && !client.DryRun {
		if info, err := client.GetLDEV(ctx, assignedID); err == nil {
			result.Verified = &info
		}
	}
	if client.DryRun {
		result.Commands = client.PlannedCommands()
	}

	return result, nil
}

// ModifyLDEVOptions controls modifying an existing LDEV's name, capacity saving, or size.
type ModifyLDEVOptions struct {
	ID             ldevid.ID
	Name           string
	Dedupe         bool
	Compression    bool
	ExplicitSaving string
	SavingMode     string
	ExpandBy       string // Additional capacity for `raidcom extend ldev`
	AsyncTimeout   time.Duration
}

// ModifyLDEV updates an existing LDEV's name, capacity saving, mode, and/or expands its size.
func ModifyLDEV(ctx context.Context, client *Client, opts ModifyLDEVOptions) ([]string, error) {
	timeout := opts.AsyncTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}

	savingVal, _, err := ResolveCapacitySaving(opts.ExplicitSaving, opts.Dedupe, opts.Compression)
	if err != nil {
		return nil, err
	}
	savingMode, err := ValidateSavingMode(opts.SavingMode)
	if err != nil {
		return nil, err
	}

	var actions []string

	if opts.ExpandBy != "" {
		normCap, err := output.NormalizeCapacity(opts.ExpandBy)
		if err != nil {
			return nil, fmt.Errorf("invalid --expand value: %w", err)
		}
		if err := runAsyncRaidcom(ctx, client, timeout, "extend LDEV",
			"extend", "ldev",
			"-ldev_id", opts.ID.Hex(),
			"-capacity", normCap,
			"-request_id", "auto",
		); err != nil {
			return actions, err
		}
		actions = append(actions, "extended by "+normCap)
	}

	if savingVal != "" || savingMode != "" {
		modArgs := []string{"modify", "ldev", "-ldev_id", opts.ID.Hex()}
		if savingVal != "" {
			modArgs = append(modArgs, "-capacity_saving", savingVal)
		}
		if savingMode != "" {
			modArgs = append(modArgs, "-capacity_saving_mode", savingMode)
		}
		modArgs = append(modArgs, "-request_id", "auto")
		if err := runAsyncRaidcom(ctx, client, timeout, "modify capacity saving", modArgs...); err != nil {
			return actions, err
		}
		if savingVal != "" {
			actions = append(actions, "capacity_saving="+savingVal)
		}
		if savingMode != "" {
			actions = append(actions, "saving_mode="+savingMode)
		}
	}

	if opts.Name != "" {
		if err := runAsyncRaidcom(ctx, client, timeout, "rename LDEV",
			"modify", "ldev",
			"-ldev_id", opts.ID.Hex(),
			"-ldev_name", opts.Name,
			"-request_id", "auto",
		); err != nil {
			return actions, err
		}
		actions = append(actions, "name="+opts.Name)
	}

	if len(actions) == 0 {
		return nil, fmt.Errorf("nothing to modify: specify at least one of --name, --dedupe, --compression, --saving, --saving-mode, or --expand")
	}

	return actions, nil
}

// DeleteLDEV safely deletes an LDEV, optionally unmapping LUN paths first.
func DeleteLDEV(ctx context.Context, client *Client, id ldevid.ID, unmap, force bool, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	if !client.DryRun && !force {
		info, err := client.GetLDEV(ctx, id)
		if err != nil {
			return fmt.Errorf("pre-delete safety check failed for LDEV %s (pass --force to skip): %w", id.Hex(), err)
		}
		if info.NumPorts > 0 {
			if !unmap {
				return fmt.Errorf("LDEV %s is mapped to %d port(s) (%s); pass --unmap or --force to proceed",
					id.Hex(), info.NumPorts, strings.Join(info.Ports, ", "))
			}
			for _, portSpec := range info.Ports {
				// `PORTs` entries look like "CL1-A-3-0" (Port CL1-A, GID 3, LUN 0)
				// `raidcom delete lun -port CL1-A-3 -ldev_id 0x1000` accepts port-gid directly.
				if port, hg, ok := parsePortMappingToken(portSpec); ok {
					delLunArgs := []string{"delete", "lun", "-port", port}
					if hg != "" {
						delLunArgs = append(delLunArgs, hg)
					}
					delLunArgs = append(delLunArgs, "-ldev_id", id.Hex())
					if _, err := client.Raidcom(ctx, delLunArgs...); err != nil {
						return fmt.Errorf("unmap LDEV %s from %s: %w", id.Hex(), portSpec, err)
					}
				}
			}
		}
	}

	return runAsyncRaidcom(ctx, client, timeout, "delete LDEV",
		"delete", "ldev",
		"-ldev_id", id.Hex(),
		"-request_id", "auto",
	)
}

func parsePortMappingToken(tok string) (port string, hostGroup string, ok bool) {
	// Typical Hitachi raidcom `PORTs` token: "CL1-A-3-0" (Port CL1-A, GID 3, LUN 0)
	// `raidcom delete lun -port CL1-A-3 -ldev_id 0x1000` accepts port-gid directly!
	parts := strings.Split(tok, "-")
	if len(parts) >= 3 {
		return strings.Join(parts[:3], "-"), "", true
	}
	return "", "", false
}

func runAsyncRaidcom(ctx context.Context, client *Client, timeout time.Duration, label string, args ...string) error {
	res, err := client.Raidcom(ctx, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if client.DryRun {
		_, _ = client.WaitCommandStatus(ctx, "<REQID>", timeout)
		return nil
	}
	reqID, err := ParseReqID(res.Stdout)
	if err != nil {
		// Some CCI commands execute synchronously without printing REQID.
		return nil
	}
	_, err = client.WaitCommandStatus(ctx, reqID, timeout)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	return nil
}
