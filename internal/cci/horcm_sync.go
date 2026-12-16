package cci

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/n8patty/vspctl/internal/horcm"
	"github.com/n8patty/vspctl/internal/ldevid"
)

// HorcmSyncMode selects how replication groups are written into horcm<N>.conf.
const (
	HorcmModeLDEVG = "ldevg" // HORCM_LDEVG (copy_group -> device_group) + HORCM_INST
	HorcmModeLDEV  = "ldev"  // HORCM_LDEV (static dev_group/dev_name/serial/CU:LDEV) + HORCM_INST
)

// HorcmSyncOptions configures editing local/remote horcm<N>.conf files and
// restarting HORCM instances as User (default "dsan001") prior to paircreate.
type HorcmSyncOptions struct {
	Enabled     bool
	Mode        string // "ldevg" (default) or "ldev"
	ConfDir     string // Default /etc
	LocalConf   string // Optional explicit local horcm<I>.conf path
	RemoteConf  string // Optional explicit remote horcm<R>.conf path
	PeerIP      string // Optional HORCM_INST peer IP (auto-detected from remote HORCM_MON if local)
	PeerService string // Optional HORCM_INST peer service/port (auto-detected if local)
	User        string // Owner & restart user (default "dsan001")
	NoRestart   bool   // Edit horcm<N>.conf only; skip horcmshutdown.sh / horcmstart.sh
	ProcRoot    string
}

// HorcmSyncSummary reports which horcm files were modified and which instances restarted.
type HorcmSyncSummary struct {
	UpdatedFiles       []string `json:"updated_files,omitempty"`
	RestartedInstances []int    `json:"restarted_instances,omitempty"`
}

type horcmSyncParams struct {
	Group        string
	DevName      string
	LocalDG      string
	RemoteDG     string
	LocalSerial  string
	RemoteSerial string
	PVOLHex      string
	SVOLHex      string
	MirrorID     string
	LocalClient  *Client
	RemoteClient *Client // nil for intra-array ShadowImage
	Opts         HorcmSyncOptions
}

func validateHorcmMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return HorcmModeLDEVG, nil
	}
	switch m {
	case HorcmModeLDEVG, HorcmModeLDEV:
		return m, nil
	default:
		return "", fmt.Errorf("invalid --horcm-mode %q (valid: ldevg, ldev)", raw)
	}
}

func formatHorcmLDEVToken(hexOrPlaceholder string) string {
	if id, err := ldevid.Parse(hexOrPlaceholder); err == nil {
		return id.Colon()
	}
	return hexOrPlaceholder
}

