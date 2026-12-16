package horcm

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/n8patty/vspctl/internal/execx"
)

// Audit state constants.
const (
	StateRunning  = "RUNNING"
	StateStopped  = "STOPPED"
	StateOrphaned = "ORPHANED"
	StateInvalid  = "INVALID"
)

// AuditOptions controls how HORCM files and processes are audited.
type AuditOptions struct {
	ConfDirs     []string
	ProcRoot     string
	UDSDir       string
	ExpectedUser string
	ExecAs       execx.ExecAsMode
	CheckDevices bool
	Probe        bool
	ProbeTimeout time.Duration
	Concurrency  int
	Only         string // all, running, stopped, orphaned, issues
	Runner       execx.Runner
}

// AuditEntry describes the full status of a single HORCM instance.
type AuditEntry struct {
	Instance      int      `json:"instance"`
	State         string   `json:"state"`
	ConfigPath    string   `json:"config_path,omitempty"`
	ConfigOwner   string   `json:"config_owner,omitempty"`
	ConfigMode    string   `json:"config_mode,omitempty"`
	MonIP         string   `json:"mon_ip,omitempty"`
	Service       string   `json:"service,omitempty"`
	Poll          int      `json:"poll,omitempty"`
	Timeout       int      `json:"timeout,omitempty"`
	CmdDevices    []string `json:"cmd_devices,omitempty"`
	LDEVCount     int      `json:"ldev_count"`
	PID           int      `json:"pid,omitempty"`
	PPID          int      `json:"ppid,omitempty"`
	ProcName      string   `json:"proc_name,omitempty"`
	RunUser       string   `json:"run_user,omitempty"`
	RSSKB         int64    `json:"rss_kb,omitempty"`
	UptimeSec     int64    `json:"uptime_sec,omitempty"`
	StaleSocket   bool     `json:"stale_socket,omitempty"`
	ProbeOK       *bool    `json:"probe_ok,omitempty"`
	ArrayModel    string   `json:"array_model,omitempty"`
	ArraySerial   string   `json:"array_serial,omitempty"`
	ProbeError    string   `json:"probe_error,omitempty"`
	Issues        []string `json:"issues,omitempty"`
}

// AuditSummary aggregates counts across all discovered HORCM instances.
type AuditSummary struct {
	Total         int `json:"total"`
	Running       int `json:"running"`
	Stopped       int `json:"stopped"`
	Orphaned      int `json:"orphaned"`
	Invalid       int `json:"invalid"`
	WithIssues    int `json:"with_issues"`
	PortConflicts int `json:"port_conflicts"`
}

// AuditReport is the complete result of a HORCM audit scan.
type AuditReport struct {
	ExpectedUser   string       `json:"expected_user,omitempty"`
	ConfDirs       []string     `json:"conf_dirs"`
	Summary        AuditSummary `json:"summary"`
	Entries        []AuditEntry `json:"entries"`
	ScanDurationMs float64      `json:"scan_duration_ms"`
}

