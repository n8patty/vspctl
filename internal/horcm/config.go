package horcm

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"
)

var (
	fileLocksMu sync.Mutex
	fileLocks   = make(map[string]*sync.Mutex)
)

// withFileLock serializes read-modify-write updates to a horcm<N>.conf file
// across both concurrent goroutines (in-process mutex) and concurrent vspctl
// processes (advisory flock on a sibling dot-lock file).
func withFileLock(path string, fn func() error) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = filepath.Clean(path)
	}

	fileLocksMu.Lock()
	mu, ok := fileLocks[absPath]
	if !ok {
		mu = &sync.Mutex{}
		fileLocks[absPath] = mu
	}
	fileLocksMu.Unlock()

	mu.Lock()
	defer mu.Unlock()

	dir := filepath.Dir(absPath)
	lockPath := filepath.Join(dir, "."+filepath.Base(absPath)+".lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o640)
	if err == nil {
		defer lf.Close()
		if lockErr := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); lockErr == nil {
			defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
		}
	}
	return fn()
}

const (
	// DefaultUser is the standard service account that owns and runs HORCM instances.
	DefaultUser = "dsan001"
	// DefaultConfDir is the standard Linux directory for horcm<N>.conf files.
	DefaultConfDir = "/etc"
	// DefaultUDSDir is the default CCI UNIX domain socket directory.
	DefaultUDSDir = "/HORCM/.uds"
	// DefaultPoll is the default HORCM_MON polling interval (in 10ms units -> 10s).
	DefaultPoll = 1000
	// DefaultTimeout is the default HORCM_MON timeout (in 10ms units -> 30s).
	DefaultTimeout = 3000
	// DefaultIPCMDPort is the standard UDP port for Hitachi VSP virtual IP command devices.
	DefaultIPCMDPort = 31001
	// DefaultBasePort is used to derive an automatic local HORCM_MON UDP port (DefaultBasePort + instance).
	DefaultBasePort = 11000
	// MaxInstance is the Hitachi CCI upper bound for HORCM instance numbers (0..2047).
	MaxInstance = 2047
)

// MonitorConfig represents the HORCM_MON section.
type MonitorConfig struct {
	IPAddress string `json:"ip_address"`
	Service   string `json:"service"`
	Poll      int    `json:"poll"`
	Timeout   int    `json:"timeout"`
}

// LDEVEntry represents a single row in HORCM_LDEV.
type LDEVEntry struct {
	DevGroup string `json:"dev_group"`
	DevName  string `json:"dev_name"`
	Serial   string `json:"serial"`
	LDEVID   string `json:"ldev_id"`
	MirrorID string `json:"mirror_id,omitempty"`
}

// LDEVGroupEntry represents a single row in HORCM_LDEVG.
type LDEVGroupEntry struct {
	DevGroup  string `json:"dev_group"`
	Serial    string `json:"serial"`
	GroupName string `json:"group_name"`
}

// InstEntry represents a peer row in HORCM_INST.
type InstEntry struct {
	DevGroup  string `json:"dev_group"`
	IPAddress string `json:"ip_address"`
	Service   string `json:"service"`
}

// Config represents a parsed or generated horcm<N>.conf configuration file.
type Config struct {
	Instance      int              `json:"instance"`
	Path          string           `json:"path,omitempty"`
	Mon           MonitorConfig    `json:"mon"`
	HasMon        bool             `json:"-"`
	CmdUnits      [][]string       `json:"cmd_units"`
	HasCmd        bool             `json:"-"`
	LDEVs         []LDEVEntry      `json:"ldevs,omitempty"`
	LDEVGs        []LDEVGroupEntry `json:"ldevgs,omitempty"`
	Insts         []InstEntry      `json:"insts,omitempty"`
	Owner         string           `json:"owner,omitempty"`
	Mode          string           `json:"mode,omitempty"`
	ParseWarnings []string         `json:"parse_warnings,omitempty"`
}

// FlatCmdDevices returns all command devices flattened across storage units.
func (c Config) FlatCmdDevices() []string {
	var total int
	for _, unit := range c.CmdUnits {
		total += len(unit)
	}
	out := make([]string, 0, total)
	for _, unit := range c.CmdUnits {
		out = append(out, unit...)
	}
	return out
}

// DefaultConfPath returns the canonical path for an instance (e.g. /etc/horcm100.conf).
func DefaultConfPath(confDir string, instance int) string {
	if confDir == "" {
		confDir = DefaultConfDir
	}
	return filepath.Join(confDir, fmt.Sprintf("horcm%d.conf", instance))
}

