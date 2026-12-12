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
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"

	v1 "kubevirt.io/api/core/v1"
)

func hostTestSample(value float64) *model.Sample {
	return &model.Sample{
		Metric:    model.Metric{deviceLabel: "vda", namespaceLabel: "monitoring", "pod": "node-exporter"},
		Value:     model.SampleValue(value),
		Timestamp: model.Now(),
	}
}

func hostInventorySample(device, node string) *model.Sample {
	sample := hostTestSample(1)
	sample.Metric[deviceLabel] = model.LabelValue(device)
	sample.Metric[nodeLabel] = model.LabelValue(node)
	return sample
}

func expectedHostTables(read, write, total, activity, discard, flush string) string {
	return strings.Join([]string{
		"Read/write",
		"DISK DEVICE OPERATION IOPS MiB/s KiB/op MEAN LATENCY ms",
		"data vda read " + read,
		"write " + write,
		"total " + total,
		"",
		"Device activity",
		"DISK DEVICE IN-FLIGHT I/O AVG QUEUE DEPTH BUSY TIME %",
		"data vda " + activity,
		"",
		"Discard and flush",
		"DISK DEVICE OPERATION OPS/s MEAN LATENCY ms DISCARDED MiB",
		"data vda discard " + discard,
		"flush " + flush,
	}, "\n")
}