// Audit discovers all horcm*.conf files across ConfDirs, scans live horcmd_*
// daemons via /proc, detects port/user/device/socket issues, and optionally
// probes live instances for Hitachi array serial/model connectivity.
func Audit(ctx context.Context, opts AuditOptions) (*AuditReport, error) {
	start := time.Now()

	confDirs := opts.ConfDirs
	if len(confDirs) == 0 {
		confDirs = []string{DefaultConfDir}
	}
	procRoot := opts.ProcRoot
	if procRoot == "" {
		procRoot = DefaultProcRoot
	}
	udsDir := opts.UDSDir
	if udsDir == "" {
		udsDir = DefaultUDSDir
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = max(4, runtime.NumCPU()*2)
	}
	probeTimeout := opts.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = 5 * time.Second
	}

	// Step 1: Discover horcm*.conf files and scan /proc concurrently.
	var (
		confPaths []string
		procs     []ProcessInfo
		procErr   error
		wgInit    sync.WaitGroup
	)
	wgInit.Add(2)
	go func() {
		defer wgInit.Done()
		confPaths = discoverConfFiles(confDirs)
	}()
	go func() {
		defer wgInit.Done()
		procs, procErr = ScanProcesses(procRoot)
	}()
	wgInit.Wait()

	if procErr != nil {
		return nil, fmt.Errorf("scan running HORCM processes: %w", procErr)
	}

	// Step 2: Parse all discovered horcm*.conf files in parallel.
	type parsedFile struct {
		path string
		cfg  Config
		err  error
	}
	parsed := make([]parsedFile, len(confPaths))
	if len(confPaths) > 0 {
		workers := min(concurrency, len(confPaths))
		jobs := make(chan int, len(confPaths))
		for i := range confPaths {
			jobs <- i
		}
		close(jobs)

		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for i := range jobs {
					cfg, err := ParseFile(confPaths[i])
					parsed[i] = parsedFile{path: confPaths[i], cfg: cfg, err: err}
				}
			}()
		}
		wg.Wait()
	}

	// Index running processes by instance (preserve duplicates as issues).
	procByInst := make(map[int][]ProcessInfo, len(procs))
	for _, p := range procs {
		procByInst[p.Instance] = append(procByInst[p.Instance], p)
	}

	// Build entries from config files and detect port/service conflicts.
	entriesByInst := make(map[int]*AuditEntry, len(parsed)+len(procByInst))
	serviceUsers := make(map[string][]int, len(parsed))
	var duplicateConfigs []AuditEntry

	for _, pf := range parsed {
		inst := pf.cfg.Instance
		entry := &AuditEntry{
			Instance:   inst,
			ConfigPath: pf.path,
		}

		if pf.err != nil {
			entry.State = StateInvalid
			entry.Issues = append(entry.Issues, fmt.Sprintf("read/parse error: %v", pf.err))
		} else {
			entry.ConfigOwner = pf.cfg.Owner
			entry.ConfigMode = pf.cfg.Mode
			entry.MonIP = pf.cfg.Mon.IPAddress
			entry.Service = pf.cfg.Mon.Service
			entry.Poll = pf.cfg.Mon.Poll
			entry.Timeout = pf.cfg.Mon.Timeout
			entry.CmdDevices = pf.cfg.FlatCmdDevices()
			entry.LDEVCount = len(pf.cfg.LDEVs)

			if !pf.cfg.HasMon {
				entry.Issues = append(entry.Issues, "missing HORCM_MON section")
			}
			if !pf.cfg.HasCmd || len(entry.CmdDevices) == 0 {
				entry.Issues = append(entry.Issues, "missing HORCM_CMD section")
			}
			for _, w := range pf.cfg.ParseWarnings {
				entry.Issues = append(entry.Issues, w)
			}
			if opts.ExpectedUser != "" && entry.ConfigOwner != "" && entry.ConfigOwner != opts.ExpectedUser {
				entry.Issues = append(entry.Issues,
					fmt.Sprintf("config owned by %s (expected %s)", entry.ConfigOwner, opts.ExpectedUser))
			}
			if opts.CheckDevices {
				for _, dev := range entry.CmdDevices {
					if strings.HasPrefix(dev, "/dev/") {
						if _, err := os.Stat(dev); err != nil {
							entry.Issues = append(entry.Issues, fmt.Sprintf("command device missing: %s", dev))
						}
					}
				}
			}
			if entry.Service != "" {
				key := strings.ToLower(entry.Service)
				if !slices.Contains(serviceUsers[key], inst) {
					serviceUsers[key] = append(serviceUsers[key], inst)
				}
			}
		}

		if _, exists := entriesByInst[inst]; exists {
			entry.State = StateInvalid
			entry.Issues = append(entry.Issues, "duplicate horcm config for same instance")
			duplicateConfigs = append(duplicateConfigs, *entry)
			continue
		}
		entriesByInst[inst] = entry
	}

	// Cross-reference running horcmd processes against discovered configs.
	for inst, plist := range procByInst {
		primary := plist[0]
		entry, exists := entriesByInst[inst]
		if !exists {
			entry = &AuditEntry{
				Instance: inst,
				State:    StateOrphaned,
				Issues:   []string{"running daemon has no matching horcm.conf in audited directories"},
			}
			entriesByInst[inst] = entry
		} else if entry.State != StateInvalid {
			entry.State = StateRunning
		}

		entry.PID = primary.PID
		entry.PPID = primary.PPID
		entry.ProcName = primary.Name
		entry.RunUser = primary.User
		entry.RSSKB = primary.RSSKB
		entry.UptimeSec = primary.UptimeSec

		if len(plist) > 1 {
			entry.Issues = append(entry.Issues, fmt.Sprintf("%d horcmd processes running for instance %d", len(plist), inst))
		}
		if opts.ExpectedUser != "" && primary.User != "" && primary.User != opts.ExpectedUser {
			entry.Issues = append(entry.Issues,
				fmt.Sprintf("running as %s (expected %s)", primary.User, opts.ExpectedUser))
		}
	}

	// Mark remaining config entries without running daemons as STOPPED and check stale UDS sockets.
	for _, entry := range entriesByInst {
		if entry.State == "" {
			if !hasCriticalConfigMissing(entry) {
				entry.State = StateStopped
			} else {
				entry.State = StateInvalid
			}
		}
		if entry.State == StateStopped {
			if hasStaleSocket(udsDir, entry.Instance) {
				entry.StaleSocket = true
				entry.Issues = append(entry.Issues, fmt.Sprintf("stale socket in %s", udsDir))
			}
		}
	}

	// Record port/service conflicts across instances.
	conflictCount := 0
	for svc, insts := range serviceUsers {
		if len(insts) <= 1 {
			continue
		}
		slices.Sort(insts)
		conflictCount++
		for _, inst := range insts {
			if e, ok := entriesByInst[inst]; ok {
				e.Issues = append(e.Issues, fmt.Sprintf("service/port %q conflicts with instances %v", svc, insts))
			}
		}
	}

	// Collect and sort all entries by instance ID.
	allEntries := make([]AuditEntry, 0, len(entriesByInst)+len(duplicateConfigs))
	for _, e := range entriesByInst {
		allEntries = append(allEntries, *e)
	}
	allEntries = append(allEntries, duplicateConfigs...)
	slices.SortFunc(allEntries, func(a, b AuditEntry) int {
		if c := cmp.Compare(a.Instance, b.Instance); c != 0 {
			return c
		}
		return cmp.Compare(a.ConfigPath, b.ConfigPath)
	})

	// Step 3: Optional concurrent live connectivity probes against running instances.
	if opts.Probe && opts.Runner != nil {
		probeIndices := make([]int, 0, len(allEntries))
		for i := range allEntries {
			if allEntries[i].State == StateRunning || allEntries[i].State == StateOrphaned {
				probeIndices = append(probeIndices, i)
			}
		}
		if len(probeIndices) > 0 {
			workers := min(concurrency, len(probeIndices))
			jobs := make(chan int, len(probeIndices))
			for _, idx := range probeIndices {
				jobs <- idx
			}
			close(jobs)

			var wg sync.WaitGroup
			wg.Add(workers)
			for range workers {
				go func() {
					defer wg.Done()
					for idx := range jobs {
						probeUser := allEntries[idx].RunUser
						if probeUser == "" {
							probeUser = opts.ExpectedUser
						}
						probeInstance(ctx, opts.Runner, probeUser, opts.ExecAs, probeTimeout, &allEntries[idx])
					}
				}()
			}
			wg.Wait()
		}
	}

	// Build summary from all entries (before optional display filtering).
	summary := AuditSummary{
		Total:         len(allEntries),
		PortConflicts: conflictCount,
	}
	for _, e := range allEntries {
		switch e.State {
		case StateRunning:
			summary.Running++
		case StateStopped:
			summary.Stopped++
		case StateOrphaned:
			summary.Orphaned++
		case StateInvalid:
			summary.Invalid++
		}
		if len(e.Issues) > 0 {
			summary.WithIssues++
		}
	}

	filtered := filterAuditEntries(allEntries, opts.Only)

	return &AuditReport{
		ExpectedUser:   opts.ExpectedUser,
		ConfDirs:       confDirs,
		Summary:        summary,
		Entries:        filtered,
		ScanDurationMs: float64(time.Since(start).Microseconds()) / 1000.0,
	}, nil
}

