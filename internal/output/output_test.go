package output

import (
	"bytes"
	"strings"
	"testing"
)

func TestNormalizeCapacity(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"500G", "500G", false},
		{"500gb", "500G", false},
		{"2TiB", "2T", false},
		{"1024MB", "1024M", false},
		{"20971520", "20971520", false},
		{"20971520blk", "20971520", false},
		{"0G", "", true},
		{"", "", true},
		{"abcG", "", true},
	}

	for _, tc := range tests {
		got, err := NormalizeCapacity(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeCapacity(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeCapacity(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeCapacity(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatBlocksHuman(t *testing.T) {
	// 2097152 blocks * 512 bytes = 1 GiB
	if got := FormatBlocksHuman(2097152); got != "1.00 GiB" {
		t.Errorf("FormatBlocksHuman(2097152) = %q, want 1.00 GiB", got)
	}
	// 2 TiB = 4294967296 blocks
	if got := FormatBlocksHuman(4294967296); got != "2.00 TiB" {
		t.Errorf("FormatBlocksHuman(4294967296) = %q, want 2.00 TiB", got)
	}
}

func TestPrinterTableAndJSON(t *testing.T) {
	var buf bytes.Buffer
	p := NewPrinter(&buf, &buf, false, true)
	if err := p.WriteTable([]string{"COL1", "COL2"}, [][]string{{"a", "b"}}); err != nil {
		t.Fatalf("WriteTable: %v", err)
	}
	if !strings.Contains(buf.String(), "COL1") || !strings.Contains(buf.String(), "----") {
		t.Errorf("unexpected table output: %s", buf.String())
	}

	buf.Reset()
	pj := NewPrinter(&buf, &buf, true, true)
	if err := pj.WriteJSON(map[string]int{"ok": 1}); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if !strings.Contains(buf.String(), `"ok": 1`) {
		t.Errorf("unexpected JSON output: %s", buf.String())
	}

	// Verify ANSI-colored badges do not skew column alignment in WriteTable.
	buf.Reset()
	pc := &Printer{Out: &buf, Err: &buf, Format: FormatTable, Color: true}
	if err := pc.WriteTable([]string{"INST", "STATE", "PID"}, [][]string{
		{"0", pc.Badge("STOPPED"), "-"},
		{"100", pc.Badge("OK"), "1234"},
	}); err != nil {
		t.Fatalf("colored WriteTable: %v", err)
	}
	outLines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(outLines) != 4 {
		t.Fatalf("expected 4 lines, got %d:\n%s", len(outLines), buf.String())
	}
	stripANSI := func(s string) string {
		for _, code := range []string{"\x1b[31m", "\x1b[32m", "\x1b[33m", "\x1b[0m"} {
			s = strings.ReplaceAll(s, code, "")
		}
		return s
	}
	hdrPIDCol := strings.Index(outLines[0], "PID")
	row0PIDCol := strings.Index(stripANSI(outLines[2]), "-")
	row1PIDCol := strings.Index(stripANSI(outLines[3]), "1234")
	if hdrPIDCol != row0PIDCol || hdrPIDCol != row1PIDCol {
		t.Errorf("ANSI color skewed column alignment: hdr=%d row0=%d row1=%d\n%s",
			hdrPIDCol, row0PIDCol, row1PIDCol, buf.String())
	}
}
