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
}
