package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultSearchPaths lists standard Hitachi CCI and system binary locations.
var DefaultSearchPaths = []string{
	"/HORCM/usr/bin",
	"/usr/bin",
	"/usr/sbin",
	"/usr/local/bin",
	"/bin",
	"/sbin",
}

// ExecAsMode controls how commands are executed as a different OS user.
type ExecAsMode string

const (
	ExecAsAuto   ExecAsMode = "auto"
	ExecAsDirect ExecAsMode = "direct"
	ExecAsCred   ExecAsMode = "cred"
	ExecAsSudo   ExecAsMode = "sudo"
	ExecAsSu     ExecAsMode = "su"
)

// CommandSpec describes a subprocess invocation.
type CommandSpec struct {
	Name     string
	Args     []string
	Env      []string   // Additional KEY=VALUE entries merged over the base environment.
	UnsetEnv []string   // Environment variable names explicitly removed from the child process.
	Dir      string     // Optional working directory.
	User     string     // Optional target OS username (e.g., "dsan001").
	ExecAs   ExecAsMode // How to switch to User; defaults to ExecAsAuto.
	Stdin    io.Reader  // Optional stdin payload.
}

// FormatCommand renders a readable shell-safe command preview.
func (s CommandSpec) FormatCommand() string {
	var b strings.Builder
	if s.User != "" {
		b.WriteString("[as ")
		b.WriteString(s.User)
		b.WriteString("] ")
	}
	if len(s.Env) > 0 {
		for _, kv := range s.Env {
			b.WriteString(redactEnv(kv))
			b.WriteByte(' ')
		}
	}
	b.WriteString(shellQuote(s.Name))
	for i, a := range s.Args {
		b.WriteByte(' ')
		if i >= 2 && s.Args[i-2] == "-login" {
			b.WriteString("***")
		} else {
			b.WriteString(shellQuote(a))
		}
	}
	return b.String()
}

// Result holds subprocess outputs and timing metadata.
type Result struct {
	Stdout      string
	Stderr      string
	ExitCode    int
	Duration    time.Duration
	CommandLine string
}

// Runner executes external commands and resolves binary paths.
type Runner interface {
	Run(ctx context.Context, spec CommandSpec) (Result, error)
	LookPath(file string) (string, error)
}

// OSRunner executes real OS subprocesses with Hitachi CCI path discovery and
// user-switching support.
type OSRunner struct {
	ExtraPaths []string
	Verbose    bool
	LogWriter  io.Writer
	CurrentUID func() int // Injectable for tests; defaults to os.Geteuid.

	logMu sync.Mutex
}

// NewOSRunner returns an OSRunner configured with standard Hitachi CCI paths.
func NewOSRunner(verbose bool, logWriter io.Writer) *OSRunner {
	if logWriter == nil {
		logWriter = os.Stderr
	}
	return &OSRunner{
		ExtraPaths: DefaultSearchPaths,
		Verbose:    verbose,
		LogWriter:  logWriter,
		CurrentUID: os.Geteuid,
	}
}

