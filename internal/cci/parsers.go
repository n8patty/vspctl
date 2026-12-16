package cci

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"

	"github.com/n8patty/vspctl/internal/ldevid"
	"github.com/n8patty/vspctl/internal/output"
)

// CommandStatus represents a parsed row from `raidcom get command_status`.
type CommandStatus struct {
	ReqID       string `json:"req_id"`
	Result      string `json:"result"`
	SSB1        string `json:"ssb1"`
	SSB2        string `json:"ssb2"`
	Serial      string `json:"serial"`
	ObjectID    string `json:"object_id"`
	Description string `json:"description"`
}

// IsDone returns true if the asynchronous command has reached a terminal state.
func (s CommandStatus) IsDone() bool {
	r := strings.ToUpper(strings.TrimSpace(s.Result))
	if r == "" || r == "P" || r == "*" || r == "EXECUTING" || r == "INPROGRESS" {
		return false
	}
	return true
}

// IsSuccess returns true if the command completed without error.
func (s CommandStatus) IsSuccess() bool {
	return s.Result == "-" && (s.SSB1 == "-" || s.SSB1 == "") && (s.SSB2 == "-" || s.SSB2 == "")
}

// LDEVInfo represents structured attributes parsed from `raidcom get ldev -fx`.
type LDEVInfo struct {
	Serial         string    `json:"serial,omitempty"`
	LDEVID         ldevid.ID `json:"ldev_id"`
	LDEVHex        string    `json:"ldev_hex"`
	LDEVColon      string    `json:"ldev_colon"`
	Name           string    `json:"name,omitempty"`
	VolType        string    `json:"vol_type,omitempty"`
	Status         string    `json:"status,omitempty"`
	CapacityBlocks uint64    `json:"capacity_blocks,omitempty"`
	CapacityHuman  string    `json:"capacity_human,omitempty"`
	UsedBlocks     uint64    `json:"used_blocks,omitempty"`
	PoolID         string    `json:"pool_id,omitempty"`
	Emulation      string    `json:"emulation,omitempty"`
	CapacitySaving string    `json:"capacity_saving,omitempty"`
	SavingStatus   string    `json:"saving_status,omitempty"`
	SavingMode     string    `json:"saving_mode,omitempty"`
	DRS            bool      `json:"drs,omitempty"`
	VolAttr        string    `json:"vol_attr,omitempty"`
	ResourceGroup  string    `json:"resource_group,omitempty"`
	CLPR           string    `json:"clpr,omitempty"`
	MPBlade        string    `json:"mp_blade,omitempty"`
	NumPorts       int       `json:"num_ports"`
	Ports          []string  `json:"ports,omitempty"`
}

// PoolInfo represents a parsed row from `raidcom get pool -key opt`.
type PoolInfo struct {
	PoolID        int    `json:"pool_id"`
	Status        string `json:"status"`
	UsedPercent   int    `json:"used_percent"`
	AvailMB       uint64 `json:"avail_mb"`
	TotalMB       uint64 `json:"total_mb"`
	WarnPercent   int    `json:"warn_percent"`
	DeplPercent   int    `json:"depl_percent"`
	VolCount      int    `json:"vol_count"`
	PoolType      string `json:"pool_type"`
	PoolName      string `json:"pool_name"`
	SavingRatio   string `json:"saving_ratio,omitempty"`
	DedupeEnabled string `json:"dedupe_enabled,omitempty"`
}

// SnapshotPair represents a parsed row from `raidcom get snapshot -fx` (with or without `-key detail`).
type SnapshotPair struct {
	Group          string `json:"group"`
	Role           string `json:"role"`   // P-VOL or S-VOL
	Status         string `json:"status"` // PAIR, PSUS, COPY, PSUE, SMPL, SMPP, etc.
	Serial         string `json:"serial"`
	LDEV           string `json:"ldev"`
	MirrorID       string `json:"mirror_id"`
	PairedLDEV     string `json:"paired_ldev"`
	SVOLless       bool   `json:"svol_less,omitempty"`
	PoolID         string `json:"pool_id"`
	CopyPct        int    `json:"copy_pct"`
	Mode           string `json:"mode,omitempty"`
	SplitTime      string `json:"split_time,omitempty"`
	Type           string `json:"type,omitempty"`
	RetentionHours int    `json:"retention_hours,omitempty"`
	RetentionRaw   string `json:"retention,omitempty"`
	Immutable      bool   `json:"immutable,omitempty"`
}

