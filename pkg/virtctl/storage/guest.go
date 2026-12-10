/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 */

package storage

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"
)

const (
	FilesystemCapacity = "kubevirt_vmi_filesystem_capacity_bytes"
	FilesystemUsed     = "kubevirt_vmi_filesystem_used_bytes"
	guestDeviceLabel   = "disk_name"
	guestMountLabel    = "mount_point"
	guestFSTypeLabel   = "file_system_type"
	bytesPerGiB        = 1024 * 1024 * 1024
)

type guestLevel struct {
	source *prometheusSource
	client kubecli.KubevirtClient
}

type guestFilesystem struct {
	device, mount, fsType    string
	capacityBytes, usedBytes *float64
}

func (g guestLevel) print(cmd *cobra.Command, vmi *v1.VirtualMachineInstance, disk string, details bool) error {
	if !vmiRunningOnNode(vmi) {
		cmd.Println("\nGuest filesystems: unavailable (VMI is not running on a node).")
		return nil
	}
	agentStatus := guestAgentStatus(vmi)
	if g.source == nil {
		cmd.Printf("\nGuest filesystems: unavailable (set --%s).\nGuest agent: %s\n", prometheusURLFlag, agentStatus)
		return nil
	}
	at := time.Now()
	filesystems, err := g.query(cmd.Context(), vmi, at)
	if err != nil {
		if cmd.Context().Err() != nil {
			return cmd.Context().Err()
		}
		cmd.Printf("\nGuest filesystems: unavailable\nGuest agent: %s\n", agentStatus)
		cmd.PrintErrf("Warning: Guest filesystems unavailable: %v\n", err)
		return nil
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), monitoringTimeout)
	defer cancel()
	info, err := g.client.VirtualMachineInstance(vmi.Namespace).FilesystemList(ctx, vmi.Name)
	if err != nil {
		if cmd.Context().Err() != nil {
			return cmd.Context().Err()
		}
		info = v1.VirtualMachineInstanceFileSystemList{}
		cmd.PrintErrf("Warning: cannot map guest filesystems to disks: %v\n", err)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "\nGuest filesystems (Prometheus, evaluated at %s):\nGuest agent: %s\n", at.UTC().Format(time.RFC3339), agentStatus)
	ordered := slices.SortedFunc(maps.Values(filesystems), func(a, b guestFilesystem) int {
		if a.mount == b.mount {
			return strings.Compare(a.device, b.device)
		}
		return strings.Compare(a.mount, b.mount)
	})
	var printed, unmapped bool
	for _, fs := range ordered {
		names := guestDiskNames(vmi, info, fs.device, fs.mount)
		if disk != "" && !slices.Contains(names, disk) {
			continue
		}
		if !printed {
			if details {
				fmt.Fprintln(w, "DEVICE\tMOUNT POINT\tFSTYPE\tCAPACITY GiB\tUSED GiB\tUSED %\tVM DISK")
			} else {
				fmt.Fprintln(w, "MOUNT POINT\tUSED %\tVM DISK")
			}
			printed = true
		}
		diskNames := strings.Join(names, ",")
		if len(names) == 0 {
			diskNames, unmapped = "-", true
		}
		usedPercent := Unavailable
		if fs.capacityBytes != nil && *fs.capacityBytes > 0 && fs.usedBytes != nil {
			usedPercent = formatRate(*fs.usedBytes / *fs.capacityBytes * 100, true)
		}
		if details {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", fs.device, fs.mount, present(fs.fsType, Unavailable),
				formatGuestGiB(fs.capacityBytes), formatGuestGiB(fs.usedBytes), usedPercent, diskNames)
		} else {
			fmt.Fprintf(w, "%s\t%s\t%s\n", fs.mount, usedPercent, diskNames)
		}
	}
	if !printed {
		fmt.Fprintf(w, "No guest filesystems mapped to disk %s.\n", disk)
	} else if unmapped {
		fmt.Fprintln(w, `
VM DISK: "-" means the association is unavailable.`)
	}
	return w.Flush()
}

func guestAgentStatus(vmi *v1.VirtualMachineInstance) string {
	// virt-handler removes AgentConnected when the agent disconnects.
	status := corev1.ConditionFalse
	for _, condition := range vmi.Status.Conditions {
		if condition.Type == v1.VirtualMachineInstanceAgentConnected {
			status = condition.Status
			break
		}
	}
	switch status {
	case corev1.ConditionTrue:
		return "connected"
	case corev1.ConditionFalse:
		return "not connected"
	default:
		return Unknown
	}
}

func formatGuestGiB(value *float64) string {
	if value == nil {
		return Unavailable
	}
	return formatRate(*value/bytesPerGiB, true)
}

func (g guestLevel) query(ctx context.Context, vmi *v1.VirtualMachineInstance, at time.Time) (map[string]guestFilesystem, error) {
	if err := checkMetricMigration(vmi); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, monitoringTimeout)
	defer cancel()
	rows := map[string]guestFilesystem{}
	cutoff := at.Add(-min(monitoringMaxAge, vmiMetricsWindow(vmi, at))).Unix()
	for _, metric := range []string{FilesystemCapacity, FilesystemUsed} {
		selector := fmt.Sprintf("%s{%s}", metric, vmiMetricSelector(vmi))
		query := fmt.Sprintf("%s and (timestamp(%s) >= %d)", selector, selector, cutoff)
		vector, err := g.source.queryVector(ctx, metric, query, at)
		if err != nil {
			return nil, err
		}
		for _, sample := range vector {
			labels := sample.Metric
			device, mount := string(labels[guestDeviceLabel]), string(labels[guestMountLabel])
			if !matchesVMI(labels, vmi) || mount == "" {
				continue
			}
			if !validMetricSample(sample) {
				return nil, fmt.Errorf("invalid filesystem value %s for mount %s", metric, mount)
			}
			key := fmt.Sprintf("%q:%q", device, mount)
			row, found := rows[key]
			if !found {
				row = guestFilesystem{device: present(device, NotReported), mount: mount}
			}
			field := &row.capacityBytes
			if metric == FilesystemUsed {
				field = &row.usedBytes
			}
			if *field != nil {
				return nil, fmt.Errorf("ambiguous filesystem value %s for mount %s", metric, mount)
			}
			value := float64(sample.Value)
			*field = &value
			if fsType := string(labels[guestFSTypeLabel]); fsType != "" {
				if row.fsType != "" && row.fsType != fsType {
					fsType = Unavailable
				}
				row.fsType = fsType
			}
			rows[key] = row
		}
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no recent filesystem metrics for VMI %s/%s; check guest-agent filesystem reporting", vmi.Namespace, vmi.Name)
	}
	return rows, nil
}

// Guest filesystem serials identify backing disks even when device names differ.
func guestDiskNames(vmi *v1.VirtualMachineInstance, info v1.VirtualMachineInstanceFileSystemList, device, mount string) []string {
	serials := map[string]string{}
	for _, disk := range vmi.Spec.Domain.Devices.Disks {
		if disk.Serial != "" {
			if _, duplicate := serials[disk.Serial]; duplicate {
				serials[disk.Serial] = Unresolved
			} else {
				serials[disk.Serial] = disk.Name
			}
		}
	}
	var names []string
	found := false
	for _, fs := range info.Items {
		if fs.DiskName != device || fs.MountPoint != mount {
			continue
		}
		if found || len(fs.Disk) == 0 {
			return nil
		}
		found = true
		for _, disk := range fs.Disk {
			name := serials[disk.Serial]
			if name == "" || name == Unresolved {
				return nil
			}
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return slices.Compact(names)
}
