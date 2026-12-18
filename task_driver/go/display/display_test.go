// Copyright 2019 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package display

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/task_driver/go/db"
	"go.skia.org/infra/task_driver/go/td"
)

func TestTruncateError(t *testing.T) {

	test := func(input, expect string) {
		assert.Equal(t, expect, truncateError(input))
	}

	// Too small to truncate.
	test("", "")
	test("abc", "abc")

	// Max number of lines.
	test(`1
2
3
4
5
6
7
8
9
10
11
12
13
14
15
16
17
18
19
20`, `1
2
3
4
5
6
7
8
9
10
11
12
13
14
15
16
17
18
19
20`)

	// Trim final newline.
	test(`1
2
3
4
5
6
7
8
9
10
11
12
13
14
15
16
17
18
19
20
`, `1
2
3
4
5
6
7
8
9
10
11
12
13
14
15
16
17
18
19
20`)

	// One line is cut off.
	test(`1
2
3
4
5
6
7
8
9
10
11
12
13
14
15
16
17
18
19
20
21`, `...2
3
4
5
6
7
8
9
10
11
12
13
14
15
16
17
18
19
20
21`)
	// Right at the line and char limit.
	test(`01abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
02abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
03abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
04abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
05abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
06abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
07abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
08abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
09abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
10abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
11abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
12abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
13abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
14abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
15abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
16abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
17abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
18abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
19abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
20abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV`, `01abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
02abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
03abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
04abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
05abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
06abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
07abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
08abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
09abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
10abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
11abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
12abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
13abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
14abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
15abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
16abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
17abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
18abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
19abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
20abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV`)

	// Just over the char limit.
	test(`01abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
02abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
03abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
04abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
05abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
06abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
07abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
08abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
09abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
10abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
11abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
12abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
13abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
14abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
15abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
16abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
17abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
18abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
19abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
20abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVW`, `...cdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
02abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
03abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
04abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
05abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
06abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
07abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
08abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
09abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
10abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
11abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
12abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
13abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
14abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
15abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
16abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
17abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
18abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
19abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTU
20abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVW`)
}

func TestTaskDriverForDisplay_SortingByIndex(t *testing.T) {
	now := time.Now()

	// Sibling steps with identical started times but different index.
	// We construct them in non-sorted map order and verify they display sorted by index.
	runA := &db.TaskDriverRun{
		TaskId: "task-A",
		Properties: &td.RunProperties{
			Local: true,
		},
		Steps: map[string]*db.Step{
			td.StepIDRoot: {
				Properties: &td.StepProperties{
					Id: td.StepIDRoot,
				},
				Started: now,
			},
			"step-2": {
				Properties: &td.StepProperties{
					Id:     "step-2",
					Parent: td.StepIDRoot,
					Index:  2,
					Name:   "step-2",
				},
				Started: now,
			},
			"step-3": {
				Properties: &td.StepProperties{
					Id:     "step-3",
					Parent: td.StepIDRoot,
					Index:  3,
					Name:   "step-3",
				},
				Started: now,
			},
			"step-1": {
				Properties: &td.StepProperties{
					Id:     "step-1",
					Parent: td.StepIDRoot,
					Index:  1,
					Name:   "step-1",
				},
				Started: now,
			},
		},
	}

	displayA, err := TaskDriverForDisplay(runA)
	require.NoError(t, err)
	require.NotNil(t, displayA)
	require.Len(t, displayA.Steps, 3)
	assert.Equal(t, "step-1", displayA.Steps[0].Id)
	assert.Equal(t, "step-2", displayA.Steps[1].Id)
	assert.Equal(t, "step-3", displayA.Steps[2].Id)
}