// SnapshotGroupSummary aggregates snapshot metrics per snapshot group.
type SnapshotGroupSummary struct {
	Group             string         `json:"group"`
	SnapshotCount     int            `json:"snapshot_count"`
	PVOLCount         int            `json:"pvol_count"`
	ImmutableCount    int            `json:"immutable_count"`
	MaxRetentionHours int            `json:"max_retention_hours,omitempty"`
	Pools             []string       `json:"pools,omitempty"`
	Statuses          map[string]int `json:"statuses"`
	LatestSplitTime   string         `json:"latest_split_time,omitempty"`
}

// PairInfo represents a parsed row from `pairdisplay -fx` / `pairdisplay -fcx`.
type PairInfo struct {
	Group        string `json:"group"`
	PairVol      string `json:"pair_vol"`
	Location     string `json:"location"` // L or R
	Serial       string `json:"serial"`
	LDEV         string `json:"ldev"`
	Role         string `json:"role"`   // P-VOL, S-VOL, or SMPL
	Status       string `json:"status"` // PAIR, COPY, PSUS, SMPL, PSUE
	Fence        string `json:"fence,omitempty"`
	CopyPct      int    `json:"copy_pct"`
	RemoteSerial string `json:"remote_serial,omitempty"`
	PairedLDEV   string `json:"paired_ldev,omitempty"`
	Mode         string `json:"mode,omitempty"`
}

// CopyGroupInfo represents a parsed row from `raidcom get copy_grp`.
type CopyGroupInfo struct {
	CopyGroup   string `json:"copy_group"`
	DeviceGroup string `json:"device_group"`
	MirrorID    string `json:"mirror_id,omitempty"`
	JournalID   string `json:"journal_id,omitempty"`
	Serial      string `json:"serial,omitempty"`
}

// DeviceGroupSummary represents a row from `raidcom get device_grp` (summary view).
type DeviceGroupSummary struct {
	DeviceGroup string `json:"device_group"`
	Serial      string `json:"serial"`
}

// DeviceGroupMember represents a row from `raidcom get device_grp -device_grp_name <dg>`.
type DeviceGroupMember struct {
	DeviceGroup string    `json:"device_group"`
	DeviceName  string    `json:"device_name"`
	LDEVID      ldevid.ID `json:"ldev_id"`
	LDEVHex     string    `json:"ldev_hex"`
	LDEVColon   string    `json:"ldev_colon"`
	Serial      string    `json:"serial"`
}

// HostGroupInfo represents a parsed row from `raidcom get host_grp`.
type HostGroupInfo struct {
	Port      string `json:"port"`
	GID       string `json:"gid"`
	GroupName string `json:"group_name"`
	Serial    string `json:"serial"`
	HostMode  string `json:"host_mode"`
	Options   string `json:"options,omitempty"`
}

// LUNMapping represents a parsed row from `raidcom get lun`.
type LUNMapping struct {
	Port      string `json:"port"`
	GID       string `json:"gid"`
	HostMode  string `json:"host_mode,omitempty"`
	LUN       int    `json:"lun"`
	NumLDEV   int    `json:"num_ldev,omitempty"`
	LDEV      string `json:"ldev"`
	Serial    string `json:"serial,omitempty"`
}

// SystemInfo represents storage array metadata from `raidqry -l`.
type SystemInfo struct {
	Instance     int    `json:"instance"`
	Hostname     string `json:"hostname,omitempty"`
	HORCMVersion string `json:"horcm_version,omitempty"`
	Serial       string `json:"serial,omitempty"`
	MicroVersion string `json:"micro_version,omitempty"`
	CacheMB      uint64 `json:"cache_mb,omitempty"`
}