func syncHorcmConfigs(ctx context.Context, p horcmSyncParams) (*HorcmSyncSummary, error) {
	if !p.Opts.Enabled {
		return nil, nil
	}
	mode, err := validateHorcmMode(p.Opts.Mode)
	if err != nil {
		return nil, err
	}
	owner := strings.TrimSpace(p.Opts.User)
	if owner == "" {
		owner = horcm.DefaultUser
	}
	confDir := strings.TrimSpace(p.Opts.ConfDir)
	if confDir == "" {
		confDir = horcm.DefaultConfDir
	}

	localConf := strings.TrimSpace(p.Opts.LocalConf)
	if localConf == "" {
		localConf = horcm.DefaultConfPath(confDir, p.LocalClient.Instance)
	}

	var remoteConf string
	remoteConfExists := false
	if p.RemoteClient != nil {
		remoteConf = strings.TrimSpace(p.Opts.RemoteConf)
		if remoteConf == "" {
			remoteConf = horcm.DefaultConfPath(confDir, p.RemoteClient.Instance)
		}
		if _, err := os.Stat(remoteConf); err == nil {
			remoteConfExists = true
		} else if strings.TrimSpace(p.Opts.RemoteConf) != "" && !p.LocalClient.DryRun {
			return nil, fmt.Errorf("specified --remote-conf %s does not exist: %w", remoteConf, err)
		}
	}

	// Read local HORCM_MON (best-effort in dry-run if file doesn't exist yet on test host).
	var localMon horcm.MonitorConfig
	localCfg, localParseErr := horcm.ParseFile(localConf)
	if localParseErr == nil {
		localMon = localCfg.Mon
	} else if !p.LocalClient.DryRun {
		return nil, fmt.Errorf("read local HORCM config %s (create it first with `vspctl horcm init`): %w", localConf, localParseErr)
	} else {
		localMon = horcm.MonitorConfig{IPAddress: "localhost", Service: fmt.Sprintf("%d", horcm.DefaultBasePort+p.LocalClient.Instance)}
	}

	// Determine HORCM_INST peer endpoint for local config (and remote config if present locally).
	peerIP := strings.TrimSpace(p.Opts.PeerIP)
	peerSvc := strings.TrimSpace(p.Opts.PeerService)
	var remoteMon horcm.MonitorConfig
	if p.RemoteClient == nil {
		// Intra-array ShadowImage points HORCM_INST to the local instance itself.
		if peerIP == "" {
			peerIP = localMon.IPAddress
		}
		if peerSvc == "" {
			peerSvc = localMon.Service
		}
	} else if remoteConfExists {
		if rCfg, err := horcm.ParseFile(remoteConf); err == nil {
			remoteMon = rCfg.Mon
			if peerIP == "" {
				peerIP = remoteMon.IPAddress
			}
			if peerSvc == "" {
				peerSvc = remoteMon.Service
			}
		}
	} else if p.LocalClient.DryRun {
		if peerIP == "" {
			peerIP = "<REMOTE_HORCM_IP>"
		}
		if peerSvc == "" {
			peerSvc = fmt.Sprintf("%d", horcm.DefaultBasePort+p.RemoteClient.Instance)
		}
	}

	if peerIP == "" || peerSvc == "" {
		return nil, fmt.Errorf("cannot determine remote HORCM_INST peer for %s: remote config %s not found locally; pass --peer-ip and --peer-service",
			localConf, remoteConf)
	}

	localUpsert := buildUpsertEntries(mode, p.Group, p.DevName, p.LocalDG, p.LocalSerial, p.PVOLHex, p.MirrorID, peerIP, peerSvc)
	summary := &HorcmSyncSummary{}

	// 1. Update local horcm<I>.conf (and restart HORCM <I> as dsan001 if changed).
	if p.LocalClient.DryRun {
		p.LocalClient.RecordDryRunNote(formatUpsertPreview(localConf, owner, mode, p.Group, p.LocalDG, peerIP, peerSvc))
		summary.UpdatedFiles = append(summary.UpdatedFiles, localConf)
		if !p.Opts.NoRestart {
			recordDryRunRestart(p.LocalClient, p.LocalClient.Instance, localConf, owner)
			summary.RestartedInstances = append(summary.RestartedInstances, p.LocalClient.Instance)
		}
	} else {
		changed, _, err := horcm.UpsertEntriesInFile(localConf, localUpsert, owner, false)
		if err != nil {
			return nil, fmt.Errorf("update local HORCM config %s: %w", localConf, err)
		}
		if changed {
			summary.UpdatedFiles = append(summary.UpdatedFiles, localConf)
			if !p.Opts.NoRestart {
				if _, err := horcm.Restart(ctx, p.LocalClient.Runner, horcm.LifecycleOptions{
					Instances: []int{p.LocalClient.Instance},
					ConfDir:   filepath.Dir(localConf),
					User:      owner,
					ExecAs:    p.LocalClient.ExecAs,
					ProcRoot:  p.Opts.ProcRoot,
				}); err != nil {
					return summary, err
				}
				summary.RestartedInstances = append(summary.RestartedInstances, p.LocalClient.Instance)
			}
		}
	}

	// 2. Update remote horcm<R>.conf (when TrueCopy -R is present on this management host).
	if p.RemoteClient != nil && (remoteConfExists || p.LocalClient.DryRun) {
		remoteUpsert := buildUpsertEntries(mode, p.Group, p.DevName, p.RemoteDG, p.RemoteSerial, p.SVOLHex, p.MirrorID, localMon.IPAddress, localMon.Service)
		if p.RemoteClient.DryRun {
			p.RemoteClient.RecordDryRunNote(formatUpsertPreview(remoteConf, owner, mode, p.Group, p.RemoteDG, localMon.IPAddress, localMon.Service))
			summary.UpdatedFiles = append(summary.UpdatedFiles, remoteConf)
			if !p.Opts.NoRestart {
				recordDryRunRestart(p.RemoteClient, p.RemoteClient.Instance, remoteConf, owner)
				summary.RestartedInstances = append(summary.RestartedInstances, p.RemoteClient.Instance)
			}
		} else {
			changed, _, err := horcm.UpsertEntriesInFile(remoteConf, remoteUpsert, owner, false)
			if err != nil {
				return summary, fmt.Errorf("update remote HORCM config %s: %w", remoteConf, err)
			}
			if changed {
				summary.UpdatedFiles = append(summary.UpdatedFiles, remoteConf)
				if !p.Opts.NoRestart {
					if _, err := horcm.Restart(ctx, p.RemoteClient.Runner, horcm.LifecycleOptions{
						Instances: []int{p.RemoteClient.Instance},
						ConfDir:   filepath.Dir(remoteConf),
						User:      owner,
						ExecAs:    p.RemoteClient.ExecAs,
						ProcRoot:  p.Opts.ProcRoot,
					}); err != nil {
						return summary, err
					}
					summary.RestartedInstances = append(summary.RestartedInstances, p.RemoteClient.Instance)
				}
			}
		}
	}

	return summary, nil
}

