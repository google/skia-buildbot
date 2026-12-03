// Copyright 2017 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package db

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.skia.org/infra/go/deepequal/assertdeep"
	"go.skia.org/infra/task_scheduler/go/types"
)

func TestJobSearch(t *testing.T) {

	now := time.Now()

	j := types.MakeFullJob(now)
	j.Name = "Build-Win-Clang-x86_64-Debug-Vulkan"

	emptyParams := func() *JobSearchParams {
		start := now.Add(-1 * time.Hour)
		end := now.Add(1 * time.Hour)
		return &JobSearchParams{
			TimeStart: &start,
			TimeEnd:   &end,
		}
	}
	stringPtr := func(s string) *string {
		rv := new(string)
		*rv = s
		return rv
	}
	intPtr := func(i int64) *int64 {
		rv := new(int64)
		*rv = i
		return rv
	}
	boolPtr := func(b bool) *bool {
		rv := new(bool)
		*rv = b
		return rv
	}
	timePtr := func(ts time.Time) *time.Time {
		rv := new(time.Time)
		*rv = ts
		return rv
	}
	matchParams := func() *JobSearchParams {
		return &JobSearchParams{
			Issue:              stringPtr(j.Issue),
			Patchset:           stringPtr(j.Patchset),
			Repo:               stringPtr(j.Repo),
			Revision:           stringPtr(j.Revision),
			BuildbucketBuildID: intPtr(j.BuildbucketBuildId),
			IsForce:            boolPtr(j.IsForce),
			Name:               stringPtr(j.Name),
			Status:             (*types.JobStatus)(stringPtr(string(j.Status))),
			TimeStart:          timePtr(now.Add(-1 * time.Hour)),
			TimeEnd:            timePtr(now.Add(1 * time.Hour)),
		}
	}

	checkMatches := func(p *JobSearchParams) {
		jobs := FilterJobs([]*types.Job{j}, p)
		assert.Equal(t, 1, len(jobs))
		assertdeep.Equal(t, j, jobs[0])
	}
	checkNoMatch := func(p *JobSearchParams) {
		jobs := FilterJobs([]*types.Job{j}, p)
		assert.Equal(t, 0, len(jobs))
	}

	// Both emptyParams and matchParams should match.
	checkMatches(matchParams())
	checkMatches(emptyParams())
	checkMatches(&JobSearchParams{})

	// Check each individual parameter.

	// Issue
	p := emptyParams()
	p.Issue = stringPtr(j.Issue)
	checkMatches(p)
	p = matchParams()
	p.Issue = stringPtr("bogus")
	checkNoMatch(p)

	// Patchset
	p = emptyParams()
	p.Patchset = stringPtr(j.Patchset)
	checkMatches(p)
	p = matchParams()
	p.Patchset = stringPtr("bogus")
	checkNoMatch(p)

	// Repo
	p = emptyParams()
	p.Repo = stringPtr(j.Repo)
	checkMatches(p)
	p = matchParams()
	p.Repo = stringPtr("bogus")
	checkNoMatch(p)

	// Revision
	p = emptyParams()
	p.Revision = stringPtr(j.Revision)
	checkMatches(p)
	p = matchParams()
	p.Revision = stringPtr("bogus")
	checkNoMatch(p)

	// BuildbucketBuildId
	p = emptyParams()
	p.BuildbucketBuildID = intPtr(j.BuildbucketBuildId)
	checkMatches(p)
	p = matchParams()
	p.BuildbucketBuildID = intPtr(999991)
	checkNoMatch(p)

	// IsForce
	p = emptyParams()
	testIsForce := new(bool)
	*testIsForce = j.IsForce
	p.IsForce = testIsForce
	checkMatches(p)
	p = matchParams()
	*testIsForce = false
	p.IsForce = testIsForce
	checkNoMatch(p)

	// Name
	p = emptyParams()
	p.Name = stringPtr(j.Name)
	checkMatches(p)
	p = matchParams()
	p.Name = stringPtr("bogus")
	checkNoMatch(p)
	p = matchParams()
	p.Name = stringPtr("^T.*")
	checkNoMatch(p)
	p.Name = stringPtr("(((")
	checkNoMatch(p)

	// Status
	p = emptyParams()
	p.Status = (*types.JobStatus)(stringPtr(string(j.Status)))
	checkMatches(p)
	p = matchParams()
	p.Status = (*types.JobStatus)(stringPtr("bogus"))
	checkNoMatch(p)

	// Check time periods.

	// Inclusive TimeStart.
	p = matchParams()
	p.TimeStart = timePtr(j.Created)
	checkMatches(p)

	// j.Created just before p.TimeStart.
	p.TimeStart = timePtr(j.Created.Add(time.Millisecond))
	checkNoMatch(p)

	// Non-inclusive TimeEnd.
	p = matchParams()
	p.TimeEnd = timePtr(j.Created)
	checkNoMatch(p)

	// j.Created Just before TimeEnd.
	p.TimeEnd = timePtr(j.Created.Add(time.Millisecond))
	checkMatches(p)
}