// FindServiceConflict checks whether any existing horcm*.conf file in confDir
// (other than excludeInstance) already uses the given HORCM_MON service/port.
func FindServiceConflict(confDir, service string, excludeInstance int) (int, string, bool) {
	if service == "" {
		return 0, "", false
	}
	target := strings.ToLower(strings.TrimSpace(service))
	paths := discoverConfFiles([]string{confDir})
	for _, p := range paths {
		cfg, err := ParseFile(p)
		if err != nil || cfg.Instance == excludeInstance {
			continue
		}
		if strings.ToLower(strings.TrimSpace(cfg.Mon.Service)) == target {
			return cfg.Instance, p, true
		}
	}
	return 0, "", false
}

func discoverConfFiles(dirs []string) []string {
	seen := make(map[string]struct{}, 32)
	var out []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if _, ok := InstanceFromFilename(entry.Name()); !ok {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			if _, dup := seen[full]; !dup {
				seen[full] = struct{}{}
				out = append(out, full)
			}
		}
	}
	slices.Sort(out)
	return out
}

func hasCriticalConfigMissing(e *AuditEntry) bool {
	return e.MonIP == "" || e.Service == "" || len(e.CmdDevices) == 0
}

func hasStaleSocket(udsDir string, instance int) bool {
	candidates := []string{
		filepath.Join(udsDir, fmt.Sprintf(".uds_%02d", instance)),
		filepath.Join(udsDir, fmt.Sprintf(".uds_%d", instance)),
		filepath.Join(udsDir, fmt.Sprintf("horcmd_%02d", instance)),
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func probeInstance(ctx context.Context, runner execx.Runner, runUser string, execAs execx.ExecAsMode, timeout time.Duration, entry *AuditEntry) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	spec := execx.CommandSpec{
		Name:   "raidqry",
		Args:   []string{"-l", fmt.Sprintf("-I%d", entry.Instance)},
		Env:    []string{fmt.Sprintf("HORCMINST=%d", entry.Instance)},
		User:   runUser,
		ExecAs: execAs,
	}
	res, err := runner.Run(pctx, spec)
	ok := err == nil
	entry.ProbeOK = &ok
	if err != nil {
		entry.ProbeError = strings.TrimSpace(err.Error())
		entry.Issues = append(entry.Issues, "array probe failed")
		return
	}

	// Parse raidqry -l output:
	// No  Group  Hostname  HORCM_ver  Uid  Serial#  Micro_ver  Cache(MB)
	// 1   ---    host01    01-67-03   0    512345   90-08-01   524288
	lines := strings.Split(res.Stdout, "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 7 && isAllDigits(fields[0]) {
			entry.ArraySerial = fields[5]
			entry.ArrayModel = "Micro " + fields[6]
			break
		}
	}
}

func filterAuditEntries(entries []AuditEntry, only string) []AuditEntry {
	mode := strings.ToLower(strings.TrimSpace(only))
	if mode == "" || mode == "all" {
		return entries
	}
	out := make([]AuditEntry, 0, len(entries))
	for _, e := range entries {
		switch mode {
		case "running":
			if e.State == StateRunning {
				out = append(out, e)
			}
		case "stopped":
			if e.State == StateStopped {
				out = append(out, e)
			}
		case "orphaned":
			if e.State == StateOrphaned {
				out = append(out, e)
			}
		case "issues":
			if len(e.Issues) > 0 || e.State == StateOrphaned || e.State == StateInvalid {
				out = append(out, e)
			}
		}
	}
	return out
}
