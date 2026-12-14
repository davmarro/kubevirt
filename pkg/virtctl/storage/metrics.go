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
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/prometheus/common/model"
	v1 "kubevirt.io/api/core/v1"
)

const (
	namespaceLabel        = "namespace"
	nameLabel             = "name"
	nodeLabel             = "node"
	monitoringWindow      = 5 * time.Minute
	monitoringMaxAge      = 2 * time.Minute
	metricValueFormat     = "%.2f"
	meanLatencyColumn     = "MEAN LATENCY ms"
	bytesPerKiB           = 1024
	bytesPerMiB           = 1024 * bytesPerKiB
	millisecondsPerSecond = 1000
	noCompletedOperations = "-"
)

type diskRates map[string]float64

type ioMetricKeys struct {
	ops, bytes, elapsed string
}

type ioReadWriteRow struct {
	operation, ops, throughput, requestSize, latency string
}

func (r ioReadWriteRow) values() []string {
	return []string{r.ops, r.throughput, r.requestSize, r.latency}
}

func readWriteRows(rates diskRates, read, write ioMetricKeys) []ioReadWriteRow {
	readOps, hasRead := rates[read.ops]
	writeOps, hasWrite := rates[write.ops]
	readTime, hasReadTime := rates[read.elapsed]
	writeTime, hasWriteTime := rates[write.elapsed]
	total := readOps + writeOps
	return []ioReadWriteRow{
		readWriteRow(readOperation, rates, read),
		readWriteRow(writeOperation, rates, write),
		{operation: "total", ops: formatRate(total, hasRead && hasWrite),
			latency: formatPerOperation(readTime+writeTime, total, millisecondsPerSecond, hasRead && hasWrite && hasReadTime && hasWriteTime)},
	}
}

func readWriteRow(operation string, rates diskRates, keys ioMetricKeys) ioReadWriteRow {
	ops, hasOps := rates[keys.ops]
	traffic, hasTraffic := rates[keys.bytes]
	elapsed, hasTime := rates[keys.elapsed]
	return ioReadWriteRow{
		operation:   operation,
		ops:         formatRate(ops, hasOps),
		throughput:  formatRate(traffic/bytesPerMiB, hasTraffic),
		requestSize: formatPerOperation(traffic, ops, 1.0/bytesPerKiB, hasTraffic && hasOps),
		latency:     formatPerOperation(elapsed, ops, millisecondsPerSecond, hasTime && hasOps),
	}
}

func operationMetrics(rates diskRates, opsMetric, timeMetric string) []string {
	ops, hasOps := rates[opsMetric]
	elapsed, hasTime := rates[timeMetric]
	return []string{formatRate(ops, hasOps), formatPerOperation(elapsed, ops, millisecondsPerSecond, hasOps && hasTime)}
}

func vmiRunningOnNode(vmi *v1.VirtualMachineInstance) bool {
	return vmi != nil && vmi.IsRunning() && vmi.Status.NodeName != ""
}

func checkMetricMigration(vmi *v1.VirtualMachineInstance) error {
	if state := vmi.Status.MigrationState; state != nil && !state.Completed {
		return errors.New("VMI migration is in progress; retry after completion")
	}
	return nil
}

func vmiMetricSelector(vmi *v1.VirtualMachineInstance) string {
	return fmt.Sprintf("%s=%q,%s=%q,%s=%q", namespaceLabel, vmi.Namespace, nameLabel, vmi.Name, nodeLabel, vmi.Status.NodeName)
}

func matchesVMI(labels model.Metric, vmi *v1.VirtualMachineInstance) bool {
	return labels[namespaceLabel] == model.LabelValue(vmi.Namespace) &&
		labels[nameLabel] == model.LabelValue(vmi.Name) &&
		labels[nodeLabel] == model.LabelValue(vmi.Status.NodeName)
}

func validMetricSample(sample *model.Sample) bool {
	value := float64(sample.Value)
	return sample.Histogram == nil && !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
}

// Keep the lookback inside the current VMI's known lifetime and running segment.
// Metric labels do not include a VMI UID, so a reused name must not select an older lifetime.
func vmiMetricsWindow(vmi *v1.VirtualMachineInstance, at time.Time) time.Duration {
	start := at.Add(-monitoringWindow)
	if vmi.CreationTimestamp.Time.After(start) {
		start = vmi.CreationTimestamp.Time
	}
	for _, transition := range vmi.Status.PhaseTransitionTimestamps {
		if transition.Phase == v1.Running && transition.PhaseTransitionTimestamp.Time.After(start) {
			start = transition.PhaseTransitionTimestamp.Time
		}
	}
	if migration := vmi.Status.MigrationState; migration != nil && migration.Completed && migration.EndTimestamp != nil && migration.EndTimestamp.Time.After(start) {
		start = migration.EndTimestamp.Time
	}
	return at.Sub(start).Truncate(time.Second)
}

func rateQuery(selector string, window time.Duration) string {
	return recentSampleQuery(fmt.Sprintf("rate(%s[%ds])", selector, int64(window.Seconds())), selector, monitoringMaxAge)
}

// Require a recent stored sample without depending on one scrape containing the series.
func recentSampleQuery(query, selector string, maxAge time.Duration) string {
	return fmt.Sprintf("%s and present_over_time(%s[%ds])", query, selector, int64(maxAge.Seconds()))
}

func formatRate(rate float64, available bool) string {
	if !available {
		return Unavailable
	}
	return fmt.Sprintf(metricValueFormat, rate)
}

func formatPerOperation(amount, operations, scale float64, available bool) string {
	switch {
	case !available:
		return Unavailable
	case operations <= 0:
		return noCompletedOperations
	default:
		return fmt.Sprintf(metricValueFormat, amount/operations*scale)
	}
}
