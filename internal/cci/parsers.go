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

// SnapshotPair represents a parsed row from `raidcom get snapshot -fx`.
type SnapshotPair struct {
	Group      string `json:"group"`
	Role       string `json:"role"`   // P-VOL or S-VOL
	Status     string `json:"status"` // PAIR, PSUS, COPY, PSUE, SMPL, etc.
	Serial     string `json:"serial"`
	LDEV       string `json:"ldev"`
	MirrorID   string `json:"mirror_id"`
	PairedLDEV string `json:"paired_ldev"`
	PoolID     string `json:"pool_id"`
	CopyPct    int    `json:"copy_pct"`
	Mode       string `json:"mode,omitempty"`
	SplitTime  string `json:"split_time,omitempty"`
}

// PairInfo represents a parsed row from `pairdisplay -fx`.
type PairInfo struct {
	Group      string `json:"group"`
	PairVol    string `json:"pair_vol"`
	Location   string `json:"location"` // L or R
	Serial     string `json:"serial"`
	LDEV       string `json:"ldev"`
	Role       string `json:"role"`   // P-VOL or S-VOL
	Status     string `json:"status"` // PAIR, COPY, PSUS, SMPL, PSUE
	PairedLDEV string `json:"paired_ldev"`
	CopyPct    int    `json:"copy_pct"`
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
			// With `-fx`, Hitachi prints hex without 0x (e.g. "100a" or "00:10" or "0x100a").
			// Try colon, 0x-prefixed hex, then bare hex if hex digits or 4-char padded.
			id, err := parseRaidcomLDEVField(val)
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

func parseRaidcomLDEVField(val string) (ldevid.ID, error) {
	v := strings.TrimSpace(val)
	if v == "" {
		return 0, fmt.Errorf("empty LDEV field")
	}
	if strings.Contains(v, ":") || strings.HasPrefix(v, "0x") || strings.HasPrefix(v, "0X") {
		return ldevid.Parse(v)
	}
	// Under `-fx`, `raidcom get ldev` prints 4-digit hex (e.g. "0010" or "100a").
	hasHexLetter := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			hasHexLetter = true
			break
		}
	}
	if hasHexLetter || (len(v) == 4 && v[0] == '0') {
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

// ParseSnapshotOutput parses `raidcom get snapshot -fx` rows.
// Expected format:
// SnapShot_name  P/S    STAT  Serial#  LDEV#  MU#  P-LDEV#  PID  %    MODE  SPLT-TIME
func ParseSnapshotOutput(stdout string) ([]SnapshotPair, error) {
	var pairs []SnapshotPair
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
			continue
		}
		pct := 0
		if len(fields) >= 9 && fields[8] != "-" {
			pct, _ = strconv.Atoi(fields[8])
		}
		mode := ""
		if len(fields) >= 10 {
			mode = fields[9]
		}
		splitTime := ""
		if len(fields) >= 11 {
			splitTime = strings.Join(fields[10:], " ")
		}
		pairs = append(pairs, SnapshotPair{
			Group:      fields[0],
			Role:       fields[1],
			Status:     fields[2],
			Serial:     fields[3],
			LDEV:       fields[4],
			MirrorID:   fields[5],
			PairedLDEV: fields[6],
			PoolID:     fields[7],
			CopyPct:    pct,
			Mode:       mode,
			SplitTime:  splitTime,
		})
	}
	return pairs, scanner.Err()
}

// ParsePairDisplayOutput parses `pairdisplay -fx` rows.
// Standard layout:
// Group  PairVol(L/R) (Port#,TID,LU),Seq#,LDEV#.P/S,Status,Fence,Seq#,P-LDEV# M
// or tabular whitespace columns:
// Group  PairVol  L/R  Port#  TID  LU  Seq#  LDEV#  P/S  Status  %  Seq#  P-LDEV#  M
func ParsePairDisplayOutput(stdout string) ([]PairInfo, error) {
	var pairs []PairInfo
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		if strings.EqualFold(fields[0], "Group") {
			continue
		}

		// Locate P-VOL / S-VOL / SMPL role column dynamically to handle minor CCI variations.
		roleIdx := -1
		for i, f := range fields {
			u := strings.ToUpper(f)
			if u == "P-VOL" || u == "S-VOL" || u == "SMPL" {
				roleIdx = i
				break
			}
		}
		if roleIdx < 2 || roleIdx+1 >= len(fields) {
			continue
		}

		info := PairInfo{
			Group:    fields[0],
			PairVol:  fields[1],
			Location: fields[2],
			Serial:   fields[roleIdx-2],
			LDEV:     fields[roleIdx-1],
			Role:     fields[roleIdx],
			Status:   fields[roleIdx+1],
		}
		if roleIdx+2 < len(fields) {
			if pct, err := strconv.Atoi(fields[roleIdx+2]); err == nil {
				info.CopyPct = pct
			}
		}
		if roleIdx+4 < len(fields) {
			info.PairedLDEV = fields[roleIdx+4]
		} else if roleIdx+3 < len(fields) {
			info.PairedLDEV = fields[roleIdx+3]
		}
		pairs = append(pairs, info)
	}
	return pairs, scanner.Err()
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