func TestTaskDriverForDisplay_LegacySortingByStarted(t *testing.T) {
	now := time.Now()

	// Sibling steps with index = 0 (legacy mode) but different start times.
	// We verify they fall back to sorting by Started timestamp.
	runB := &db.TaskDriverRun{
		TaskId: "task-B",
		Properties: &td.RunProperties{
			Local: true,
		},
		Steps: map[string]*db.Step{
			td.StepIDRoot: {
				Properties: &td.StepProperties{
					Id: td.StepIDRoot,
				},
				Started: now,
			},
			"step-2": {
				Properties: &td.StepProperties{
					Id:     "step-2",
					Parent: td.StepIDRoot,
					Name:   "step-2",
				},
				Started: now.Add(2 * time.Second),
			},
			"step-3": {
				Properties: &td.StepProperties{
					Id:     "step-3",
					Parent: td.StepIDRoot,
					Name:   "step-3",
				},
				Started: now.Add(3 * time.Second),
			},
			"step-1": {
				Properties: &td.StepProperties{
					Id:     "step-1",
					Parent: td.StepIDRoot,
					Name:   "step-1",
				},
				Started: now.Add(1 * time.Second),
			},
		},
	}

	displayB, err := TaskDriverForDisplay(runB)
	require.NoError(t, err)
	require.NotNil(t, displayB)
	require.Len(t, displayB.Steps, 3)
	assert.Equal(t, "step-1", displayB.Steps[0].Id)
	assert.Equal(t, "step-2", displayB.Steps[1].Id)
	assert.Equal(t, "step-3", displayB.Steps[2].Id)
}

func TestTaskDriverForDisplay_EqualIndexFallsBackToStarted(t *testing.T) {
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	run := &db.TaskDriverRun{
		TaskId: "louhi-exec-1",
		Properties: &td.RunProperties{
			LouhiExecutionID: "exec-1",
			LouhiProjectID:   "6316342352543744",
			LouhiFlowName:    "Build Foo",
		},
		Steps: map[string]*db.Step{
			"stage-2": {
				Properties: &td.StepProperties{
					Id:     "stage-2",
					Parent: td.StepIDRoot,
					Index:  1,
					Name:   "update-references",
				},
				Started:  base.Add(5 * time.Minute),
				Finished: base.Add(6 * time.Minute),
				Result:   td.StepResultSuccess,
			},
			"stage-1": {
				Properties: &td.StepProperties{
					Id:     "stage-1",
					Parent: td.StepIDRoot,
					Index:  1,
					Name:   "build-bazel",
				},
				Started:  base,
				Finished: base.Add(2 * time.Minute),
				Result:   td.StepResultSuccess,
			},
		},
	}
	disp, err := TaskDriverForDisplay(run)
	require.NoError(t, err)
	require.NotNil(t, disp.StepDisplay)
	assert.Equal(t, td.StepIDRoot, disp.Id)
	assert.Equal(t, "Build Foo", disp.Name)
	assert.Equal(t, base, disp.Started)
	assert.Equal(t, base.Add(6*time.Minute), disp.Finished)
	assert.Equal(t, td.StepResultSuccess, disp.Result)
	require.Len(t, disp.Steps, 2)
	assert.Equal(t, "stage-1", disp.Steps[0].Id)
	assert.Equal(t, "stage-2", disp.Steps[1].Id)
}

