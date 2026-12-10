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
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/common/model"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "kubevirt.io/api/core/v1"
)

func rateSample(drive string, value float64) *model.Sample {
	return &model.Sample{Metric: model.Metric{namespaceLabel: testNamespace, nameLabel: "demo", nodeLabel: "worker-a", driveLabel: model.LabelValue(drive)}, Value: model.SampleValue(value), Timestamp: model.Now()}
}

func latencyBucketSample(drive, operation, upperBound string, value float64) *model.Sample {
	sample := rateSample(drive, value)
	sample.Metric["operation"] = model.LabelValue(operation)
	sample.Metric["le"] = model.LabelValue(upperBound)
	return sample
}

func writeRates(w http.ResponseWriter, r *http.Request, rates domainRates) {
	Expect(r.ParseForm()).To(Succeed())
	query := r.Form.Get("query")
	vector := model.Vector{}
	for _, metric := range []string{IOPSRead, IOPSWrite, ReadTrafficBytes, WriteTrafficBytes, ReadTimesSeconds, WriteTimesSeconds, FlushRequests, FlushTimesSeconds} {
		if !strings.Contains(query, kubevirtVmiStoragePrefix+metric+"{") {
			continue
		}
		for drive, values := range rates {
			if value, exists := values[metric]; exists {
				vector = append(vector, rateSample(drive, value))
			}
		}
	}
	writeVector(w, vector)
}