// ParseReqID extracts the asynchronous request ID from `raidcom ... -request_id auto` output.
// Example line: "REQID : 00000100"
func ParseReqID(stdout string) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(strings.ToUpper(line), "REQID") {
			continue
		}
		_, val, ok := strings.Cut(line, ":")
		if !ok {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				return strings.TrimSpace(fields[1]), nil
			}
			continue
		}
		id := strings.TrimSpace(val)
		if id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("REQID not found in raidcom output: %q", strings.TrimSpace(stdout))
}

// ParseCommandStatus parses the output of `raidcom get command_status -request_id <id>`.
// Expected format:
//
//	REQID    R  SSB1  SSB2  Serial#  ID      Description
//	00000100 -  -     -     512345   0x1000  -
func ParseCommandStatus(stdout string) (CommandStatus, error) {
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		if strings.EqualFold(fields[0], "REQID") {
			continue
		}
		desc := "-"
		if len(fields) >= 7 {
			desc = strings.Join(fields[6:], " ")
		}
		return CommandStatus{
			ReqID:       fields[0],
			Result:      fields[1],
			SSB1:        fields[2],
			SSB2:        fields[3],
			Serial:      fields[4],
			ObjectID:    fields[5],
			Description: desc,
		}, nil
	}
	return CommandStatus{}, fmt.Errorf("no command_status row found in output: %q", strings.TrimSpace(stdout))
}

// ParseLDEVOutput parses one or more LDEV records from `raidcom get ldev -fx`.
func ParseLDEVOutput(stdout string) ([]LDEVInfo, error) {
	var list []LDEVInfo
	var cur *LDEVInfo

	flush := func() {
		if cur == nil {
			return
		}
		if cur.CapacityBlocks > 0 {
			cur.CapacityHuman = output.FormatBlocksHuman(cur.CapacityBlocks)
		}
		if cur.LDEVHex == "" {
			cur.LDEVHex = cur.LDEVID.Hex()
		}
		if cur.LDEVColon == "" {
			cur.LDEVColon = cur.LDEVID.Colon()
		}
		list = append(list, *cur)
		cur = nil
	}

	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)

		// Each LDEV record begins with "Serial#" (or "LDEV" if Serial# was omitted).
		if key == "Serial#" {
			flush()
			cur = &LDEVInfo{Serial: val}
			continue
		}
		if cur == nil {
			if key == "LDEV" {
				cur = &LDEVInfo{}
			} else {
				continue
			}
		}

		switch key {
		case "LDEV":
			// With `-fx`, Hitachi prints hex without 0x (e.g., "1000", "0010", "100a", or "10:0a").
			id, err := parseHexLDEVField(val)
			if err == nil {
				cur.LDEVID = id
				cur.LDEVHex = id.Hex()
				cur.LDEVColon = id.Colon()
			}
		case "LDEV_NAMING":
			cur.Name = val
		case "VOL_TYPE":
			cur.VolType = val
		case "STS":
			cur.Status = val
		case "VOL_Capacity(BLK)":
			if n, err := strconv.ParseUint(val, 10, 64); err == nil {
				cur.CapacityBlocks = n
			}
		case "Used_Block(BLK)":
			if n, err := strconv.ParseUint(val, 10, 64); err == nil {
				cur.UsedBlocks = n
			}
		case "B_POOLID":
			cur.PoolID = val
		case "EMULATION":
			cur.Emulation = val
		case "VOL_ATTR":
			cur.VolAttr = val
			upper := strings.ToUpper(val)
			if strings.Contains(upper, "DRS") {
				cur.DRS = true
			}
		case "AL_STATUS", "CMP_DEDUP", "Capacity_Saving", "CAPACITY_SAVING", "SAVING":
			cur.CapacitySaving = val
		case "COM_STATUS", "SAVING_STATUS", "DATA_REDUCTION_STATUS":
			cur.SavingStatus = val
		case "SAVING_MODE", "DATA_REDUCTION_MODE", "CAPACITY_SAVING_MODE":
			cur.SavingMode = val
		case "DRS":
			upper := strings.ToUpper(val)
			cur.DRS = upper == "ENABLE" || upper == "ENABLED" || upper == "YES" || upper == "ON"
		case "RSGID":
			cur.ResourceGroup = val
		case "CLPR":
			cur.CLPR = val
		case "MP#", "MP_Blade_ID":
			cur.MPBlade = val
		case "NUM_PORT":
			if n, err := strconv.Atoi(val); err == nil {
				cur.NumPorts = n
			}
		case "PORTs":
			if val != "" && val != "-" {
				cur.Ports = strings.Fields(val)
			}
		}
	}
	flush()

	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return list, nil
}

