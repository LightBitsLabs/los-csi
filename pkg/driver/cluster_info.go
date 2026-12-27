// Copyright (C) 2016--2020 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lightbitslabs/los-csi/pkg/lb"
)

// volClusterInfo returns the info of the LB cluster that holds volume `vid`:
// its subsystem NQN and the endpoints a node connects to.
//
// an LB cluster describes itself, so against one this is the plain
// GetClusterInfo() call it always was. Lightbits ICM serves the volumes of
// several clusters through one management endpoint and has no cluster of its
// own to describe: it refuses that call with InvalidArgument and wants the
// cluster named. it reports the cluster on each volume, so the volume is
// looked up and the call repeated for its cluster. hence, two volumes with
// the same management endpoint can yield different cluster infos.
func volClusterInfo(ctx context.Context, clnt lb.Client, vid lbResourceID) (*lb.ClusterInfo, error) {
	ci, _, err := volClusterInfoShared(ctx, clnt, vid)
	return ci, err
}

// volClusterInfoShared is volClusterInfo() that also tells if the info is
// `shared` by every volume of the management endpoint of `vid`, as it is
// when the endpoint is an LB cluster. if it isn't, the info must be fetched
// for each volume.
func volClusterInfoShared(
	ctx context.Context, clnt lb.Client, vid lbResourceID,
) (ci *lb.ClusterInfo, shared bool, err error) {
	ci, err = clnt.GetClusterInfo(ctx, "")
	if status.Code(err) != codes.InvalidArgument {
		return ci, true, err
	}

	vol, volErr := clnt.GetVolume(ctx, vid.uuid, vid.projName)
	if volErr != nil {
		return nil, false, volErr
	}
	if vol.ClusterID == "" {
		// not ICM after all: report what the endpoint had to say.
		return nil, false, err
	}
	ci, err = clnt.GetClusterInfo(ctx, vol.ClusterID)
	return ci, false, err
}