var _ = Describe("Domain performance from Prometheus", func() {
	BeforeEach(mockStorageClient)

	DescribeTable("format per-disk rates and completed-operation latency", func(rates diskRates, read, write, total, flush string) {
		readWrite, flushRow := diskPerformance("data", rates)
		Expect(readWrite).To(Equal([][]string{
			append([]string{"data", "read"}, strings.Fields(read)...),
			append([]string{"", "write"}, strings.Fields(write)...),
			append([]string{"", "total"}, strings.Split(total, "\t")...),
		}))
		Expect(flushRow).To(Equal(append([]string{"data"}, strings.Fields(flush)...)))
	},
		Entry("missing rates", diskRates{}, "unavailable unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "unavailable unavailable"),
		Entry("active reads and writes", diskRates{IOPSRead: 4, IOPSWrite: 2, ReadTrafficBytes: 2 * bytesPerMiB, WriteTrafficBytes: bytesPerMiB, ReadTimesSeconds: .008, WriteTimesSeconds: .01}, "4.00 2.00 512.00 2.00", "2.00 1.00 512.00 5.00", "6.00\t\t\t3.00", "unavailable unavailable"),
		Entry("average request size uses the rates of each direction", diskRates{IOPSRead: 2, IOPSWrite: 4, ReadTrafficBytes: 5 * bytesPerKiB, WriteTrafficBytes: 48 * bytesPerKiB}, "2.00 0.00 2.50 unavailable", "4.00 0.05 12.00 unavailable", "6.00\t\t\tunavailable", "unavailable unavailable"),
		Entry("idle is zero activity and undefined latency", diskRates{IOPSRead: 0, ReadTrafficBytes: 0, ReadTimesSeconds: 0}, "0.00 0.00 - -", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "unavailable unavailable"),
		Entry("missing operation rate", diskRates{ReadTimesSeconds: .01}, "unavailable unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "unavailable unavailable"),
		Entry("missing operation rate preserves throughput", diskRates{ReadTrafficBytes: bytesPerMiB}, "unavailable 1.00 unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "unavailable unavailable"),
		Entry("missing time rate preserves IOPS", diskRates{IOPSRead: 2}, "2.00 unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "unavailable unavailable"),
		Entry("missing byte rate does not hide latency", diskRates{IOPSRead: 2, ReadTimesSeconds: .004}, "2.00 unavailable unavailable 2.00", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "unavailable unavailable"),
		Entry("active flushes", diskRates{FlushRequests: 4, FlushTimesSeconds: .02}, "unavailable unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "4.00 5.00"),
		Entry("idle flushes", diskRates{FlushRequests: 0, FlushTimesSeconds: 0}, "unavailable unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "0.00 -"),
		Entry("missing flush request rate", diskRates{FlushTimesSeconds: .01}, "unavailable unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "unavailable unavailable"),
		Entry("missing flush time preserves flush rate", diskRates{FlushRequests: 2}, "unavailable unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "2.00 unavailable"),
		Entry("nil observation", nil, "unavailable unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable\t\t\tunavailable", "unavailable unavailable"),
		Entry("idle read and write counters show zero total IOPS and undefined latency", diskRates{IOPSRead: 0, IOPSWrite: 0, ReadTimesSeconds: 0, WriteTimesSeconds: 0}, "0.00 unavailable unavailable -", "0.00 unavailable unavailable -", "0.00\t\t\t-", "unavailable unavailable"),
		Entry("an idle direction and active flushes do not change the read and write totals", diskRates{IOPSRead: 0, IOPSWrite: 4, ReadTimesSeconds: 0, WriteTimesSeconds: .012, FlushRequests: 2, FlushTimesSeconds: .01}, "0.00 unavailable unavailable -", "4.00 unavailable unavailable 3.00", "4.00\t\t\t3.00", "2.00 5.00"),
		Entry("missing write time preserves total IOPS but not total latency", diskRates{IOPSRead: 4, IOPSWrite: 2, ReadTimesSeconds: .008}, "4.00 unavailable unavailable 2.00", "2.00 unavailable unavailable unavailable", "6.00\t\t\tunavailable", "unavailable unavailable"),
	)

	DescribeTable("validate rate series and resource identity", func(change func(model.Vector) model.Vector, expected string, present bool) {
		vector := change(model.Vector{rateSample("data", 10)})
		rates := domainRates{}
		err := (domainLevel{}).addRates(rates, vector, IOPSRead, newFixture().vmi)
		if expected != "" {
			Expect(err).To(MatchError(ContainSubstring(expected)))
		} else {
			Expect(err).NotTo(HaveOccurred())
			if present {
				Expect(rates).To(Equal(domainRates{"data": diskRates{IOPSRead: 10}}))
			} else {
				Expect(rates).To(BeEmpty())
			}
		}
	},
		Entry("matching disk alias", func(v model.Vector) model.Vector { return v }, "", true),
		Entry("another namespace", func(v model.Vector) model.Vector { v[0].Metric[namespaceLabel] = "other"; return v }, "", false),
		Entry("another VMI", func(v model.Vector) model.Vector { v[0].Metric[nameLabel] = "other"; return v }, "", false),
		Entry("another node", func(v model.Vector) model.Vector { v[0].Metric[nodeLabel] = "worker-b"; return v }, "", false),
		Entry("missing disk", func(v model.Vector) model.Vector { delete(v[0].Metric, driveLabel); return v }, "", false),
		Entry("other VMI alongside selected VMI", func(v model.Vector) model.Vector {
			other := rateSample("data", 20)
			other.Metric[nameLabel] = "other"
			return append(v, other)
		}, "", true),
		Entry("ambiguous series", func(v model.Vector) model.Vector { return append(v, rateSample("data", 20)) }, "ambiguous monitoring rate", false),
		Entry("negative rate", func(v model.Vector) model.Vector { v[0].Value = -1; return v }, "invalid monitoring rate", false),
		Entry("NaN rate", func(v model.Vector) model.Vector { v[0].Value = model.SampleValue(math.NaN()); return v }, "invalid monitoring rate", false),
		Entry("infinite rate", func(v model.Vector) model.Vector { v[0].Value = model.SampleValue(math.Inf(1)); return v }, "invalid monitoring rate", false),
		Entry("histogram instead of scalar rate", func(v model.Vector) model.Vector { v[0].Histogram = &model.SampleHistogram{}; return v }, "invalid monitoring rate", false),
		Entry("empty vector", func(model.Vector) model.Vector { return model.Vector{} }, "", false),
	)

	DescribeTable("preserve resource inspection when monitoring is unavailable", func(change func(*fixture), warning string) {
		f := newFixture()
		change(f)
		out, stderr, err := f.run("inspect", "demo", "--details")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("example.csi.test"))
		Expect(out).To(ContainSubstring("Domain performance (Prometheus): unavailable"))
		Expect(out).To(ContainSubstring(Unavailable))
		Expect(stderr).To(ContainSubstring(warning))
	},
		Entry("forbidden endpoint", func(f *fixture) { f.monitorStatus = http.StatusForbidden }, "cannot query"),
		Entry("unavailable endpoint", func(f *fixture) { f.monitorStatus = http.StatusBadGateway }, "cannot query"),
		Entry("missing rates", func(f *fixture) { f.rates = nil }, "no recent storage rates"),
		Entry("malformed response", func(f *fixture) { f.monitorBody = "bad{" }, "cannot query"),
		Entry("wrong result type", func(f *fixture) {
			f.monitorBody = `{"status":"success","data":{"resultType":"scalar","result":[1,"2"]}}`
		}, "expected an instant vector"),
		Entry("partial query result", func(f *fixture) {
			f.monitorBody = `{"status":"success","warnings":["partial response"],"data":{"resultType":"vector","result":[]}}`
		}, "incomplete monitoring result"),
		Entry("migration in progress", func(f *fixture) { f.vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{} }, "migration is in progress"),
		Entry("not enough current VMI history", func(f *fixture) { f.vmi.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Minute)) }, "insufficient metric history"),
	)

	DescribeTable("bound the query window to the current VMI running segment", func(change func(*v1.VirtualMachineInstance, time.Time), expected time.Duration) {
		at := time.Unix(1700000000, 0)
		vmi := newFixture().vmi
		vmi.CreationTimestamp = metav1.NewTime(at.Add(-time.Hour))
		change(vmi, at)
		Expect(vmiMetricsWindow(vmi, at)).To(Equal(expected))
	},
		Entry("existing VMI", func(*v1.VirtualMachineInstance, time.Time) {}, monitoringWindow),
		Entry("recently recreated VMI", func(v *v1.VirtualMachineInstance, t time.Time) {
			v.CreationTimestamp = metav1.NewTime(t.Add(-30 * time.Second))
		}, 30*time.Second),
		Entry("recent running transition", func(v *v1.VirtualMachineInstance, t time.Time) {
			v.Status.PhaseTransitionTimestamps = []v1.VirtualMachineInstancePhaseTransitionTimestamp{{Phase: v1.Running, PhaseTransitionTimestamp: metav1.NewTime(t.Add(-20 * time.Second))}}
		}, 20*time.Second),
		Entry("recent completed migration", func(v *v1.VirtualMachineInstance, t time.Time) {
			end := metav1.NewTime(t.Add(-10 * time.Second))
			v.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{Completed: true, EndTimestamp: &end}
		}, 10*time.Second),
		Entry("old completed migration", func(v *v1.VirtualMachineInstance, t time.Time) {
			end := metav1.NewTime(t.Add(-time.Hour))
			v.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{Completed: true, EndTimestamp: &end}
		}, monitoringWindow),
	)

	DescribeTable("queries all eight counters at one evaluation time, with rates, identity and freshness filters", func(disk, matcher string) {
		at := time.Now().Truncate(time.Second)
		times := []string{}
		queries := []string{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			Expect(r.ParseForm()).To(Succeed())
			queries = append(queries, r.Form.Get("query"))
			times = append(times, r.Form.Get("time"))
			data := domainRates{"data": diskRates{IOPSRead: 4, ReadTimesSeconds: .008, FlushRequests: 2, FlushTimesSeconds: .01}}
			if disk != "" {
				data["other"] = diskRates{IOPSRead: -1}
			}
			writeRates(w, r, data)
		}))
		defer server.Close()
		level := domainLevel{source: testPrometheusSource(server.URL), disk: disk}
		rates, err := level.query(context.Background(), newFixture().vmi, at, monitoringWindow)
		Expect(err).NotTo(HaveOccurred())
		Expect(rates["data"]).To(Equal(diskRates{IOPSRead: 4, ReadTimesSeconds: .008, FlushRequests: 2, FlushTimesSeconds: .01}))
		Expect(queries).To(HaveLen(8))
		Expect(times).To(HaveLen(8))
		for i, q := range queries {
			Expect(q).To(HavePrefix("rate(kubevirt_vmi_storage_"))
			Expect(q).To(ContainSubstring(`namespace="storage-test",name="demo",node="worker-a",` + matcher))
			Expect(q).To(ContainSubstring("[300s]) and present_over_time("))
			Expect(q).To(HaveSuffix("[120s])"))
			Expect(times[i]).To(Equal(times[0]))
		}
	},
		Entry("whole VM", "", `drive!=""`),
		Entry("selected disk", "data", `drive="data"`),
	)

	DescribeTable("use disk aliases for performance and estimated queue depth", func(drive string, rates diskRates, read, write, total, flush, expectedQueue string) {
		f := newFixture()
		f.rates = domainRates{drive: rates}
		out, stderr, err := f.run("inspect", "demo", "--details")
		Expect(err).NotTo(HaveOccurred())
		Expect(stderr).To(BeEmpty())
		Expect(strings.Count(out, "Rates and means use the lookback. IN-FLIGHT I/O is the latest sample.")).To(Equal(1))
		_, domain, found := strings.Cut(out, "\nDomain performance (Prometheus):\n")
		Expect(found).To(BeTrue())
		performance, queue, found := strings.Cut(domain, "\nEstimated average queue depth (I/O):\n")
		Expect(found).To(BeTrue())
		lines := normalizedReportLines(strings.TrimSpace(performance))
		Expect(lines[0]).To(HavePrefix("Lookback 5m0s, evaluated at "))
		Expect(lines[1:]).To(Equal([]string{
			"",
			"DISK OPERATION IOPS MiB/s KiB/op MEAN LATENCY ms",
			"data read " + read,
			"write " + write,
			"total " + total,
			"",
			"Flush",
			"DISK OPS/s MEAN LATENCY ms",
			"data " + flush,
		}))
		for _, line := range strings.Split(performance, "\n") {
			Expect(len(line)).To(BeNumerically("<=", 80), "line wraps in an 80-column terminal: %s", line)
		}
		queue, _, _ = strings.Cut(queue, "\nLatency distribution")
		Expect(normalizedReportLines(strings.TrimSpace(queue))).To(Equal([]string{"DISK READ WRITE TOTAL", "data " + expectedQueue}))
	},
		Entry("VMI disk alias with only read rates", "data",
			diskRates{IOPSRead: 10, ReadTimesSeconds: .02, FlushRequests: 2, FlushTimesSeconds: .01},
			"10.00 unavailable unavailable 2.00", "unavailable unavailable unavailable unavailable", "unavailable unavailable", "2.00 5.00",
			"0.02 unavailable unavailable"),
		Entry("VMI disk alias with read and write rates", "data",
			diskRates{IOPSRead: 10, ReadTimesSeconds: .02, IOPSWrite: 2, WriteTimesSeconds: .01, FlushRequests: 2, FlushTimesSeconds: .01},
			"10.00 unavailable unavailable 2.00", "2.00 unavailable unavailable 5.00", "12.00 2.50", "2.00 5.00",
			"0.02 0.01 0.03"),
		Entry("idle disk has a zero estimated queue depth", "data",
			diskRates{IOPSRead: 0, ReadTimesSeconds: 0, IOPSWrite: 0, WriteTimesSeconds: 0},
			"0.00 unavailable unavailable -", "0.00 unavailable unavailable -", "0.00 -", "unavailable unavailable",
			"0.00 0.00 0.00"),
		Entry("unmapped target name", "vdb",
			diskRates{IOPSRead: 10, ReadTimesSeconds: .02, FlushRequests: 2, FlushTimesSeconds: .01},
			"unavailable unavailable unavailable unavailable", "unavailable unavailable unavailable unavailable", "unavailable unavailable", "unavailable unavailable",
			"unavailable unavailable unavailable"),
	)

	DescribeTable("report the Domain latency distribution from classic Prometheus buckets", func(buckets model.Vector, status int, expected []string) {
		f := newFixture()
		f.latencyBuckets, f.latencyStatus = buckets, status
		out, stderr, err := f.run("inspect", "demo", "--details")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Domain performance (Prometheus):\nLookback 5m0s, evaluated at"))
		Expect(normalizedReportLines(out)).To(ContainElement("data 0.00 0.00 0.00"))
		if status == 0 {
			Expect(stderr).To(BeEmpty())
		} else {
			Expect(stderr).To(ContainSubstring("Warning: Domain latency distribution unavailable"))
		}

		selector := "kubevirt_vmi_storage_io_latency_seconds_bucket{namespace=\"storage-test\",name=\"demo\",node=\"worker-a\",drive!=\"\",operation=~\"read|write|flush\"}"
		Expect(f.latencyQuery).To(Equal("increase(" + selector + "[300s]) and present_over_time(" + selector + "[120s])"))
		_, distribution, found := strings.Cut(out, "\nLatency distribution")
		Expect(found).To(BeTrue())
		distribution, _, _ = strings.Cut(distribution, "\nGuest filesystems")
		Expect(normalizedReportLines(strings.TrimSpace("Latency distribution" + distribution))).To(Equal(expected))
	},
		Entry("sorts bounds and separates read, write, and flush", model.Vector{
			latencyBucketSample("data", "read", "+Inf", 6),
			latencyBucketSample("data", "read", "0.05", 5),
			latencyBucketSample("data", "read", "0.01", 3.25),
			latencyBucketSample("data", "read", "0.1", 5),
			latencyBucketSample("data", "write", "0.01", 0),
			latencyBucketSample("data", "write", "0.05", 2),
			latencyBucketSample("data", "write", "+Inf", 2),
			latencyBucketSample("data", "flush", "0.01", 1),
			latencyBucketSample("data", "flush", "+Inf", 1),
		}, 0, []string{
			"Latency distribution (estimated completions):", "DISK OPERATION LATENCY ms COMPLETIONS",
			"data read <= 10 3.25", "data read (10, 50] 1.75", "data read > 100 1.00",
			"data write (10, 50] 2.00", "data flush <= 10 1.00",
		}),
		Entry("shows zero activity and keeps missing operations unavailable", model.Vector{
			latencyBucketSample("data", "read", "0.01", 0),
			latencyBucketSample("data", "read", "+Inf", 0),
		}, 0, []string{
			"Latency distribution (estimated completions):", "DISK OPERATION LATENCY ms COMPLETIONS",
			"data read - 0.00", "data write - unavailable", "data flush - unavailable",
		}),
		Entry("keeps a valid histogram when another operation lacks the overflow bucket", model.Vector{
			latencyBucketSample("data", "read", "0.01", 2),
			latencyBucketSample("data", "read", "0.05", 3),
			latencyBucketSample("data", "flush", "0.01", 1),
			latencyBucketSample("data", "flush", "+Inf", 2),
		}, 0, []string{
			"Latency distribution (estimated completions):", "DISK OPERATION LATENCY ms COMPLETIONS",
			"data read - unavailable", "data write - unavailable",
			"data flush <= 10 1.00", "data flush > 10 1.00",
		}),
		Entry("rejects decreasing cumulative counts", model.Vector{
			latencyBucketSample("data", "read", "0.01", 3),
			latencyBucketSample("data", "read", "+Inf", 1),
		}, 0, []string{"Latency distribution: unavailable"}),
		Entry("rejects duplicate bucket bounds", model.Vector{
			latencyBucketSample("data", "read", "0.01", 1),
			latencyBucketSample("data", "read", "1e-2", 2),
			latencyBucketSample("data", "read", "+Inf", 2),
		}, 0, []string{"Latency distribution: unavailable"}),
		Entry("ignores an unmapped disk", model.Vector{
			latencyBucketSample("vdb", "read", "0.01", 1),
			latencyBucketSample("vdb", "read", "+Inf", 1),
		}, 0, []string{"Latency distribution: unavailable"}),
		Entry("shows unavailable when the series is absent", model.Vector{}, 0, []string{"Latency distribution: unavailable"}),
		Entry("keeps the existing report when the histogram query fails", model.Vector{}, http.StatusBadGateway, []string{"Latency distribution: unavailable"}),
	)

	It("propagates cancellation without hiding the resource report", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { Fail("a cancelled request must not reach monitoring") }))
		defer server.Close()
		level := domainLevel{source: testPrometheusSource(server.URL)}
		cmd := &cobra.Command{}
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetContext(ctx)
		Expect(level.print(cmd, newFixture().vmi, []diskInfo{{name: "data"}})).To(MatchError(context.Canceled))
	})

	It("exposes the monitoring URL and CA flags", func() {
		command := NewCommand()
		inspect, _, err := command.Find([]string{"inspect"})
		Expect(err).NotTo(HaveOccurred())
		Expect(inspect.Flags().Lookup(prometheusURLFlag)).NotTo(BeNil())
		Expect(inspect.Flags().Lookup(prometheusCAFlag)).NotTo(BeNil())
		Expect(inspect.Flags().Lookup("interval")).To(BeNil())
	})
})
