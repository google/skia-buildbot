// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package regression

import (
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/perf/go/alerts"
	"go.skia.org/infra/perf/go/config"
)

const (
	// DefaultRefinerName is the refiner used when neither the alert nor the
	// instance configures one, or when the configured name is unknown.
	DefaultRefinerName = "default"

	// AnomalyBoundsRefinerName is the anomaly bounds refiner.
	AnomalyBoundsRefinerName = "anomaly_bounds"

	// ImprovedRefinerName is the improved anomaly bounds refiner.
	ImprovedRefinerName = "improved"

	// refinerProcessTimerName times RegressionRefiner.Process, by refiner.
	refinerProcessTimerName = "perf_regression_refiner_process"

	// refinerInputMetric counts the detection responses passed to the refiner.
	refinerInputMetric = "perf_refiner_input_total"

	// refinerOutputMetric counts the regressions the refiner confirmed.
	refinerOutputMetric = "perf_refiner_output_total"
)

// RefinerName returns the name of the refiner that processes the regressions
// found by the given alert: the alert's Refiner, otherwise the instance's
// default refiner, otherwise DefaultRefinerName. Unknown names resolve to
// DefaultRefinerName, which is the refiner that runs for them, so the refiner
// metrics are labeled with the refiner that actually ran.
func RefinerName(alert *alerts.Alert) string {
	name := DefaultRefinerName
	if alert != nil && alert.Refiner != "" {
		name = alert.Refiner
	} else if config.Config != nil && config.Config.AnomalyConfig.DefaultRefiner != "" {
		name = config.Config.AnomalyConfig.DefaultRefiner
	}
	switch name {
	case DefaultRefinerName, AnomalyBoundsRefinerName, ImprovedRefinerName:
		return name
	default:
		sklog.Warningf("Unknown refiner %q, using %q", name, DefaultRefinerName)
		return DefaultRefinerName
	}
}

// refinerMetricTags returns the labels of the refiner metrics.
func refinerMetricTags(refinerName string) map[string]string {
	return map[string]string{"refiner": refinerName}
}

// recordRefinerCounts records how many detection responses went into the
// refiner and how many regressions came out, so the share each refiner
// filters out can be charted as output / input.
func recordRefinerCounts(refinerName string, numIn, numOut int) {
	tags := refinerMetricTags(refinerName)
	metrics2.GetCounter(refinerInputMetric, tags).Inc(int64(numIn))
	metrics2.GetCounter(refinerOutputMetric, tags).Inc(int64(numOut))
}