func cleanupHorcmGroup(ctx context.Context, client *Client, group string, opts HorcmSyncOptions) {
	if !opts.Enabled || strings.TrimSpace(group) == "" {
		return
	}
	owner := strings.TrimSpace(opts.User)
	if owner == "" {
		owner = horcm.DefaultUser
	}
	confDir := strings.TrimSpace(opts.ConfDir)
	if confDir == "" {
		confDir = horcm.DefaultConfDir
	}
	localConf := strings.TrimSpace(opts.LocalConf)
	if localConf == "" {
		localConf = horcm.DefaultConfPath(confDir, client.Instance)
	}

	if client.DryRun {
		client.RecordDryRunNote(fmt.Sprintf("[edit %s as %s] remove temporary group %s from HORCM_LDEV/HORCM_LDEVG/HORCM_INST", localConf, owner, group))
		if !opts.NoRestart {
			recordDryRunRestart(client, client.Instance, localConf, owner)
		}
		return
	}

	changed, _, err := horcm.RemoveGroupEntriesInFile(localConf, group, owner, false)
	if err == nil && changed && !opts.NoRestart {
		_, _ = horcm.Restart(ctx, client.Runner, horcm.LifecycleOptions{
			Instances: []int{client.Instance},
			ConfDir:   filepath.Dir(localConf),
			User:      owner,
			ExecAs:    client.ExecAs,
			ProcRoot:  opts.ProcRoot,
		})
	}
}

func buildUpsertEntries(mode, group, devName, dgName, serial, ldevHex, mu, peerIP, peerSvc string) horcm.UpsertEntriesOptions {
	if serial == "" {
		serial = "<SERIAL>"
	}
	inst := horcm.InstEntry{
		DevGroup:  group,
		IPAddress: peerIP,
		Service:   peerSvc,
	}
	if mode == HorcmModeLDEV {
		muField := mu
		if muField == "<AUTO_MU>" {
			muField = ""
		}
		return horcm.UpsertEntriesOptions{
			LDEVs: []horcm.LDEVEntry{{
				DevGroup: group,
				DevName:  devName,
				Serial:   serial,
				LDEVID:   formatHorcmLDEVToken(ldevHex),
				MirrorID: muField,
			}},
			Insts: []horcm.InstEntry{inst},
		}
	}
	return horcm.UpsertEntriesOptions{
		LDEVGs: []horcm.LDEVGroupEntry{{
			DevGroup:  group,
			GroupName: dgName,
			Serial:    serial,
		}},
		Insts: []horcm.InstEntry{inst},
	}
}

func formatUpsertPreview(confPath, owner, mode, group, dgName, peerIP, peerSvc string) string {
	if mode == HorcmModeLDEV {
		return fmt.Sprintf("[edit %s as %s] upsert HORCM_LDEV (%s) & HORCM_INST (%s -> %s:%s)",
			confPath, owner, group, group, peerIP, peerSvc)
	}
	return fmt.Sprintf("[edit %s as %s] upsert HORCM_LDEVG (%s -> %s) & HORCM_INST (%s -> %s:%s)",
		confPath, owner, group, dgName, group, peerIP, peerSvc)
}

func recordDryRunRestart(client *Client, inst int, confPath, owner string) {
	client.RecordDryRunNote(fmt.Sprintf("[as %s] HORCMINST=%d HORCM_CONF=%s horcmshutdown.sh %d", owner, inst, confPath, inst))
	client.RecordDryRunNote(fmt.Sprintf("[as %s] HORCMINST=%d HORCM_CONF=%s horcmstart.sh %d", owner, inst, confPath, inst))
}
