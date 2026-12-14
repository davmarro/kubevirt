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
	"bytes"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

const firstDetailTabKey diskKey = '1'

var detailTabNames = []string{"I/O", "Latency", "Volume", "Guest"}

func isDetailTabKey(key diskKey) bool {
	return key >= firstDetailTabKey && int(key-firstDetailTabKey) < len(detailTabNames)
}

func detailTabBar(active int) string {
	tabs := make([]string, len(detailTabNames))
	for i, name := range detailTabNames {
		label := fmt.Sprintf("%d %s", i+1, name)
		if i == active {
			label = "[" + label + "]"
		}
		tabs[i] = label
	}
	return strings.Join(tabs, "    ")
}

func (s *storageCommand) diskDetailTabs(cmd *cobra.Command, snapshot *diskSnapshot) ([][]string, error) {
	var body, warnings bytes.Buffer
	cmd.SetOut(&body)
	cmd.SetErr(&warnings)
	report := snapshot.storage
	renderers := []func() error{
		func() error { return printDetailIO(&body, snapshot) },
		func() error { return printDetailLatency(&body, snapshot) },
		func() error { return s.printDetailVolume(cmd, report) },
		func() error {
			writeDetailSection(&body, "Guest filesystems")
			return (guestLevel{source: snapshot.source, client: s.client}).printAt(cmd, report.vmi, s.disk, snapshot.metrics.at, true)
		},
	}
	tabs := make([][]string, len(renderers))
	for i, render := range renderers {
		if err := render(); err != nil {
			return nil, err
		}
		if i == 0 {
			warnings.WriteString(snapshot.warnings)
		}
		text := body.String()
		if warnings.Len() > 0 {
			text += "\n" + warnings.String()
		}
		tabs[i] = reportLines(text)
		body.Reset()
		warnings.Reset()
	}
	return tabs, nil
}

func printDetailIO(out io.Writer, snapshot *diskSnapshot) error {
	if !vmiRunningOnNode(snapshot.storage.vmi) {
		_, err := fmt.Fprintln(out, "I/O performance unavailable (VMI is not running on a node).")
		return err
	}
	vm := snapshot.metrics.domain.rates[snapshot.storage.disks[0].name]
	host := snapshot.metrics.host[snapshot.device]
	mapped := snapshot.device != ""
	w := tabwriter.NewWriter(out, 0, 3, 2, ' ', 0)
	writeDetailSection(w, "Read / write")
	metricsColumns := "OPS/s\tMiB/s\tKiB/op\t" + meanLatencyColumn
	columns := "OP\t" + metricsColumns
	group := "\tVM disk\t\t\t"
	if mapped {
		group += "\t│\tHost device"
		columns += "\t│\t" + metricsColumns
	}
	fmt.Fprintln(w, group)
	fmt.Fprintln(w, columns)
	hostRows := hostReadWrite(host)
	for i, row := range domainReadWrite(vm) {
		values := append([]string{row.operation}, row.values()...)
		if mapped {
			values = append(append(values, "│"), hostRows[i].values()...)
		}
		fmt.Fprintln(w, strings.Join(values, "\t"))
	}

	fmt.Fprintln(w)
	writeDetailSection(w, "Flush / discard")
	fmt.Fprintln(w, "LAYER\tOPERATION\tOPS/s\t"+meanLatencyColumn+"\tDISCARDED MiB")
	fmt.Fprintf(w, "VM\tflush\t%s\tN/A\n", strings.Join(operationMetrics(vm, FlushRequests, FlushTimesSeconds), "\t"))
	if mapped {
		fmt.Fprintf(w, "Host\tflush\t%s\tN/A\n", strings.Join(operationMetrics(host, hostFlushes, hostFlushTime), "\t"))
		fmt.Fprintf(w, "Host\tdiscard\t%s\t%s\n", strings.Join(operationMetrics(host, hostDiscards, hostDiscardTime), "\t"),
			hostDiscardedMiB(host, snapshot.metrics.window))
	}

	fmt.Fprintln(w)
	writeDetailSection(w, "Queue / activity")
	fmt.Fprintln(w, "VM estimated average queue depth (I/O)")
	fmt.Fprintf(w, "READ\tWRITE\tTOTAL\n%s\n", strings.Join(domainQueueDepth(vm), "\t"))
	if mapped {
		fmt.Fprintln(w, "\nHost activity · IN-FLIGHT I/O uses the latest sample")
		fmt.Fprintf(w, "IN-FLIGHT I/O\tAVG QUEUE DEPTH\tBUSY TIME %%\n%s\n", strings.Join(hostActivity(host), "\t"))
	}
	return w.Flush()
}

func printDetailLatency(out io.Writer, snapshot *diskSnapshot) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	writeDetailSection(w, "VM latency distribution")
	printLatencyDistribution(w, snapshot.storage.disks, snapshot.metrics.domain.distributions, true)
	return w.Flush()
}

func (s *storageCommand) printDetailVolume(cmd *cobra.Command, report vmStorageReport) error {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	writeDetailSection(w, "Volume")
	osImage, kernel := s.readNodeInfo(cmd, report.vmi)
	disk := report.disks[0]
	fields := []struct{ label, value string }{
		{"Disk configuration", report.configuration},
		{"Node OS", osImage},
		{"Kernel", kernel},
		{"Source", disk.source},
		{"PVC", disk.pvc},
		{"PVC STATUS", disk.pvcStatus},
		{"PVC CAPACITY", disk.pvcCapacity},
		{"PV", disk.pv},
		{"PV STATUS", disk.pvStatus},
		{"STORAGE CLASS", disk.storageClass},
		{"CSI DRIVER", disk.driver},
		{"CSI ATTACHMENT", disk.attachment},
		{"HOST PATH", disk.hostPath},
		{"CSI VOLUME HANDLE", disk.csiVolumeHandle},
	}
	for _, field := range fields {
		fmt.Fprintf(w, "%s\t%s\n", field.label, present(field.value, "-"))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return report.csi.printVolumeWarnings(cmd, report.disks, nil, volumeWarningDetail)
}

func writeDetailSection(out io.Writer, name string) {
	const ruleWidth = 72
	fmt.Fprintf(out, "── %s %s\n", name, strings.Repeat("─", max(0, ruleWidth-len(name)-4)))
}