// LookPath searches PATH and DefaultSearchPaths for an executable binary.
func (r *OSRunner) LookPath(file string) (string, error) {
	if p, err := exec.LookPath(file); err == nil {
		return p, nil
	}
	paths := r.ExtraPaths
	if len(paths) == 0 {
		paths = DefaultSearchPaths
	}
	for _, dir := range paths {
		candidate := filepath.Join(dir, file)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in PATH or CCI directories (%s)", file, strings.Join(paths, ":"))
}

// Run executes the requested command with context cancellation and optional user switching.
func (r *OSRunner) Run(ctx context.Context, spec CommandSpec) (Result, error) {
	if spec.Name == "" {
		return Result{}, errors.New("empty command name")
	}

	resolvedBin := spec.Name
	if !strings.ContainsRune(spec.Name, '/') {
		if p, err := r.LookPath(spec.Name); err == nil {
			resolvedBin = p
		}
	}

	cmd, cmdLine, err := r.buildCmd(ctx, resolvedBin, spec)
	if err != nil {
		return Result{CommandLine: spec.FormatCommand()}, err
	}

	if r.Verbose && r.LogWriter != nil {
		r.logMu.Lock()
		fmt.Fprintf(r.LogWriter, "+ %s\n", cmdLine)
		r.logMu.Unlock()
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if spec.Stdin != nil {
		cmd.Stdin = spec.Stdin
	}

	start := time.Now()
	runErr := cmd.Run()
	dur := time.Since(start)

	res := Result{
		Stdout:      stdout.String(),
		Stderr:      stderr.String(),
		Duration:    dur,
		CommandLine: cmdLine,
	}

	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		errMsg := strings.TrimSpace(res.Stderr)
		if errMsg == "" {
			errMsg = strings.TrimSpace(res.Stdout)
		}
		if errMsg != "" {
			return res, fmt.Errorf("command failed (exit %d): %s: %w", res.ExitCode, errMsg, runErr)
		}
		return res, fmt.Errorf("command failed (exit %d): %w", res.ExitCode, runErr)
	}

	return res, nil
}

func (r *OSRunner) buildCmd(ctx context.Context, resolvedBin string, spec CommandSpec) (*exec.Cmd, string, error) {
	baseEnv := mergeEnv(os.Environ(), append([]string{ensureCCIPath()}, spec.Env...), spec.UnsetEnv)

	mode := spec.ExecAs
	if mode == "" {
		mode = ExecAsAuto
	}

	if spec.User == "" || mode == ExecAsDirect {
		cmd := exec.CommandContext(ctx, resolvedBin, spec.Args...)
		cmd.Env = baseEnv
		cmd.Dir = spec.Dir
		return cmd, spec.FormatCommand(), nil
	}

	uidFn := r.CurrentUID
	if uidFn == nil {
		uidFn = os.Geteuid
	}
	euid := uidFn()

	// Check if already running as the target user.
	targetUser, lookupErr := user.Lookup(spec.User)
	if lookupErr == nil {
		if targetUID, err := strconv.Atoi(targetUser.Uid); err == nil && targetUID == euid {
			cmd := exec.CommandContext(ctx, resolvedBin, spec.Args...)
			cmd.Env = baseEnv
			cmd.Dir = spec.Dir
			return cmd, spec.FormatCommand(), nil
		}
	}

	if mode == ExecAsAuto {
		if euid == 0 && lookupErr == nil {
			mode = ExecAsCred
		} else {
			mode = ExecAsSudo
		}
	}

	switch mode {
	case ExecAsCred:
		if lookupErr != nil {
			return nil, "", fmt.Errorf("cannot switch to user %q: %w", spec.User, lookupErr)
		}
		cred, err := buildCredential(targetUser)
		if err != nil {
			return nil, "", err
		}
		userEnv := []string{
			"USER=" + targetUser.Username,
			"LOGNAME=" + targetUser.Username,
			"HOME=" + targetUser.HomeDir,
		}
		cmd := exec.CommandContext(ctx, resolvedBin, spec.Args...)
		cmd.Env = mergeEnv(baseEnv, userEnv, spec.UnsetEnv)
		cmd.Dir = spec.Dir
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
		return cmd, spec.FormatCommand(), nil

	case ExecAsSudo:
		sudoPath, err := r.LookPath("sudo")
		if err != nil {
			return nil, "", fmt.Errorf("sudo required to run as %q: %w", spec.User, err)
		}
		sudoArgs := []string{"-n", "-u", spec.User, "--", "env"}
		for _, k := range spec.UnsetEnv {
			if k != "" {
				sudoArgs = append(sudoArgs, "-u", k)
			}
		}
		// Pass explicit HORCM/CCI env vars through `env` so sudo's env_reset preserves them.
		envPrefix := append([]string{ensureCCIPath()}, spec.Env...)
		sudoArgs = append(sudoArgs, envPrefix...)
		sudoArgs = append(sudoArgs, resolvedBin)
		sudoArgs = append(sudoArgs, spec.Args...)

		cmd := exec.CommandContext(ctx, sudoPath, sudoArgs...)
		cmd.Env = baseEnv
		cmd.Dir = spec.Dir
		return cmd, formatExecPreview("sudo", sudoArgs), nil

	case ExecAsSu:
		suPath, err := r.LookPath("su")
		if err != nil {
			return nil, "", fmt.Errorf("su required to run as %q: %w", spec.User, err)
		}
		envList := append([]string{ensureCCIPath()}, spec.Env...)
		inner := buildShellLine(envList, spec.UnsetEnv, resolvedBin, spec.Args)
		suArgs := []string{"-s", "/bin/sh", spec.User, "-c", inner}
		cmd := exec.CommandContext(ctx, suPath, suArgs...)
		cmd.Env = baseEnv
		cmd.Dir = spec.Dir
		redactedInner := buildShellLineRedacted(envList, resolvedBin, spec.Args)
		return cmd, formatExecPreview("su", []string{"-s", "/bin/sh", spec.User, "-c", redactedInner}), nil

	default:
		return nil, "", fmt.Errorf("unsupported --exec-as mode %q (valid: auto, direct, cred, sudo, su)", mode)
	}
}

func buildCredential(u *user.User) (*syscall.Credential, error) {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid uid %q for user %q: %w", u.Uid, u.Username, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid gid %q for user %q: %w", u.Gid, u.Username, err)
	}
	cred := &syscall.Credential{
		Uid: uint32(uid),
		Gid: uint32(gid),
	}
	if groupIDs, err := u.GroupIds(); err == nil {
		groups := make([]uint32, 0, len(groupIDs))
		for _, gs := range groupIDs {
			if g, err := strconv.ParseUint(gs, 10, 32); err == nil {
				groups = append(groups, uint32(g))
			}
		}
		cred.Groups = groups
	}
	return cred, nil
}

