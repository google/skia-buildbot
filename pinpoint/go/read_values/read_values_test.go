// Copyright 2023 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package read_values

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	rbeclient "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apipb "go.chromium.org/luci/swarming/proto/api_v2"
	"google.golang.org/grpc"

	"go.skia.org/infra/perf/go/perfresults"
)

var testData = map[string]perfresults.PerfResults{
	"rendering.desktop": {
		Histograms: map[perfresults.TraceKey]perfresults.Histogram{
			{
				ChartName: "thread_total_rendering_cpu_time_per_frame",
				Unit:      "unitless_smallerIsBetter",
			}: {SampleValues: []float64{12.9322}},
			{
				ChartName: "tasks_per_frame_browser",
				Unit:      "unitless_smallerIsBetter",
			}: {SampleValues: []float64{0.3917, 0.34}},
			{
				ChartName: "empty_samples",
				Unit:      "unitless_smallerIsBetter",
			}: {},
			{
				ChartName: "Compositing.Display.DrawToSwapUs",
				Unit:      "unitless_smallerIsBetter",
			}: {SampleValues: []float64{169.9406, 169.9406, 206.3219, 654.8641}},
		},
	},
	// the possibility of two benchmarks in one results dataset
	// is very unlikely. We test for it out of an abundance of caution.
	"rendering.desktop.notracing": {
		Histograms: map[perfresults.TraceKey]perfresults.Histogram{
			{
				ChartName: "thread_total_rendering_cpu_time_per_frame.Display.DrawToSwapUs",
				Unit:      "unitless_smallerIsBetter",
			}: {SampleValues: []float64{0.78}},
		},
	},
}

type mockedProvider struct {
	closeErr error
}

func (mp mockedProvider) Close() error {
	return mp.closeErr
}

func (mp mockedProvider) Fetch(ctx context.Context, cas *apipb.CASReference) (map[string]perfresults.PerfResults, error) {
	return testData, nil
}

func TestReadChart_ReadSampleValues(t *testing.T) {
	c := perfCASClient{
		provider: mockedProvider{},
	}
	test := func(name, benchmark, chart string, expected ...float64) {
		t.Run(name, func(t *testing.T) {
			values, err := c.ReadValuesByChart(context.Background(), benchmark, chart, []*apipb.CASReference{{}}, "")
			require.NoError(t, err)
			assert.Equal(t, expected, values.Values[chart])
		})
	}

	test("basic chart test", "rendering.desktop", "thread_total_rendering_cpu_time_per_frame", 12.9322)
	test("multiple value test", "rendering.desktop", "Compositing.Display.DrawToSwapUs", 169.9406, 169.9406, 206.3219, 654.8641)
	test("null case", "fake benchmark", "fake chart")
}

func TestReadChart_ReadAggregatedValues(t *testing.T) {
	c := perfCASClient{
		provider: mockedProvider{},
	}
	test := func(name, benchmark, chart, agg string, expected ...float64) {
		t.Run(name, func(t *testing.T) {
			// Load three same CAS
			values, err := c.ReadValuesByChart(context.Background(), benchmark, chart, []*apipb.CASReference{{}, {}, {}}, agg)
			require.NoError(t, err)
			assert.Equal(t, expected, values.Values[chart])
		})
	}

	// compute min for each sample set which only contains one value
	test("single value chart - min", "rendering.desktop", "thread_total_rendering_cpu_time_per_frame", "min", 12.9322, 12.9322, 12.9322)

	// compute mean for each sample set
	test("multiple values chart - mean", "rendering.desktop", "Compositing.Display.DrawToSwapUs", "mean", 300.2668, 300.2668, 300.2668)

	// load the same samples three times
	test("multiple values chart - all samples", "rendering.desktop", "tasks_per_frame_browser", "", 0.3917, 0.34, 0.3917, 0.34, 0.3917, 0.34)

	test("multiple empty values chart - min", "rendering.desktop", "empty_samples", "min")

	// compute max on the empty set
	test("null case", "fake benchmark", "fake chart", "max")
}

