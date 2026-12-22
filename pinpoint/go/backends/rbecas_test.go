// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package backends

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	rbeclient "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"go.skia.org/infra/go/skerr"
)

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

func newFakeRBEClient(ctx context.Context, instance string) (*rbeclient.Client, *fakeGrpcClientConn, error) {
	conn := &fakeGrpcClientConn{}
	cl, err := rbeclient.NewClientFromConnection(ctx, instance, conn, conn, rbeclient.StartupCapabilities(false))
	if err != nil {
		return nil, nil, skerr.Wrap(err)
	}
	return cl, conn, nil
}

func TestDialRBECASInstance_AllowedInstance_DialsOnlyRequestedInstance(t *testing.T) {
	const target = "projects/chrome-swarming/instances/default_instance"
	var dialed []string
	var createdConn *fakeGrpcClientConn

	cl, err := dialRBECASInstance(
		context.Background(),
		target,
		func(ctx context.Context, casInstance string) (*rbeclient.Client, error) {
			dialed = append(dialed, casInstance)
			c, conn, err := newFakeRBEClient(ctx, casInstance)
			if err != nil {
				return nil, err
			}
			createdConn = conn
			return c, nil
		},
	)

	require.NoError(t, err)
	require.NotNil(t, cl)
	assert.Equal(t, []string{target}, dialed)
	assert.Zero(t, createdConn.closeCount.Load())

	require.NoError(t, cl.Close())
	assert.Equal(t, int32(1), createdConn.closeCount.Load())
}

func TestDialRBECASInstance_DisallowedInstance_ReturnsErrorWithoutDialing(t *testing.T) {
	const disallowed = "projects/unknown-swarming/instances/default_instance"

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cl, err := DialRBECASInstance(ctx, disallowed)
	require.ErrorContains(t, err, "not within the set of allowed instances")
	require.NotErrorIs(t, err, context.Canceled)
	assert.Nil(t, cl)
}

func TestDialRBECASInstance_FailureReturningClientAndError_ClosesClient(t *testing.T) {
	const target = "projects/chrome-swarming/instances/default_instance"
	var createdConn *fakeGrpcClientConn

	cl, err := dialRBECASInstance(
		context.Background(),
		target,
		func(ctx context.Context, casInstance string) (*rbeclient.Client, error) {
			c, conn, err := newFakeRBEClient(ctx, casInstance)
			if err != nil {
				return nil, err
			}
			createdConn = conn
			return c, errors.New("partial init error")
		},
	)

	require.ErrorContains(t, err, "partial init error")
	assert.Nil(t, cl)
	require.NotNil(t, createdConn)
	assert.Equal(t, int32(1), createdConn.closeCount.Load())
}