func TestTaskDriverForDisplay_SyntheticRootStates(t *testing.T) {
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	t.Run("in-progress child keeps root in progress with nested sub-steps", func(t *testing.T) {
		run := &db.TaskDriverRun{
			TaskId: "louhi-exec-2",
			Steps: map[string]*db.Step{
				"stage-1": {
					Properties: &td.StepProperties{Id: "stage-1", Parent: td.StepIDRoot, Index: 1, Name: "build-bazel"},
					Started:    base,
					Finished:   base.Add(time.Minute),
					Result:     td.StepResultSuccess,
				},
				"stage-1-sub": {
					Properties: &td.StepProperties{Id: "stage-1-sub", Parent: "stage-1", Index: 2, Name: "Clone"},
					Started:    base.Add(10 * time.Second),
					Finished:   base.Add(20 * time.Second),
					Result:     td.StepResultSuccess,
				},
				"stage-2": {
					Properties: &td.StepProperties{Id: "stage-2", Parent: td.StepIDRoot, Index: 1, Name: "update-references"},
					Started:    base.Add(2 * time.Minute),
				},
			},
		}
		disp, err := TaskDriverForDisplay(run)
		require.NoError(t, err)
		require.NotNil(t, disp.StepDisplay)
		assert.Equal(t, "louhi-exec-2", disp.Name)
		assert.Equal(t, base, disp.Started)
		assert.True(t, disp.Finished.IsZero())
		assert.Equal(t, td.StepResult(""), disp.Result)
		require.Len(t, disp.Steps, 2)
		assert.Equal(t, "stage-1", disp.Steps[0].Id)
		require.Len(t, disp.Steps[0].Steps, 1)
		assert.Equal(t, "stage-1-sub", disp.Steps[0].Steps[0].Id)
		assert.Equal(t, "stage-2", disp.Steps[1].Id)
	})

	t.Run("exception takes precedence over failure and success", func(t *testing.T) {
		run := &db.TaskDriverRun{
			TaskId: "louhi-exec-3",
			Steps: map[string]*db.Step{
				"stage-1": {
					Properties: &td.StepProperties{Id: "stage-1", Parent: td.StepIDRoot, Name: "s1"},
					Started:    base,
					Finished:   base.Add(time.Minute),
					Result:     td.StepResultFailure,
				},
				"stage-2": {
					Properties: &td.StepProperties{Id: "stage-2", Parent: td.StepIDRoot, Name: "s2"},
					Started:    base.Add(2 * time.Minute),
					Finished:   base.Add(3 * time.Minute),
					Result:     td.StepResultException,
				},
			},
		}
		disp, err := TaskDriverForDisplay(run)
		require.NoError(t, err)
		require.NotNil(t, disp.StepDisplay)
		assert.Equal(t, td.StepResultException, disp.Result)
		assert.Equal(t, base.Add(3*time.Minute), disp.Finished)
	})

	t.Run("failure takes precedence over success", func(t *testing.T) {
		run := &db.TaskDriverRun{
			TaskId: "louhi-exec-4",
			Steps: map[string]*db.Step{
				"stage-1": {
					Properties: &td.StepProperties{Id: "stage-1", Parent: td.StepIDRoot, Name: "s1"},
					Started:    base,
					Finished:   base.Add(time.Minute),
					Result:     td.StepResultSuccess,
				},
				"stage-2": {
					Properties: &td.StepProperties{Id: "stage-2", Parent: td.StepIDRoot, Name: "s2"},
					Started:    base.Add(2 * time.Minute),
					Finished:   base.Add(3 * time.Minute),
					Result:     td.StepResultFailure,
				},
			},
		}
		disp, err := TaskDriverForDisplay(run)
		require.NoError(t, err)
		require.NotNil(t, disp.StepDisplay)
		assert.Equal(t, td.StepResultFailure, disp.Result)
		assert.Equal(t, base.Add(3*time.Minute), disp.Finished)
	})

	t.Run("failed child without finished timestamp keeps root unfinished", func(t *testing.T) {
		run := &db.TaskDriverRun{
			TaskId: "louhi-exec-5",
			Steps: map[string]*db.Step{
				"stage-1": {
					Properties: &td.StepProperties{Id: "stage-1", Parent: td.StepIDRoot, Name: "s1"},
					Started:    base,
					Finished:   base.Add(time.Minute),
					Result:     td.StepResultSuccess,
				},
				"stage-2": {
					Properties: &td.StepProperties{Id: "stage-2", Parent: td.StepIDRoot, Name: "s2"},
					Started:    base.Add(2 * time.Minute),
					Result:     td.StepResultFailure,
				},
			},
		}
		disp, err := TaskDriverForDisplay(run)
		require.NoError(t, err)
		require.NotNil(t, disp.StepDisplay)
		assert.Equal(t, td.StepResultFailure, disp.Result)
		assert.Equal(t, base, disp.Started)
		assert.True(t, disp.Finished.IsZero())
	})

	t.Run("failed child with in-progress sibling keeps root failed and unfinished", func(t *testing.T) {
		run := &db.TaskDriverRun{
			TaskId: "louhi-exec-6",
			Steps: map[string]*db.Step{
				"stage-1": {
					Properties: &td.StepProperties{Id: "stage-1", Parent: td.StepIDRoot, Name: "s1"},
					Started:    base,
					Finished:   base.Add(time.Minute),
					Result:     td.StepResultFailure,
				},
				"stage-2": {
					Properties: &td.StepProperties{Id: "stage-2", Parent: td.StepIDRoot, Name: "s2"},
					Started:    base.Add(2 * time.Minute),
				},
			},
		}
		disp, err := TaskDriverForDisplay(run)
		require.NoError(t, err)
		require.NotNil(t, disp.StepDisplay)
		assert.Equal(t, td.StepResultFailure, disp.Result)
		assert.Equal(t, base, disp.Started)
		assert.True(t, disp.Finished.IsZero())
	})

	t.Run("orphaned steps without root parent leave StepDisplay nil", func(t *testing.T) {
		run := &db.TaskDriverRun{
			TaskId: "task-orphan",
			Steps: map[string]*db.Step{
				"orphan": {
					Properties: &td.StepProperties{Id: "orphan", Parent: "missing-parent", Name: "orphan"},
					Started:    base,
				},
			},
		}
		disp, err := TaskDriverForDisplay(run)
		require.NoError(t, err)
		assert.Nil(t, disp.StepDisplay)
	})
}
