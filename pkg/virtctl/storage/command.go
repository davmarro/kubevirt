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
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/virtctl/clientconfig"
	"kubevirt.io/kubevirt/pkg/virtctl/templates"
)

const PVC = "PVC"
const DataVolume = "DataVolume"
const EphemeralPVC = "ephemeral PVC"
const ContainerDisk = "containerDisk"
const CloudInit = "cloud-init"
const EmptyDisk = "emptyDisk"
const HostDisk = "hostDisk"
const Unresolved = "unresolved"
const Unavailable = "unavailable"
const NotCSI = "not CSI"
const Unknown = "unknown"
const NotApplicable = "not applicable"
const VMTemplate = "VM template (no current VMI)"
const NotPresent = "not present"
const NotScheduled = "not scheduled"
const VMTemplateFinal = "VM template (VMI is final)"
const CurrentVMI = "current VMI"
const NotAvailable = "not available"
const NotReported = "not reported"
const VolumeMissing = "volume missing"
const (
	detailsFlag = "details"
	diskFlag    = "disk"
)

type storageCommand struct {
	client        kubecli.KubevirtClient
	namespace     string
	prometheusURL string
	prometheusCA  string
	hostDevices   map[string]string
	disk          string
	details       bool
}

type diskInfo struct {
	name, source, pvc, pv, driver, pvcStatus, pvStatus, attachment, hostPath, csiVolumeHandle string
	storageClass, pvcCapacity                                                                 string
	hasCSIDriver                                                                              bool
	pvcUID                                                                                    types.UID
}

// NewCommand creates the storage inspection commands.
func NewCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "storage",
		Short: "Inspect VM storage resources (PoC).",
	}
	cmd.SetUsageTemplate(templates.UsageTemplate())
	storageCommand := newStorageCommand()
	inspect := &cobra.Command{
		Use:   "inspect [VM]",
		Short: "List namespace VMs, list a VM's disks or inspect one disk.",
		Example: `  {{ProgramName}} storage inspect -n my-namespace
  {{ProgramName}} storage inspect my-vm -n my-namespace
  {{ProgramName}} storage inspect my-vm -n my-namespace --disk data --host-device data=vda --prometheus-url http://127.0.0.1:9090`,
		Args: cobra.MaximumNArgs(1),
		RunE: storageCommand.run,
	}
	inspect.SetUsageTemplate(templates.UsageTemplate())
	inspect.Flags().StringVar(&storageCommand.prometheusURL, prometheusURLFlag, "", "Prometheus-compatible base URL for monitoring metrics.")
	inspect.Flags().StringVar(&storageCommand.prometheusCA, prometheusCAFlag, "", "CA certificate file for the monitoring endpoint (default: system trust).")
	inspect.Flags().StringToStringVar(&storageCommand.hostDevices, hostDeviceFlag, nil, "Explicit VM disk to node-exporter device mappings, e.g. data=vda.")
	inspect.Flags().StringVar(&storageCommand.disk, diskFlag, "", "Inspect only the disk with this VM disk name.")
	inspect.Flags().BoolVar(&storageCommand.details, detailsFlag, false, "Show the complete report for the VM or selected disk.")
	cmd.AddCommand(inspect)
	return cmd
}

func newStorageCommand() *storageCommand {
	return &storageCommand{}
}

func (s *storageCommand) run(cmd *cobra.Command, args []string) error {
	input, output, interactive := storageTerminal(cmd)
	// An explicit whole-VM details request still opens the complete VM report.
	interactive = interactive && !(s.details && s.disk == "" && len(args) > 0)
	if cmd.Flags().Changed(diskFlag) {
		if len(args) == 0 {
			return fmt.Errorf("--%s requires a VM name", diskFlag)
		}
		if strings.TrimSpace(s.disk) == "" {
			return fmt.Errorf("--%s requires a disk name", diskFlag)
		}
	}
	if len(s.hostDevices) > 0 {
		if len(args) == 0 {
			return fmt.Errorf("--%s requires a VM name", hostDeviceFlag)
		}
		if s.disk == "" && !s.details && !interactive {
			return fmt.Errorf("--%s requires --%s or --%s", hostDeviceFlag, diskFlag, detailsFlag)
		}
		for name := range s.hostDevices {
			if s.disk != "" && name != s.disk {
				return fmt.Errorf("--%s must map the selected disk %q", hostDeviceFlag, s.disk)
			}
		}
	}
	var err error
	s.client, s.namespace, _, err = clientconfig.ClientAndNamespaceFromContext(cmd.Context())
	if err != nil {
		return fmt.Errorf("cannot obtain KubeVirt client: %v", err)
	}
	if interactive {
		location := storageLocation{disk: s.disk}
		if len(args) > 0 {
			location.vm = args[0]
		}
		return s.runStorageTUI(cmd.Context(), location, input, output)
	}
	if len(args) == 0 {
		return s.listVMs(cmd)
	}
	return s.inspectVM(cmd, args[0])
}

