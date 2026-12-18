// Copyright 2025 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package gerrit_common

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/autoroll/go/revision"
	"go.skia.org/infra/go/gerrit"
	gerrit_testutils "go.skia.org/infra/go/gerrit/testutils"
	"go.skia.org/infra/go/mockhttpclient"
)

func TestGetNotSubmittedReason_IsSubmitted(t *testing.T) {
	test := func(name string, rev *revision.Revision, results ...*gerrit.ChangeInfo) {
		t.Run(name, func(t *testing.T) {
			mockGerrit := gerrit_testutils.NewGerrit(t)
			if len(results) > 0 {
				mockGerrit.MockSearch(results, 0, gerrit.SearchCommit(rev.Id))
			}
			actual, err := GetNotSubmittedReason(t.Context(), rev, mockGerrit.Mock.Client())
			require.NoError(t, err)
			require.Equal(t, "", actual)
			mockGerrit.AssertEmpty()
		})
	}
	test("Merged", &revision.Revision{
		Id: "fake-commit",
		Details: `some commit message

Change-Id: 56789
`,
		URL: strings.Replace(gerrit_testutils.FakeGerritURL, "-review", "", 1),
	}, &gerrit.ChangeInfo{
		Issue:    56789,
		ChangeId: "56789",
		Status:   gerrit.ChangeStatusMerged,
	})

	test("Ambiguous", &revision.Revision{
		Id: "fake-commit",
		Details: `some commit message

Change-Id: 56789
`,
		URL: strings.Replace(gerrit_testutils.FakeGerritURL, "-review", "", 1),
	}, &gerrit.ChangeInfo{
		Issue:    23238732,
		ChangeId: "wrong one",
		Status:   gerrit.ChangeStatusMerged,
	}, &gerrit.ChangeInfo{
		Issue:    56789,
		ChangeId: "56789",
		Status:   gerrit.ChangeStatusMerged,
	})

}

func TestGetNotSubmittedReason_NotSubmitted(t *testing.T) {
	test := func(name, expect string, rev *revision.Revision, results ...*gerrit.ChangeInfo) {
		t.Run(name, func(t *testing.T) {
			mockGerrit := gerrit_testutils.NewGerrit(t)
			if len(results) > 0 {
				mockGerrit.MockSearch(results, 0, gerrit.SearchCommit(rev.Id))
			}
			actual, err := GetNotSubmittedReason(t.Context(), rev, mockGerrit.Mock.Client())
			require.NoError(t, err)
			require.Equal(t, expect, actual)
			mockGerrit.AssertEmpty()
		})
	}
	test("Not a Gerrit change", "Revision is not a Gerrit change; cannot verify that it has been reviewed and submitted", &revision.Revision{
		Id:      "fake-commit",
		Details: "some commit message with no footers",
	})

	test("Not merged", fmt.Sprintf("CL %s/c/12345 is not merged", gerrit_testutils.FakeGerritURL), &revision.Revision{
		Id: "fake-commit",
		Details: `some commit message

Change-Id: 12345
`,
		URL: strings.Replace(gerrit_testutils.FakeGerritURL, "-review", "", 1),
	}, &gerrit.ChangeInfo{
		Issue:    12345,
		ChangeId: "12345",
	})
}

func TestGetNotSubmittedReason_NotInSearchButFound_Success(t *testing.T) {
	mockGerrit := gerrit_testutils.NewGerrit(t)
	rev := &revision.Revision{
		Id: "fake-commit",
		Details: `some commit message

Change-Id: 56789
`,
		URL: strings.Replace(gerrit_testutils.FakeGerritURL, "-review", "", 1),
	}
	results := []*gerrit.ChangeInfo{
		{
			Issue:    23238732,
			ChangeId: "wrong one",
			Status:   gerrit.ChangeStatusMerged,
		},
		{
			Issue:    3782378,
			ChangeId: "also wrong",
			Status:   gerrit.ChangeStatusMerged,
		},
	}
	mockGerrit.MockSearch(results, 0, gerrit.SearchCommit(rev.Id))
	mockGerrit.MockGetIssueProperties(&gerrit.ChangeInfo{
		Issue:    56789,
		ChangeId: "56789",
		Status:   gerrit.ChangeStatusMerged,
	})

	actual, err := GetNotSubmittedReason(context.Background(), rev, mockGerrit.Mock.Client())
	require.NoError(t, err)
	require.Equal(t, "", actual)
	mockGerrit.AssertEmpty()
}

func TestGetNotSubmittedReason_NotInSearchNotFound_Returns404(t *testing.T) {
	mockGerrit := gerrit_testutils.NewGerrit(t)
	rev := &revision.Revision{
		Id: "fake-commit",
		Details: `some commit message

Change-Id: 56789
`,
		URL: strings.Replace(gerrit_testutils.FakeGerritURL, "-review", "", 1),
	}
	results := []*gerrit.ChangeInfo{
		{
			Issue:    23238732,
			ChangeId: "wrong one",
			Status:   gerrit.ChangeStatusMerged,
		},
		{
			Issue:    3782378,
			ChangeId: "also wrong",
			Status:   gerrit.ChangeStatusMerged,
		},
	}
	mockGerrit.MockSearch(results, 0, gerrit.SearchCommit(rev.Id))
	url := gerrit_testutils.FakeGerritURL + "/a" + fmt.Sprintf(gerrit.URLTmplChange, "56789")
	mockGerrit.Mock.MockOnce(url, mockhttpclient.MockGetError("404 change not found", 404))

	actual, err := GetNotSubmittedReason(context.Background(), rev, mockGerrit.Mock.Client())
	require.NoError(t, err)
	require.Equal(t, "failed to retrieve Gerrit CL for change ID \"56789\"", actual)
	mockGerrit.AssertEmpty()
}

