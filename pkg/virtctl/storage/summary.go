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
	name     string
	vm, host ioMetricKeys
}

var summaryOperations = []summaryOperation{
	{readOperation, ioMetricKeys{IOPSRead, ReadTrafficBytes, ReadTimesSeconds}, ioMetricKeys{hostReads, hostReadBytes, hostReadTime}},
	{writeOperation, ioMetricKeys{IOPSWrite, WriteTrafficBytes, WriteTimesSeconds}, ioMetricKeys{hostWrites, hostWrittenBytes, hostWriteTime}},
	{flushOperation, ioMetricKeys{ops: FlushRequests, elapsed: FlushTimesSeconds}, ioMetricKeys{ops: hostFlushes, elapsed: hostFlushTime}},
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

	metrics, err := readDiskMetrics(cmd, vmi, disk, domain, host)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "\nI/O performance (lookback %s, evaluated at %s)\n", metrics.window, metrics.at.UTC().Format(time.RFC3339))
	device := host.devices[disk.name]
	printDiskSummary(w, disk.name, device, metrics.domain, metrics.host[device], false)
	return w.Flush()
}

type diskMetrics struct {
	at     time.Time
	window time.Duration
	domain domainPerformance
	host   map[string]diskRates
}

func readDiskMetrics(cmd *cobra.Command, vmi *v1.VirtualMachineInstance, disk diskInfo, domain domainLevel, host hostLevel) (diskMetrics, error) {
	metrics := diskMetrics{at: time.Now()}
	if !vmiRunningOnNode(vmi) || domain.source == nil {
		return metrics, nil
	}
	metrics.window = vmiMetricsWindow(vmi, metrics.at)
	var err error
	metrics.domain, err = domain.collect(cmd, vmi, []diskInfo{disk}, metrics.at, metrics.window)
	if err != nil {
		return metrics, err
	}
	metrics.host, err = host.collect(cmd, vmi, metrics.at, metrics.window)
	return metrics, err
}

func printDiskSummary(w *tabwriter.Writer, disk, device string, domain domainPerformance, host diskRates, screen bool) {
	vm := domain.rates[disk]
	var rows, idleRows []string
	var vmActive bool
	var slowestOperation string
	var slowestIntervals []latencyInterval
	noThroughput := "-"
	if screen {
		noThroughput = "N/A"
	}
	for _, op := range summaryOperations {
		vmOps, hasVMOps := vm[op.vm.ops]
		hostOps, hasHostOps := host[op.host.ops]

		intervals := domain.distributions[latencyDiskOperation{disk: disk, operation: op.name}]
		vmOperationActive := vmOps > 0 || vm[op.vm.bytes] > 0 || len(intervals) > 0
		vmActive = vmActive || vmOperationActive
		operationActive := vmOperationActive || hostOps > 0
		if !operationActive && !hasVMOps && !hasHostOps {
			continue
		}
		row := append([]string{op.name}, summaryIOValues(vm, op.vm, noThroughput)...)
		if device != "" {
			if screen {
				row = append(row, "│")
			}
			row = append(row, summaryIOValues(host, op.host, noThroughput)...)
		}
		formatted := strings.Join(row, "\t")
		if !operationActive {
			idleRows = append(idleRows, formatted)
			continue
		}
		rows = append(rows, formatted)
		if len(intervals) > 0 && (len(slowestIntervals) == 0 || intervals[len(intervals)-1].upperBound > slowestIntervals[len(slowestIntervals)-1].upperBound) {
			slowestOperation, slowestIntervals = op.name, intervals
		}
	}
	if len(rows) == 0 {
		rows = idleRows
	}
	if len(rows) == 0 {
		fmt.Fprintf(w, "Disk %s I/O: %s\n", disk, Unavailable)
	} else {
		columns := "OPERATION\tVM OPS/s\tVM MiB/s\tVM " + meanLatencyColumn
		if screen {
			metricsColumns := "OPS/s\tMiB/s\t" + meanLatencyColumn
			columns = "OPERATION\t" + metricsColumns
			group := "\tVM disk " + disk + "\t\t"
			if device != "" {
				group += "\t│\tHost device " + device + " (whole device)"
				columns += "\t│\t" + metricsColumns
			}
			fmt.Fprintln(w, group)
		} else if device != "" {
			columns += "\tHOST OPS/s\tHOST MiB/s\tHOST " + meanLatencyColumn
		}
		fmt.Fprintln(w, columns)
		fmt.Fprintln(w, strings.Join(rows, "\n"))
	}
	var columns, values []string
	if device != "" {
		depth, available := host[hostWeightedIOTime]
		columns = append(columns, "HOST DEVICE", "HOST AVG QUEUE DEPTH")
		values = append(values, device+" (whole device)", formatRate(depth, available))
	}
	if vmActive {
		columns = append(columns, "VM OPERATION", "SLOWEST VM BUCKET ms", "EST. COMPLETIONS")
		bucket, completions := Unavailable, "-"
		if len(slowestIntervals) > 0 {
			var total float64
			for _, interval := range slowestIntervals {
				total += interval.completions
			}
			tail := slowestIntervals[len(slowestIntervals)-1]
			bucket = tail.label
			completions = fmt.Sprintf("%.2f/%.2f", tail.completions, total)
		}
		values = append(values, present(slowestOperation, "-"), bucket, completions)
	}
	if len(columns) > 0 {
		fmt.Fprintln(w)
		if screen {
			fmt.Fprintln(w, signalsSection)
		}
		fmt.Fprintln(w, strings.Join(columns, "\t"))
		fmt.Fprintln(w, strings.Join(values, "\t"))
	}
}

func summaryIOValues(rates diskRates, keys ioMetricKeys, noThroughput string) []string {
	opsAndLatency := operationMetrics(rates, keys.ops, keys.elapsed)
	throughput := noThroughput
	if keys.bytes != "" {
		bytes, available := rates[keys.bytes]
		throughput = formatRate(bytes/bytesPerMiB, available)
	}
	return []string{opsAndLatency[0], throughput, opsAndLatency[1]}
}
