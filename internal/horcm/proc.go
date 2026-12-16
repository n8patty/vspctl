package horcm

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// DefaultProcRoot is the Linux procfs mount point.
const DefaultProcRoot = "/proc"

// ProcessInfo represents a live horcmd_<instance> daemon discovered from /proc.
type ProcessInfo struct {
	Instance  int    `json:"instance"`
	PID       int    `json:"pid"`
	PPID      int    `json:"ppid"`
	Name      string `json:"name"`
	User      string `json:"user"`
	UID       int    `json:"uid"`
	Cmdline   string `json:"cmdline,omitempty"`
	RSSKB     int64  `json:"rss_kb,omitempty"`
	UptimeSec int64  `json:"uptime_sec,omitempty"`
}

// ParseDaemonName extracts the HORCM instance number from a process name like
// "horcmd_00", "horcmd_05", "horcmd_100", or "/HORCM/usr/bin/horcmd_10".
func ParseDaemonName(name string) (int, bool) {
	base := filepath.Base(strings.TrimSpace(name))
	if !strings.HasPrefix(base, "horcmd_") {
		return 0, false
	}
	suffix := base[len("horcmd_"):]
	if suffix == "" {
		return 0, false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return 0, false
		}
	}
	inst, err := strconv.Atoi(suffix)
	if err != nil || inst < 0 || inst > MaxInstance {
		return 0, false
	}
	return inst, true
}

// ScanProcesses performs a high-speed native Linux /proc scan to locate all
// running horcmd_* daemons without spawning ps/grep subprocesses.
func ScanProcesses(procRoot string) ([]ProcessInfo, error) {
	if procRoot == "" {
		procRoot = DefaultProcRoot
	}

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", procRoot, err)
	}

	systemUptime := readSystemUptime(procRoot)
	uidCache := make(map[int]string, 16)
	var procs []ProcessInfo

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pidStr := entry.Name()
		if !isAllDigits(pidStr) {
			continue
		}

		pidDir := filepath.Join(procRoot, pidStr)

		// Fast path: read the tiny /proc/<pid>/comm file first (~10 bytes).
		// Non-horcmd processes are rejected immediately with a single read.
		commBytes, err := os.ReadFile(filepath.Join(pidDir, "comm"))
		if err != nil {
			continue
		}
		comm := strings.TrimSpace(string(commBytes))
		inst, ok := ParseDaemonName(comm)

		var cmdline string
		if !ok {
			// Fallback: handle kernels/wrappers where argv[0] holds horcmd_XXXX
			// beyond TASK_COMM_LEN or wrapped execution.
			if !strings.HasPrefix(comm, "horcm") {
				continue
			}
			cmdBytes, err := os.ReadFile(filepath.Join(pidDir, "cmdline"))
			if err != nil || len(cmdBytes) == 0 {
				continue
			}
			args := splitCmdline(cmdBytes)
			if len(args) == 0 {
				continue
			}
			inst, ok = ParseDaemonName(args[0])
			if !ok {
				continue
			}
			cmdline = strings.Join(args, " ")
		} else {
			if cmdBytes, err := os.ReadFile(filepath.Join(pidDir, "cmdline")); err == nil && len(cmdBytes) > 0 {
				cmdline = strings.Join(splitCmdline(cmdBytes), " ")
			}
		}

		pid, _ := strconv.Atoi(pidStr)
		p := ProcessInfo{
			Instance: inst,
			PID:      pid,
			Name:     comm,
			Cmdline:  cmdline,
			UID:      -1,
		}

		if !parseProcStatus(filepath.Join(pidDir, "status"), &p) {
			// Process exited between reading /proc/<pid>/comm and /proc/<pid>/status.
			continue
		}
		if p.UID >= 0 {
			p.User = lookupUserCached(p.UID, uidCache)
		}
		if systemUptime > 0 {
			p.UptimeSec = readProcUptime(filepath.Join(pidDir, "stat"), systemUptime)
		}

		procs = append(procs, p)
	}

	return procs, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func splitCmdline(raw []byte) []string {
	parts := bytes.Split(raw, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func parseProcStatus(statusPath string, p *ProcessInfo) bool {
	f, err := os.Open(statusPath)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	found := 0
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "PPid:"):
			if v, err := strconv.Atoi(strings.TrimSpace(line[len("PPid:"):])); err == nil {
				p.PPID = v
			}
			found++
		case strings.HasPrefix(line, "Uid:"):
			// Format: Uid:\tReal\tEffective\tSaved\tFS
			fields := strings.Fields(line[len("Uid:"):])
			if len(fields) >= 2 {
				if v, err := strconv.Atoi(fields[1]); err == nil {
					p.UID = v
				}
			} else if len(fields) == 1 {
				if v, err := strconv.Atoi(fields[0]); err == nil {
					p.UID = v
				}
			}
			found++
		case strings.HasPrefix(line, "VmRSS:"):
			fields := strings.Fields(line[len("VmRSS:"):])
			if len(fields) >= 1 {
				if v, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
					p.RSSKB = v
				}
			}
			found++
		}
		if found >= 3 {
			break
		}
	}
	return p.UID >= 0
}

func readSystemUptime(procRoot string) float64 {
	raw, err := os.ReadFile(filepath.Join(procRoot, "uptime"))
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return v
}

func readProcUptime(statPath string, sysUptime float64) int64 {
	raw, err := os.ReadFile(statPath)
	if err != nil {
		return 0
	}
	// Fields after closing ')' of comm start at field index 3 (state).
	// Field 22 (1-based) is starttime in clock ticks -> index 19 after ')'.
	idx := bytes.LastIndexByte(raw, ')')
	if idx < 0 || idx+2 >= len(raw) {
		return 0
	}
	fields := strings.Fields(string(raw[idx+2:]))
	if len(fields) <= 19 {
		return 0
	}
	startTicks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0
	}
	const clkTck = 100.0 // Standard Linux USER_HZ.
	elapsed := sysUptime - (float64(startTicks) / clkTck)
	if elapsed < 0 {
		return 0
	}
	return int64(elapsed)
}

func lookupUserCached(uid int, cache map[int]string) string {
	if name, ok := cache[uid]; ok {
		return name
	}
	uidStr := strconv.Itoa(uid)
	if u, err := user.LookupId(uidStr); err == nil {
		cache[uid] = u.Username
		return u.Username
	}
	cache[uid] = uidStr
	return uidStr
}

func fileOwnerName(info os.FileInfo) string {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	uidStr := strconv.Itoa(int(st.Uid))
	if u, err := user.LookupId(uidStr); err == nil {
		return u.Username
	}
	return uidStr
}