func TestReadValuesForAllCharts_HappyPath(t *testing.T) {
	c := perfCASClient{
		provider: mockedProvider{},
	}
	valuesByChart, err := c.ReadValuesForAllCharts(context.Background(), "rendering.desktop", []*apipb.CASReference{{}}, "")
	require.NoError(t, err)
	require.Equal(t, map[string][]float64{
		"thread_total_rendering_cpu_time_per_frame": {12.9322},
		"tasks_per_frame_browser":                   {0.3917, 0.34},
		"empty_samples":                             nil,
		"Compositing.Display.DrawToSwapUs":          {169.9406, 169.9406, 206.3219, 654.8641},
	}, valuesByChart.Values)
	require.Equal(t, map[string]string{
		"thread_total_rendering_cpu_time_per_frame": "unitless_smallerIsBetter",
		"tasks_per_frame_browser":                   "unitless_smallerIsBetter",
		"empty_samples":                             "unitless_smallerIsBetter",
		"Compositing.Display.DrawToSwapUs":          "unitless_smallerIsBetter",
	}, valuesByChart.Units)
}

func TestAggData_NonBlankData_AggData(t *testing.T) {
	testData := perfresults.Histogram{
		SampleValues: []float64{8, 2, -9, 15, 4},
	}
	test := func(name string, expected float64) {
		t.Run(name, func(t *testing.T) {
			ans, ok := perfresults.AggregationMapping[name]
			assert.True(t, ok)
			assert.InDelta(t, expected, ans(testData), 1e-6)
		})
	}

	test("count", 5.0)
	test("mean", 4.0)
	test("max", 15.0)
	test("min", -9.0)
	test("std", 8.803408)
	test("sum", 20.0)
}

type fakeGrpcClientConn struct {
	closeCount atomic.Int32
}

func (f *fakeGrpcClientConn) Invoke(context.Context, string, any, any, ...grpc.CallOption) error {
	return nil
}

func (f *fakeGrpcClientConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, nil
}

func (f *fakeGrpcClientConn) Close() error {
	f.closeCount.Add(1)
	return nil
}

func TestDialRBECAS_AllowedInstance_DialsOnlyRequestedAndCloses(t *testing.T) {
	const target = "projects/chrome-swarming/instances/default_instance"
	var dialed []string
	conn := &fakeGrpcClientConn{}

	c, err := dialRBECAS(context.Background(), target, func(ctx context.Context, instance string) (*rbeclient.Client, error) {
		dialed = append(dialed, instance)
		return rbeclient.NewClientFromConnection(ctx, instance, conn, conn, rbeclient.StartupCapabilities(false))
	})

	require.NoError(t, err)
	require.NotNil(t, c)
	assert.Equal(t, []string{target}, dialed)
	assert.Zero(t, conn.closeCount.Load())

	require.NoError(t, c.Close())
	assert.Equal(t, int32(1), conn.closeCount.Load())
}

func TestDialRBECAS_DisallowedInstance_ReturnsErrorWithoutDialing(t *testing.T) {
	c, err := DialRBECAS(context.Background(), "projects/unknown-swarming/instances/default_instance")
	require.ErrorContains(t, err, "not within the set of allowed instances")
	assert.Nil(t, c)
}

func TestPerfCASClient_Close_HandlesNilAndPropagatesError(t *testing.T) {
	var nilClient *perfCASClient
	require.NoError(t, nilClient.Close())
	require.NoError(t, (&perfCASClient{}).Close())
	require.NoError(t, (&rbeProvider{}).Close())

	closeErr := errors.New("close failed")
	c := &perfCASClient{provider: mockedProvider{closeErr: closeErr}}
	require.ErrorIs(t, c.Close(), closeErr)
}
