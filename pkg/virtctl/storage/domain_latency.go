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
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	v1 "kubevirt.io/api/core/v1"
)

const (
	domainLatencyBucketMetric = kubevirtVmiStoragePrefix + "io_latency_seconds_bucket"
	readOperation             = "read"
	writeOperation            = "write"
	flushOperation            = "flush"
)

var latencyOperations = []string{readOperation, writeOperation, flushOperation}

type latencyDiskOperation struct {
	disk, operation string
}

type latencyInterval struct {
	label       string
	completions float64
	upperBound  float64
}

func (d domainLevel) queryLatencyDistribution(ctx context.Context, vmi *v1.VirtualMachineInstance, disks []diskInfo, at time.Time, window time.Duration) (map[latencyDiskOperation][]latencyInterval, error) {
	if window < time.Second || checkMetricMigration(vmi) != nil {
		return nil, nil
	}

	selector := fmt.Sprintf("%s{%s,%s,operation=~%q}", domainLatencyBucketMetric, vmiMetricSelector(vmi), d.driveSelector(), strings.Join(latencyOperations, "|"))
	increase := fmt.Sprintf("increase(%s[%ds])", selector, int64(window.Seconds()))
	vector, err := d.source.queryVector(ctx, domainLatencyBucketMetric, recentSampleQuery(increase, selector, monitoringMaxAge), at)
	if err != nil {
		return nil, err
	}

	groups := map[latencyDiskOperation]model.Vector{}
	for _, sample := range vector {
		if sample == nil || !matchesVMI(sample.Metric, vmi) {
			continue
		}
		disk, operation := string(sample.Metric[driveLabel]), string(sample.Metric["operation"])
		if !slices.Contains(latencyOperations, operation) || !slices.ContainsFunc(disks, func(d diskInfo) bool { return d.name == disk }) {
			continue
		}
		key := latencyDiskOperation{disk, operation}
		groups[key] = append(groups[key], sample)
	}

	distributions := map[latencyDiskOperation][]latencyInterval{}
	for key, samples := range groups {
		if intervals := latencyIntervals(samples); intervals != nil {
			distributions[key] = intervals
		}
	}
	return distributions, nil
}

func latencyIntervals(samples model.Vector) []latencyInterval {
	counts := make(map[float64]float64, len(samples))
	var source model.Metric
	for _, sample := range samples {
		upper, err := strconv.ParseFloat(string(sample.Metric["le"]), 64)
		if err != nil || math.IsNaN(upper) || upper < 0 || !validMetricSample(sample) {
			return nil
		}
		if _, duplicate := counts[upper]; duplicate {
			return nil
		}
		labels := sample.Metric.Clone()
		delete(labels, "le")
		if source != nil && !source.Equal(labels) {
			return nil
		}
		source = labels
		counts[upper] = float64(sample.Value)
	}
	if _, hasTotal := counts[math.Inf(1)]; !hasTotal || len(counts) < 2 {
		return nil
	}

	intervals := []latencyInterval{}
	var lower, previousCount float64
	for i, upper := range slices.Sorted(maps.Keys(counts)) {
		count := counts[upper]
		completions := count - previousCount
		if completions < -1e-12*(count+previousCount) {
			return nil
		}
		if completions > 0 {
			label := fmt.Sprintf("(%g, %g]", lower*millisecondsPerSecond, upper*millisecondsPerSecond)
			switch {
			case i == 0:
				label = fmt.Sprintf("<= %g", upper*millisecondsPerSecond)
			case math.IsInf(upper, 1):
				label = fmt.Sprintf("> %g", lower*millisecondsPerSecond)
			}
			intervals = append(intervals, latencyInterval{label: label, completions: completions, upperBound: upper})
		}
		lower, previousCount = upper, max(previousCount, count)
	}
	return intervals
}

func printLatencyDistribution(w io.Writer, disks []diskInfo, distributions map[latencyDiskOperation][]latencyInterval, highlight bool) {
	if len(distributions) == 0 {
		fmt.Fprintln(w, "\nLatency distribution: unavailable")
		return
	}
	slowest := -1.0
	if highlight {
		for _, intervals := range distributions {
			if len(intervals) > 0 {
				slowest = max(slowest, intervals[len(intervals)-1].upperBound)
			}
		}
		fmt.Fprintln(w, "DISK\tOPERATION\tLATENCY ms\tEST. COMPLETIONS")
	} else {
		fmt.Fprintln(w, "\nLatency distribution (estimated completions):\nDISK\tOPERATION\tLATENCY ms\tCOMPLETIONS")
	}
	for _, disk := range disks {
		for _, operation := range latencyOperations {
			intervals, available := distributions[latencyDiskOperation{disk.name, operation}]
			if len(intervals) == 0 {
				fmt.Fprintf(w, "%s\t%s\t-\t%s\n", disk.name, operation, formatRate(0, available))
			}
			for _, interval := range intervals {
				marker := ""
				if highlight && interval.upperBound == slowest {
					marker = "\t← slowest"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s%s\n", disk.name, operation, interval.label, formatRate(interval.completions, true), marker)
			}
		}
	}
}