func ensureCCIPath() string {
	cur := os.Getenv("PATH")
	parts := strings.Split(cur, ":")
	seen := make(map[string]struct{}, len(parts)+len(DefaultSearchPaths))
	out := make([]string, 0, len(parts)+len(DefaultSearchPaths))

	// Put /HORCM/usr/bin first if not already present so Hitachi CCI tools resolve cleanly.
	for _, p := range append([]string{"/HORCM/usr/bin"}, parts...) {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range DefaultSearchPaths {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return "PATH=" + strings.Join(out, ":")
}

func mergeEnv(base, overrides, unset []string) []string {
	unsetSet := make(map[string]struct{}, len(unset))
	for _, k := range unset {
		if k != "" {
			unsetSet[k] = struct{}{}
		}
	}
	idx := make(map[string]int, len(base)+len(overrides))
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, drop := unsetSet[k]; drop {
			continue
		}
		if pos, exists := idx[k]; exists {
			out[pos] = kv
		} else {
			idx[k] = len(out)
			out = append(out, kv)
		}
	}
	for _, kv := range overrides {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, drop := unsetSet[k]; drop {
			continue
		}
		if pos, exists := idx[k]; exists {
			out[pos] = kv
		} else {
			idx[k] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

func buildShellLine(env, unset []string, bin string, args []string) string {
	var b strings.Builder
	for _, k := range unset {
		if k != "" {
			b.WriteString("unset ")
			b.WriteString(shellQuote(k))
			b.WriteString("; ")
		}
	}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(shellQuote(v))
		b.WriteByte(' ')
	}
	b.WriteString(shellQuote(bin))
	for _, a := range args {
		b.WriteByte(' ')
		b.WriteString(shellQuote(a))
	}
	return b.String()
}

func buildShellLineRedacted(env []string, bin string, args []string) string {
	var b strings.Builder
	for _, kv := range env {
		b.WriteString(redactEnv(kv))
		b.WriteByte(' ')
	}
	b.WriteString(shellQuote(bin))
	for i, a := range args {
		b.WriteByte(' ')
		if i >= 2 && args[i-2] == "-login" {
			b.WriteString("***")
		} else {
			b.WriteString(shellQuote(a))
		}
	}
	return b.String()
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '=' || c == '+' || c == '@') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func formatExecPreview(bin string, args []string) string {
	var b strings.Builder
	b.WriteString(shellQuote(bin))
	for i, a := range args {
		b.WriteByte(' ')
		if i >= 2 && args[i-2] == "-login" {
			b.WriteString("***")
		} else if strings.Contains(a, "=") {
			b.WriteString(redactEnv(a))
		} else {
			b.WriteString(shellQuote(a))
		}
	}
	return b.String()
}

func redactEnv(kv string) string {
	k, v, ok := strings.Cut(kv, "=")
	if !ok {
		return shellQuote(kv)
	}
	upper := strings.ToUpper(k)
	if strings.Contains(upper, "PASS") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "TOKEN") {
		return k + "=***"
	}
	return k + "=" + shellQuote(v)
}

// MockRunner is a thread-safe test double implementing Runner.
type MockRunner struct {
	mu      sync.Mutex
	Calls   []CommandSpec
	Handler func(ctx context.Context, spec CommandSpec) (Result, error)
	Bins    map[string]string
}

// Run records the invocation and delegates to Handler.
func (m *MockRunner) Run(ctx context.Context, spec CommandSpec) (Result, error) {
	m.mu.Lock()
	// Make a defensive copy of Args, Env, and UnsetEnv so callers can inspect safely.
	copied := spec
	copied.Args = append([]string(nil), spec.Args...)
	copied.Env = append([]string(nil), spec.Env...)
	copied.UnsetEnv = append([]string(nil), spec.UnsetEnv...)
	m.Calls = append(m.Calls, copied)
	handler := m.Handler
	m.mu.Unlock()

	if handler == nil {
		return Result{CommandLine: spec.FormatCommand()}, nil
	}
	res, err := handler(ctx, spec)
	if res.CommandLine == "" {
		res.CommandLine = spec.FormatCommand()
	}
	return res, err
}

// LookPath looks up a binary from Bins or returns /HORCM/usr/bin/<file>.
func (m *MockRunner) LookPath(file string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Bins != nil {
		if p, ok := m.Bins[file]; ok {
			if p == "" {
				return "", fmt.Errorf("executable %q not found", file)
			}
			return p, nil
		}
	}
	return filepath.Join("/HORCM/usr/bin", file), nil
}

// RecordedCalls returns a snapshot of recorded command calls.
func (m *MockRunner) RecordedCalls() []CommandSpec {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CommandSpec, len(m.Calls))
	copy(out, m.Calls)
	return out
}
