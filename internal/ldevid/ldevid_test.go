package ldevid

import "testing"

func TestParse(t *testing.T) {
	tests := []struct {
		in      string
		wantHex string
		wantCol string
		wantDec string
		wantErr bool
	}{
		{in: "0x100A", wantHex: "0x100A", wantCol: "10:0A", wantDec: "4106"},
		{in: "0x0000", wantHex: "0x0000", wantCol: "00:00", wantDec: "0"},
		{in: "10:0a", wantHex: "0x100A", wantCol: "10:0A", wantDec: "4106"},
		{in: "00:ff", wantHex: "0x00FF", wantCol: "00:FF", wantDec: "255"},
		{in: "4106", wantHex: "0x100A", wantCol: "10:0A", wantDec: "4106"},
		{in: "65279", wantHex: "0xFEFF", wantCol: "FE:FF", wantDec: "65279"},
		{in: "", wantErr: true},
		{in: "0x10000", wantErr: true},
		{in: "100:00", wantErr: true},
		{in: "10:", wantErr: true},
		{in: "-1", wantErr: true},
		{in: "notanid", wantErr: true},
	}

	for _, tc := range tests {
		id, err := Parse(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("Parse(%q) expected error, got %s", tc.in, id.Hex())
			}
			continue
		}
		if err != nil {
			t.Errorf("Parse(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if id.Hex() != tc.wantHex || id.Colon() != tc.wantCol || id.Decimal() != tc.wantDec {
			t.Errorf("Parse(%q) = (%s, %s, %s), want (%s, %s, %s)",
				tc.in, id.Hex(), id.Colon(), id.Decimal(), tc.wantHex, tc.wantCol, tc.wantDec)
		}
	}
}

func TestParseList(t *testing.T) {
	ids, err := ParseList("0x1000-0x1002, 10:01, 4100")
	if err != nil {
		t.Fatalf("ParseList failed: %v", err)
	}
	want := []ID{0x1000, 0x1001, 0x1002, 0x1004}
	if len(ids) != len(want) {
		t.Fatalf("ParseList got %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("ids[%d] = %s, want %s", i, ids[i], want[i])
		}
	}

	if _, err := ParseList("0x1005-0x1001"); err == nil {
		t.Error("expected error for reversed range")
	}
}