// parseHexLDEVField parses LDEV identifiers emitted by `-fx` commands where
// bare values (such as "1000", "0010", or "100a") are always hexadecimal.
func parseHexLDEVField(val string) (ldevid.ID, error) {
	v := strings.TrimSpace(val)
	if v == "" {
		return 0, fmt.Errorf("empty LDEV field")
	}
	if strings.Contains(v, ":") || strings.HasPrefix(v, "0x") || strings.HasPrefix(v, "0X") {
		return ldevid.Parse(v)
	}
	n, err := strconv.ParseUint(v, 16, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid hex LDEV field %q: %w", val, err)
	}
	return ldevid.ID(n), nil
}

// parseRaidcomLDEVField parses LDEV identifiers from non-`-fx` commands (such as
// `command_status` ID) which may be 0x-prefixed hex, CU:LDEV, decimal, or bare hex with a-f.
func parseRaidcomLDEVField(val string) (ldevid.ID, error) {
	v := strings.TrimSpace(val)
	if v == "" {
		return 0, fmt.Errorf("empty LDEV field")
	}
	if strings.Contains(v, ":") || strings.HasPrefix(v, "0x") || strings.HasPrefix(v, "0X") {
		return ldevid.Parse(v)
	}
	hasHexLetter := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			hasHexLetter = true
			break
		}
	}
	if hasHexLetter {
		n, err := strconv.ParseUint(v, 16, 16)
		if err == nil {
			return ldevid.ID(n), nil
		}
	}
	return ldevid.Parse(v)
}

