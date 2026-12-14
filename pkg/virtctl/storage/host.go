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
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/prometheus/common/model"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	v1 "kubevirt.io/api/core/v1"
)

const (
	hostDeviceFlag       = "host-device"
	deviceLabel          = "device"
	anyHostDevice        = ".+"
	hostReads            = "node_disk_reads_completed_total"
	hostWrites           = "node_disk_writes_completed_total"
	hostReadTime         = "node_disk_read_time_seconds_total"
	hostWriteTime        = "node_disk_write_time_seconds_total"
	hostWeightedIOTime   = "node_disk_io_time_weighted_seconds_total"
	hostBusyTime         = "node_disk_io_time_seconds_total"
	hostInFlightIO       = "node_disk_io_now"
	hostReadBytes        = "node_disk_read_bytes_total"
	hostWrittenBytes     = "node_disk_written_bytes_total"
	hostDiscards         = "node_disk_discards_completed_total"
	hostDiscardTime      = "node_disk_discard_time_seconds_total"
	hostDiscardSectors   = "node_disk_discarded_sectors_total"
	hostFlushes          = "node_disk_flush_requests_total"
	hostFlushTime        = "node_disk_flush_requests_time_seconds_total"
	diskStatsSectorBytes = 512
)

type hostLevel struct {
	source  *prometheusSource
	devices map[string]string
}

type hostDeviceReport struct {
	readWrite, activity, discardFlush [][]string
}

func pvHostPath(pv *corev1.PersistentVolume) string {
	switch {
	case pv.Spec.HostPath != nil:
		return pv.Spec.HostPath.Path
	case pv.Spec.Local != nil:
		return pv.Spec.Local.Path
	default:
		return ""
	}
}

func printHostStorage(w io.Writer, disks []diskInfo) {
	fmt.Fprintln(w, "\nHost storage:\nDISK\tHOST PATH")
	for _, disk := range disks {
		fmt.Fprintf(w, "%s\t%s\n", disk.name, present(disk.hostPath, "-"))
	}
}

func validateHostDevices(devices map[string]string, disks []diskInfo) error {
	for _, name := range slices.Sorted(maps.Keys(devices)) {
		if !slices.ContainsFunc(disks, func(disk diskInfo) bool { return disk.name == name }) {
			return fmt.Errorf("--%s names disk %q, which is not configured on the VM", hostDeviceFlag, name)
		}
		if strings.TrimSpace(devices[name]) == "" {
			return fmt.Errorf("--%s requires a device for disk %q", hostDeviceFlag, name)
		}
	}
	return nil
}

func (h hostLevel) print(cmd *cobra.Command, vmi *v1.VirtualMachineInstance, disks []diskInfo) error {
	if len(h.devices) == 0 {
		return nil
	}
	if !vmiRunningOnNode(vmi) {
		cmd.Println("\nHost device performance: unavailable (VMI is not running on a node).")
		return nil
	}

	at := time.Now()
	window := vmiMetricsWindow(vmi, at)
	rates, err := h.collect(cmd, vmi, at, window)
	if err != nil {
		return err
	}
	return h.writePerformance(cmd.OutOrStdout(), vmi, disks, rates, at, window)
}

func (h hostLevel) writePerformance(out io.Writer, vmi *v1.VirtualMachineInstance, disks []diskInfo, rates map[string]diskRates, at time.Time, window time.Duration) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if rates == nil {
		fmt.Fprintln(w, "\nHost device performance: unavailable")
	} else {
		fmt.Fprintf(w, "\nHost device performance (whole device on %s):\nLookback %s, evaluated at %s\n", vmi.Status.NodeName, window, at.UTC().Format(time.RFC3339))
	}
	var report hostDeviceReport
	for _, disk := range disks {
		if device, ok := h.devices[disk.name]; ok {
			report.addDisk(disk.name, device, rates[device], window)
		}
	}
	report.print(w)
	return w.Flush()
}

func (h hostLevel) collect(cmd *cobra.Command, vmi *v1.VirtualMachineInstance, at time.Time, window time.Duration) (map[string]diskRates, error) {
	if len(h.devices) == 0 {
		return nil, nil
	}
	rates, err := h.query(cmd.Context(), vmi, at, window)
	if err != nil {
		if cmd.Context().Err() != nil {
			return nil, cmd.Context().Err()
		}
		cmd.PrintErrf("Warning: Host device metrics unavailable: %v\n", err)
	}
	return rates, nil
}

