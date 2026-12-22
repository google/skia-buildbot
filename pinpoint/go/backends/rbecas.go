// Copyright 2023 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package backends

// TODO(seanmccullough): consolidate whatever we can with skia's existing RBE-CAS client library
// code in buildbot/go/cas, after we have the rest cabe's analyzer logic moved into this repo.

import (
	"context"
	"slices"

	"google.golang.org/grpc"

	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/util"

	rbeclient "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
)

const (
	rbeServiceAddress = "remotebuildexecution.googleapis.com:443"
)

var casInstances = []string{
	"projects/chrome-swarming/instances/default_instance",
	"projects/chromium-swarm/instances/default_instance",
	"projects/omnibot-swarming-server/instances/default_instance",
}

type rbeClientDialer func(ctx context.Context, casInstance string) (*rbeclient.Client, error)

func isAllowedCASInstance(instance string) bool {
	return slices.Contains(casInstances, instance)
}

func newRBECASDialer(ctx context.Context, dialOpts ...grpc.DialOption) (rbeClientDialer, error) {
	creds, err := outboundGRPCCreds(ctx)
	if err != nil {
		sklog.Errorf("getting grpc creds: %v", err)
		return nil, skerr.Wrap(err)
	}
	dialParams := rbeclient.DialParams{
		Service:               rbeServiceAddress,
		UseApplicationDefault: true,
		DialOpts:              dialOpts,
	}
	perRPCCreds := &rbeclient.PerRPCCreds{
		Creds: *creds,
	}
	return func(ctx context.Context, casInstance string) (*rbeclient.Client, error) {
		return rbeclient.NewClient(ctx, casInstance, dialParams, perRPCCreds)
	}, nil
}

// DialRBECASInstance dials a single RBE-CAS client for the given allowed CAS instance.
// Callers are responsible for calling Close() on the returned client.
func DialRBECASInstance(ctx context.Context, instance string, dialOpts ...grpc.DialOption) (*rbeclient.Client, error) {
	// Validate against the allowlist before fetching OAuth credentials so
	// disallowed instances fail fast without credential or gRPC setup.
	if !isAllowedCASInstance(instance) {
		return nil, skerr.Fmt("swarming instance %s is not within the set of allowed instances", instance)
	}
	dial, err := newRBECASDialer(ctx, dialOpts...)
	if err != nil {
		return nil, err
	}
	return dialRBECASInstance(ctx, instance, dial)
}

func dialRBECASInstance(ctx context.Context, instance string, dial rbeClientDialer) (*rbeclient.Client, error) {
	rbeClient, err := dial(ctx, instance)
	if err != nil {
		if rbeClient != nil {
			util.Close(rbeClient)
		}
		return nil, skerr.Wrapf(err, "dialing RBE-CAS instance %q", instance)
	}
	return rbeClient, nil
}