// ParsePoolOutput parses `raidcom get pool -key opt` table output.
func ParsePoolOutput(stdout string) ([]PoolInfo, error) {
	var pools []PoolInfo
	headerIdx := map[string]int{}

	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if fields[0] == "PID" {
			for i, h := range fields {
				headerIdx[strings.ToUpper(h)] = i
			}
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		p := PoolInfo{PoolID: pid}

		getField := func(names ...string) string {
			for _, name := range names {
				if idx, ok := headerIdx[name]; ok && idx < len(fields) {
					return fields[idx]
				}
			}
			return ""
		}

		if len(headerIdx) > 0 {
			p.Status = getField("POLS", "STATUS")
			p.UsedPercent, _ = strconv.Atoi(getField("U(%)", "USED(%)"))
			p.AvailMB, _ = strconv.ParseUint(getField("AV_CAP(MB)", "AVAIL(MB)"), 10, 64)
			p.TotalMB, _ = strconv.ParseUint(getField("TP_CAP(MB)", "TOTAL(MB)"), 10, 64)
			p.WarnPercent, _ = strconv.Atoi(getField("W(%)"))
			p.DeplPercent, _ = strconv.Atoi(getField("H(%)"))
			p.VolCount, _ = strconv.Atoi(getField("VCNT", "VOL_CNT"))
			p.PoolType = getField("PT", "TYPE")
			p.PoolName = getField("POOL_NAME", "NAME")
			p.SavingRatio = getField("DATA_REDUCTION_RATE", "SAVING_RATIO", "RED_RATE")
			p.DedupeEnabled = getField("DDP", "DEDUP")
		} else {
			// Positional fallback matching standard `raidcom get pool -key opt` columns:
			// PID POLS U(%) AV_CAP(MB) TP_CAP(MB) W(%) H(%) LC VCNT PT POOL_NAME
			p.Status = fields[1]
			p.UsedPercent, _ = strconv.Atoi(fields[2])
			p.AvailMB, _ = strconv.ParseUint(fields[3], 10, 64)
			p.TotalMB, _ = strconv.ParseUint(fields[4], 10, 64)
			if len(fields) > 5 {
				p.WarnPercent, _ = strconv.Atoi(fields[5])
			}
			if len(fields) > 6 {
				p.DeplPercent, _ = strconv.Atoi(fields[6])
			}
			if len(fields) > 8 {
				p.VolCount, _ = strconv.Atoi(fields[8])
			}
			if len(fields) > 9 {
				p.PoolType = fields[9]
			}
			if len(fields) > 10 {
				p.PoolName = fields[10]
			}
		}

		pools = append(pools, p)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return pools, nil
}

// ParseSnapshotOutput parses `raidcom get snapshot -fx` and `-key detail -fx` rows.
// Supports both standard headers:
//   SnapShot_name  P/S  STAT  Serial#  LDEV#  MU#  P-LDEV#  PID  %  MODE  SPLT-TIME
// and Thin Image Advanced `-key detail` headers with TYPE / RETENTION(H) / R_TIME columns.
func ParseSnapshotOutput(stdout string) ([]SnapshotPair, error) {
	var pairs []SnapshotPair
	headerIdx := map[string]int{}
	headerCols := 0

	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		if strings.EqualFold(fields[0], "SnapShot_name") || strings.EqualFold(fields[0], "Snapshot_name") {
			headerIdx = make(map[string]int, len(fields))
			headerCols = len(fields)
			for i, h := range fields {
				headerIdx[strings.ToUpper(h)] = i
			}
			continue
		}

		// Normalize 2-token SPLT-TIME (e.g. "2026-12-15 23:00:00") so columns
		// appearing after SPLT-TIME (such as TYPE or RETENTION(H)) remain aligned.
		if headerCols > 0 && len(fields) > headerCols {
			if spltIdx, ok := headerIdx["SPLT-TIME"]; ok && spltIdx < len(fields) {
				if spltIdx == headerCols-1 {
					fields[spltIdx] = strings.Join(fields[spltIdx:], " ")
					fields = fields[:spltIdx+1]
				} else if spltIdx+1 < len(fields) && (len(fields) == headerCols+1 || strings.Contains(fields[spltIdx+1], ":")) {
					fields[spltIdx] = fields[spltIdx] + " " + fields[spltIdx+1]
					fields = append(fields[:spltIdx+1], fields[spltIdx+2:]...)
				}
			}
		}

		getField := func(fallback int, names ...string) string {
			if len(headerIdx) > 0 {
				for _, n := range names {
					if idx, ok := headerIdx[n]; ok && idx < len(fields) {
						return fields[idx]
					}
				}
				return ""
			}
			if fallback >= 0 && fallback < len(fields) {
				return fields[fallback]
			}
			return ""
		}

		p := SnapshotPair{
			Group:      getField(0, "SNAPSHOT_NAME"),
			Role:       getField(1, "P/S"),
			Status:     getField(2, "STAT", "STATUS"),
			Serial:     getField(3, "SERIAL#"),
			LDEV:       getField(4, "LDEV#", "LDEV"),
			MirrorID:   getField(5, "MU#"),
			PairedLDEV: getField(6, "P-LDEV#", "S-LDEV#"),
			PoolID:     getField(7, "PID", "POOL#"),
			Mode:       getField(9, "MODE"),
			Type:       getField(-1, "TYPE", "SNAP_TYPE", "ATTR"),
		}
		if p.Group == "" {
			p.Group = fields[0]
		}
		if p.PairedLDEV == "" || p.PairedLDEV == "-" || strings.Trim(p.PairedLDEV, "-") == "" {
			p.SVOLless = true
			if p.PairedLDEV == "" {
				p.PairedLDEV = "-"
			}
		}

		pctStr := getField(8, "%", "RATE(%)")
		if pctStr != "" && pctStr != "-" {
			p.CopyPct, _ = strconv.Atoi(pctStr)
		}

		if idx, ok := headerIdx["SPLT-TIME"]; ok && idx < len(fields) {
			p.SplitTime = fields[idx]
		} else if len(headerIdx) == 0 && len(fields) >= 11 {
			p.SplitTime = strings.Join(fields[10:], " ")
		}

		retStr := getField(-1, "RETENTION(H)", "RETENTION", "R_TIME", "R_TIME(H)", "RM_TIME", "RETENTION_TIME")
		if retStr != "" && !isEmptyRetentionToken(retStr) {
			p.RetentionRaw = retStr
			if hrs, err := parseRetentionValue(retStr); err == nil {
				if hrs > 0 {
					p.RetentionHours = hrs
					p.Immutable = true
				}
			} else {
				// Non-numeric non-sentinel value (e.g., an explicit expiration date/time).
				p.Immutable = true
			}
		}
		// In Hitachi CCI `raidcom get snapshot -key detail`, MODE containing 'S'
		// also indicates active Safe Snap snapshot data retention.
		if p.Mode != "" && p.Mode != "-" && strings.Contains(strings.ToUpper(p.Mode), "S") {
			p.Immutable = true
		}

		pairs = append(pairs, p)
	}
	return pairs, scanner.Err()
}

