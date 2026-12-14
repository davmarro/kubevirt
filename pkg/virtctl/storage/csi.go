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
	"slices"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	storagev1 "k8s.io/client-go/kubernetes/typed/storage/v1"
	v1 "kubevirt.io/api/core/v1"
)

const (
	warningEventsSelector     = "type=" + corev1.EventTypeWarning
	persistentVolumeClaimKind = "PersistentVolumeClaim"
	podKind                   = "Pod"
	failedAttachVolumeReason  = "FailedAttachVolume"
	failedMountReason         = "FailedMount"
	volumeWarningRow          = "%s\t%s\t%s\t%q\n"
)

type volumeWarningLayout int

const (
	volumeWarningTable volumeWarningLayout = iota
	volumeWarningCompact
	volumeWarningDetail
)

type csiLevel struct {
	client storagev1.StorageV1Interface
	events coreclient.EventInterface
}

func (c csiLevel) readAttachments(cmd *cobra.Command, vmi *v1.VirtualMachineInstance, disks []diskInfo) {
	if vmi == nil || vmi.IsFinal() || vmi.Status.NodeName == "" ||
		!slices.ContainsFunc(disks, func(disk diskInfo) bool { return disk.hasCSIDriver }) {
		return
	}
	attachments, err := c.client.VolumeAttachments().List(cmd.Context(), metav1.ListOptions{})
	if err != nil {
		cmd.PrintErrf("Warning: cannot list CSI volume attachments: %v\n", err)
		return
	}

	type volumeKey struct{ pv, driver string }
	statuses := map[volumeKey]string{}
	for _, attachment := range attachments.Items {
		pvName := attachment.Spec.Source.PersistentVolumeName
		if pvName == nil || attachment.Spec.NodeName != vmi.Status.NodeName || attachment.DeletionTimestamp != nil {
			continue
		}
		key := volumeKey{pv: *pvName, driver: attachment.Spec.Attacher}
		_, duplicate := statuses[key]
		switch {
		case duplicate:
			statuses[key] = Unavailable
		case attachment.Status.Attached:
			statuses[key] = "attached"
		case attachment.Status.AttachError != nil && attachment.Status.AttachError.Message != "":
			statuses[key] = fmt.Sprintf("not attached (last error: %q)", attachment.Status.AttachError.Message)
		default:
			statuses[key] = "not attached"
		}
	}
	for i := range disks {
		disk := &disks[i]
		if disk.hasCSIDriver {
			disk.attachment = present(statuses[volumeKey{pv: disk.pv, driver: disk.driver}], Unavailable)
		}
	}
}

func (c csiLevel) printVolumeWarnings(cmd *cobra.Command, disks []diskInfo, activePods map[types.UID]string, layout volumeWarningLayout) error {
	latest := map[types.UID]*corev1.Event{}
	for _, disk := range disks {
		if disk.pvcUID != "" {
			latest[disk.pvcUID] = nil
		}
	}
	if len(latest) == 0 && len(activePods) == 0 {
		return nil
	}

	events, err := c.events.List(cmd.Context(), metav1.ListOptions{FieldSelector: warningEventsSelector})
	if err != nil {
		cmd.PrintErrf("Warning: cannot list volume warning events: %v\n", err)
		return nil
	}

	var latestPodWarning *corev1.Event
	for i := range events.Items {
		event := &events.Items[i]
		if event.Type != corev1.EventTypeWarning {
			continue
		}
		uid := event.InvolvedObject.UID
		switch event.InvolvedObject.Kind {
		case persistentVolumeClaimKind:
			if previous, known := latest[uid]; known && (previous == nil || eventLastSeen(event).After(eventLastSeen(previous))) {
				latest[uid] = event
			}
		case podKind:
			_, active := activePods[uid]
			if !active || (event.Reason != failedAttachVolumeReason && event.Reason != failedMountReason) {
				continue
			}
			if latestPodWarning == nil || eventLastSeen(event).After(eventLastSeen(latestPodWarning)) {
				latestPodWarning = event
			}
		}
	}

	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	printedHeader := false
	warningFormat := volumeWarningRow
	switch layout {
	case volumeWarningCompact:
		warningFormat = "Volume warning for PVC %s: %s (last seen %s): %q\n"
	case volumeWarningDetail:
		warningFormat = "\nVolume warning for PVC %s\nREASON\t%s\nLAST SEEN\t%s\nMESSAGE\t%q\n"
	}
	for _, disk := range disks {
		event := latest[disk.pvcUID]
		if event == nil {
			continue
		}
		if layout == volumeWarningTable && !printedHeader {
			fmt.Fprintln(w, "\nVolume warnings:\nPVC\tREASON\tLAST SEEN\tMESSAGE")
			printedHeader = true
		}
		printVolumeWarning(w, warningFormat, disk.pvc, event)
		delete(latest, disk.pvcUID)
	}
	if latestPodWarning != nil {
		fmt.Fprintln(w, "\nvirt-launcher volume warning:\nPOD\tREASON\tLAST SEEN\tMESSAGE")
		printVolumeWarning(w, volumeWarningRow, latestPodWarning.InvolvedObject.Name, latestPodWarning)
	}
	return w.Flush()
}

func printVolumeWarning(w *tabwriter.Writer, format, name string, event *corev1.Event) {
	lastSeen := NotReported
	if at := eventLastSeen(event); !at.IsZero() {
		lastSeen = at.UTC().Format(time.RFC3339)
	}
	fmt.Fprintf(w, format, name, event.Reason, lastSeen, event.Message)
}

func eventLastSeen(event *corev1.Event) time.Time {
	switch {
	case event.Series != nil && !event.Series.LastObservedTime.IsZero():
		return event.Series.LastObservedTime.Time
	case !event.LastTimestamp.IsZero():
		return event.LastTimestamp.Time
	case !event.EventTime.IsZero():
		return event.EventTime.Time
	case !event.FirstTimestamp.IsZero():
		return event.FirstTimestamp.Time
	default:
		return event.CreationTimestamp.Time
	}
}
