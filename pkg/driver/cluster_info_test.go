// Copyright (C) 2016--2020 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"testing"

	guuid "github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lightbitslabs/los-csi/pkg/lb"
)

// what Lightbits ICM answers to a GetClusterInfo() that names no cluster.
var errICMNoClusterID = status.Error(codes.InvalidArgument,
	"bad value of 'clusterId': missing; pass the UUID of an attached cluster")

func TestVolClusterInfo(t *testing.T) {
	const clusterID = "01a2b6b9-3200-7e2b-a227-7fd8bb0377af"
	noCI := (*lb.ClusterInfo)(nil)
	noVol := (*lb.Volume)(nil)
	own := &lb.ClusterInfo{SubsysNQN: "nqn.own"}
	held := &lb.ClusterInfo{SubsysNQN: "nqn.held"}
	notFound := status.Error(codes.NotFound, "no such volume")
	down := status.Error(codes.Unavailable, "down")

	testCases := []struct {
		name       string
		ownErr     error // of the call that names no cluster.
		vol        *lb.Volume
		volErr     error
		heldErr    error // of the call that names the cluster of the volume.
		want       *lb.ClusterInfo
		wantShared bool
		wantErr    error
	}{
		{
			name:       "LB cluster describes itself, the volume is not looked up",
			want:       own,
			wantShared: true,
		},
		{
			name:       "LB cluster error is passed on, the volume is not looked up",
			ownErr:     down,
			wantShared: true,
			wantErr:    down,
		},
		{
			name:   "ICM is asked for the cluster the volume reports",
			ownErr: errICMNoClusterID,
			vol:    &lb.Volume{ClusterID: clusterID},
			want:   held,
		},
		{
			name:    "ICM: missing volume",
			ownErr:  errICMNoClusterID,
			vol:     noVol,
			volErr:  notFound,
			wantErr: notFound,
		},
		{
			name:    "ICM: cluster of the volume not reported yet",
			ownErr:  errICMNoClusterID,
			vol:     &lb.Volume{ClusterID: clusterID},
			heldErr: down,
			wantErr: down,
		},
		{
			name:    "refusal of an endpoint that reports no cluster on the volume is passed on",
			ownErr:  errICMNoClusterID,
			vol:     &lb.Volume{},
			wantErr: errICMNoClusterID,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vid := lbResourceID{uuid: guuid.New(), projName: "proj"}
			clnt := &ClientMock{}
			if tc.ownErr != nil {
				clnt.On("GetClusterInfo", mock.Anything, "").Return(noCI, tc.ownErr).Once()
			} else {
				clnt.On("GetClusterInfo", mock.Anything, "").Return(own, nil).Once()
			}
			if tc.vol != nil || tc.volErr != nil {
				clnt.On("GetVolume", mock.Anything, vid.uuid, vid.projName).
					Return(tc.vol, tc.volErr).Once()
			}
			if tc.heldErr != nil {
				clnt.On("GetClusterInfo", mock.Anything, clusterID).Return(noCI, tc.heldErr).Once()
			} else if tc.want == held {
				clnt.On("GetClusterInfo", mock.Anything, clusterID).Return(held, nil).Once()
			}

			ci, shared, err := volClusterInfoShared(context.Background(), clnt, vid)
			require.Equal(t, tc.wantErr, err)
			require.Equal(t, tc.wantShared, shared)
			if tc.wantErr == nil {
				require.Equal(t, tc.want, ci)
			}
			clnt.AssertExpectations(t)
		})
	}
}