func isEmptyRetentionToken(raw string) bool {
	u := strings.ToUpper(strings.TrimSpace(raw))
	if u == "" || strings.Trim(u, "-") == "" {
		return true
	}
	switch u {
	case "NONE", "N/A", "NA", "DISABLE", "DISABLED", "OFF", "EXPIRED", "FALSE", "NO":
		return true
	}
	return false
}

func parseRetentionValue(raw string) (int, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	s = strings.TrimSuffix(s, "H")
	s = strings.TrimSuffix(s, "HR")
	s = strings.TrimSuffix(s, "HRS")
	return strconv.Atoi(strings.TrimSpace(s))
}

// ParsePairDisplayOutput parses `pairdisplay -fx` / `-fcx` / `-CLI` rows across
// TrueCopy, Universal Replicator, and ShadowImage output layouts, including:
//   - Classic `-fcx`: `oradb vol01(L) (CL1-A,0,0) 560123 100a..P-VOL PAIR NEVER 100 200a -`
//   - Classic `-fx`:  `oradb vol01(L) (CL1-A , 0, 0) 560123 100a..P-VOL PAIR NEVER , 560999 200a -`
//   - Simplex row:    `oradb vol01(L) (CL1-A,0,0) 560123 100a..SMPL ---- ------ - ---- -`
//   - Tabular:        `sigrp vol01 L CL1-A 0 1 560123 100a P-VOL PSUS 100 560123 200a -`
func ParsePairDisplayOutput(stdout string) ([]PairInfo, error) {
	var pairs []PairInfo
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Group ") || strings.HasPrefix(line, "Group\t") {
			continue
		}

		// Split joined `LDEV#..P-VOL` / `LDEV#..S-VOL` / `LDEV#..SMPL` tokens and drop comma separators.
		normalized := strings.ReplaceAll(line, "..", " ")
		rawFields := strings.Fields(normalized)
		fields := make([]string, 0, len(rawFields))
		for _, f := range rawFields {
			f = strings.Trim(f, ",")
			if f != "" {
				fields = append(fields, f)
			}
		}
		if len(fields) < 6 {
			continue
		}
		if strings.EqualFold(fields[0], "Group") {
			continue
		}

		// Locate P-VOL / S-VOL / SMPL role column dynamically.
		roleIdx := -1
		for i, f := range fields {
			u := strings.ToUpper(f)
			if u == "P-VOL" || u == "S-VOL" || u == "SMPL" {
				roleIdx = i
				break
			}
		}
		if roleIdx < 2 {
			continue
		}

		group := fields[0]
		pairVol := ""
		loc := ""
		if roleIdx >= 3 {
			pairVol = fields[1]
			if strings.HasSuffix(pairVol, "(L)") {
				pairVol = strings.TrimSuffix(pairVol, "(L)")
				loc = "L"
			} else if strings.HasSuffix(pairVol, "(R)") {
				pairVol = strings.TrimSuffix(pairVol, "(R)")
				loc = "R"
			} else if roleIdx >= 4 && (fields[2] == "L" || fields[2] == "R") {
				loc = fields[2]
			}
		}

		role := strings.ToUpper(fields[roleIdx])
		info := PairInfo{
			Group:    group,
			PairVol:  pairVol,
			Location: loc,
			Serial:   fields[roleIdx-2],
			LDEV:     fields[roleIdx-1],
			Role:     role,
		}

		tailIdx := roleIdx + 1
		if role == "SMPL" {
			info.Status = "SMPL"
			// Skip placeholder "----" status if present.
			if tailIdx < len(fields) && strings.Trim(fields[tailIdx], "-") == "" {
				tailIdx++
			}
		} else if tailIdx < len(fields) {
			info.Status = fields[tailIdx]
			tailIdx++
		}

		// Parse remaining tail tokens positionally:
		//   [Fence] [<%|->] [RemoteSeq#] <P-LDEV#> [Mode]
		// Positional parsing guarantees a small P-LDEV# (e.g. "42" or "100") is never
		// misread as CopyPct when `-fx` omits `%` or `%` is "-".
		tail := fields[tailIdx:]
		if len(tail) > 0 && isFenceToken(strings.ToUpper(tail[0])) {
			if strings.Trim(tail[0], "-") != "" {
				info.Fence = strings.ToUpper(tail[0])
			}
			tail = tail[1:]
		}
		if len(tail) >= 2 && isModeToken(tail[len(tail)-1]) {
			info.Mode = tail[len(tail)-1]
			tail = tail[:len(tail)-1]
		}

		switch len(tail) {
		case 1:
			info.PairedLDEV = tail[0]
		case 2:
			// Either [<%|->, <P-LDEV#>] or [<RemoteSeq#>, <P-LDEV#>].
			// Array serial numbers are 5+ digits; copy percentages are 0..100 (<= 3 chars) or "-".
			if tail[0] == "-" {
				info.PairedLDEV = tail[1]
			} else if pct, ok := parseCopyPct(tail[0]); ok {
				info.CopyPct = pct
				info.PairedLDEV = tail[1]
			} else {
				info.RemoteSerial = tail[0]
				info.PairedLDEV = tail[1]
			}
		default:
			if len(tail) >= 3 {
				if pct, ok := parseCopyPct(tail[0]); ok {
					info.CopyPct = pct
				}
				info.RemoteSerial = tail[len(tail)-2]
				info.PairedLDEV = tail[len(tail)-1]
			}
		}

		pairs = append(pairs, info)
	}
	return pairs, scanner.Err()
}