var _ = Describe("Host device metrics", func() {
	BeforeEach(mockStorageClient)

	DescribeTable("discover recent node-exporter devices on the selected node", func(vector model.Vector, unavailable bool, expected []string) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			Expect(r.ParseForm()).To(Succeed())
			query := r.Form.Get("query")
			Expect(query).To(ContainSubstring(`node_disk_io_time_seconds_total{device=~".+",node="worker-a"}`))
			Expect(query).To(ContainSubstring(`kube_pod_info{node="worker-a"}`))
			Expect(query).To(ContainSubstring("present_over_time"))
			if unavailable {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			writeVector(w, vector)
		}))
		defer server.Close()
		devices, err := (hostLevel{source: testPrometheusSource(server.URL)}).availableDevices(context.Background(), "worker-a", time.Now())
		if unavailable {
			Expect(err).To(MatchError(ContainSubstring(hostBusyTime)))
			Expect(devices).To(BeEmpty())
		} else {
			Expect(err).NotTo(HaveOccurred())
			Expect(devices).To(Equal(expected))
		}
	},
		Entry("sort names, combine duplicate series, and exclude other nodes", model.Vector{
			hostInventorySample("vdb", "worker-a"), hostInventorySample("dm-1", ""), hostInventorySample("dm-1", "worker-a"),
			hostInventorySample("vdc", "worker-b"), hostInventorySample("", "worker-a"),
		}, false, []string{"dm-1", "vdb"}),
		Entry("no recent devices", model.Vector{}, false, []string(nil)),
		Entry("Prometheus unavailable", model.Vector{}, true, nil),
	)

	unavailableHostReport := expectedHostTables(
		"unavailable unavailable unavailable unavailable",
		"unavailable unavailable unavailable unavailable",
		"unavailable unavailable",
		"unavailable unavailable unavailable",
		"unavailable unavailable unavailable",
		"unavailable unavailable",
	)

	DescribeTable("inspect only explicitly mapped host devices", func(device string, change func(*fixture), expected, warning string, queries int) {
		f := newFixture()
		f.hostVectors = map[string]model.Vector{
			hostReads:          {hostTestSample(4)},
			hostWrites:         {hostTestSample(2)},
			hostReadTime:       {hostTestSample(.008)},
			hostWriteTime:      {hostTestSample(.01)},
			hostWeightedIOTime: {hostTestSample(.25)},
			hostBusyTime:       {hostTestSample(.125)},
			hostInFlightIO:     {hostTestSample(3)},
			hostReadBytes:      {hostTestSample(bytesPerMiB)},
			hostWrittenBytes:   {hostTestSample(2 * bytesPerMiB)},
			hostDiscards:       {hostTestSample(2)},
			hostDiscardTime:    {hostTestSample(.012)},
			hostDiscardSectors: {hostTestSample(1024)},
			hostFlushes:        {hostTestSample(.5)},
			hostFlushTime:      {hostTestSample(.00175)},
		}
		f.hostVectors[hostInFlightIO][0].Metric[model.MetricNameLabel] = hostInFlightIO
		if change != nil {
			change(f)
		}

		args := []string{"inspect", "demo", "--details"}
		if device != "" {
			args = append(args, "--host-device=data="+device)
		}
		out, stderr, err := f.run(args...)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Host storage:"))
		Expect(out).To(ContainSubstring("Domain performance"))
		Expect(f.hostQueries).To(HaveLen(queries))
		if expected == "" {
			Expect(out).NotTo(ContainSubstring("Host device performance"))
		} else {
			Expect(strings.Join(normalizedReportLines(out), "\n")).To(ContainSubstring(expected))
		}
		if warning == "" {
			Expect(stderr).To(BeEmpty())
		} else {
			Expect(stderr).To(ContainSubstring(warning))
		}
		if _, hostTables, found := strings.Cut(out, "\nRead/write\n"); found {
			hostTables, _, _ = strings.Cut(hostTables, "\nDomain performance")
			for _, line := range strings.Split(hostTables, "\n") {
				Expect(len(line)).To(BeNumerically("<=", 80), "line wraps in an 80-column terminal: %s", line)
			}
		}
		for _, query := range f.hostQueries {
			Expect(query).To(ContainSubstring(`device=~"vda",node="worker-a"`))
			Expect(query).To(ContainSubstring(`device=~"vda",node="",namespace!="",pod!=""`))
			Expect(query).To(ContainSubstring(`and on (cluster,namespace,pod) kube_pod_info{node="worker-a"}`))
			if strings.Contains(query, hostInFlightIO+"{") {
				Expect(query).NotTo(ContainSubstring("rate("))
				Expect(query).To(ContainSubstring(" and present_over_time("))
				Expect(query).To(ContainSubstring("[120s])"))
			} else {
				Expect(query).To(ContainSubstring("[300s]) and present_over_time("))
			}
		}
	},
		Entry("performance with activity including discard and flush", "vda", nil, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 2.00 1024.00 5.00", "6.00 3.00", "3 0.25 12.50", "2.00 6.00 150.00", "0.50 3.50"), "", 14),
		Entry("no device mapping", "", nil, "", "", 0),
		Entry("local PV without an explicit device mapping", "", func(f *fixture) {
			f.pv.Spec.PersistentVolumeSource = corev1.PersistentVolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: "/var/local/data"},
			}
		}, "", "", 0),
		Entry("missing write time keeps IOPS and queue depth visible", "vda", func(f *fixture) {
			delete(f.hostVectors, hostWriteTime)
		}, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 2.00 1024.00 unavailable", "6.00 unavailable", "3 0.25 12.50", "2.00 6.00 150.00", "0.50 3.50"), "", 14),
		Entry("missing write bytes keeps write IOPS and latency visible", "vda", func(f *fixture) {
			delete(f.hostVectors, hostWrittenBytes)
		}, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 unavailable unavailable 5.00", "6.00 3.00", "3 0.25 12.50", "2.00 6.00 150.00", "0.50 3.50"), "", 14),
		Entry("missing discard time and sectors keep discard IOPS visible", "vda", func(f *fixture) {
			delete(f.hostVectors, hostDiscardTime)
			delete(f.hostVectors, hostDiscardSectors)
		}, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 2.00 1024.00 5.00", "6.00 3.00", "3 0.25 12.50", "2.00 unavailable unavailable", "0.50 3.50"), "", 14),
		Entry("missing discard completions keep total discarded MiB visible", "vda", func(f *fixture) {
			delete(f.hostVectors, hostDiscards)
		}, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 2.00 1024.00 5.00", "6.00 3.00", "3 0.25 12.50", "unavailable unavailable 150.00", "0.50 3.50"), "", 14),
		Entry("missing flush time keeps flush rate visible", "vda", func(f *fixture) {
			delete(f.hostVectors, hostFlushTime)
		}, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 2.00 1024.00 5.00", "6.00 3.00", "3 0.25 12.50", "2.00 6.00 150.00", "0.50 unavailable"), "", 14),
		Entry("missing flush completions leave flush metrics unavailable", "vda", func(f *fixture) {
			delete(f.hostVectors, hostFlushes)
		}, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 2.00 1024.00 5.00", "6.00 3.00", "3 0.25 12.50", "2.00 6.00 150.00", "unavailable unavailable"), "", 14),
		Entry("missing in-flight gauge keeps average queue depth visible", "vda", func(f *fixture) {
			delete(f.hostVectors, hostInFlightIO)
		}, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 2.00 1024.00 5.00", "6.00 3.00", "unavailable 0.25 12.50", "2.00 6.00 150.00", "0.50 3.50"), "", 14),
		Entry("missing busy time keeps average queue depth visible", "vda", func(f *fixture) {
			delete(f.hostVectors, hostBusyTime)
		}, expectedHostTables("4.00 1.00 256.00 2.00", "2.00 2.00 1024.00 5.00", "6.00 3.00", "3 0.25 unavailable", "2.00 6.00 150.00", "0.50 3.50"), "", 14),
		Entry("idle device", "vda", func(f *fixture) {
			for _, samples := range f.hostVectors {
				samples[0].Value = 0
			}
		}, expectedHostTables("0.00 0.00 - -", "0.00 0.00 - -", "0.00 -", "0 0.00 0.00", "0.00 - 0.00", "0.00 -"), "", 14),
		Entry("rates for another device or node", "vda", func(f *fixture) {
			f.hostVectors[hostReads][0].Metric[nodeLabel] = "worker-b"
			f.hostVectors[hostWrites][0].Metric[deviceLabel] = "vdb"
		}, expectedHostTables("unavailable 1.00 unavailable unavailable", "unavailable 2.00 unavailable unavailable", "unavailable unavailable", "3 0.25 12.50", "2.00 6.00 150.00", "0.50 3.50"), "", 14),
		Entry("duplicate sources are ambiguous", "vda", func(f *fixture) {
			f.hostVectors[hostReads] = append(f.hostVectors[hostReads], hostTestSample(8))
		}, unavailableHostReport, "ambiguous monitoring rate", 1),
		Entry("rates from different exporter targets are not combined", "vda", func(f *fixture) {
			f.hostVectors[hostReadTime][0].Metric["pod"] = "another-exporter"
		}, unavailableHostReport, "different node-exporter targets", 3),
		Entry("node-exporter rates missing", "vda", func(f *fixture) {
			f.hostVectors = nil
		}, unavailableHostReport, "no recent node-exporter device rates", 14),
		Entry("stopped VM", "vda", func(f *fixture) {
			f.vmi = nil
		}, "Host device performance: unavailable (VMI is not running on a node).", "", 0),
		Entry("migration in progress", "vda", func(f *fixture) {
			f.vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{}
		}, unavailableHostReport, "migration is in progress", 0),
	)

	DescribeTable("reject incomplete host device mappings", func(args []string, expected string) {
		f := newFixture()
		_, _, err := f.run(args...)
		Expect(err).To(MatchError(ContainSubstring(expected)))
		Expect(f.hostQueries).To(BeEmpty())
	},
		Entry("missing VM argument", []string{"inspect", "--host-device=data=vda"}, "requires a VM name"),
		Entry("unknown disk alias", []string{"inspect", "demo", "--details", "--host-device=other=vda"}, "is not configured on the VM"),
		Entry("mapping needs a disk or a full report", []string{"inspect", "demo", "--host-device=data=vda"}, "requires --disk or --details"),
		Entry("mapping must match the selected disk", []string{"inspect", "demo", "--disk=data", "--host-device=other=vda"}, "must map the selected disk"),
		Entry("empty device", []string{"inspect", "demo", "--details", "--host-device=data="}, "requires a device for disk"),
	)
})