func (h hostLevel) query(ctx context.Context, vmi *v1.VirtualMachineInstance, at time.Time, window time.Duration) (map[string]diskRates, error) {
	if err := checkMetricMigration(vmi); err != nil {
		return nil, err
	}
	if window < time.Second {
		return nil, fmt.Errorf("the current VMI running period has insufficient metric history")
	}
	ctx, cancel := context.WithTimeout(ctx, monitoringTimeout)
	defer cancel()

	devices := map[string]bool{}
	for _, device := range h.devices {
		devices[device] = true
	}
	patterns := slices.Sorted(maps.Keys(devices))
	for i := range patterns {
		patterns[i] = regexp.QuoteMeta(patterns[i])
	}
	devicePattern := strings.Join(patterns, "|")
	sources := map[string]model.Metric{}
	rates := map[string]diskRates{}
	for _, metric := range []string{
		hostReads, hostWrites, hostReadTime, hostWriteTime, hostWeightedIOTime, hostReadBytes, hostWrittenBytes, hostInFlightIO,
		hostDiscards, hostDiscardTime, hostDiscardSectors, hostFlushes, hostFlushTime, hostBusyTime,
	} {
		query := hostDeviceQuery(metric, devicePattern, vmi.Status.NodeName, window, metric != hostInFlightIO)
		vector, err := h.source.queryVector(ctx, metric, query, at)
		if err != nil {
			return nil, err
		}
		for _, sample := range vector {
			if sample == nil || !validMetricSample(sample) {
				return nil, fmt.Errorf("invalid monitoring rate %s", metric)
			}
			device := string(sample.Metric[deviceLabel])
			node := string(sample.Metric[nodeLabel])
			if !devices[device] || (node != "" && node != vmi.Status.NodeName) {
				continue
			}
			if _, duplicate := rates[device][metric]; duplicate {
				return nil, fmt.Errorf("ambiguous monitoring rate %s for device %s", metric, device)
			}
			// Gauge samples can retain their metric name, which is not part of the exporter identity.
			delete(sample.Metric, model.MetricNameLabel)
			if previous := sources[device]; previous != nil && !previous.Equal(sample.Metric) {
				return nil, fmt.Errorf("monitoring rates for device %s have different node-exporter targets", device)
			}
			if rates[device] == nil {
				rates[device] = diskRates{}
				sources[device] = sample.Metric
			}
			rates[device][metric] = float64(sample.Value)
		}
	}
	if len(rates) == 0 {
		return nil, fmt.Errorf("no recent node-exporter device rates on node %s", vmi.Status.NodeName)
	}
	return rates, nil
}

func (h hostLevel) availableDevices(ctx context.Context, node string, at time.Time) ([]string, error) {
	// Busy time is collected on OpenShift even with the minimal monitoring profile.
	query := hostDeviceQuery(hostBusyTime, anyHostDevice, node, monitoringMaxAge, false)
	vector, err := h.source.queryVector(ctx, hostBusyTime, query, at)
	if err != nil {
		return nil, err
	}
	devices := map[string]struct{}{}
	for _, sample := range vector {
		if sample == nil {
			continue
		}
		device := string(sample.Metric[deviceLabel])
		sampleNode := string(sample.Metric[nodeLabel])
		if device != "" && (sampleNode == "" || sampleNode == node) {
			devices[device] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(devices)), nil
}

func hostDeviceQuery(metric, devices, node string, window time.Duration, rate bool) string {
	byNode := fmt.Sprintf(`%s{device=~%q,node=%q}`, metric, devices, node)
	// Exporters without a node label can be associated through their scrape pod.
	byPod := fmt.Sprintf(`%s{device=~%q,node="",namespace!="",pod!=""}`, metric, devices)
	query := func(selector string) string {
		if rate {
			return rateQuery(selector, window)
		}
		return recentSampleQuery(selector, selector, min(window, monitoringMaxAge))
	}
	return fmt.Sprintf(`(%s) or ((%s) and on (cluster,namespace,pod) kube_pod_info{node=%q})`, query(byNode), query(byPod), node)
}

func hostReadWrite(rates diskRates) []ioReadWriteRow {
	return readWriteRows(rates, ioMetricKeys{hostReads, hostReadBytes, hostReadTime}, ioMetricKeys{hostWrites, hostWrittenBytes, hostWriteTime})
}

func hostActivity(rates diskRates) []string {
	queueDepth, hasQueueDepth := rates[hostWeightedIOTime]
	busyTime, hasBusyTime := rates[hostBusyTime]
	inFlight := Unavailable
	if operations, available := rates[hostInFlightIO]; available {
		inFlight = fmt.Sprintf("%.0f", operations)
	}
	return []string{inFlight, formatRate(queueDepth, hasQueueDepth), formatRate(busyTime*100, hasBusyTime)}
}

func hostDiscardedMiB(rates diskRates, window time.Duration) string {
	sectors, available := rates[hostDiscardSectors]
	return formatRate(sectors*window.Seconds()*diskStatsSectorBytes/bytesPerMiB, available)
}

func (r *hostDeviceReport) addDisk(disk, device string, rates diskRates, window time.Duration) {
	for i, row := range hostReadWrite(rates) {
		columns := []string{"", "", row.operation}
		if i == 0 {
			columns[0], columns[1] = disk, device
		}
		r.readWrite = append(r.readWrite, append(columns, row.values()...))
	}
	r.activity = append(r.activity, append([]string{disk, device}, hostActivity(rates)...))
	discard := append([]string{disk, device, "discard"}, operationMetrics(rates, hostDiscards, hostDiscardTime)...)
	flush := append([]string{"", "", "flush"}, operationMetrics(rates, hostFlushes, hostFlushTime)...)
	r.discardFlush = append(r.discardFlush, append(discard, hostDiscardedMiB(rates, window)), append(flush, ""))
}

func (r hostDeviceReport) print(w io.Writer) {
	for _, table := range []struct {
		title, columns string
		rows           [][]string
	}{
		{"Read/write", "DISK\tDEVICE\tOPERATION\tIOPS\tMiB/s\tKiB/op\t" + meanLatencyColumn, r.readWrite},
		{"Device activity", "DISK\tDEVICE\tIN-FLIGHT I/O\tAVG QUEUE DEPTH\tBUSY TIME %", r.activity},
		{"Discard and flush", "DISK\tDEVICE\tOPERATION\tOPS/s\t" + meanLatencyColumn + "\tDISCARDED MiB", r.discardFlush},
	} {
		fmt.Fprintf(w, "\n%s\n%s\n", table.title, table.columns)
		for _, row := range table.rows {
			fmt.Fprintln(w, strings.Join(row, "\t"))
		}
	}
}
