package output

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
)

// Format selects the output rendering mode.
type Format string

const (
	FormatTable Format = "table"
	FormatJSON  Format = "json"
)

// Printer writes structured tables and JSON responses cleanly.
type Printer struct {
	Out    io.Writer
	Err    io.Writer
	Format Format
	Color  bool
}

// NewPrinter constructs a Printer with automatic TTY color detection.
func NewPrinter(out, errOut io.Writer, asJSON, noColor bool) *Printer {
	if out == nil {
		out = os.Stdout
	}
	if errOut == nil {
		errOut = os.Stderr
	}
	format := FormatTable
	if asJSON {
		format = FormatJSON
	}
	useColor := !asJSON && !noColor && os.Getenv("NO_COLOR") == "" && isTerminal(out)
	return &Printer{
		Out:    out,
		Err:    errOut,
		Format: format,
		Color:  useColor,
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

// WriteJSON pretty-prints v as indented JSON.
func (p *Printer) WriteJSON(v any) error {
	enc := json.NewEncoder(p.Out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// WriteTable writes an aligned header + rows table using text/tabwriter.
func (p *Printer) WriteTable(headers []string, rows [][]string) error {
	tw := tabwriter.NewWriter(p.Out, 0, 4, 2, ' ', 0)
	if len(headers) > 0 {
		if _, err := fmt.Fprintln(tw, strings.Join(headers, "\t")); err != nil {
			return err
		}
		sep := make([]string, len(headers))
		for i, h := range headers {
			sep[i] = strings.Repeat("-", len(h))
		}
		if _, err := fmt.Fprintln(tw, strings.Join(sep, "\t")); err != nil {
			return err
		}
	}
	for _, row := range rows {
		if _, err := fmt.Fprintln(tw, strings.Join(row, "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// Badge colorizes a status string when terminal color is enabled.
func (p *Printer) Badge(status string) string {
	if !p.Color {
		return status
	}
	switch strings.ToUpper(status) {
	case "RUNNING", "OK", "NORMAL", "NML", "PAIR", "PSUS", "SMPL", "CREATED", "CLONED", "SPLIT", "ONLINE":
		return "\x1b[32m" + status + "\x1b[0m"
	case "STOPPED", "WARN", "WARNING", "COPY", "PDUB", "SMP", "DRY-RUN":
		return "\x1b[33m" + status + "\x1b[0m"
	case "ORPHANED", "INVALID", "ERROR", "FAILED", "PSUE", "BLK", "OFFLINE", "CONFLICT":
		return "\x1b[31m" + status + "\x1b[0m"
	default:
		return status
	}
}

// NormalizeCapacity converts user-friendly capacity strings into canonical Hitachi
// raidcom format (e.g., "100GB" -> "100G", "2tb" -> "2T", "512MB" -> "512M",
// "20971520" -> "20971520" blocks).
func NormalizeCapacity(raw string) (string, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if s == "" {
		return "", fmt.Errorf("empty capacity value")
	}

	// Support suffixes: T/TB/TIB, G/GB/GIB, M/MB/MIB, K/KB/KIB, B/BLK, CYL
	type suffixRule struct {
		suffix string
		unit   string
	}
	// Order multi-character suffixes before single-character suffixes so e.g. "BLK"
	// matches before "K" and "GB" matches before "B".
	rules := []suffixRule{
		{"TIB", "T"}, {"GIB", "G"}, {"MIB", "M"}, {"KIB", "K"}, {"BLK", ""},
		{"TB", "T"}, {"GB", "G"}, {"MB", "M"}, {"KB", "K"},
		{"T", "T"}, {"G", "G"}, {"M", "M"}, {"K", "K"}, {"B", ""},
	}

	for _, r := range rules {
		if strings.HasSuffix(s, r.suffix) {
			numPart := strings.TrimSpace(strings.TrimSuffix(s, r.suffix))
			if numPart == "" {
				return "", fmt.Errorf("invalid capacity %q", raw)
			}
			v, err := strconv.ParseUint(numPart, 10, 64)
			if err != nil || v == 0 {
				return "", fmt.Errorf("invalid capacity number in %q", raw)
			}
			return strconv.FormatUint(v, 10) + r.unit, nil
		}
	}

	// Plain positive integer = 512-byte blocks in raidcom.
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 {
		return "", fmt.Errorf("invalid capacity %q (examples: 100G, 2T, 512M, or block count)", raw)
	}
	return strconv.FormatUint(v, 10), nil
}

// FormatBlocksHuman converts Hitachi 512-byte block counts into a concise
// human-readable string (e.g., "100.00 GiB", "2.00 TiB").
func FormatBlocksHuman(blocks uint64) string {
	bytes := float64(blocks) * 512.0
	const (
		kib = 1024.0
		mib = kib * 1024.0
		gib = mib * 1024.0
		tib = gib * 1024.0
		pib = tib * 1024.0
	)
	switch {
	case bytes >= pib:
		return fmt.Sprintf("%.2f PiB", bytes/pib)
	case bytes >= tib:
		return fmt.Sprintf("%.2f TiB", bytes/tib)
	case bytes >= gib:
		return fmt.Sprintf("%.2f GiB", bytes/gib)
	case bytes >= mib:
		return fmt.Sprintf("%.2f MiB", bytes/mib)
	case bytes >= kib:
		return fmt.Sprintf("%.2f KiB", bytes/kib)
	default:
		return fmt.Sprintf("%d B", blocks*512)
	}
}
