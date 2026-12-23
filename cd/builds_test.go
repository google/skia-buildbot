// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package cd_test

import (
	_ "embed"
	"testing"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/cd/go/build_config"
)

//go:embed builds.yaml
var buildsYAML []byte

func TestBuildsYAML_IsValid(t *testing.T) {
	_, err := build_config.Parse(buildsYAML)
	require.NoError(t, err)
}
