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
	"strings"
	"text/tabwriter"
	"time"

	"github.com/prometheus/common/model"
	"github.com/spf13/cobra"
	v1 "kubevirt.io/api/core/v1"
)

const (
	IOPSRead                 = "iops_read_total"
	IOPSWrite                = "iops_write_total"
	ReadTrafficBytes         = "read_traffic_bytes_total"
	WriteTrafficBytes        = "write_traffic_bytes_total"
	ReadTimesSeconds         = "read_times_seconds_total"
	WriteTimesSeconds        = "write_times_seconds_total"
	FlushRequests            = "flush_requests_total"
	FlushTimesSeconds        = "flush_times_seconds_total"
	kubevirtVmiStoragePrefix = "kubevirt_vmi_storage_"
	driveLabel               = "drive"
)

type domainLevel struct {
	source *prometheusSource
	disk   string
}

type domainRates map[string]diskRates

type domainPerformance struct {
	rates         domainRates
	distributions map[latencyDiskOperation][]latencyInterval
}

func (d domainLevel) print(cmd *cobra.Command, vmi *v1.VirtualMachineInstance, disks []diskInfo) error {
	if len(disks) == 0 {
		return nil
	}
	if !vmiRunningOnNode(vmi) {
		cmd.Println("\nDomain performance: unavailable (VMI is not running on a node).")
		return nil
	}
	at := time.Now()
	window := vmiMetricsWindow(vmi, at)
	performance, err := d.collect(cmd, vmi, disks, at, window)
	if err != nil {
		return err
	}
	return writeDomainPerformance(cmd.OutOrStdout(), disks, performance, at, window)
}

func writeDomainPerformance(out io.Writer, disks []diskInfo, performance domainPerformance, at time.Time, window time.Duration) error {
	rates := performance.rates
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if rates != nil {
		fmt.Fprintf(w, "\nDomain performance (Prometheus):\nLookback %s, evaluated at %s\n", window, at.UTC().Format(time.RFC3339))
	} else {
		fmt.Fprintln(w, "\nDomain performance (Prometheus): unavailable")
	}
	fmt.Fprintln(w, "\nDISK\tOPERATION\tIOPS\tMiB/s\tKiB/op\t"+meanLatencyColumn)
	flushRows := make([][]string, 0, len(disks))
	for _, disk := range disks {
		readWrite, flush := diskPerformance(disk.name, rates[disk.name])
		for _, row := range readWrite {
			fmt.Fprintln(w, strings.Join(row, "\t"))
		}
		flushRows = append(flushRows, flush)
	}

	fmt.Fprintln(w, "\nFlush\nDISK\tOPS/s\t"+meanLatencyColumn)
	for _, row := range flushRows {
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}

	// Accumulated I/O seconds per second give a completion-based estimate of queue depth.
	fmt.Fprintln(w, "\nEstimated average queue depth (I/O):\nDISK\tREAD\tWRITE\tTOTAL")
	for _, disk := range disks {
		metrics := rates[disk.name]
		read, hasRead := metrics[ReadTimesSeconds]
		write, hasWrite := metrics[WriteTimesSeconds]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", disk.name,
			formatRate(read, hasRead), formatRate(write, hasWrite), formatRate(read+write, hasRead && hasWrite))
	}
	printLatencyDistribution(w, disks, performance.distributions)
	return w.Flush()
}

func (d domainLevel) collect(cmd *cobra.Command, vmi *v1.VirtualMachineInstance, disks []diskInfo, at time.Time, window time.Duration) (domainPerformance, error) {
	ctx, cancel := context.WithTimeout(cmd.Context(), monitoringTimeout)
	defer cancel()
	rates, err := d.query(ctx, vmi, at, window)
	if err != nil {
		if cmd.Context().Err() != nil {
			return domainPerformance{}, cmd.Context().Err()
		}
		cmd.PrintErrf("Warning: Domain metrics unavailable: %v\n", err)
	}
	distributions, histogramErr := d.queryLatencyDistribution(ctx, vmi, disks, at, window)
	if cmd.Context().Err() != nil {
		return domainPerformance{}, cmd.Context().Err()
	}
	if histogramErr != nil && err == nil {
		cmd.PrintErrf("Warning: Domain latency distribution unavailable: %v\n", histogramErr)
	}
	return domainPerformance{rates: rates, distributions: distributions}, nil
}

