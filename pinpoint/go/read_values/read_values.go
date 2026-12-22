// Copyright 2023 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package read_values

import (
	"context"
	"fmt"

	apipb "go.chromium.org/luci/swarming/proto/api_v2"

	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/perf/go/perfresults"
	"go.skia.org/infra/pinpoint/go/backends"
	"go.skia.org/infra/pinpoint/go/workflows"

	rbeclient "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
)

// IsSupportedAggregation checks if the aggregation method
// is supported by read_values. If not, return false.
// Empty string is supported and means that no data will be aggregated.
func IsSupportedAggregation(aggregationMethod string) bool {
	if aggregationMethod == "" {
		return true
	}
	if _, ok := perfresults.AggregationMapping[aggregationMethod]; ok {
		return true
	}
	return false
}

// CASProvider provides API to fetch perf results from a given CAS digest.
type CASProvider interface {
	Close() error
	Fetch(context.Context, *apipb.CASReference) (map[string]perfresults.PerfResults, error)
}

// rbeProvider implements CASProvider to fetch perf results from RBE backend.
type rbeProvider struct {
	*rbeclient.Client
}

func (r *rbeProvider) Close() error {
	if r == nil || r.Client == nil {
		return nil
	}
	return skerr.Wrap(r.Client.Close())
}

func (r *rbeProvider) Fetch(ctx context.Context, digest *apipb.CASReference) (map[string]perfresults.PerfResults, error) {
	path := fmt.Sprintf("%s/%d", digest.Digest.Hash, digest.Digest.SizeBytes)
	res, err := backends.FetchBenchmarkJSON(ctx, r.Client, path)
	return res, skerr.Wrap(err)
}

type perfCASClient struct {
	provider CASProvider
}

// Close closes the underlying CAS provider and its gRPC connections.
func (c *perfCASClient) Close() error {
	if c == nil || c.provider == nil {
		return nil
	}
	return skerr.Wrap(c.provider.Close())
}

// DialRBECAS dials an RBE CAS client given a swarming instance.
// Pinpoint uses 3 swarming instances to store CAS results.
// Callers are responsible for calling Close() on the returned client.
func DialRBECAS(ctx context.Context, instance string) (*perfCASClient, error) {
	return dialRBECAS(ctx, instance, func(ctx context.Context, instance string) (*rbeclient.Client, error) {
		return backends.DialRBECASInstance(ctx, instance)
	})
}

func dialRBECAS(ctx context.Context, instance string, dial func(context.Context, string) (*rbeclient.Client, error)) (*perfCASClient, error) {
	client, err := dial(ctx, instance)
	if err != nil {
		sklog.Errorf("Failed to dial RBE CAS client for instance %q due to error: %v", instance, err)
		return nil, skerr.Wrap(err)
	}
	return &perfCASClient{
		provider: &rbeProvider{
			Client: client,
		},
	}, nil
}

// ReadValuesByChart reads Pinpoint results for the benchmark and chart from a list of CAS digests.
// ReadValuesByChart will also apply data aggregations if there are any.
//
// Example Usage:
//
//	ctx := context.Background()
//	client, err := DialRBECAS(ctx, instance)
//	if err != nil { ... }
//	defer util.Close(client)
//	values, err := client.ReadValuesByChart(ctx, benchmark, chart, digests, "")

// TODO(b/327020123): Migrate CABE backends into pinpoint/go/backends/
func (c *perfCASClient) ReadValuesByChart(ctx context.Context, benchmark, chart string, digests []*apipb.CASReference, agg string) (*workflows.TestResults, error) {
	aggMethod, ok := perfresults.AggregationMapping[agg]
	if !ok && agg != "" {
		return nil, skerr.Fmt("unsupported aggregation method (%s).", agg)
	}

	var values []float64
	results := workflows.TestResults{
		Values: map[string][]float64{},
		Units:  map[string]string{},
	}
	for _, digest := range digests {
		res, err := c.provider.Fetch(ctx, digest)
		if err != nil {
			return nil, skerr.Wrapf(err, "could not fetch results from CAS (%v)", digest)
		}

		// res should be map[string]*PerfResults, right now we work around with the pointer.
		pr := res[benchmark]
		var samples []float64
		for k, sv := range pr.Histograms {
			if k.ChartName == chart {
				samples = append(samples, sv.SampleValues...)
				results.OSName = k.OSName
				results.Architecture = k.Architecture
				results.Units[chart] = k.Unit
			}
		}
		if aggMethod != nil && samples != nil {
			values = append(values, aggMethod(perfresults.Histogram{SampleValues: samples}))
		} else {
			values = append(values, samples...)
		}
	}
	results.Values[chart] = values
	return &results, nil
}

func (c *perfCASClient) ReadValuesForAllCharts(ctx context.Context, benchmark string, digests []*apipb.CASReference, agg string) (*workflows.TestResults, error) {
	aggMethod, ok := perfresults.AggregationMapping[agg]
	if !ok && agg != "" {
		return nil, skerr.Fmt("unsupported aggregation method (%s).", agg)
	}

	results := workflows.TestResults{
		Values: map[string][]float64{},
		Units:  map[string]string{},
	}
	// a digest is a CAS output from one swarming task
	for _, digest := range digests {
		res, err := c.provider.Fetch(ctx, digest)
		if err != nil {
			return nil, skerr.Wrapf(err, "could not fetch results from CAS (%v)", digest)
		}
		pr := res[benchmark]
		for k, sv := range pr.Histograms {
			var values []float64
			if aggMethod != nil && sv.SampleValues != nil {
				values = []float64{aggMethod(perfresults.Histogram{SampleValues: sv.SampleValues})}
			} else {
				values = sv.SampleValues
			}
			results.OSName = k.OSName
			results.Architecture = k.Architecture
			results.Values[k.ChartName] = append(results.Values[k.ChartName], values...)
			results.Units[k.ChartName] = k.Unit
		}
	}
	return &results, nil
}