func TestCommitURLToGerritURL(t *testing.T) {
	test := func(inp, expect string) {
		actual, err := commitURLToGerritURL(inp)
		require.NoError(t, err)
		require.Equal(t, expect, actual)
	}
	test("https://skia.googlesource.com/skia.git/+show/16fe2a7fa5c404b7dac7bc83e28cb8fd9a1cc42e", "https://skia-review.googlesource.com")
}

func TestSetChangeLabels_AbandonsOnSetReviewError(t *testing.T) {
	newCI := func() *gerrit.ChangeInfo {
		return &gerrit.ChangeInfo{
			Project: "test-project",
			Issue:   123,
			Patchsets: []*gerrit.Revision{
				{ID: "ps1", Number: 1},
				{ID: "ps2", Number: 2},
			},
			Revisions: map[string]*gerrit.Revision{
				"ps1": {ID: "ps1", Number: 1},
				"ps2": {ID: "ps2", Number: 2},
			},
		}
	}
	const reviewURL = gerrit_testutils.FakeGerritURL + "/a/changes/test-project~123/revisions/2/review"
	const abandonURL = gerrit_testutils.FakeGerritURL + "/a/changes/test-project~123/abandon"
	abandonReq := []byte(`{"message":"Failed to set review."}`)

	t.Run("abandon succeeds", func(t *testing.T) {
		mockGerrit := gerrit_testutils.NewGerrit(t)
		ci := newCI()
		_, reviewReq := mockGerrit.MakePostRequest(ci, "", gerrit.MergeLabels(mockGerrit.Gerrit.Config().SelfApproveLabels, mockGerrit.Gerrit.Config().SetCqLabels), []string{"reviewer@example.com"})
		mockGerrit.Mock.MockOnce(reviewURL, mockhttpclient.MockPostError("application/json", reviewReq, "cannot post review on edit", http.StatusConflict))
		mockGerrit.Mock.MockOnce(abandonURL, mockhttpclient.MockPostDialogue("application/json", abandonReq, []byte("")))

		err := SetChangeLabels(t.Context(), mockGerrit.Gerrit, ci, []string{"reviewer@example.com"}, false, false)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to set review")
		require.NotContains(t, err.Error(), "failed to abandon")
		mockGerrit.AssertEmpty()
	})

	t.Run("abandon also fails", func(t *testing.T) {
		mockGerrit := gerrit_testutils.NewGerrit(t)
		ci := newCI()
		_, reviewReq := mockGerrit.MakePostRequest(ci, "", gerrit.MergeLabels(mockGerrit.Gerrit.Config().SelfApproveLabels, mockGerrit.Gerrit.Config().SetCqLabels), []string{"reviewer@example.com"})
		mockGerrit.Mock.MockOnce(reviewURL, mockhttpclient.MockPostError("application/json", reviewReq, "cannot post review on edit", http.StatusConflict))
		mockGerrit.Mock.MockOnce(abandonURL, mockhttpclient.MockPostError("application/json", abandonReq, "internal error", http.StatusInternalServerError))

		err := SetChangeLabels(t.Context(), mockGerrit.Gerrit, ci, []string{"reviewer@example.com"}, false, false)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to set review and failed to abandon")
		mockGerrit.AssertEmpty()
	})

	t.Run("abandons even when context is cancelled", func(t *testing.T) {
		var abandonPaths []string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			abandonPaths = append(abandonPaths, r.URL.EscapedPath())
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		g, err := gerrit.NewGerritWithConfig(gerrit.ConfigChromium, ts.URL, ts.Client())
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err = SetChangeLabels(ctx, g, newCI(), []string{"reviewer@example.com"}, false, false)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, []string{"/a/changes/test-project~123/abandon"}, abandonPaths)

		wipCI := newCI()
		wipCI.WorkInProgress = true
		err = UnsetWIP(ctx, g, wipCI, 0)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, []string{"/a/changes/test-project~123/abandon", "/a/changes/test-project~123/abandon"}, abandonPaths)
	})
}

func TestSetChangeLabels_IgnoreAutomaticAttentionSetRules(t *testing.T) {
	for _, ignoreAutoAttention := range []bool{false, true} {
		t.Run(fmt.Sprintf("ignore=%v", ignoreAutoAttention), func(t *testing.T) {
			var gotBody map[string]interface{}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "/a/changes/myProject~12345/revisions/1/review", r.URL.Path)
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(body, &gotBody))
				w.WriteHeader(http.StatusOK)
				_, err = fmt.Fprintln(w, ")]}'\n{}")
				require.NoError(t, err)
			}))
			defer ts.Close()

			cfg := *gerrit.ConfigChromiumBotCommit
			cfg.IgnoreAutomaticAttentionSetRules = ignoreAutoAttention
			g, err := gerrit.NewGerritWithConfig(&cfg, ts.URL, ts.Client())
			require.NoError(t, err)

			ci := &gerrit.ChangeInfo{
				Project:   "myProject",
				Issue:     12345,
				Patchsets: []*gerrit.Revision{{ID: "ps1", Number: 1}},
			}
			err = SetChangeLabels(context.Background(), g, ci, []string{"reviewer@google.com"}, false, false)
			require.NoError(t, err)
			if ignoreAutoAttention {
				require.Equal(t, true, gotBody["ignore_automatic_attention_set_rules"])
			} else {
				_, ok := gotBody["ignore_automatic_attention_set_rules"]
				require.False(t, ok)
			}
		})
	}
}