func (d domainLevel) query(ctx context.Context, vmi *v1.VirtualMachineInstance, at time.Time, window time.Duration) (domainRates, error) {
	if err := checkMetricMigration(vmi); err != nil {
		return nil, err
	}
	if window < time.Second {
		return nil, fmt.Errorf("the current VMI running period has insufficient metric history")
	}
	rates := domainRates{}
	for _, metric := range []string{IOPSRead, IOPSWrite, ReadTrafficBytes, WriteTrafficBytes, ReadTimesSeconds, WriteTimesSeconds, FlushRequests, FlushTimesSeconds} {
		vector, err := d.source.queryVector(ctx, kubevirtVmiStoragePrefix+metric, d.rateQuery(metric, vmi, window), at)
		if err != nil {
			return nil, err
		}
		if err := d.addRates(rates, vector, metric, vmi); err != nil {
			return nil, err
		}
	}
	if len(rates) == 0 {
		return nil, fmt.Errorf("no recent storage rates for VMI %s/%s on node %s; check metric collection and available history", vmi.Namespace, vmi.Name, vmi.Status.NodeName)
	}
	return rates, nil
}

func (d domainLevel) driveSelector() string {
	if d.disk == "" {
		return driveLabel + `!=""`
	}
	return fmt.Sprintf("%s=%q", driveLabel, d.disk)
}

func (d domainLevel) rateQuery(metric string, vmi *v1.VirtualMachineInstance, window time.Duration) string {
	selector := fmt.Sprintf("%s%s{%s,%s}", kubevirtVmiStoragePrefix, metric, vmiMetricSelector(vmi), d.driveSelector())
	return rateQuery(selector, window)
}

func (d domainLevel) addRates(rates domainRates, vector model.Vector, metric string, vmi *v1.VirtualMachineInstance) error {
	for _, sample := range vector {
		labels := sample.Metric
		drive := string(labels[driveLabel])
		if !matchesVMI(labels, vmi) || drive == "" || (d.disk != "" && drive != d.disk) {
			continue
		}
		if !validMetricSample(sample) {
			return fmt.Errorf("invalid monitoring rate %s for disk %s", metric, drive)
		}
		if rates[drive] == nil {
			rates[drive] = diskRates{}
		}
		if _, duplicate := rates[drive][metric]; duplicate {
			return fmt.Errorf("ambiguous monitoring rate %s for disk %s", metric, drive)
		}
		rates[drive][metric] = float64(sample.Value)
	}
	return nil
}

func diskPerformance(disk string, rates diskRates) (readWrite [][]string, flush []string) {
	readOps, hasReadOps := rates[IOPSRead]
	writeOps, hasWriteOps := rates[IOPSWrite]
	readBytes, hasReadBytes := rates[ReadTrafficBytes]
	writeBytes, hasWriteBytes := rates[WriteTrafficBytes]
	readSeconds, hasReadSeconds := rates[ReadTimesSeconds]
	writeSeconds, hasWriteSeconds := rates[WriteTimesSeconds]
	flushOps, hasFlushOps := rates[FlushRequests]
	flushSeconds, hasFlushSeconds := rates[FlushTimesSeconds]

	totalOps, hasTotalOps := readOps+writeOps, hasReadOps && hasWriteOps
	return [][]string{
		{disk, "read",
			formatRate(readOps, hasReadOps), formatRate(readBytes/bytesPerMiB, hasReadBytes),
			formatPerOperation(readBytes, readOps, 1.0/bytesPerKiB, hasReadBytes && hasReadOps),
			formatPerOperation(readSeconds, readOps, millisecondsPerSecond, hasReadSeconds && hasReadOps),
		},
		{"", "write",
			formatRate(writeOps, hasWriteOps), formatRate(writeBytes/bytesPerMiB, hasWriteBytes),
			formatPerOperation(writeBytes, writeOps, 1.0/bytesPerKiB, hasWriteBytes && hasWriteOps),
			formatPerOperation(writeSeconds, writeOps, millisecondsPerSecond, hasWriteSeconds && hasWriteOps),
		},
		{"", "total", formatRate(totalOps, hasTotalOps), "", "",
			formatPerOperation(readSeconds+writeSeconds, totalOps, millisecondsPerSecond, hasReadSeconds && hasWriteSeconds && hasTotalOps),
		},
	}, []string{disk, formatRate(flushOps, hasFlushOps),
		formatPerOperation(flushSeconds, flushOps, millisecondsPerSecond, hasFlushSeconds && hasFlushOps),
	}
}