func (s *storageCommand) listVMs(cmd *cobra.Command) error {
	items, err := s.readVMs(cmd.Context())
	if err != nil {
		return err
	}
	if len(items) == 0 {
		cmd.Printf("No virtual machines found in namespace %s.\n", s.namespace)
		return nil
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "Namespace: %s\n\n", s.namespace)
	printVMRows(w, items)
	return w.Flush()
}

func (s *storageCommand) readVMs(ctx context.Context) ([]v1.VirtualMachine, error) {
	options := metav1.ListOptions{}
	var items []v1.VirtualMachine
	for {
		vms, err := s.client.GeneratedKubeVirtClient().KubevirtV1().VirtualMachines(s.namespace).List(ctx, options)
		if err != nil {
			return nil, fmt.Errorf("cannot list VMs in namespace %s: %w", s.namespace, err)
		}
		items = append(items, vms.Items...)
		if vms.Continue == "" {
			break
		}
		options.Continue = vms.Continue
	}

	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

func printVMRows(w *tabwriter.Writer, items []v1.VirtualMachine) {
	fmt.Fprintln(w, "NAME\tSTATUS")
	for _, vm := range items {
		fmt.Fprintf(w, "%s\t%s\n", vm.Name, present(string(vm.Status.PrintableStatus), Unknown))
	}
}

type vmStorageReport struct {
	name, configuration, phase, node string
	vmi                              *v1.VirtualMachineInstance
	disks                            []diskInfo
	csi                              csiLevel
}

func (s *storageCommand) inspectVM(cmd *cobra.Command, name string) error {
	report, err := s.readVMStorage(cmd, name)
	if err != nil {
		return err
	}
	return s.printVMStorage(cmd, report, nil)
}

func (s *storageCommand) readVMStorage(cmd *cobra.Command, name string) (vmStorageReport, error) {
	ctx := cmd.Context()
	api := s.client.GeneratedKubeVirtClient().KubevirtV1()
	vm, err := api.VirtualMachines(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return vmStorageReport{}, fmt.Errorf("cannot read VM %s/%s: %w", s.namespace, name, err)
	}
	vmi, err := api.VirtualMachineInstances(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return vmStorageReport{}, fmt.Errorf("cannot read VMI %s/%s: %w", s.namespace, name, err)
	}
	if apierrors.IsNotFound(err) {
		vmi = nil
	}
	if vmi != nil && !metav1.IsControlledBy(vmi, vm) {
		return vmStorageReport{}, fmt.Errorf("VMI %s/%s is not controlled by the selected VM", s.namespace, name)
	}

	var spec *v1.VirtualMachineInstanceSpec
	configuration, phase, nodeName := VMTemplate, NotPresent, NotScheduled
	if vm.Spec.Template != nil {
		spec = &vm.Spec.Template.Spec
	}
	if vmi != nil {
		phase = present(string(vmi.Status.Phase), Unknown)
		if vmi.IsFinal() {
			configuration = VMTemplateFinal
		} else {
			spec = &vmi.Spec
			configuration = CurrentVMI
			nodeName = present(vmi.Status.NodeName, NotScheduled)
		}
	}
	if spec == nil {
		return vmStorageReport{}, fmt.Errorf("VM %s/%s has no instance template or current VMI specification", s.namespace, name)
	}

	volumes := make(map[string]v1.Volume, len(spec.Volumes))
	for _, volume := range spec.Volumes {
		volumes[volume.Name] = volume
	}
	claims := map[string]string{}
	if vmi != nil && !vmi.IsFinal() {
		for _, status := range vmi.Status.VolumeStatus {
			if info := status.PersistentVolumeClaimInfo; info != nil {
				claims[status.Name] = info.ClaimName
			}
		}
	}
	rows := make([]diskInfo, 0, len(spec.Domain.Devices.Disks))
	for _, disk := range spec.Domain.Devices.Disks {
		if s.disk != "" && disk.Name != s.disk {
			continue
		}
		volume, found := volumes[disk.Name]
		if !found {
			rows = append(rows, diskInfo{name: disk.Name, source: VolumeMissing, pvc: "-", pv: "-", driver: "-", pvcStatus: Unresolved, pvStatus: "-", attachment: Unavailable})
			continue
		}
		rows = append(rows, s.inspectDisk(cmd, volume, claims[disk.Name]))
	}
	if len(rows) == 0 && s.disk != "" {
		return vmStorageReport{}, fmt.Errorf("disk %q is not configured on VM %s/%s", s.disk, s.namespace, name)
	}
	if err := validateHostDevices(s.hostDevices, rows); err != nil {
		return vmStorageReport{}, err
	}
	csi := csiLevel{client: s.client.StorageV1(), events: s.client.CoreV1().Events(s.namespace)}
	csi.readAttachments(cmd, vmi, rows)
	sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })

	return vmStorageReport{name, configuration, phase, nodeName, vmi, rows, csi}, nil
}

