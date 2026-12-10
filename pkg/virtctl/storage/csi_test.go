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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	v1 "kubevirt.io/api/core/v1"
)

var _ = Describe("CSI attachment status", func() {
	BeforeEach(mockStorageClient)

	DescribeTable("report the attachment for the VM disk and node", func(change func(*fixture, *storagev1.VolumeAttachment), expected, warning string, lists int) {
		f := newFixture()
		attachment := &storagev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "attachment"},
			Spec: storagev1.VolumeAttachmentSpec{
				Attacher: f.pv.Spec.CSI.Driver,
				NodeName: f.vmi.Status.NodeName,
				Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: &f.pv.Name},
			},
			Status: storagev1.VolumeAttachmentStatus{Attached: true},
		}
		f.attachments = []*storagev1.VolumeAttachment{attachment}
		change(f, attachment)

		out, stderr, err := f.run("inspect", "demo", "--details")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("CSI ATTACHMENT"))
		Expect(normalizedReportLines(out)).To(ContainElement("data PVC claim-a demo-class 1Gi pv-a " + expected))
		Expect(f.attachmentLists).To(Equal(lists))
		if warning == "" {
			Expect(stderr).To(BeEmpty())
		} else {
			Expect(stderr).To(ContainSubstring(warning))
		}
	},
		Entry("attached", func(*fixture, *storagev1.VolumeAttachment) {}, "example.csi.test Bound Bound attached", "", 1),
		Entry("multiple disks share a single attachment list", func(f *fixture, _ *storagev1.VolumeAttachment) {
			volume := f.vmi.Spec.Volumes[0]
			volume.Name = "other-disk"
			f.vmi.Spec.Volumes = append(f.vmi.Spec.Volumes, volume)
			f.vmi.Spec.Domain.Devices.Disks = append(f.vmi.Spec.Domain.Devices.Disks, v1.Disk{Name: volume.Name})
		}, "example.csi.test Bound Bound attached", "", 1),
		Entry("not attached yet", func(_ *fixture, a *storagev1.VolumeAttachment) {
			a.Status.Attached = false
		}, "example.csi.test Bound Bound not attached", "", 1),
		Entry("last attach error stays on the disk row", func(_ *fixture, a *storagev1.VolumeAttachment) {
			a.Status.Attached = false
			a.Status.AttachError = &storagev1.VolumeError{Message: "access denied\nretrying"}
		}, `example.csi.test Bound Bound not attached (last error: "access denied\nretrying")`, "", 1),
		Entry("attached after a previous error", func(_ *fixture, a *storagev1.VolumeAttachment) {
			a.Status.AttachError = &storagev1.VolumeError{Message: "previous error"}
		}, "example.csi.test Bound Bound attached", "", 1),
		Entry("unrelated PV", func(_ *fixture, a *storagev1.VolumeAttachment) {
			a.Spec.Source.PersistentVolumeName = new("other-pv")
		}, "example.csi.test Bound Bound unavailable", "", 1),
		Entry("unrelated node", func(_ *fixture, a *storagev1.VolumeAttachment) {
			a.Spec.NodeName = "worker-b"
		}, "example.csi.test Bound Bound unavailable", "", 1),
		Entry("unrelated driver", func(_ *fixture, a *storagev1.VolumeAttachment) {
			a.Spec.Attacher = "other.csi.test"
		}, "example.csi.test Bound Bound unavailable", "", 1),
		Entry("attachment without a PV source", func(_ *fixture, a *storagev1.VolumeAttachment) {
			a.Spec.Source.PersistentVolumeName = nil
		}, "example.csi.test Bound Bound unavailable", "", 1),
		Entry("no attachment record", func(f *fixture, _ *storagev1.VolumeAttachment) {
			f.attachments = nil
		}, "example.csi.test Bound Bound unavailable", "", 1),
		Entry("ambiguous attachment records", func(f *fixture, a *storagev1.VolumeAttachment) {
			other := a.DeepCopy()
			other.Name = "duplicate"
			f.attachments = append(f.attachments, other)
		}, "example.csi.test Bound Bound unavailable", "", 1),
		Entry("attachment is being deleted", func(_ *fixture, a *storagev1.VolumeAttachment) {
			now := metav1.Now()
			a.DeletionTimestamp = &now
		}, "example.csi.test Bound Bound unavailable", "", 1),
		Entry("forbidden list preserves the disk row", func(f *fixture, _ *storagev1.VolumeAttachment) {
			f.fail = "volumeattachments"
		}, "example.csi.test Bound Bound unavailable", "cannot list CSI volume attachments", 1),
		Entry("non-CSI volume skips the lookup", func(f *fixture, _ *storagev1.VolumeAttachment) {
			f.pv.Spec.CSI = nil
		}, "not CSI Bound Bound not applicable", "", 0),
		Entry("missing driver name skips the lookup", func(f *fixture, _ *storagev1.VolumeAttachment) {
			f.pv.Spec.CSI.Driver = ""
		}, "not reported Bound Bound unavailable", "", 0),
		Entry("stopped VM skips the lookup", func(f *fixture, _ *storagev1.VolumeAttachment) {
			f.vmi = nil
		}, "example.csi.test Bound Bound unavailable", "", 0),
		Entry("completed VMI skips the lookup", func(f *fixture, _ *storagev1.VolumeAttachment) {
			f.vmi.Status.Phase = v1.Succeeded
		}, "example.csi.test Bound Bound unavailable", "", 0),
		Entry("unscheduled VMI skips the lookup", func(f *fixture, _ *storagev1.VolumeAttachment) {
			f.vmi.Status.NodeName = ""
		}, "example.csi.test Bound Bound unavailable", "", 0),
	)
})