// DaemonName returns the expected Hitachi CCI daemon process name for an instance.
// Hitachi CCI zero-pads single-digit instances (e.g., horcmd_00, horcmd_05, horcmd_100).
func DaemonName(instance int) string {
	return fmt.Sprintf("horcmd_%02d", instance)
}

// InstanceFromFilename extracts the HORCM instance number from "horcm<N>.conf".
func InstanceFromFilename(name string) (int, bool) {
	base := filepath.Base(name)
	if !strings.HasPrefix(base, "horcm") || !strings.HasSuffix(base, ".conf") {
		return 0, false
	}
	numStr := base[len("horcm") : len(base)-len(".conf")]
	if numStr == "" {
		return 0, false
	}
	for i := 0; i < len(numStr); i++ {
		if numStr[i] < '0' || numStr[i] > '9' {
			return 0, false
		}
	}
	inst, err := strconv.Atoi(numStr)
	if err != nil || inst < 0 || inst > MaxInstance {
		return 0, false
	}
	return inst, true
}

func containsWhitespace(s string) bool {
	return strings.ContainsAny(s, " \t\r\n")
}

func isHexByte(s string) bool {
	if len(s) != 2 {
		return false
	}
	for i := 0; i < 2; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// FormatIPCMD normalizes an IP or host[:port] into Linux Hitachi CCI virtual
// IP command device syntax: `\\.\IPCMD-<host>-<port>`.
func FormatIPCMD(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty IPCMD address")
	}
	if containsWhitespace(s) {
		return "", fmt.Errorf("IPCMD address %q must not contain whitespace or newlines", raw)
	}
	if strings.HasPrefix(s, `\\.\IPCMD-`) {
		rest := strings.TrimPrefix(s, `\\.\IPCMD-`)
		if rest == "" {
			return "", fmt.Errorf("incomplete IPCMD entry %q", raw)
		}
		return s, nil
	}
	if strings.HasPrefix(s, "IPCMD-") {
		return `\\.\` + s, nil
	}

	host := s
	port := strconv.Itoa(DefaultIPCMDPort)
	if h, p, err := net.SplitHostPort(s); err == nil {
		host = h
		port = p
	} else if strings.Count(s, ":") == 1 {
		h, p, _ := strings.Cut(s, ":")
		host = h
		port = p
	}
	if host == "" {
		return "", fmt.Errorf("missing host in IPCMD %q", raw)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return "", fmt.Errorf("invalid IPCMD port %q in %q", port, raw)
	}
	return fmt.Sprintf(`\\.\IPCMD-%s-%d`, host, portNum), nil
}

// ParseLDEVSpec parses a CLI flag value "group:dev_name:serial:ldev_id[:mirror_id]"
// into an LDEVEntry, supporting both 0xHHHH/decimal and Hitachi CU:LDEV (HH:HH)
// notation (e.g., "dbgrp:vol01:560123:10:0A" or "dbgrp:vol01:560123:10:0A:2").
func ParseLDEVSpec(spec string) (LDEVEntry, error) {
	if containsWhitespace(strings.TrimSpace(spec)) {
		return LDEVEntry{}, fmt.Errorf("HORCM_LDEV entry %q must not contain whitespace", spec)
	}
	parts := strings.Split(strings.TrimSpace(spec), ":")
	var e LDEVEntry
	switch len(parts) {
	case 4:
		e = LDEVEntry{
			DevGroup: parts[0],
			DevName:  parts[1],
			Serial:   parts[2],
			LDEVID:   parts[3],
		}
	case 5:
		// Detect Hitachi CU:LDEV colon notation (e.g., 10:0A) without MU#.
		if isHexByte(parts[3]) && isHexByte(parts[4]) {
			e = LDEVEntry{
				DevGroup: parts[0],
				DevName:  parts[1],
				Serial:   parts[2],
				LDEVID:   parts[3] + ":" + parts[4],
			}
		} else {
			e = LDEVEntry{
				DevGroup: parts[0],
				DevName:  parts[1],
				Serial:   parts[2],
				LDEVID:   parts[3],
				MirrorID: parts[4],
			}
		}
	case 6:
		// Hitachi CU:LDEV notation WITH MU# (e.g., group:dev:serial:10:0A:2).
		if !isHexByte(parts[3]) || !isHexByte(parts[4]) {
			return LDEVEntry{}, fmt.Errorf("invalid HORCM_LDEV entry %q (expected CU:LDEV hex bytes before MU#)", spec)
		}
		e = LDEVEntry{
			DevGroup: parts[0],
			DevName:  parts[1],
			Serial:   parts[2],
			LDEVID:   parts[3] + ":" + parts[4],
			MirrorID: parts[5],
		}
	default:
		return LDEVEntry{}, fmt.Errorf("invalid HORCM_LDEV entry %q (expected group:dev_name:serial:ldev_id[:mu])", spec)
	}

	if e.DevGroup == "" || e.DevName == "" || e.Serial == "" || e.LDEVID == "" {
		return LDEVEntry{}, fmt.Errorf("incomplete HORCM_LDEV entry %q", spec)
	}
	return e, nil
}

// ParseInstSpec parses a CLI flag value "group:ip_address:service" into an InstEntry.
func ParseInstSpec(spec string) (InstEntry, error) {
	parts := strings.Split(spec, ":")
	if len(parts) != 3 {
		return InstEntry{}, fmt.Errorf("invalid HORCM_INST entry %q (expected group:ip:service)", spec)
	}
	e := InstEntry{
		DevGroup:  strings.TrimSpace(parts[0]),
		IPAddress: strings.TrimSpace(parts[1]),
		Service:   strings.TrimSpace(parts[2]),
	}
	if e.DevGroup == "" || e.IPAddress == "" || e.Service == "" {
		return InstEntry{}, fmt.Errorf("incomplete HORCM_INST entry %q", spec)
	}
	return e, nil
}

// Validate checks a Config for structural errors before rendering or starting.
func (c Config) Validate() error {
	if c.Instance < 0 || c.Instance > MaxInstance {
		return fmt.Errorf("instance %d out of range (0..%d)", c.Instance, MaxInstance)
	}
	if strings.TrimSpace(c.Mon.IPAddress) == "" || containsWhitespace(c.Mon.IPAddress) {
		return fmt.Errorf("HORCM_MON ip_address is required and must not contain whitespace")
	}
	if strings.TrimSpace(c.Mon.Service) == "" || containsWhitespace(c.Mon.Service) {
		return fmt.Errorf("HORCM_MON service/port is required and must not contain whitespace")
	}
	if c.Mon.Poll <= 0 {
		return fmt.Errorf("HORCM_MON poll must be > 0")
	}
	if c.Mon.Timeout <= 0 {
		return fmt.Errorf("HORCM_MON timeout must be > 0")
	}
	devs := c.FlatCmdDevices()
	if len(devs) == 0 {
		return fmt.Errorf("HORCM_CMD requires at least one command device or IPCMD endpoint")
	}
	for _, d := range devs {
		if containsWhitespace(d) {
			return fmt.Errorf("HORCM_CMD device %q must not contain whitespace", d)
		}
	}
	return nil
}

// Render generates a clean, valid Hitachi CCI horcm<N>.conf file body.
func Render(c Config) (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("# Generated by vspctl for HORCM instance %d\n", c.Instance))
	b.WriteString("HORCM_MON\n")
	b.WriteString("#ip_address\tservice\tpoll(10ms)\ttimeout(10ms)\n")
	b.WriteString(fmt.Sprintf("%s\t%s\t%d\t%d\n", c.Mon.IPAddress, c.Mon.Service, c.Mon.Poll, c.Mon.Timeout))

	b.WriteString("\nHORCM_CMD\n")
	b.WriteString("#dev_name\t[dev_name ...]\n")
	for _, unit := range c.CmdUnits {
		clean := make([]string, 0, len(unit))
		for _, dev := range unit {
			if s := strings.TrimSpace(dev); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) > 0 {
			b.WriteString(strings.Join(clean, "\t"))
			b.WriteByte('\n')
		}
	}

	if len(c.LDEVs) > 0 {
		b.WriteString("\nHORCM_LDEV\n")
		b.WriteString("#dev_group\tdev_name\tSerial#\tCU:LDEV(LDEV#)\tMU#\n")
		for _, e := range c.LDEVs {
			if e.MirrorID != "" {
				b.WriteString(fmt.Sprintf("%s\t%s\t%s\t%s\t%s\n", e.DevGroup, e.DevName, e.Serial, e.LDEVID, e.MirrorID))
			} else {
				b.WriteString(fmt.Sprintf("%s\t%s\t%s\t%s\n", e.DevGroup, e.DevName, e.Serial, e.LDEVID))
			}
		}
	}

	if len(c.LDEVGs) > 0 {
		b.WriteString("\nHORCM_LDEVG\n")
		b.WriteString("#copy_group\tldev_group\tSerial#\n")
		for _, g := range c.LDEVGs {
			b.WriteString(fmt.Sprintf("%s\t%s\t%s\n", g.DevGroup, g.GroupName, g.Serial))
		}
	}

	if len(c.Insts) > 0 {
		b.WriteString("\nHORCM_INST\n")
		b.WriteString("#dev_group\tip_address\tservice\n")
		for _, inst := range c.Insts {
			b.WriteString(fmt.Sprintf("%s\t%s\t%s\n", inst.DevGroup, inst.IPAddress, inst.Service))
		}
	}

	return b.String(), nil
}

// ParseFile reads and parses a horcm<N>.conf file from disk, collecting file
// metadata (permissions and owner).
func ParseFile(path string) (Config, error) {
	inst, ok := InstanceFromFilename(path)
	if !ok {
		inst = -1
	}

	f, err := os.Open(path)
	if err != nil {
		return Config{Instance: inst, Path: path}, err
	}
	defer f.Close()

	cfg, err := Parse(f, inst, path)
	if err != nil {
		return cfg, err
	}

	if info, statErr := f.Stat(); statErr == nil {
		cfg.Mode = fmt.Sprintf("%04o", info.Mode().Perm())
		cfg.Owner = fileOwnerName(info)
	}
	return cfg, nil
}

// Parse parses a horcm*.conf stream without regex overhead.
func Parse(r io.Reader, instance int, path string) (Config, error) {
	cfg := Config{
		Instance: instance,
		Path:     path,
	}

	scanner := bufio.NewScanner(r)
	// Support long HORCM_CMD lines with many alternate paths.
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)

	var section string
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		// Strip comments starting with '#'.
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// Detect section headers.
		fields := strings.Fields(line)
		if len(fields) == 1 && strings.HasPrefix(fields[0], "HORCM_") {
			section = fields[0]
			continue
		}

		switch section {
		case "HORCM_MON":
			if len(fields) < 4 {
				cfg.ParseWarnings = append(cfg.ParseWarnings,
					fmt.Sprintf("line %d: malformed HORCM_MON row (expected 4 fields, got %d)", lineNo, len(fields)))
				continue
			}
			poll, err1 := strconv.Atoi(fields[2])
			timeout, err2 := strconv.Atoi(fields[3])
			if err1 != nil || err2 != nil {
				cfg.ParseWarnings = append(cfg.ParseWarnings,
					fmt.Sprintf("line %d: non-numeric poll/timeout in HORCM_MON", lineNo))
				continue
			}
			cfg.Mon = MonitorConfig{
				IPAddress: fields[0],
				Service:   fields[1],
				Poll:      poll,
				Timeout:   timeout,
			}
			cfg.HasMon = true

		case "HORCM_CMD", "HORCM_VCMD":
			unit := make([]string, len(fields))
			copy(unit, fields)
			cfg.CmdUnits = append(cfg.CmdUnits, unit)
			cfg.HasCmd = true

		case "HORCM_LDEV", "HORCM_DEV":
			if len(fields) >= 4 {
				entry := LDEVEntry{
					DevGroup: fields[0],
					DevName:  fields[1],
					Serial:   fields[2],
					LDEVID:   fields[3],
				}
				if len(fields) >= 5 {
					entry.MirrorID = fields[4]
				}
				cfg.LDEVs = append(cfg.LDEVs, entry)
			}

		case "HORCM_LDEVG":
			if len(fields) >= 3 {
				cfg.LDEVGs = append(cfg.LDEVGs, LDEVGroupEntry{
					DevGroup:  fields[0],
					GroupName: fields[1],
					Serial:    fields[2],
				})
			}

		case "HORCM_INST", "HORCM_INSTP":
			if len(fields) >= 3 {
				cfg.Insts = append(cfg.Insts, InstEntry{
					DevGroup:  fields[0],
					IPAddress: fields[1],
					Service:   fields[2],
				})
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return cfg, fmt.Errorf("reading %s: %w", path, err)
	}
	return cfg, nil
}

// WriteAtomic writes content to path via a temp file in the same directory,
// sets permissions and optional owner/group, and atomically renames into place.
func WriteAtomic(path string, content string, mode os.FileMode, ownerUser, ownerGroup string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("ensure config dir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".horcm-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", tmpPath, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpPath, err)
	}

	if ownerUser != "" || ownerGroup != "" {
		uid, gid, err := resolveOwner(ownerUser, ownerGroup)
		if err != nil {
			return err
		}
		// Only chown when effective ownership differs from desired ownership.
		curUID := os.Geteuid()
		curGID := os.Getegid()
		if (uid != -1 && uid != curUID) || (gid != -1 && gid != curGID) {
			if err := os.Chown(tmpPath, uid, gid); err != nil {
				return fmt.Errorf("chown %s to %s:%s failed (run as root or as %s): %w", path, ownerUser, ownerGroup, ownerUser, err)
			}
		}
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpPath, path, err)
	}
	cleanup = false
	return nil
}

func resolveOwner(ownerUser, ownerGroup string) (int, int, error) {
	uid := -1
	gid := -1
	if ownerUser != "" {
		u, err := user.Lookup(ownerUser)
		if err != nil {
			return -1, -1, fmt.Errorf("lookup user %q: %w", ownerUser, err)
		}
		v, err := strconv.Atoi(u.Uid)
		if err != nil {
			return -1, -1, fmt.Errorf("parse uid %q: %w", u.Uid, err)
		}
		uid = v
		if ownerGroup == "" {
			if g, err := strconv.Atoi(u.Gid); err == nil {
				gid = g
			}
		}
	}
	if ownerGroup != "" {
		g, err := user.LookupGroup(ownerGroup)
		if err != nil {
			return -1, -1, fmt.Errorf("lookup group %q: %w", ownerGroup, err)
		}
		v, err := strconv.Atoi(g.Gid)
		if err != nil {
			return -1, -1, fmt.Errorf("parse gid %q: %w", g.Gid, err)
		}
		gid = v
	}
	return uid, gid, nil
}

// RenamePairInFile renames a pair's dev_name inside the HORCM_LDEV or HORCM_DEV
// section of a horcm<N>.conf file while preserving comments, formatting, file
// permissions, and ownership. Returns the matched LDEV string (if present) and
// the updated file content. When dryRun is true, the file is not modified.
func RenamePairInFile(path, group, oldName, newName, ownerUser string, dryRun bool) (ldev string, updated string, err error) {
	if strings.TrimSpace(group) == "" || strings.TrimSpace(oldName) == "" || strings.TrimSpace(newName) == "" {
		return "", "", fmt.Errorf("group, oldName, and newName are required")
	}
	if containsWhitespace(group) || containsWhitespace(oldName) || containsWhitespace(newName) {
		return "", "", fmt.Errorf("group, oldName, and newName must not contain whitespace or newlines")
	}
	if oldName == newName {
		return "", "", fmt.Errorf("old and new pair names are identical (%q)", oldName)
	}

	run := func() error {
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return fmt.Errorf("read %s: %w", path, rErr)
		}
		info, sErr := os.Stat(path)
		if sErr != nil {
			return fmt.Errorf("stat %s: %w", path, sErr)
		}

		lines := strings.Split(string(raw), "\n")
		var section string
		matchedLine := -1
		matchedLDEV := ""

		for i, origLine := range lines {
			code := origLine
			if idx := strings.IndexByte(code, '#'); idx >= 0 {
				code = code[:idx]
			}
			trimmed := strings.TrimSpace(code)
			if trimmed == "" {
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) == 1 && strings.HasPrefix(fields[0], "HORCM_") {
				section = fields[0]
				continue
			}
			if section != "HORCM_LDEV" && section != "HORCM_DEV" {
				continue
			}
			if len(fields) < 4 || fields[0] != group {
				continue
			}
			if fields[1] == newName {
				return fmt.Errorf("pair name %q already exists in group %q in %s (line %d)", newName, group, path, i+1)
			}
			if fields[1] == oldName {
				if matchedLine >= 0 {
					return fmt.Errorf("duplicate pair entry %s/%s in %s (lines %d and %d)", group, oldName, path, matchedLine+1, i+1)
				}
				matchedLine = i
				matchedLDEV = fields[3]
			}
		}

		if matchedLine < 0 {
			return fmt.Errorf("pair %s/%s not found in HORCM_LDEV/HORCM_DEV of %s", group, oldName, path)
		}

		// Replace only the second token (dev_name) on matchedLine while preserving leading/trailing whitespace and inline comments.
		lines[matchedLine] = replaceSecondToken(lines[matchedLine], oldName, newName)
		newContent := strings.Join(lines, "\n")

		if !dryRun {
			owner := ownerUser
			if owner == "" {
				owner = fileOwnerName(info)
			}
			if wErr := WriteAtomic(path, newContent, info.Mode().Perm(), owner, ""); wErr != nil {
				return wErr
			}
		}
		ldev = matchedLDEV
		updated = newContent
		return nil
	}

	if dryRun {
		err = run()
	} else {
		err = withFileLock(path, run)
	}
	return ldev, updated, err
}

func replaceSecondToken(line, oldTok, newTok string) string {
	i := 0
	skipSpace := func() {
		for i < len(line) {
			r, sz := utf8.DecodeRuneInString(line[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += sz
		}
	}
	skipToken := func() {
		for i < len(line) {
			r, sz := utf8.DecodeRuneInString(line[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += sz
		}
	}
	skipSpace()
	skipToken()
	skipSpace()
	if strings.HasPrefix(line[i:], oldTok) {
		return line[:i] + newTok + line[i+len(oldTok):]
	}
	return line
}

// UpsertEntriesOptions specifies entries to idempotently add/update inside an
// existing horcm<N>.conf file without disturbing comments or unrelated sections.
type UpsertEntriesOptions struct {
	LDEVs  []LDEVEntry
	LDEVGs []LDEVGroupEntry
	Insts  []InstEntry
}

// UpsertEntriesInFile idempotently inserts or updates HORCM_LDEV, HORCM_LDEVG,
// and HORCM_INST entries in path while preserving existing comments, layout,
// permissions, and owner (defaults to existing file owner or ownerUser).
// Returns changed=false if all entries already exist identically.
func UpsertEntriesInFile(path string, opts UpsertEntriesOptions, ownerUser string, dryRun bool) (changed bool, updated string, err error) {
	// Validate all tokens against whitespace/newline injection before reading or modifying.
	for _, e := range opts.LDEVs {
		if e.DevGroup == "" || e.DevName == "" || e.Serial == "" || e.LDEVID == "" {
			return false, "", fmt.Errorf("incomplete HORCM_LDEV entry: %+v", e)
		}
		if containsWhitespace(e.DevGroup) || containsWhitespace(e.DevName) || containsWhitespace(e.Serial) || containsWhitespace(e.LDEVID) || containsWhitespace(e.MirrorID) {
			return false, "", fmt.Errorf("HORCM_LDEV entry must not contain whitespace: %+v", e)
		}
	}
	for _, g := range opts.LDEVGs {
		if g.DevGroup == "" || g.GroupName == "" || g.Serial == "" {
			return false, "", fmt.Errorf("incomplete HORCM_LDEVG entry: %+v", g)
		}
		if containsWhitespace(g.DevGroup) || containsWhitespace(g.GroupName) || containsWhitespace(g.Serial) {
			return false, "", fmt.Errorf("HORCM_LDEVG entry must not contain whitespace: %+v", g)
		}
	}
	for _, inst := range opts.Insts {
		if inst.DevGroup == "" || inst.IPAddress == "" || inst.Service == "" {
			return false, "", fmt.Errorf("incomplete HORCM_INST entry: %+v", inst)
		}
		if containsWhitespace(inst.DevGroup) || containsWhitespace(inst.IPAddress) || containsWhitespace(inst.Service) {
			return false, "", fmt.Errorf("HORCM_INST entry must not contain whitespace: %+v", inst)
		}
	}

	run := func() error {
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return fmt.Errorf("read %s: %w", path, rErr)
		}
		info, sErr := os.Stat(path)
		if sErr != nil {
			return fmt.Errorf("stat %s: %w", path, sErr)
		}

		// Normalize CRLF -> LF so updated HORCM files never contain mixed line endings.
		origStr := string(raw)
		content := strings.ReplaceAll(origStr, "\r\n", "\n")

		// Build keyed maps for in-place upsert (preventing duplicate/conflicting rows).
		wantLDEV := make(map[string]LDEVEntry, len(opts.LDEVs))
		for _, e := range opts.LDEVs {
			wantLDEV[e.DevGroup+"\x00"+e.DevName] = e
		}
		wantLDEVG := make(map[string]LDEVGroupEntry, len(opts.LDEVGs))
		for _, g := range opts.LDEVGs {
			wantLDEVG[g.DevGroup] = g
		}
		wantInst := make(map[string]InstEntry, len(opts.Insts))
		for _, inst := range opts.Insts {
			wantInst[inst.DevGroup] = inst
		}

		handledLDEV := make(map[string]bool, len(opts.LDEVs))
		handledLDEVG := make(map[string]bool, len(opts.LDEVGs))
		handledInst := make(map[string]bool, len(opts.Insts))

		lines := strings.Split(content, "\n")
		var section string
		modified := false

		for i, line := range lines {
			code := line
			comment := ""
			if idx := strings.IndexByte(code, '#'); idx >= 0 {
				comment = strings.TrimSpace(code[idx:])
				code = code[:idx]
			}
			trimmed := strings.TrimSpace(code)
			if trimmed == "" {
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) == 1 && strings.HasPrefix(fields[0], "HORCM_") {
				section = fields[0]
				continue
			}

			switch section {
			case "HORCM_LDEV", "HORCM_DEV":
				if len(fields) >= 4 {
					key := fields[0] + "\x00" + fields[1]
					if want, ok := wantLDEV[key]; ok {
						handledLDEV[key] = true
						curMU := ""
						if len(fields) >= 5 {
							curMU = fields[4]
						}
						if fields[2] != want.Serial || !strings.EqualFold(fields[3], want.LDEVID) || curMU != want.MirrorID {
							lines[i] = formatWithInlineComment(formatLDEVLine(want), comment)
							modified = true
						}
					}
				}
			case "HORCM_LDEVG":
				if len(fields) >= 3 {
					key := fields[0]
					if want, ok := wantLDEVG[key]; ok {
						handledLDEVG[key] = true
						if fields[1] != want.GroupName || fields[2] != want.Serial {
							lines[i] = formatWithInlineComment(fmt.Sprintf("%s\t%s\t%s", want.DevGroup, want.GroupName, want.Serial), comment)
							modified = true
						}
					}
				}
			case "HORCM_INST", "HORCM_INSTP":
				if len(fields) >= 3 {
					key := fields[0]
					if want, ok := wantInst[key]; ok {
						handledInst[key] = true
						if fields[1] != want.IPAddress || fields[2] != want.Service {
							lines[i] = formatWithInlineComment(fmt.Sprintf("%s\t%s\t%s", want.DevGroup, want.IPAddress, want.Service), comment)
							modified = true
						}
					}
				}
			}
		}

		// Collect genuinely new entries that did not already exist in the file.
		var newLDEVs, newLDEVGs, newInsts []string
		for _, want := range opts.LDEVs {
			key := want.DevGroup + "\x00" + want.DevName
			if !handledLDEV[key] {
				handledLDEV[key] = true
				newLDEVs = append(newLDEVs, formatLDEVLine(want))
			}
		}
		for _, want := range opts.LDEVGs {
			if !handledLDEVG[want.DevGroup] {
				handledLDEVG[want.DevGroup] = true
				newLDEVGs = append(newLDEVGs, fmt.Sprintf("%s\t%s\t%s", want.DevGroup, want.GroupName, want.Serial))
			}
		}
		for _, want := range opts.Insts {
			if !handledInst[want.DevGroup] {
				handledInst[want.DevGroup] = true
				newInsts = append(newInsts, fmt.Sprintf("%s\t%s\t%s", want.DevGroup, want.IPAddress, want.Service))
			}
		}

		if !modified && len(newLDEVs) == 0 && len(newLDEVGs) == 0 && len(newInsts) == 0 {
			changed = false
			updated = origStr
			return nil
		}

		content = strings.Join(lines, "\n")
		if len(newLDEVs) > 0 {
			content = appendLinesToSection(content, "HORCM_LDEV", "#dev_group\tdev_name\tSerial#\tCU:LDEV(LDEV#)\tMU#", newLDEVs)
		}
		if len(newLDEVGs) > 0 {
			content = appendLinesToSection(content, "HORCM_LDEVG", "#copy_group\tldev_group\tSerial#", newLDEVGs)
		}
		if len(newInsts) > 0 {
			content = appendLinesToSection(content, "HORCM_INST", "#dev_group\tip_address\tservice", newInsts)
		}

		if !dryRun {
			owner := ownerUser
			if owner == "" {
				owner = fileOwnerName(info)
			}
			if wErr := WriteAtomic(path, content, info.Mode().Perm(), owner, ""); wErr != nil {
				return wErr
			}
		}
		changed = true
		updated = content
		return nil
	}

	if dryRun {
		err = run()
	} else {
		err = withFileLock(path, run)
	}
	return changed, updated, err
}

func formatLDEVLine(e LDEVEntry) string {
	if e.MirrorID != "" {
		return fmt.Sprintf("%s\t%s\t%s\t%s\t%s", e.DevGroup, e.DevName, e.Serial, e.LDEVID, e.MirrorID)
	}
	return fmt.Sprintf("%s\t%s\t%s\t%s", e.DevGroup, e.DevName, e.Serial, e.LDEVID)
}

func formatWithInlineComment(row, comment string) string {
	if comment == "" {
		return row
	}
	return row + " " + comment
}

// RemoveGroupEntriesInFile removes all HORCM_LDEV, HORCM_LDEVG, and HORCM_INST
// rows belonging to group from path while preserving all other entries and comments.
func RemoveGroupEntriesInFile(path, group, ownerUser string, dryRun bool) (changed bool, updated string, err error) {
	if strings.TrimSpace(group) == "" || containsWhitespace(group) {
		return false, "", fmt.Errorf("group is required and must not contain whitespace")
	}

	run := func() error {
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return fmt.Errorf("read %s: %w", path, rErr)
		}
		info, sErr := os.Stat(path)
		if sErr != nil {
			return fmt.Errorf("stat %s: %w", path, sErr)
		}

		origStr := string(raw)
		content := strings.ReplaceAll(origStr, "\r\n", "\n")
		lines := strings.Split(content, "\n")
		out := make([]string, 0, len(lines))
		var section string
		removed := 0

		for _, line := range lines {
			code := line
			if idx := strings.IndexByte(code, '#'); idx >= 0 {
				code = code[:idx]
			}
			trimmed := strings.TrimSpace(code)
			if trimmed != "" {
				fields := strings.Fields(trimmed)
				if len(fields) == 1 && strings.HasPrefix(fields[0], "HORCM_") {
					section = fields[0]
				} else if (section == "HORCM_LDEV" || section == "HORCM_DEV" || section == "HORCM_LDEVG" || section == "HORCM_INST" || section == "HORCM_INSTP") &&
					len(fields) >= 3 && fields[0] == group {
					removed++
					continue
				}
			}
			out = append(out, line)
		}

		if removed == 0 {
			changed = false
			updated = origStr
			return nil
		}
		newContent := strings.Join(out, "\n")
		if !dryRun {
			owner := ownerUser
			if owner == "" {
				owner = fileOwnerName(info)
			}
			if wErr := WriteAtomic(path, newContent, info.Mode().Perm(), owner, ""); wErr != nil {
				return wErr
			}
		}
		changed = true
		updated = newContent
		return nil
	}

	if dryRun {
		err = run()
	} else {
		err = withFileLock(path, run)
	}
	return changed, updated, err
}

// appendLinesToSection appends newLines right after the last non-blank entry of
// sectionName, or appends a new section at the end of content if not present.
func appendLinesToSection(content, sectionName, headerComment string, newLines []string) string {
	hadTrailingNL := strings.HasSuffix(content, "\n")
	trimmedContent := strings.TrimSuffix(content, "\n")
	lines := strings.Split(trimmedContent, "\n")

	secStart := -1
	insertAfter := -1
	inSection := false

	for i, line := range lines {
		code := line
		if idx := strings.IndexByte(code, '#'); idx >= 0 {
			code = code[:idx]
		}
		t := strings.TrimSpace(code)
		if t == "" {
			continue
		}
		fields := strings.Fields(t)
		if len(fields) == 1 && strings.HasPrefix(fields[0], "HORCM_") {
			if fields[0] == sectionName {
				secStart = i
				insertAfter = i
				inSection = true
				continue
			}
			if inSection {
				break
			}
		} else if inSection {
			insertAfter = i
		}
	}

	if secStart >= 0 {
		// Advance past all consecutive header comment lines if the section has no data rows yet.
		if insertAfter == secStart {
			for insertAfter+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[insertAfter+1]), "#") {
				insertAfter++
			}
		}
		out := make([]string, 0, len(lines)+len(newLines))
		out = append(out, lines[:insertAfter+1]...)
		out = append(out, newLines...)
		out = append(out, lines[insertAfter+1:]...)
		res := strings.Join(out, "\n")
		if hadTrailingNL {
			res += "\n"
		}
		return res
	}

	// Section does not exist yet: append cleanly at end of file.
	var b strings.Builder
	cleanTail := strings.TrimRight(content, "\r\n")
	b.WriteString(cleanTail)
	if cleanTail != "" {
		b.WriteString("\n\n")
	}
	b.WriteString(sectionName)
	b.WriteByte('\n')
	if headerComment != "" {
		b.WriteString(headerComment)
		b.WriteByte('\n')
	}
	for _, nl := range newLines {
		b.WriteString(nl)
		b.WriteByte('\n')
	}
	return b.String()
}