func (s *storageCommand) printVMStorage(cmd *cobra.Command, report vmStorageReport, snapshot *diskSnapshot) error {
	name, configuration, phase, nodeName := report.name, report.configuration, report.phase, report.node
	vmi, rows := report.vmi, report.disks
	ctx := cmd.Context()
	osImage, kernel := NotAvailable, NotAvailable
	if s.details && vmi != nil && !vmi.IsFinal() && vmi.Status.NodeName != "" {
		node, err := s.client.CoreV1().Nodes().Get(ctx, vmi.Status.NodeName, metav1.GetOptions{})
		if err != nil {
			cmd.PrintErrf("Warning: cannot read node %s: %v\n", vmi.Status.NodeName, err)
		} else {
			osImage = present(node.Status.NodeInfo.OSImage, NotReported)
			kernel = present(node.Status.NodeInfo.KernelVersion, NotReported)
		}
	}

	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	if snapshot != nil {
		fmt.Fprintf(w, "Disk configuration: %s\nNode OS: %s\nKernel: %s\n\n", configuration, osImage, kernel)
	} else if s.details {
		fmt.Fprintf(w, "VM: %s/%s\nVMI phase: %s\nDisk configuration: %s\nNode: %s\nNode OS: %s\nKernel: %s\n\n", s.namespace, name, phase, configuration, nodeName, osImage, kernel)
	} else {
		fmt.Fprintf(w, "VM: %s/%s (%s)\nNode: %s\n", s.namespace, name, phase, nodeName)
		if configuration != CurrentVMI {
			fmt.Fprintf(w, "Disk configuration: %s\n", configuration)
		}
		fmt.Fprintln(w)
	}
	printVMDisks(w, rows, s.details)
	if err := w.Flush(); err != nil {
		return err
	}
	var activePods map[types.UID]string
	if s.disk == "" && vmi != nil && !vmi.IsFinal() {
		activePods = vmi.Status.ActivePods
	}
	if err := report.csi.printVolumeWarnings(cmd, rows, activePods, s.disk != "" && !s.details); err != nil {
		return err
	}
	if s.disk == "" && !s.details {
		return nil
	}
	if snapshot != nil {
		host := hostLevel{source: snapshot.source, devices: s.hostDevices}
		return s.printScreenDetails(cmd, report, host, snapshot.metrics)
	}
	var source *prometheusSource
	if s.details || s.prometheusURL != "" {
		source = newPrometheusSource(s.prometheusURL, s.prometheusCA, s.client.Config)
	}
	host := hostLevel{source: source, devices: s.hostDevices}
	domain := domainLevel{source: source, disk: s.disk}
	if !s.details {
		return printPerformanceSummary(cmd, vmi, rows[0], domain, host)
	}
	if s.prometheusURL != "" && vmiRunningOnNode(vmi) && len(rows) > 0 {
		cmd.Println("\nRates and means use the lookback. IN-FLIGHT I/O is the latest sample.")
	}
	if err := host.print(cmd, vmi, rows); err != nil {
		return err
	}
	if err := domain.print(cmd, vmi, rows); err != nil {
		return err
	}
	return guestLevel{source: source, client: s.client}.print(cmd, vmi, s.disk)
}

func printVMDisks(w *tabwriter.Writer, rows []diskInfo, details bool) {
	switch {
	case len(rows) == 0:
		fmt.Fprintln(w, "No disks configured.")
	case details:
		fmt.Fprintln(w, "DISK\tSOURCE\tPVC\tSTORAGE CLASS\tPVC CAPACITY\tPV\tCSI DRIVER\tPVC STATUS\tPV STATUS\tCSI ATTACHMENT")
		for _, row := range rows {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", row.name, row.source, row.pvc, present(row.storageClass, "-"), present(row.pvcCapacity, "-"), row.pv, row.driver, row.pvcStatus, row.pvStatus, row.attachment)
		}
		printHostStorage(w, rows)
		printStorageProvider(w, rows)
	default:
		fmt.Fprintln(w, "DISK\tSOURCE\tPVC\tPVC STATUS\tPV STATUS\tCSI ATTACHMENT")
		for _, row := range rows {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", row.name, row.source, row.pvc, row.pvcStatus, row.pvStatus, row.attachment)
		}
	}
}