var _ = Describe("Volume warnings", func() {
	BeforeEach(mockStorageClient)

	DescribeTable("shows only the latest warning for each resolved PVC",
		func(change func(*fixture, *corev1.Event, *corev1.Event), expected []string, lists int, stderrWarning string) {
			f := newFixture()
			at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			older := &corev1.Event{
				ObjectMeta: metav1.ObjectMeta{Name: "z-older", Namespace: testNamespace, CreationTimestamp: metav1.NewTime(at)},
				InvolvedObject: corev1.ObjectReference{
					Kind: persistentVolumeClaimKind, Namespace: f.pvc.Namespace, Name: f.pvc.Name, UID: f.pvc.UID,
				},
				Type: corev1.EventTypeWarning, Reason: "ProvisioningFailed", Message: "earlier error",
				LastTimestamp: metav1.NewTime(at),
			}
			newer := older.DeepCopy()
			newer.Name = "a-newer"
			newer.Message = "last error\nretrying"
			newer.LastTimestamp = metav1.NewTime(at.Add(time.Minute))
			f.coreExtras = append(f.coreExtras, older, newer)
			if change != nil {
				change(f, older, newer)
			}

			out, stderr, err := f.run("inspect", "demo", "--details")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("DISK"))
			Expect(f.eventLists).To(Equal(lists))
			_, section, found := strings.Cut(out, "Volume warnings:\n")
			if len(expected) == 0 {
				Expect(found).To(BeFalse())
			} else {
				Expect(found).To(BeTrue())
				warnings, _, _ := strings.Cut(section, "\n\n")
				Expect(normalizedReportLines(warnings)).To(Equal(append([]string{"PVC REASON LAST SEEN MESSAGE"}, expected...)))
			}
			if stderrWarning == "" {
				Expect(stderr).To(BeEmpty())
			} else {
				Expect(stderr).To(ContainSubstring(stderrWarning))
			}
		},
		Entry("orders warnings by their last occurrence", nil,
			[]string{`claim-a ProvisioningFailed 2026-01-01T12:01:00Z "last error\nretrying"`}, 1, ""),
		Entry("uses the last observation of a repeated event", func(_ *fixture, older, newer *corev1.Event) {
			older.Series = &corev1.EventSeries{LastObservedTime: metav1.NewMicroTime(newer.LastTimestamp.Add(time.Minute))}
		}, []string{`claim-a ProvisioningFailed 2026-01-01T12:02:00Z "earlier error"`}, 1, ""),
		Entry("uses the observation time of a singleton event", func(_ *fixture, older, newer *corev1.Event) {
			older.EventTime = metav1.NewMicroTime(newer.LastTimestamp.Add(time.Minute))
			older.LastTimestamp = metav1.Time{}
		}, []string{`claim-a ProvisioningFailed 2026-01-01T12:02:00Z "earlier error"`}, 1, ""),
		Entry("uses the first observation of a legacy event without a last timestamp", func(_ *fixture, older, newer *corev1.Event) {
			older.FirstTimestamp = metav1.NewTime(newer.LastTimestamp.Add(time.Minute))
			older.LastTimestamp = metav1.Time{}
		}, []string{`claim-a ProvisioningFailed 2026-01-01T12:02:00Z "earlier error"`}, 1, ""),
		Entry("falls back to creation time when observation times are absent", func(_ *fixture, older, newer *corev1.Event) {
			older.CreationTimestamp = metav1.NewTime(newer.LastTimestamp.Add(time.Minute))
			older.LastTimestamp = metav1.Time{}
		}, []string{`claim-a ProvisioningFailed 2026-01-01T12:02:00Z "earlier error"`}, 1, ""),
		Entry("skips events for an earlier PVC of the same name", func(_ *fixture, older, newer *corev1.Event) {
			older.InvolvedObject.UID, newer.InvolvedObject.UID = "old-claim-uid", "old-claim-uid"
		}, nil, 1, ""),
		Entry("skips normal events and unrelated resource kinds", func(_ *fixture, older, newer *corev1.Event) {
			older.Type = corev1.EventTypeNormal
			newer.InvolvedObject.Kind = podKind
		}, nil, 1, ""),
		Entry("omits the section when no warnings exist", func(f *fixture, _, _ *corev1.Event) {
			f.coreExtras = nil
		}, nil, 1, ""),
		Entry("shows a provisioning warning for an unbound PVC of a stopped VM", func(f *fixture, _, _ *corev1.Event) {
			f.vmi = nil
			f.pvc.Spec.VolumeName = ""
			f.pvc.Status.Phase = corev1.ClaimPending
		}, []string{`claim-a ProvisioningFailed 2026-01-01T12:01:00Z "last error\nretrying"`}, 1, ""),
		Entry("deduplicates disks backed by the same claim", func(f *fixture, _, _ *corev1.Event) {
			volume := f.vmi.Spec.Volumes[0]
			volume.Name = "other-disk"
			f.vmi.Spec.Volumes = append(f.vmi.Spec.Volumes, volume)
			f.vmi.Spec.Domain.Devices.Disks = append(f.vmi.Spec.Domain.Devices.Disks, v1.Disk{Name: volume.Name})
		}, []string{`claim-a ProvisioningFailed 2026-01-01T12:01:00Z "last error\nretrying"`}, 1, ""),
		Entry("shows a warning for each affected claim with one API call", func(f *fixture, _, newer *corev1.Event) {
			other := f.pvc.DeepCopy()
			other.Name, other.UID, other.Spec.VolumeName = "claim-b", "other-uid", ""
			event := newer.DeepCopy()
			event.Name, event.Message = "other-event", "other error"
			event.InvolvedObject.Name, event.InvolvedObject.UID = other.Name, other.UID
			f.coreExtras = append(f.coreExtras, other, event)
			volume := f.vmi.Spec.Volumes[0].DeepCopy()
			volume.Name, volume.PersistentVolumeClaim.ClaimName = "other-disk", other.Name
			f.vmi.Spec.Volumes = append(f.vmi.Spec.Volumes, *volume)
			f.vmi.Spec.Domain.Devices.Disks = append(f.vmi.Spec.Domain.Devices.Disks, v1.Disk{Name: volume.Name})
		}, []string{`claim-a ProvisioningFailed 2026-01-01T12:01:00Z "last error\nretrying"`, `claim-b ProvisioningFailed 2026-01-01T12:01:00Z "other error"`}, 1, ""),
		Entry("skips the lookup without a resolved claim", func(f *fixture, _, _ *corev1.Event) {
			f.pvc = nil
		}, nil, 0, "cannot read PVC"),
		Entry("preserves the report when listing events is forbidden", func(f *fixture, _, _ *corev1.Event) {
			f.fail = "events"
		}, nil, 1, "cannot list volume warning events"),
	)

	DescribeTable("shows the latest attach or mount warning for an active virt-launcher pod",
		func(change func(*fixture, *corev1.Event, *corev1.Event), expected string) {
			f := newFixture()
			f.vmi.Status.Phase, f.vmi.Status.NodeName = v1.Scheduling, ""
			f.vmi.Status.ActivePods = map[types.UID]string{"pod-uid": "worker-a"}
			at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			attach := &corev1.Event{
				ObjectMeta: metav1.ObjectMeta{Name: "z-attach", Namespace: testNamespace},
				InvolvedObject: corev1.ObjectReference{
					Kind: podKind, Namespace: testNamespace, Name: "virt-launcher-demo", UID: "pod-uid",
				},
				Type: corev1.EventTypeWarning, Reason: failedAttachVolumeReason, Message: "attach failed",
				LastTimestamp: metav1.NewTime(at),
			}
			mount := attach.DeepCopy()
			mount.Name, mount.Reason, mount.Message = "a-mount", failedMountReason, "mount failed\nretrying"
			mount.LastTimestamp = metav1.NewTime(at.Add(time.Minute))
			pvc := &corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "provisioning", Namespace: testNamespace},
				InvolvedObject: corev1.ObjectReference{Kind: persistentVolumeClaimKind, Name: f.pvc.Name, UID: f.pvc.UID},
				Type:           corev1.EventTypeWarning,
				Reason:         "ProvisioningFailed",
				Message:        "provisioning warning",
			}
			f.coreExtras = append(f.coreExtras, attach, mount, pvc)
			if change != nil {
				change(f, attach, mount)
			}

			out, stderr, err := f.run("inspect", "demo", "--details")
			Expect(err).NotTo(HaveOccurred())
			Expect(stderr).To(BeEmpty())
			Expect(f.eventLists).To(Equal(1))
			Expect(normalizedReportLines(out)).To(ContainElement("claim-a ProvisioningFailed not reported \"provisioning warning\""))
			_, section, found := strings.Cut(out, "\nvirt-launcher volume warning:\n")
			if expected == "" {
				Expect(found).To(BeFalse())
				return
			}
			Expect(found).To(BeTrue())
			warning, _, _ := strings.Cut(section, "\n\n")
			Expect(normalizedReportLines(warning)).To(Equal([]string{"POD REASON LAST SEEN MESSAGE", expected}))
		},
		Entry("latest mount error while the VMI is scheduling", nil, "virt-launcher-demo FailedMount 2026-01-01T12:01:00Z \"mount failed\\nretrying\""),
		Entry("uses the last observation of a repeated attach error", func(_ *fixture, attach, mount *corev1.Event) {
			attach.Series = &corev1.EventSeries{LastObservedTime: metav1.NewMicroTime(mount.LastTimestamp.Add(time.Minute))}
		}, "virt-launcher-demo FailedAttachVolume 2026-01-01T12:02:00Z \"attach failed\""),
		Entry("ignores an earlier pod with the same name", func(_ *fixture, _, mount *corev1.Event) {
			mount.InvolvedObject.UID = "earlier-pod-uid"
		}, "virt-launcher-demo FailedAttachVolume 2026-01-01T12:00:00Z \"attach failed\""),
		Entry("considers multiple active pods", func(f *fixture, _, mount *corev1.Event) {
			mount.InvolvedObject.Name, mount.InvolvedObject.UID = "virt-launcher-demo-target", "target-pod-uid"
			f.vmi.Status.ActivePods[mount.InvolvedObject.UID] = "worker-b"
		}, "virt-launcher-demo-target FailedMount 2026-01-01T12:01:00Z \"mount failed\\nretrying\""),
		Entry("ignores normal and unrelated pod events", func(_ *fixture, attach, mount *corev1.Event) {
			attach.Type = corev1.EventTypeNormal
			mount.Reason = "FailedScheduling"
		}, ""),
		Entry("omits pod warnings for a completed VMI", func(f *fixture, _, _ *corev1.Event) {
			f.vmi.Status.Phase = v1.Succeeded
		}, ""),
	)
})
