// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package louhi

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFlowExecution_Finished(t *testing.T) {
	assert.False(t, (&FlowExecution{Result: FlowResultUnknown}).Finished())
	assert.False(t, (&FlowExecution{Result: FlowResultPending}).Finished())
	assert.True(t, (&FlowExecution{Result: FlowResultSuccess}).Finished())
	assert.True(t, (&FlowExecution{Result: FlowResultFailure}).Finished())
}

func TestSkiaCDStartedBy(t *testing.T) {
	formatted := FormatSkiaCDStartedBy("abc-123")
	assert.Equal(t, "skia-cd:abc-123", formatted)

	id, ok := ParseSkiaCDStartedBy(formatted)
	assert.True(t, ok)
	assert.Equal(t, "abc-123", id)

	for _, s := range []string{"", "Louhi", "skia-cd:", "other:abc-123"} {
		id, ok := ParseSkiaCDStartedBy(s)
		assert.False(t, ok, "expected false for %q", s)
		assert.Empty(t, id)
	}
}