func (s *storageCommand) inspectDisk(cmd *cobra.Command, volume v1.Volume, currentClaim string) diskInfo {
	row := diskInfo{name: volume.Name, source: "non-PVC", pvc: "-", pv: "-", driver: "-", pvcStatus: NotApplicable, pvStatus: "-", attachment: Unavailable}
	var claimName string
	switch {
	case volume.PersistentVolumeClaim != nil:
		row.source, claimName = PVC, volume.PersistentVolumeClaim.ClaimName
	case volume.DataVolume != nil:
		row.source = DataVolume
		if currentClaim == "" {
			dv, err := s.client.CdiClient().CdiV1beta1().DataVolumes(s.namespace).Get(cmd.Context(), volume.DataVolume.Name, metav1.GetOptions{})
			if err != nil {
				row.pvcStatus = Unresolved
				cmd.PrintErrf("Warning: cannot resolve DataVolume %s/%s: %v\n", s.namespace, volume.DataVolume.Name, err)
				return row
			}
			claimName = present(dv.Status.ClaimName, dv.Name)
		}
	case volume.Ephemeral != nil && volume.Ephemeral.PersistentVolumeClaim != nil:
		row.source, claimName = EphemeralPVC, volume.Ephemeral.PersistentVolumeClaim.ClaimName
	case volume.ContainerDisk != nil:
		row.source = ContainerDisk
	case volume.CloudInitNoCloud != nil || volume.CloudInitConfigDrive != nil:
		row.source = CloudInit
	case volume.EmptyDisk != nil:
		row.source = EmptyDisk
	case volume.HostDisk != nil:
		row.source = HostDisk
	}
	if row.source != PVC && row.source != DataVolume && row.source != EphemeralPVC {
		row.attachment = NotApplicable
		return row
	}
	// The VMI status records the current claim, including after volume migration.
	claimName = present(currentClaim, claimName)
	if claimName == "" {
		row.pvcStatus = Unresolved
		return row
	}
	row.pvc = claimName
	pvc, err := s.client.CoreV1().PersistentVolumeClaims(s.namespace).Get(cmd.Context(), claimName, metav1.GetOptions{})
	if err != nil {
		row.pvcStatus = Unavailable
		cmd.PrintErrf("Warning: cannot read PVC %s/%s: %v\n", s.namespace, claimName, err)
		return row
	}
	row.pvcUID = pvc.UID
	row.pvcStatus = present(string(pvc.Status.Phase), Unknown)
	if class := pvc.Spec.StorageClassName; class != nil {
		row.storageClass = *class
	}
	if capacity, found := pvc.Status.Capacity[corev1.ResourceStorage]; found {
		row.pvcCapacity = capacity.String()
	}
	if pvc.Spec.VolumeName == "" {
		return row
	}
	row.pv = pvc.Spec.VolumeName
	pv, err := s.client.CoreV1().PersistentVolumes().Get(cmd.Context(), row.pv, metav1.GetOptions{})
	if err != nil {
		row.driver, row.pvStatus = Unavailable, Unavailable
		cmd.PrintErrf("Warning: cannot read PV %s: %v\n", row.pv, err)
		return row
	}
	if ref := pv.Spec.ClaimRef; ref != nil && (ref.Namespace != s.namespace || ref.Name != pvc.Name || (ref.UID != "" && ref.UID != pvc.UID)) {
		row.driver, row.pvStatus = Unresolved, Unresolved
		cmd.PrintErrf("Warning: PV %s claim reference does not match PVC %s/%s\n", row.pv, s.namespace, pvc.Name)
		return row
	}
	row.pvStatus = present(string(pv.Status.Phase), Unknown)
	if pvc.Status.Phase == corev1.ClaimBound {
		row.hostPath = pvHostPath(pv)
	}
	if pv.Spec.CSI == nil {
		row.driver, row.attachment = NotCSI, NotApplicable
	} else {
		row.driver = present(pv.Spec.CSI.Driver, NotReported)
		row.hasCSIDriver = pv.Spec.CSI.Driver != ""
		row.csiVolumeHandle = pv.Spec.CSI.VolumeHandle
	}
	return row
}

func present(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