func parseCopyPct(tok string) (int, bool) {
	if len(tok) == 0 || len(tok) > 3 {
		return 0, false
	}
	pct, err := strconv.Atoi(tok)
	if err != nil || pct < 0 || pct > 100 {
		return 0, false
	}
	return pct, true
}

func isFenceToken(u string) bool {
	switch u {
	case "NEVER", "DATA", "STATUS", "ASYNC", "------", "-----", "----":
		return true
	}
	return false
}

func isModeToken(tok string) bool {
	if tok == "-" || tok == "E" || tok == "W" || tok == "S" || tok == "G" {
		return true
	}
	return len(tok) == 4 && strings.Contains(tok, "-")
}

// ParseCopyGroupOutput parses `raidcom get copy_grp` output.
// Format: COPY_GROUP  LDEV_GROUP  MU#  JID#  Serial#
func ParseCopyGroupOutput(stdout string) ([]CopyGroupInfo, error) {
	var groups []CopyGroupInfo
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if strings.EqualFold(fields[0], "COPY_GROUP") || strings.EqualFold(fields[0], "GROUP") {
			continue
		}
		cg := CopyGroupInfo{
			CopyGroup:   fields[0],
			DeviceGroup: fields[1],
		}
		switch len(fields) {
		case 3:
			cg.Serial = fields[2]
		case 4:
			cg.MirrorID = fields[2]
			cg.Serial = fields[3]
		default:
			cg.MirrorID = fields[2]
			cg.JournalID = fields[3]
			cg.Serial = fields[4]
		}
		groups = append(groups, cg)
	}
	return groups, scanner.Err()
}

