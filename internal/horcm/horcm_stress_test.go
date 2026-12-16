package horcm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestStressConcurrentUpsertAndRemoveNoLostUpdates(t *testing.T) {
	tmp := t.TempDir()
	confPath := filepath.Join(tmp, "horcm100.conf")
	initial := `# Stress test config
HORCM_MON
localhost	11100	1000	3000

HORCM_CMD
\\.\IPCMD-10.20.30.40-31001
`
	if err := os.WriteFile(confPath, []byte(initial), 0o640); err != nil {
		t.Fatalf("write initial conf: %v", err)
	}

	// Hammer the SAME horcm100.conf with 32 concurrent UpsertEntriesInFile writers.
	const workers = 32
	var wg sync.WaitGroup
	errs := make([]error, workers)
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			grp := fmt.Sprintf("grp_%02d", idx)
			_, _, err := UpsertEntriesInFile(confPath, UpsertEntriesOptions{
				LDEVGs: []LDEVGroupEntry{{
					DevGroup:  grp,
					GroupName: grp + "_P",
					Serial:    "560123",
				}},
				Insts: []InstEntry{{
					DevGroup:  grp,
					IPAddress: "10.20.30.50",
					Service:   fmt.Sprintf("%d", 11200+idx),
				}},
			}, "", false)
			errs[idx] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}

	cfg, err := ParseFile(confPath)
	if err != nil {
		t.Fatalf("ParseFile after concurrent upserts: %v", err)
	}
	if len(cfg.LDEVGs) != workers {
		t.Fatalf("LOST UPDATE DETECTED: got %d HORCM_LDEVG entries, want %d", len(cfg.LDEVGs), workers)
	}
	if len(cfg.Insts) != workers {
		t.Fatalf("LOST UPDATE DETECTED: got %d HORCM_INST entries, want %d", len(cfg.Insts), workers)
	}

	// Now concurrently remove half of the groups while updating the other half!
	var wg2 sync.WaitGroup
	wg2.Add(workers)
	errs2 := make([]error, workers)
	for i := range workers {
		go func(idx int) {
			defer wg2.Done()
			grp := fmt.Sprintf("grp_%02d", idx)
			if idx%2 == 0 {
				_, _, errs2[idx] = RemoveGroupEntriesInFile(confPath, grp, "", false)
			} else {
				_, _, errs2[idx] = UpsertEntriesInFile(confPath, UpsertEntriesOptions{
					Insts: []InstEntry{{
						DevGroup:  grp,
						IPAddress: "10.99.99.99",
						Service:   "12999",
					}},
				}, "", false)
			}
		}(i)
	}
	wg2.Wait()

	for i, err := range errs2 {
		if err != nil {
			t.Fatalf("phase2 worker %d failed: %v", i, err)
		}
	}

	cfg2, err := ParseFile(confPath)
	if err != nil {
		t.Fatalf("ParseFile after phase 2: %v", err)
	}
	if len(cfg2.LDEVGs) != workers/2 {
		t.Fatalf("got %d HORCM_LDEVG entries after half removal, want %d", len(cfg2.LDEVGs), workers/2)
	}
	if len(cfg2.Insts) != workers/2 {
		t.Fatalf("DUPLICATE OR LOST HORCM_INST entries: got %d, want %d (must update in place!)", len(cfg2.Insts), workers/2)
	}
	for _, inst := range cfg2.Insts {
		if inst.IPAddress != "10.99.99.99" || inst.Service != "12999" {
			t.Errorf("expected updated HORCM_INST entry for %s, got %+v", inst.DevGroup, inst)
		}
	}
}

func TestStressUpsertUpdatesExistingKeyInPlaceNoDuplicates(t *testing.T) {
	tmp := t.TempDir()
	confPath := filepath.Join(tmp, "horcm100.conf")
	initial := "HORCM_MON\nlocalhost\t11100\t1000\t3000\n\nHORCM_CMD\n/dev/sdc\n\nHORCM_LDEV\nora_tc\tvol01\t560123\t10:00\t0 # keep comment\n\nHORCM_LDEVG\nora_tc\tora_old_p\t560123\n\nHORCM_INST\nora_tc\t10.1.1.1\t11200\n"
	if err := os.WriteFile(confPath, []byte(initial), 0o640); err != nil {
		t.Fatal(err)
	}

	changed, updated, err := UpsertEntriesInFile(confPath, UpsertEntriesOptions{
		LDEVs:  []LDEVEntry{{DevGroup: "ora_tc", DevName: "vol01", Serial: "560123", LDEVID: "10:0A", MirrorID: "1"}},
		LDEVGs: []LDEVGroupEntry{{DevGroup: "ora_tc", GroupName: "ora_new_p", Serial: "560123"}},
		Insts:  []InstEntry{{DevGroup: "ora_tc", IPAddress: "10.2.2.2", Service: "11300"}},
	}, "", false)
	if err != nil {
		t.Fatalf("UpsertEntriesInFile failed: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true")
	}

	cfg, err := Parse(strings.NewReader(updated), 100, confPath)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(cfg.LDEVs) != 1 || cfg.LDEVs[0].LDEVID != "10:0A" || cfg.LDEVs[0].MirrorID != "1" {
		t.Errorf("expected 1 updated HORCM_LDEV entry, got %+v\nfile:\n%s", cfg.LDEVs, updated)
	}
	if len(cfg.LDEVGs) != 1 || cfg.LDEVGs[0].GroupName != "ora_new_p" {
		t.Errorf("expected 1 updated HORCM_LDEVG entry, got %+v\nfile:\n%s", cfg.LDEVGs, updated)
	}
	if len(cfg.Insts) != 1 || cfg.Insts[0].IPAddress != "10.2.2.2" || cfg.Insts[0].Service != "11300" {
		t.Errorf("expected 1 updated HORCM_INST entry, got %+v\nfile:\n%s", cfg.Insts, updated)
	}
}

func TestStressUpsertCRLFAndEmptySectionPreservation(t *testing.T) {
	tmp := t.TempDir()
	confPath := filepath.Join(tmp, "horcm100.conf")
	crlf := "HORCM_MON\r\nlocalhost\t11100\t1000\t3000\r\n\r\nHORCM_CMD\r\n/dev/sdc\r\n\r\nHORCM_LDEVG\r\n# comment 1\r\n# comment 2\r\n\r\nHORCM_INST\r\n"
	if err := os.WriteFile(confPath, []byte(crlf), 0o640); err != nil {
		t.Fatal(err)
	}

	changed, updated, err := UpsertEntriesInFile(confPath, UpsertEntriesOptions{
		LDEVGs: []LDEVGroupEntry{{DevGroup: "g1", GroupName: "g1_P", Serial: "560123"}},
		Insts:  []InstEntry{{DevGroup: "g1", IPAddress: "localhost", Service: "11100"}},
	}, "", false)
	if err != nil || !changed {
		t.Fatalf("UpsertEntriesInFile CRLF = (%v, %v)", changed, err)
	}
	if strings.Contains(updated, "\r") {
		t.Errorf("expected normalized LF endings without stray CR: %q", updated)
	}
	cfg, err := Parse(strings.NewReader(updated), 100, confPath)
	if err != nil || len(cfg.LDEVGs) != 1 || len(cfg.Insts) != 1 {
		t.Fatalf("Parse CRLF updated failed: err=%v ldevgs=%+v insts=%+v", err, cfg.LDEVGs, cfg.Insts)
	}
}
