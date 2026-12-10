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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	v1 "kubevirt.io/api/core/v1"
)

var _ = Describe("Storage inspection summary", func() {
	BeforeEach(mockStorageClient)

	DescribeTable("show the signals for first-pass diagnosis", func(change func(*fixture), mapped bool, expected []string) {
		f := newFixture()
		change(f)
		args := []string{"inspect", "demo", "--disk=data"}
		if mapped {
			args = append(args, "--host-device=data=vda")
		}
		out, _, err := f.run(args...)
		Expect(err).NotTo(HaveOccurred())
		lines := normalizedReportLines(out)
		slowestBuckets := 0
		for _, line := range expected {
			Expect(lines).To(ContainElement(line))
			if strings.HasPrefix(line, "Slowest VM ") {
				slowestBuckets++
			}
		}
		Expect(strings.Count(out, "Slowest VM ")).To(Equal(slowestBuckets))
		for _, detail := range []string{"Node OS:", "Host storage:", "CSI VOLUME HANDLE", "KiB/op", "CAPACITY GiB", "IN-FLIGHT I/O"} {
			Expect(out).NotTo(ContainSubstring(detail))
		}
		if mapped {
			Expect(f.hostQueries).NotTo(BeEmpty())
		} else {
			Expect(f.hostQueries).To(BeEmpty())
			Expect(out).NotTo(ContainSubstring("HOST " + meanLatencyColumn))
			Expect(out).NotTo(ContainSubstring("Host device"))
		}
	},
		Entry("compares read and flush latency and reports the slowest populated bucket", func(f *fixture) {
			f.rates["data"] = diskRates{IOPSRead: 4, ReadTrafficBytes: 2 * bytesPerMiB, ReadTimesSeconds: .02, FlushRequests: 1, FlushTimesSeconds: .05}
			f.hostVectors = map[string]model.Vector{
				hostReads: {hostTestSample(8)}, hostReadTime: {hostTestSample(.016)},
				hostFlushes: {hostTestSample(.5)}, hostFlushTime: {hostTestSample(.01)},
				hostWeightedIOTime: {hostTestSample(.25)},
			}
			f.latencyBuckets = model.Vector{
				latencyBucketSample("data", readOperation, "0.01", 100),
				latencyBucketSample("data", readOperation, "+Inf", 100),
				latencyBucketSample("data", flushOperation, "0.01", 8),
				latencyBucketSample("data", flushOperation, "0.1", 8),
				latencyBucketSample("data", flushOperation, "0.5", 10),
				latencyBucketSample("data", flushOperation, "+Inf", 10),
			}
			f.vmi.Status.Conditions = []v1.VirtualMachineInstanceCondition{{Type: v1.VirtualMachineInstanceAgentConnected, Status: corev1.ConditionTrue}}
		}, true, []string{
			"DISK SOURCE PVC PVC STATUS PV STATUS CSI ATTACHMENT",
			"data PVC claim-a Bound Bound unavailable",
			"OPERATION VM OPS/s VM MiB/s VM MEAN LATENCY ms HOST MEAN LATENCY ms",
			"read 4.00 2.00 5.00 2.00",
			"flush 1.00 - 50.00 20.00",
			"Host device vda (whole device), average queue depth: 0.25",
			"Slowest VM flush bucket: (100, 500] ms (2.00/10.00 estimated completions)",
			"Guest agent: connected",
			"MOUNT POINT USED % VM DISK",
			"/data 25.00 data",
		}),
		Entry("omits unrequested host metrics and reports an unavailable histogram", func(f *fixture) {
			f.rates["data"] = diskRates{IOPSWrite: 2, WriteTrafficBytes: bytesPerMiB, WriteTimesSeconds: .008}
		}, false, []string{
			"write 2.00 1.00 4.00",
			"VM latency distribution: unavailable",
		}),
		Entry("reports unavailable metrics for the requested host device", func(f *fixture) {
			f.rates["data"] = diskRates{IOPSRead: 4, ReadTrafficBytes: bytesPerMiB, ReadTimesSeconds: .02}
		}, true, []string{"read 4.00 1.00 5.00 unavailable", "Host device vda: metrics unavailable."}),
		Entry("shows activity on a shared device even when the VM disk is idle", func(f *fixture) {
			f.hostVectors = map[string]model.Vector{hostReads: {hostTestSample(4)}, hostReadTime: {hostTestSample(.008)}}
		}, true, []string{"read 0.00 0.00 - 2.00"}),
		Entry("reports an idle disk with available counters", func(_ *fixture) {}, false,
			[]string{"Disk data I/O: no completed operations in available metrics"}),
		Entry("reports absent counters as unavailable", func(f *fixture) { f.rates = nil }, false,
			[]string{"Disk data I/O: unavailable"}),
		Entry("keeps disk state visible without a monitoring endpoint", func(f *fixture) { f.noMonitoring = true }, false, []string{
			"data PVC claim-a Bound Bound unavailable",
			"I/O performance: unavailable (set --prometheus-url).",
			"Guest filesystems: unavailable (set --prometheus-url).",
		}),
	)

	DescribeTable("scope the overview, disk and detailed reports", func(args []string, monitoring bool, expected, hidden []string) {
		f := newFixture()
		f.vmi.Spec.Domain.Devices.Disks = append(f.vmi.Spec.Domain.Devices.Disks, v1.Disk{Name: "rootdisk", Serial: "serial-root"})
		f.vmi.Spec.Volumes = append(f.vmi.Spec.Volumes, v1.Volume{Name: "rootdisk", VolumeSource: v1.VolumeSource{
			ContainerDisk: &v1.ContainerDiskSource{Image: "example/disk"},
		}})
		f.rates["data"] = diskRates{IOPSRead: 4}
		f.rates["rootdisk"] = diskRates{IOPSRead: 8}
		f.filesystems[FilesystemCapacity] = append(f.filesystems[FilesystemCapacity], filesystemSample("vda", "/", 2*bytesPerGiB))
		f.filesystems[FilesystemUsed] = append(f.filesystems[FilesystemUsed], filesystemSample("vda", "/", bytesPerGiB))
		f.filesystemInfo.Items = append(f.filesystemInfo.Items, v1.VirtualMachineInstanceFileSystem{
			DiskName: "vda", MountPoint: "/", Disk: []v1.VirtualMachineInstanceFileSystemDisk{{Serial: "serial-root"}},
		})
		f.latencyBuckets = model.Vector{
			latencyBucketSample("data", readOperation, "0.01", 100),
			latencyBucketSample("data", readOperation, "+Inf", 100),
			latencyBucketSample("rootdisk", readOperation, "0.01", 5),
			latencyBucketSample("rootdisk", readOperation, "+Inf", 100),
		}
		f.vmi.Status.ActivePods = map[types.UID]string{"pod-uid": "virt-launcher-demo"}
		f.coreExtras = append(f.coreExtras,
			&corev1.Event{
				ObjectMeta: metav1.ObjectMeta{Name: "claim-warning", Namespace: testNamespace},
				Type:       corev1.EventTypeWarning, Reason: "ProvisioningFailed", Message: "PVC problem",
				InvolvedObject: corev1.ObjectReference{Kind: persistentVolumeClaimKind, Name: f.pvc.Name, UID: f.pvc.UID},
			},
			&corev1.Event{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-warning", Namespace: testNamespace},
				Type:       corev1.EventTypeWarning, Reason: failedMountReason, Message: "launcher problem",
				InvolvedObject: corev1.ObjectReference{Kind: podKind, Name: "virt-launcher-demo", UID: "pod-uid"},
			},
		)

		out, _, err := f.run(append([]string{"inspect", "demo"}, args...)...)
		Expect(err).NotTo(HaveOccurred())
		normalized := strings.Join(normalizedReportLines(out), "\n")
		Expect(f.monitorQueries > 0).To(Equal(monitoring))
		for _, line := range expected {
			Expect(normalized).To(ContainSubstring(line))
		}
		for _, line := range hidden {
			Expect(normalized).NotTo(ContainSubstring(line))
		}
		if len(args) > 0 && args[0] == "--disk=data" {
			Expect(f.latencyQuery).To(ContainSubstring(`drive="data"`))
		}
	},
		Entry("VM overview shows both disks and the volume warnings", nil, false,
			[]string{"data PVC claim-a Bound Bound unavailable", "rootdisk containerDisk", "ProvisioningFailed", failedMountReason, "LAST SEEN"},
			[]string{"I/O performance", "Domain performance", "Guest filesystems"}),
		Entry("selected disk has only its rates, filesystem and claim warning", []string{"--disk=data"}, true,
			[]string{"read 4.00 unavailable unavailable", "/data 25.00 data", "ProvisioningFailed", "Slowest VM read bucket: <= 10"},
			[]string{"rootdisk", "/ 50.00", failedMountReason, "HOST MEAN LATENCY"}),
		Entry("details expand only the selected disk", []string{"--disk=data", "--details"}, true,
			[]string{"CSI VOLUME HANDLE", "opaque-volume-id", "Domain performance", "vdb /data ext4 2.00 0.50 25.00 data", "ProvisioningFailed"},
			[]string{"rootdisk", "vda / ext4", failedMountReason}),
		Entry("details on the VM still show the complete report", []string{"--details"}, true,
			[]string{"rootdisk containerDisk", "Domain performance", "vda / ext4 2.00 1.00 50.00 rootdisk", "ProvisioningFailed", failedMountReason},
			nil),
	)

	DescribeTable("validate disk selection", func(args []string, expected string) {
		_, _, err := newFixture().run(args...)
		Expect(err).To(MatchError(ContainSubstring(expected)))
	},
		Entry("disk without a VM", []string{"inspect", "--disk=data"}, "--disk requires a VM name"),
		Entry("empty disk name", []string{"inspect", "demo", "--disk="}, "--disk requires a disk name"),
		Entry("disk outside the VM", []string{"inspect", "demo", "--disk=other"}, `disk "other" is not configured on VM storage-test/demo`),
	)

	DescribeTable("keep volume warnings ahead of unavailable runtime metrics", func(usePVCWarning bool, heading, reason string) {
		f := newFixture()
		f.vmi.Status.Phase = v1.Scheduled
		f.vmi.Status.ActivePods = map[types.UID]string{"pod-uid": "virt-launcher-demo"}
		object := corev1.ObjectReference{Kind: podKind, Name: "virt-launcher-demo", UID: "pod-uid"}
		if usePVCWarning {
			f.pvc.Status.Phase = corev1.ClaimPending
			object = corev1.ObjectReference{Kind: persistentVolumeClaimKind, Name: f.pvc.Name, UID: f.pvc.UID}
		}
		f.coreExtras = append(f.coreExtras, &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{Name: "storage-warning", Namespace: testNamespace},
			Type:       corev1.EventTypeWarning, InvolvedObject: object, Reason: reason, Message: "storage fault",
		})
		option, performance := "--details", "Domain performance: unavailable"
		if usePVCWarning {
			option, performance = "--disk=data", "I/O performance: unavailable"
		}
		out, _, err := f.run("inspect", "demo", option)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring(reason))
		Expect(out).To(ContainSubstring("LAST SEEN"))
		Expect(out).To(ContainSubstring("storage fault"))
		Expect(strings.Index(out, heading)).To(BeNumerically(">=", 0))
		Expect(strings.Index(out, heading)).To(BeNumerically("<", strings.Index(out, performance)))
	},
		Entry("PVC provisioning", true, "Volume warnings:", "ProvisioningFailed"),
		Entry("virt-launcher mount", false, "virt-launcher volume warning:", failedMountReason),
	)
})