// ParseDeviceGroupListOutput parses `raidcom get device_grp` (summary view).
// Format: LDEV_GROUP  Serial#
func ParseDeviceGroupListOutput(stdout string) ([]DeviceGroupSummary, error) {
	var groups []DeviceGroupSummary
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.EqualFold(fields[0], "LDEV_GROUP") || strings.EqualFold(fields[0], "GROUP") {
			continue
		}
		groups = append(groups, DeviceGroupSummary{
			DeviceGroup: fields[0],
			Serial:      fields[1],
		})
	}
	return groups, scanner.Err()
}

// ParseDeviceGroupMembersOutput parses `raidcom get device_grp -device_grp_name <dg>`.
// Format: LDEV_GROUP  LDEV_NAME  LDEV#  Serial#
func ParseDeviceGroupMembersOutput(stdout string) ([]DeviceGroupMember, error) {
	var members []DeviceGroupMember
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if strings.EqualFold(fields[0], "LDEV_GROUP") || strings.EqualFold(fields[0], "GROUP") {
			continue
		}
		// `raidcom get device_grp` (without -fx) prints decimal LDEVs; ldevid.Parse handles decimal, 0x-hex, and CU:LDEV.
		id, err := ldevid.Parse(fields[2])
		m := DeviceGroupMember{
			DeviceGroup: fields[0],
			DeviceName:  fields[1],
			Serial:      fields[3],
		}
		if err == nil {
			m.LDEVID = id
			m.LDEVHex = id.Hex()
			m.LDEVColon = id.Colon()
		} else {
			m.LDEVHex = fields[2]
		}
		members = append(members, m)
	}
	return members, scanner.Err()
}

// ParseHostGroupOutput parses `raidcom get host_grp` output.
// Format: PORT  GID  GROUP_NAME  Serial#  HMD  HMO_BITs
func ParseHostGroupOutput(stdout string) ([]HostGroupInfo, error) {
	var groups []HostGroupInfo
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 || strings.EqualFold(fields[0], "PORT") {
			continue
		}
		opts := ""
		if len(fields) > 5 {
			opts = strings.Join(fields[5:], " ")
		}
		groups = append(groups, HostGroupInfo{
			Port:      fields[0],
			GID:       fields[1],
			GroupName: fields[2],
			Serial:    fields[3],
			HostMode:  fields[4],
			Options:   opts,
		})
	}
	return groups, scanner.Err()
}

// ParseLUNOutput parses `raidcom get lun` output.
// Format: PORT  GID  HMD  LUN  NUM  LDEV  CM  Serial#  HMO_BITs
func ParseLUNOutput(stdout string) ([]LUNMapping, error) {
	var luns []LUNMapping
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 6 || strings.EqualFold(fields[0], "PORT") {
			continue
		}
		lunID, err := strconv.Atoi(fields[3])
		if err != nil {
			continue
		}
		numLDEV, _ := strconv.Atoi(fields[4])
		serial := ""
		if len(fields) >= 8 {
			serial = fields[7]
		}
		luns = append(luns, LUNMapping{
			Port:     fields[0],
			GID:      fields[1],
			HostMode: fields[2],
			LUN:      lunID,
			NumLDEV:  numLDEV,
			LDEV:     fields[5],
			Serial:   serial,
		})
	}
	return luns, scanner.Err()
}

// ParseRaidqryOutput parses `raidqry -l` output.
// Format: No  Group  Hostname  HORCM_ver  Uid  Serial#  Micro_ver  Cache(MB)
func ParseRaidqryOutput(stdout string) (SystemInfo, error) {
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 7 {
			continue
		}
		if _, err := strconv.Atoi(fields[0]); err != nil {
			continue
		}
		var cacheMB uint64
		if len(fields) >= 8 {
			cacheMB, _ = strconv.ParseUint(fields[7], 10, 64)
		}
		return SystemInfo{
			Hostname:     fields[2],
			HORCMVersion: fields[3],
			Serial:       fields[5],
			MicroVersion: fields[6],
			CacheMB:      cacheMB,
		}, nil
	}
	return SystemInfo{}, fmt.Errorf("no storage system row found in raidqry output")
}