func TestJobSearchParamsJson(t *testing.T) {

	decode := func(j string) *JobSearchParams {
		var rv JobSearchParams
		assert.NoError(t, json.Unmarshal([]byte(j), &rv))
		return &rv
	}
	testIsForce := new(bool)
	*testIsForce = true
	p := &JobSearchParams{}
	assertdeep.Equal(t, p, decode(`{}`))

	p.IsForce = testIsForce
	assertdeep.Equal(t, p, decode(`{"is_force": true}`))

	*p.IsForce = false
	assertdeep.Equal(t, p, decode(`{"is_force": false}`))
}

func TestPageToken(t *testing.T) {
	created := time.Date(2026, 11, 25, 12, 34, 56, 789000, time.UTC)
	token := encodePageToken(created, "job-123")
	assert.NotEmpty(t, token)

	gotCreated, gotID, err := decodePageToken(token)
	assert.NoError(t, err)
	assert.Equal(t, created, gotCreated)
	assert.Equal(t, "job-123", gotID)

	for _, bad := range []string{"not-base64!!!", "e30", "eyJpZCI6ImEifQ", "eyJjIjoiMjAyNi0xMS0yNVQxMjozNDo1NloifQ"} {
		_, _, err := decodePageToken(bad)
		assert.ErrorIs(t, err, ErrInvalidPageToken)
	}
}

func TestResolveSearchBounds(t *testing.T) {
	t0 := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	zero := time.Time{}
	limitZero := 0
	limitFive := 5

	// Default limit and unbounded time range (including zero timestamps).
	b, err := ResolveSearchBounds(&zero, &zero, "", nil)
	assert.NoError(t, err)
	assert.Equal(t, SearchBounds{Limit: SearchResultLimit}, b)

	// Explicit limits (including 0 for unlimited).
	b, err = ResolveSearchBounds(nil, nil, "", &limitZero)
	assert.NoError(t, err)
	assert.Equal(t, 0, b.Limit)
	b, err = ResolveSearchBounds(nil, nil, "", &limitFive)
	assert.NoError(t, err)
	assert.Equal(t, 5, b.Limit)

	// Empty interval when TimeStart >= TimeEnd.
	for _, end := range []time.Time{t2, t1} {
		end := end
		b, err = ResolveSearchBounds(&t2, &end, "", nil)
		assert.NoError(t, err)
		assert.True(t, b.Empty)
	}

	// Invalid page token returns ErrInvalidPageToken.
	_, err = ResolveSearchBounds(nil, nil, "not-base64!!!", nil)
	assert.ErrorIs(t, err, ErrInvalidPageToken)

	// Cursor older than TimeStart is past the end of the descending scan.
	b, err = ResolveSearchBounds(&t1, &t3, encodePageToken(t0, "j0"), nil)
	assert.NoError(t, err)
	assert.True(t, b.Empty)

	// Cursor at TimeStart stays active for same-timestamp ID tie-breaking.
	b, err = ResolveSearchBounds(&t1, &t3, encodePageToken(t1, "j1"), nil)
	assert.NoError(t, err)
	assert.False(t, b.Empty)
	assert.True(t, b.UseCursor)
	assert.Equal(t, t1, b.CursorCreated)
	assert.Equal(t, "j1", b.CursorID)

	// Cursor inside [TimeStart, TimeEnd) stays active.
	b, err = ResolveSearchBounds(&t1, &t3, encodePageToken(t2, "j2"), nil)
	assert.NoError(t, err)
	assert.Equal(t, SearchBounds{
		HasStart:      true,
		TimeStart:     t1,
		HasEnd:        true,
		TimeEnd:       t3,
		UseCursor:     true,
		CursorCreated: t2,
		CursorID:      "j2",
		Limit:         SearchResultLimit,
	}, b)

	// Cursor at or after TimeEnd is ahead of the descending window and ignored.
	for _, cursorTs := range []time.Time{t2, t3} {
		b, err = ResolveSearchBounds(&t1, &t2, encodePageToken(cursorTs, "jx"), nil)
		assert.NoError(t, err)
		assert.False(t, b.Empty)
		assert.False(t, b.UseCursor)
		assert.True(t, b.HasEnd)
		assert.Equal(t, t2, b.TimeEnd)
	}
}

func TestPaginateSearchResults(t *testing.T) {
	created := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	items := []string{"c", "b", "a"}
	key := func(id string) (time.Time, string) {
		return created, id
	}

	// With no limit, or no more items than the limit, nothing is dropped and
	// there is no next page.
	for _, limit := range []int{0, 3, 4} {
		got, token := PaginateSearchResults(items, limit, key)
		assert.Equal(t, items, got)
		assert.Empty(t, token)
	}

	// Items beyond the limit are dropped and the token resumes after the last
	// remaining item.
	got, token := PaginateSearchResults(items, 2, key)
	assert.Equal(t, []string{"c", "b"}, got)
	assert.Equal(t, encodePageToken(created, "b"), token)
}
