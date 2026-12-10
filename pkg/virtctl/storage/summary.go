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
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	v1 "kubevirt.io/api/core/v1"
)

type summaryOperation struct {
	name, vmOps, vmBytes, vmTime, hostOps, hostTime string
}

var summaryOperations = []summaryOperation{
	{readOperation, IOPSRead, ReadTrafficBytes, ReadTimesSeconds, hostReads, hostReadTime},
	{writeOperation, IOPSWrite, WriteTrafficBytes, WriteTimesSeconds, hostWrites, hostWriteTime},
	{flushOperation, FlushRequests, "", FlushTimesSeconds, hostFlushes, hostFlushTime},
}

func printPerformanceSummary(cmd *cobra.Command, vmi *v1.VirtualMachineInstance, disk diskInfo, domain domainLevel, host hostLevel) error {
	switch {
	case !vmiRunningOnNode(vmi):
		cmd.Println("\nI/O performance: unavailable (VMI is not running on a node).")
		return nil
	case domain.source == nil:
		cmd.Printf("\nI/O performance: unavailable (set --%s).\n", prometheusURLFlag)
		return nil
	}

	at := time.Now()
	window := vmiMetricsWindow(vmi, at)
	domainReport, err := domain.collect(cmd, vmi, []diskInfo{disk}, at, window)
	if err != nil {
		return err
	}
	hostRates, err := host.collect(cmd, vmi, at, window)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "\nI/O performance (lookback %s, evaluated at %s)\n", window, at.UTC().Format(time.RFC3339))
	device := host.devices[disk.name]
	printDiskSummary(w, disk.name, device, domainReport, hostRates[device])
	return w.Flush()
}

func printDiskSummary(w *tabwriter.Writer, disk, device string, domain domainPerformance, host diskRates) {
	vm := domain.rates[disk]
	var printed, hasOperations, vmActive bool
	var slowestOperation string
	var slowestIntervals []latencyInterval
	for _, op := range summaryOperations {
		vmOps, hasVMOps := vm[op.vmOps]
		hostOps, hasHostOps := host[op.hostOps]
		hasOperations = hasOperations || hasVMOps || hasHostOps

		intervals := domain.distributions[latencyDiskOperation{disk: disk, operation: op.name}]
		vmOperationActive := vmOps > 0 || vm[op.vmBytes] > 0 || len(intervals) > 0
		vmActive = vmActive || vmOperationActive
		if !vmOperationActive && hostOps == 0 {
			continue
		}
		if !printed {
			fmt.Fprintf(w, "\nDisk %s\n", disk)
			columns := "OPERATION\tVM OPS/s\tVM MiB/s\tVM " + meanLatencyColumn
			if device != "" {
				columns += "\tHOST " + meanLatencyColumn
			}
			fmt.Fprintln(w, columns)
			printed = true
		}
		throughput := "-"
		if op.vmBytes != "" {
			bytes, hasBytes := vm[op.vmBytes]
			throughput = formatRate(bytes/bytesPerMiB, hasBytes)
		}
		row := []string{op.name, formatRate(vmOps, hasVMOps), throughput, formatMeanLatency(vm, op.vmOps, op.vmTime)}
		if device != "" {
			row = append(row, formatMeanLatency(host, op.hostOps, op.hostTime))
		}
		fmt.Fprintln(w, strings.Join(row, "\t"))
		if len(intervals) > 0 && (len(slowestIntervals) == 0 || intervals[len(intervals)-1].upperBound > slowestIntervals[len(slowestIntervals)-1].upperBound) {
			slowestOperation, slowestIntervals = op.name, intervals
		}
	}
	if !printed {
		status := Unavailable
		if hasOperations {
			status = "no completed operations in available metrics"
		}
		fmt.Fprintf(w, "\nDisk %s I/O: %s\n", disk, status)
	}
	switch {
	case device != "" && len(host) == 0:
		fmt.Fprintf(w, "Host device %s: metrics unavailable.\n", device)
	case device != "":
		depth, available := host[hostWeightedIOTime]
		fmt.Fprintf(w, "Host device %s (whole device), average queue depth: %s\n", device, formatRate(depth, available))
	}
	if len(slowestIntervals) > 0 {
		var total float64
		for _, interval := range slowestIntervals {
			total += interval.completions
		}
		tail := slowestIntervals[len(slowestIntervals)-1]
		fmt.Fprintf(w, "Slowest VM %s bucket: %s ms (%.2f/%.2f estimated completions)\n", slowestOperation, tail.label, tail.completions, total)
	} else if vmActive {
		fmt.Fprintln(w, "VM latency distribution: unavailable")
	}
}

func formatMeanLatency(rates diskRates, opsMetric, timeMetric string) string {
	ops, hasOps := rates[opsMetric]
	elapsed, hasTime := rates[timeMetric]
	return formatPerOperation(elapsed, ops, millisecondsPerSecond, hasOps && hasTime)
}
