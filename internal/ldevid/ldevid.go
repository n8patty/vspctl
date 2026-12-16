package ldevid

import (
	"fmt"
	"strconv"
	"strings"
)

// MaxID is the maximum representable 16-bit LDEV identifier (0xFFFF).
// Hitachi VSP 5600H arrays support LDEVs from 0x0000 to 0xFEFF (65,280 LDEVs).
const MaxID = 0xFFFF

// ID represents a 16-bit Hitachi Logical Device (LDEV) identifier.
type ID uint16

// Parse parses a Hitachi LDEV identifier in any common notation:
//   - Hexadecimal with prefix: "0x100A", "0X0010"
//   - CU:LDEV colon format:    "10:0A", "00:10"
//   - Decimal integer:         "4106", "16"
func Parse(raw string) (ID, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty LDEV ID")
	}

	if strings.Contains(s, ":") {
		parts := strings.Split(s, ":")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return 0, fmt.Errorf("invalid CU:LDEV format %q (expected HH:HH)", raw)
		}
		cu, err := strconv.ParseUint(parts[0], 16, 8)
		if err != nil {
			return 0, fmt.Errorf("invalid CU hex in %q: %w", raw, err)
		}
		ldev, err := strconv.ParseUint(parts[1], 16, 8)
		if err != nil {
			return 0, fmt.Errorf("invalid LDEV hex in %q: %w", raw, err)
		}
		return ID((cu << 8) | ldev), nil
	}

	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, err := strconv.ParseUint(s[2:], 16, 16)
		if err != nil {
			return 0, fmt.Errorf("invalid hex LDEV ID %q: %w", raw, err)
		}
		return ID(v), nil
	}

	v, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid decimal LDEV ID %q (use 0x prefix or CU:LDEV for hex): %w", raw, err)
	}
	return ID(v), nil
}

// ParseList parses a comma-separated list of LDEV IDs and inclusive ranges.
// Example: "0x1000-0x1003,10:0A,4110".
func ParseList(spec string) ([]ID, error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil, fmt.Errorf("empty LDEV ID list")
	}

	tokens := strings.Split(s, ",")
	result := make([]ID, 0, len(tokens))
	seen := make(map[ID]struct{}, len(tokens))

	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if dash := strings.IndexByte(tok, '-'); dash >= 0 {
			startStr := strings.TrimSpace(tok[:dash])
			endStr := strings.TrimSpace(tok[dash+1:])
			startID, err := Parse(startStr)
			if err != nil {
				return nil, fmt.Errorf("range start %q: %w", tok, err)
			}
			endID, err := Parse(endStr)
			if err != nil {
				return nil, fmt.Errorf("range end %q: %w", tok, err)
			}
			if endID < startID {
				return nil, fmt.Errorf("invalid LDEV range %q: end (%s) < start (%s)", tok, endID.Hex(), startID.Hex())
			}
			span := int(endID) - int(startID) + 1
			if span > 4096 {
				return nil, fmt.Errorf("LDEV range %q expands to %d IDs (max 4096 per command)", tok, span)
			}
			for v := int(startID); v <= int(endID); v++ {
				id := ID(v)
				if _, exists := seen[id]; !exists {
					seen[id] = struct{}{}
					result = append(result, id)
				}
			}
			continue
		}

		id, err := Parse(tok)
		if err != nil {
			return nil, err
		}
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			result = append(result, id)
		}
	}

	if len(result) == 0 {
		return nil, fmt.Errorf("no valid LDEV IDs found in %q", spec)
	}
	return result, nil
}

// Hex formats the LDEV ID as a 4-digit 0x-prefixed uppercase hex string (e.g., "0x100A").
func (id ID) Hex() string {
	return fmt.Sprintf("0x%04X", uint16(id))
}

// Colon formats the LDEV ID in Hitachi CU:LDEV notation (e.g., "10:0A").
func (id ID) Colon() string {
	return fmt.Sprintf("%02X:%02X", id.CU(), id.LDEV())
}

// Decimal formats the LDEV ID as a base-10 string.
func (id ID) Decimal() string {
	return strconv.FormatUint(uint64(id), 10)
}

// CU returns the Control Unit (high byte) of the LDEV ID.
func (id ID) CU() uint8 {
	return uint8(id >> 8)
}

// LDEV returns the LDEV number within the CU (low byte).
func (id ID) LDEV() uint8 {
	return uint8(id & 0xFF)
}

// String implements fmt.Stringer using canonical 0xHHHH hex format.
func (id ID) String() string {
	return id.Hex()
}
