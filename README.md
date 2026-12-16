# vspctl

High-performance, zero-dependency Go 1.22 CLI for administering Hitachi VSP block storage arrays (such as **VSP 5600H**) via Hitachi CCI (`raidcom`, `horcmstart.sh`, `horcmshutdown.sh`, `paircreate`, `pairsplit`, `pairevtwait`, `pairdisplay`, `raidqry`).

## Requirements

- **Go 1.22+** (strictly Go 1.22 standard library — zero external Go modules)
- Linux host with Hitachi CCI / RAID Manager installed (typically `/HORCM/usr/bin`)

## Build

```bash
make build
# or directly:
go build -trimpath -o vspctl ./cmd/vspctl
```

## Key Workflows

### 1. Create a HORCM file and start it as `dsan001` (single command)

```bash
# Virtual IP command devices (VSP 5600H dual-controller HA paths on one HORCM_CMD line)
vspctl horcm init -I 100 --ipcmd 10.20.30.40 --ipcmd 10.20.30.41

# In-band Fibre Channel command devices with explicit port
vspctl horcm init -I 10 --cmd /dev/sdc --cmd /dev/sdd --port 11010

# Preview config and startup command without writing files
vspctl horcm init -I 100 --ipcmd 10.20.30.40 --dry-run
```

- Atomically writes `/etc/horcm<instance>.conf` owned by `dsan001` (`--user` overrides).
- Checks for port/service collisions across sibling `horcm*.conf` files before writing.
- Starts `horcmstart.sh <instance>` as `dsan001` (direct when already `dsan001`, `syscall.Credential` privilege drop when `root`, or `sudo -n -u dsan001` otherwise) and verifies `horcmd_<XX>` via `/proc`.

### 2. Audit HORCM configs and running daemons

```bash
# Fast concurrent audit of /etc/horcm*.conf vs live /proc horcmd_* daemons
vspctl horcm audit

# Show only stopped instances, or only instances with issues
vspctl horcm audit --only stopped
vspctl horcm audit --only issues

# Probe live array connectivity/serial via concurrent raidqry checks & emit JSON
vspctl horcm audit --probe --json

# Return exit code 1 if any instance is stopped, orphaned, invalid, or has issues
vspctl horcm audit --strict
```

Detects:
- **RUNNING**, **STOPPED**, **ORPHANED** (daemon running with no config), and **INVALID** instances
- User ownership / runtime user mismatches against `dsan001`
- Duplicate `HORCM_MON` port/service conflicts across config files
- Missing local `/dev/*` command device paths
- Stale `/HORCM/.uds/` socket files on stopped instances

### 3. Create, name, and enable dedupe + compression in one command

```bash
# Single LDEV with inline deduplication + compression and DRS enabled
vspctl ldev create -I 100 --pool 0 --ldev 0x1000 --size 500G \
  --name prod_ora_01 --dedupe --compression --saving-mode inline --drs

# Auto-assign 4 LDEVs with compression only and dual-fabric LUN mapping
vspctl ldev create -I 100 --pool 0 --ldev auto --count 4 --size 1T \
  --name app_data --compression --port CL1-A,CL2-A --hg prod_cluster --concurrency 4
```

Handles `0xHHHH`, `CU:LDEV` (`10:0A`), decimal IDs, ranges (`0x1000-0x1007`), and `auto`, waits for asynchronous `REQID` completion via `raidcom get command_status`, names the volume, optionally maps LUNs, and reads back verified LDEV attributes.

### 4. Clone and split an LDEV in one command

```bash
# Thin Image clone + split with auto-provisioned matching target volume
vspctl ldev clone -I 100 --source 0x1000 --create-target --snap-pool 1 \
  --target-name prod_ora_01_clone

# Full independent Thin Image Clone (copies all blocks & unpairs to SMPL)
vspctl clone -I 100 --source 0x1000 --target 0x2000 --snap-pool 1 \
  --full-clone --simplex

# ShadowImage dynamic clone: pre-flight MU# 0..2 check, auto-create matching S-VOL,
# register device & copy groups, update & restart horcm100.conf as dsan001 (--update-horcm),
# sync, split to independent SMPL, and clean up temporary groups + horcm.conf entries
vspctl clone -I 100 --method si --source 0x1000 --create-target \
  --target-name prod_ora_01_si_clone --update-horcm --simplex

# ShadowImage against an existing HORCM / copy group (sets HORCC_MRCF=1)
vspctl clone -I 100 --method si --group si_db_grp --simplex
```

### 5. TrueCopy Pairs, Copy Groups, Device Groups, and Pair Renaming

