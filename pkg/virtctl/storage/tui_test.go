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
	"bufio"
	"bytes"
	"strings"
	"text/tabwriter"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
)

var _ = Describe("Interactive disk report", func() {
	DescribeTable("read the supported keys without requiring Enter", func(input string, expected diskKey) {
		key, err := readDiskKey(bufio.NewReader(strings.NewReader(input)))
		Expect(err).NotTo(HaveOccurred())
		Expect(key).To(Equal(expected))
	},
		Entry("details", "d", keyDetails),
		Entry("open I/O", "1", diskKey('1')),
		Entry("open Latency", "2", diskKey('2')),
		Entry("open Volume", "3", diskKey('3')),
		Entry("open Guest", "4", diskKey('4')),
		Entry("open the Host picker", "h", keyHost),
		Entry("open a selected row", "\r", keyOpen),
		Entry("return to the parent menu", "\x7f", keyBack),
		Entry("return using the other backspace encoding", "\x08", keyBack),
		Entry("quit", "q", keyQuit),
		Entry("interrupt in raw mode", "\x03", keyQuit),
		Entry("scroll up", "\x1b[A", keyUp),
		Entry("scroll down", "\x1bOB", keyDown),
		Entry("pan right", "\x1b[1;5C", keyRight),
		Entry("pan left", "\x1b[D", keyLeft),
		Entry("ignore an unbound sequence before a command", "\x1b[5~d", keyDetails),
		Entry("quit after a standalone escape", "\x1bq", keyQuit),
	)

	DescribeTable("navigate and keep a valid viewport", func(view diskViewport, key diskKey, expected diskViewport) {
		view.move(key)
		var output bytes.Buffer
		frame := diskFrame{header: []string{"VM: demo"}, lines: []string{
			strings.Repeat("x", 20), strings.Repeat("y", 24), strings.Repeat("z", 24),
		}}
		Expect(view.draw(&output, frame, "", 20, 5, false)).To(Succeed())
		Expect(view).To(Equal(expected))
		Expect(output.String()).To(ContainSubstring("VM: demo"))
	},
		Entry("toggle and reset the scroll position", diskViewport{line: 1, column: 2}, keyDetails, diskViewport{details: true}),
		Entry("return to the summary", diskViewport{details: true, line: 1}, keyDetails, diskViewport{}),
		Entry("scroll down and keep the header visible", diskViewport{}, keyDown, diskViewport{line: 1}),
		Entry("stop at the bottom of the report", diskViewport{line: 1}, keyDown, diskViewport{line: 1}),
		Entry("stop at the top", diskViewport{}, keyUp, diskViewport{}),
		Entry("pan to the right edge", diskViewport{}, keyRight, diskViewport{column: 4}),
		Entry("pan back to the left edge", diskViewport{column: 4}, keyLeft, diskViewport{}),
	)

	DescribeTable("render a view using the selected report", func(frame diskFrame, color bool, expected, unexpected string) {
		var output bytes.Buffer
		view := diskViewport{details: frame.details}
		Expect(view.draw(&output, frame, "Refresh failed", 80, 8, color)).To(Succeed())
		Expect(output.String()).To(ContainSubstring(expected))
		Expect(output.String()).To(ContainSubstring("Refresh failed"))
		Expect(output.String()).NotTo(ContainSubstring(unexpected))
	},
		Entry("start on the summary", diskFrame{lines: []string{ioSection}}, true, boldText+ioSection, "d Summary"),
		Entry("start on details", diskFrame{details: true, lines: []string{"Latency distribution"}}, false, "d Summary", "d Details"),
		Entry("strip terminal controls from report content", diskFrame{lines: reportLines("warning\x1b[?1049l")}, false, "warning", "\x1b[?1049l"),
	)

	DescribeTable("use plain output when a stream is redirected", func(inputRedirected bool) {
		cmd := &cobra.Command{}
		if inputRedirected {
			cmd.SetIn(strings.NewReader(""))
		} else {
			cmd.SetOut(&bytes.Buffer{})
		}
		_, _, interactive := storageTerminal(cmd)
		Expect(interactive).To(BeFalse())
	},
		Entry("input redirected", true),
		Entry("output redirected", false),
	)

	DescribeTable("navigate between namespace, VM and disk views", func(view diskViewport, choices []string, key diskKey, changed bool, expected diskViewport) {
		Expect(view.navigate(key, choices)).To(Equal(changed))
		Expect(view).To(Equal(expected))
	},
		Entry("open the highlighted VM", diskViewport{selected: "vm-b"}, []string{"vm-a", "vm-b"}, keyOpen, true,
			diskViewport{location: storageLocation{vm: "vm-b"}}),
		Entry("open the selected disk", diskViewport{location: storageLocation{vm: "vm-b"}, selected: "data"}, []string{"data", "root"}, keyOpen, true,
			diskViewport{location: storageLocation{vm: "vm-b", disk: "data"}}),
		Entry("return from the report to the disk selection", diskViewport{location: storageLocation{vm: "vm-b", disk: "data"}, details: true, line: 12}, nil, keyBack, true,
			diskViewport{location: storageLocation{vm: "vm-b"}, selected: "data"}),
		Entry("return from disk selection to the VM selection", diskViewport{location: storageLocation{vm: "vm-b"}}, []string{"data", "root"}, keyBack, true,
			diskViewport{selected: "vm-b"}),
		Entry("move the selection down without opening a page", diskViewport{selected: "vm-a"}, []string{"vm-a", "vm-b"}, keyDown, false,
			diskViewport{selected: "vm-b"}),
		Entry("stay on the last row", diskViewport{selected: "vm-b"}, []string{"vm-a", "vm-b"}, keyDown, false,
			diskViewport{selected: "vm-b"}),
		Entry("stay on an empty list", diskViewport{}, []string{}, keyOpen, false, diskViewport{}),
		Entry("stay at the namespace root", diskViewport{}, []string{"vm-a"}, keyBack, false, diskViewport{}),
	)

	DescribeTable("keep the highlighted item visible as a list refreshes", func(choices []string, selected, expected string) {
		var output bytes.Buffer
		view := diskViewport{selected: selected}
		frame := diskFrame{header: []string{"Namespace storage-test"}, lines: choices, choices: choices}
		Expect(view.draw(&output, frame, "", 65, 5, false)).To(Succeed())
		Expect(view.selected).To(Equal(expected))
		Expect(output.String()).To(ContainSubstring("> " + expected))
		Expect(output.String()).To(ContainSubstring("Enter Open"))
	},
		Entry("names inserted before the selection", []string{"vm-a", "vm-b", "vm-c", "vm-d"}, "vm-d", "vm-d"),
		Entry("selected VM was deleted", []string{"vm-a", "vm-b"}, "vm-c", "vm-a"),
	)

	scope := hostDeviceScope{node: "worker-a", vmiUID: "vmi-a", pvcUID: "pvc-a"}
	DescribeTable("use a selected Host device only for the same running VMI, node and PVC", func(current hostDeviceScope, expected string) {
		mapping := hostDeviceMapping{scope: scope, device: "dm-1"}
		Expect(mapping.deviceFor(current)).To(Equal(expected))
	},
		Entry("same VMI on the same node", scope, "dm-1"),
		Entry("VM migrated", hostDeviceScope{node: "worker-b", vmiUID: "vmi-a", pvcUID: "pvc-a"}, ""),
		Entry("VM restarted", hostDeviceScope{node: "worker-a", vmiUID: "vmi-b", pvcUID: "pvc-a"}, ""),
		Entry("disk backing was replaced", hostDeviceScope{node: "worker-a", vmiUID: "vmi-a", pvcUID: "pvc-b"}, ""),
		Entry("VM is not running", hostDeviceScope{}, ""),
	)

	DescribeTable("confirm a device from the Host menu", func(choices []string, selected, expected string) {
		picker := hostDevicePicker{view: diskViewport{selected: selected}, frame: diskFrame{choices: choices}}
		Expect(picker.selectedDevice()).To(Equal(expected))
	},
		Entry("use the highlighted device", []string{"dm-1", "vdb"}, "vdb", "vdb"),
		Entry("default to the first option when no device was mapped", []string{"dm-1", "vdb"}, "", "dm-1"),
		Entry("wait for a non-empty inventory", []string{}, "", ""),
	)

	DescribeTable("draw the selected tab under a fixed header", func(key diskKey, tab int, title string) {
		view := diskViewport{details: true, line: 2, column: 8}
		view.move(key)
		var output bytes.Buffer
		frame := diskFrame{header: []string{"VM: demo", "WINDOW Last 5 min"},
			tabs: [][]string{{"Read/write table"}, {"Latency histogram"}, {"Volume details"}, {"Guest filesystems"}}, details: true}
		Expect(view.draw(&output, frame, "", 90, 8, false)).To(Succeed())
		Expect(view.tab).To(Equal(tab))
		Expect(output.String()).To(ContainSubstring("VM: demo"))
		Expect(output.String()).To(ContainSubstring("WINDOW Last 5 min"))
		Expect(output.String()).To(ContainSubstring(detailTabBar(tab)))
		Expect(output.String()).To(ContainSubstring(title))
	},
		Entry("I/O", diskKey('1'), 0, "Read/write table"),
		Entry("Latency", diskKey('2'), 1, "Latency histogram"),
		Entry("Volume", diskKey('3'), 2, "Volume details"),
		Entry("Guest", diskKey('4'), 3, "Guest filesystems"),
	)

	DescribeTable("label the operations and signals in the interactive summary", func(device string, rates, host diskRates, lines, labels []string) {
		var output bytes.Buffer
		w := tabwriter.NewWriter(&output, 0, 4, 2, ' ', 0)
		printDiskSummary(w, "data", device, domainPerformance{rates: domainRates{"data": rates}}, host, true)
		Expect(w.Flush()).To(Succeed())
		Expect(normalizedReportLines(output.String())).To(ContainElements(lines))
		for _, label := range labels {
			Expect(output.String()).To(ContainSubstring(label))
		}
	},
		Entry("uses the same columns for VM and Host", "vdb",
			diskRates{IOPSRead: 2, ReadTrafficBytes: bytesPerMiB, ReadTimesSeconds: .01},
			diskRates{hostReads: 4, hostReadBytes: 2 * bytesPerMiB, hostReadTime: .012},
			[]string{"OPERATION OPS/s MiB/s MEAN LATENCY ms │ OPS/s MiB/s MEAN LATENCY ms",
				"read 2.00 1.00 5.00 │ 4.00 2.00 3.00"},
			[]string{"VM disk data", "Host device vdb (whole device)", signalsSection}),
		Entry("marks flush throughput as inapplicable on both layers", "vdb",
			diskRates{FlushRequests: 2, FlushTimesSeconds: .02}, diskRates{hostFlushes: 1, hostFlushTime: .008},
			[]string{"flush 2.00 N/A 10.00 │ 1.00 N/A 8.00"}, nil),
		Entry("omits the Host group without a mapped device", "",
			diskRates{FlushRequests: 2, FlushTimesSeconds: .02}, nil,
			[]string{"OPERATION OPS/s MiB/s MEAN LATENCY ms", "flush 2.00 N/A 10.00"}, nil),
	)
})
