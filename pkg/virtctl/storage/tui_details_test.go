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
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"
)

var _ = Describe("Tabbed disk details", func() {
	DescribeTable("preserve the complete report on the appropriate tab", func(tab int, expected []string) {
		f := newFixture()
		f.vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{
			Type: v1.VirtualMachineInstanceAgentConnected, Status: corev1.ConditionTrue,
		}}
		now := time.Now()
		lastSeen := metav1.NewTime(now.Add(-time.Minute))
		event := &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{Name: "warning", Namespace: testNamespace},
			Type:       corev1.EventTypeWarning, Reason: "ProvisioningFailed", Message: "PVC provisioning was retried",
			LastTimestamp:  lastSeen,
			InvolvedObject: corev1.ObjectReference{Kind: persistentVolumeClaimKind, UID: f.pvc.UID, Name: f.pvc.Name},
		}
		core := fake.NewSimpleClientset(f.node, event)
		client := kubecli.NewMockKubevirtClient(gomock.NewController(GinkgoT()))
		guest := kubecli.NewMockVirtualMachineInstanceInterface(gomock.NewController(GinkgoT()))
		client.EXPECT().CoreV1().Return(core.CoreV1())
		client.EXPECT().VirtualMachineInstance(testNamespace).Return(guest)
		guest.EXPECT().FilesystemList(gomock.Any(), "demo").Return(f.filesystemInfo, nil)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			writeFilesystems(w, r, f.filesystems)
		}))
		defer server.Close()
		snapshot := &diskSnapshot{
			device: "dm-1", source: testPrometheusSource(server.URL),
			storage: vmStorageReport{
				configuration: CurrentVMI, vmi: f.vmi,
				disks: []diskInfo{{
					name: "data", source: PVC, pvc: "claim-a", pvcUID: f.pvc.UID, pvcStatus: "Bound", pvcCapacity: "1Gi",
					pv: "pv-a", pvStatus: "Bound", storageClass: "demo-class", driver: "example.csi.test",
					attachment: "attached", hostPath: "/dev/mapper/demo", csiVolumeHandle: "opaque-volume-id",
				}},
				csi: csiLevel{events: core.CoreV1().Events(testNamespace)},
			},
			metrics: diskMetrics{
				at: now, window: 30 * time.Second,
				domain: domainPerformance{
					rates: domainRates{"data": {
						IOPSRead: 2, IOPSWrite: 1, ReadTrafficBytes: bytesPerMiB, WriteTrafficBytes: bytesPerMiB / 2,
						ReadTimesSeconds: .01, WriteTimesSeconds: .02, FlushRequests: 1, FlushTimesSeconds: .011,
					}},
					distributions: map[latencyDiskOperation][]latencyInterval{
						{"data", readOperation}:  {{label: "<= 10", completions: 7, upperBound: .01}},
						{"data", writeOperation}: {{label: "(10, 50]", completions: 4, upperBound: .05}},
						{"data", flushOperation}: {{label: "(100, 500]", completions: 2, upperBound: .5}},
					},
				},
				host: map[string]diskRates{"dm-1": {
					hostReads: 4, hostWrites: 2, hostReadBytes: 2 * bytesPerMiB, hostWrittenBytes: bytesPerMiB,
					hostReadTime: .012, hostWriteTime: .014, hostFlushes: 2, hostFlushTime: .016,
					hostDiscards: .5, hostDiscardTime: .005, hostDiscardSectors: 1024,
					hostInFlightIO: 3, hostWeightedIOTime: .5, hostBusyTime: .25,
				}},
			},
		}
		cmd := &cobra.Command{}
		cmd.SetContext(GinkgoT().Context())
		tabs, err := (&storageCommand{disk: "data", client: client}).diskDetailTabs(cmd, snapshot)
		Expect(err).NotTo(HaveOccurred())
		Expect(tabs).To(HaveLen(4))
		lines := normalizedReportLines(strings.Join(tabs[tab], "\n"))
		for _, line := range expected {
			Expect(lines).To(ContainElement(line))
		}
		if tab == 2 {
			Expect(lines).To(ContainElement("LAST SEEN " + lastSeen.UTC().Format(time.RFC3339)))
		}
	},
		Entry("I/O compares the full VM and Host operation rows", 0, []string{
			"OP OPS/s MiB/s KiB/op MEAN LATENCY ms │ OPS/s MiB/s KiB/op MEAN LATENCY ms",
			"read 2.00 1.00 512.00 5.00 │ 4.00 2.00 512.00 3.00",
			"write 1.00 0.50 512.00 20.00 │ 2.00 1.00 512.00 7.00",
			"total 3.00 10.00 │ 6.00 4.33",
			"LAYER OPERATION OPS/s MEAN LATENCY ms DISCARDED MiB",
			"VM flush 1.00 11.00 N/A", "Host flush 2.00 8.00 N/A", "Host discard 0.50 10.00 15.00",
			"VM estimated average queue depth (I/O)", "READ WRITE TOTAL", "0.01 0.02 0.03",
			"Host activity · IN-FLIGHT I/O uses the latest sample",
			"IN-FLIGHT I/O AVG QUEUE DEPTH BUSY TIME %", "3 0.50 25.00",
		}),
		Entry("Latency keeps each operation and highlights the highest populated bucket", 1, []string{
			"DISK OPERATION LATENCY ms EST. COMPLETIONS",
			"data read <= 10 7.00", "data write (10, 50] 4.00", "data flush (100, 500] 2.00 ← slowest",
		}),
		Entry("Volume keeps storage identity, state, node details and warnings", 2, []string{
			"Disk configuration current VMI", "Node OS Test Linux", "Kernel 6.12.0",
			"Source PVC", "PVC claim-a", "PVC STATUS Bound", "PVC CAPACITY 1Gi", "PV pv-a", "PV STATUS Bound",
			"STORAGE CLASS demo-class", "CSI DRIVER example.csi.test", "CSI ATTACHMENT attached",
			"HOST PATH /dev/mapper/demo", "CSI VOLUME HANDLE opaque-volume-id",
			"Volume warning for PVC claim-a", "REASON ProvisioningFailed", "MESSAGE \"PVC provisioning was retried\"",
		}),
		Entry("Guest keeps agent state and the complete filesystem row", 3, []string{
			"Guest agent: connected", "DEVICE MOUNT POINT FSTYPE CAPACITY GiB USED GiB USED % VM DISK",
			"vdb /data ext4 2.00 0.50 25.00 data",
		}),
	)

	DescribeTable("preserve the distinction between idle and unavailable metrics", func(rates diskRates, running bool, expected string) {
		f := newFixture()
		if !running {
			f.vmi.Status.Phase = v1.Pending
		}
		report := diskSnapshot{
			storage: vmStorageReport{vmi: f.vmi, disks: []diskInfo{{name: "data"}}},
			metrics: diskMetrics{domain: domainPerformance{rates: domainRates{"data": rates}}},
		}
		var out bytes.Buffer
		Expect(printDetailIO(&out, &report)).To(Succeed())
		Expect(normalizedReportLines(out.String())).To(ContainElement(expected))
	},
		Entry("idle reads report zero activity without a mean latency", newFixture().rates["data"], true, "read 0.00 0.00 - -"),
		Entry("missing rates are unavailable", diskRates{}, true, "read unavailable unavailable unavailable unavailable"),
		Entry("the VMI is not running", diskRates{}, false, "I/O performance unavailable (VMI is not running on a node)."),
	)
})