```bash
# Create a TrueCopy pair for an existing group (with optional --wait for PAIR sync)
vspctl pair create -I 100 --group ora_tc --dev vol01 --fence never --wait

# Full end-to-end TrueCopy setup across primary (-I 100) and secondary (-R 200) arrays:
# pre-flight checks MU# 0..3 (auto-picking free MU#), auto-creates a matching remote S-VOL
# with dedupe+compression, creates copy groups, edits & restarts horcm100/horcm200 as dsan001
# (--update-horcm), syncs, and optionally splits S-VOL read/write
vspctl pair create -I 100 -R 200 --group ora_tc --dev vol01 \
  --pvol 0x1000 --create-svol --svol-pool 0 --svol-name ora_svol_01 \
  --svol-dedupe --svol-compression --create-copy-group --update-horcm \
  --fence data --pace 5 --split --svol-rw

# Standalone TrueCopy / ShadowImage lifecycle commands
vspctl pair split -I 100 --group ora_tc --dev vol01 --rw
vspctl pair resync -I 100 --group ora_tc --dev vol01 --pace 5 --wait
vspctl pair delete -I 100 --group ora_tc --dev vol01

# View pairs (single group, specific LDEV, or auto-discover all groups concurrently)
vspctl pair list -I 100 --group ora_tc
vspctl pair list -I 100 --all --status PSUS,PSUE
vspctl pair list -I 100 --ldev 0x1000 --local

# View / manage copy groups and device groups
vspctl copygroup list -I 100 --with-pairs          # alias: cg
vspctl copygroup create -I 100 --name ora_tc --dg ora_dg_p --mu 0
vspctl devicegroup list -I 100 --expand            # alias: dg
vspctl devicegroup add -I 100 --name ora_dg_p --dev vol01 --ldev 0x1000

# Rename a pair in lockstep across primary & secondary device groups (+ optional LDEV nickname)
vspctl pair rename -I 100 -R 200 --dg ora_dg_p --remote-dg ora_dg_s \
  --group ora_tc --old vol01 --new prod_ora_01 --rename-ldev

# Or rename a pair inside HORCM_LDEV of horcm<N>.conf (preserving comments & dsan001 ownership)
vspctl pair rename --mode horcm-conf -I 100 -R 200 --group ora_tc \
  --old vol01 --new prod_ora_01 --restart
```

### 6. Thin Image Advanced (TIA) & Immutable Safe Snap Snapshots

```bash
# Take a 7-day immutable Thin Image Advanced (S-VOL-less) snapshot of a DRS P-VOL
# Automatically infers the ADR DP pool, uses -snap_mode cascade, and locks with -retention 168
vspctl snapshot create -I 100 --ldev 0x1000 --group prod_imm_daily --immutable --retention 7d

# Crash-consistent multi-LDEV immutable snapshot (auto-enables cascade + CTG, enforces DRS)
vspctl snap create -I 100 --ldev 0x1000-0x1003 --group ora_consistent \
  --retention 30d --require-tia

# View/list snapshots and snapshot groups (with Safe Snap immutability & remaining retention)
vspctl snap list -I 100
vspctl snap list -I 100 --immutable-only
vspctl snap list -I 100 --ldev 0x1000-0x1007 --concurrency 8
vspctl snap groups -I 100

# Restore P-VOL(s) from a split (PSUS) snapshot or snapshot group
vspctl snap restore -I 100 --group prod_imm_daily --wait
vspctl snap restore -I 100 --ldev 0x1000 --mu 0

# Extend immutable Safe Snap retention (refuses shortening active locks)
vspctl snap retain -I 100 --group prod_imm_daily --retention 60d

# Attach a host-accessible DRS S-VOL to a TIA S-VOL-less snapshot (and detach later)
vspctl snap map -I 100 --ldev 0x1000 --mu 0 --create-svol --svol-name recovery_mount_01
vspctl snap unmap -I 100 --ldev 0x1000 --mu 0

# Resync or delete non-immutable snapshots (fails fast if Safe Snap retention is active)
vspctl snap resync -I 100 --group dev_daily
vspctl snap delete -I 100 --group dev_daily
```

### 7. Additional Operations

```bash
# HORCM lifecycle (as dsan001)
vspctl horcm start 100 101
vspctl horcm stop 100
vspctl horcm restart 100

# Concurrent LDEV inspection, modification, mapping, safe deletion
vspctl ldev get -I 100 --ldev 0x1000-0x100F --concurrency 8
vspctl ldev modify -I 100 --ldev 0x1000 --name new_name --dedupe --expand 200G
vspctl ldev map -I 100 --ldev 0x1000 --port CL1-A,CL2-A --hg prod_cluster
vspctl ldev unmap -I 100 --ldev 0x1000 --port CL1-A,CL2-A --hg prod_cluster
vspctl ldev delete -I 100 --ldev 0x1000 --unmap

# Pools, host groups, LUNs, and array metadata
vspctl pool list -I 100
vspctl hostgroup list -I 100 --port CL1-A,CL2-A
vspctl hostgroup luns -I 100 --port CL1-A --hg prod_cluster
vspctl array info --all
vspctl array login -I 100 --array-user storageadmin --password-env VSP_PASSWORD
vspctl version
```

All commands support `--dry-run`, `--json`, `--verbose`, `--no-color`, `--timeout`, and `--exec-as`.

## License

MIT License — see [LICENSE](LICENSE).
