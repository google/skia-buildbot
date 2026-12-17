// Copyright 2023 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package backends

import (
	"context"

	"go.opencensus.io/plugin/ochttp"
	"go.skia.org/infra/go/skerr"
	swarmingv2 "go.skia.org/infra/go/swarming/v2"
)

const (
	swarmingServiceAddress = "chrome-swarming.appspot.com:443"
)

func DialSwarming(ctx context.Context) (swarmingv2.SwarmingV2Client, error) {
	prpcClient, err := swarmingv2.DefaultPRPCClient(ctx, swarmingServiceAddress)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	prpcClient.C.Transport = &ochttp.Transport{
		Base: prpcClient.C.Transport,
	}
	return swarmingv2.NewClient(prpcClient), nil
}
