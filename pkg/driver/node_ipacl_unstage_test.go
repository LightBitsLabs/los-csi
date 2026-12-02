// Copyright (C) 2016--2020 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	guuid "github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mountutils "k8s.io/mount-utils"

	"github.com/lightbitslabs/los-csi/pkg/driver/backend"
)

// detachBackend fails Detach() with `st`; any other backend call panics.
type detachBackend struct {
	backend.Backend
	st *status.Status
}

func (b detachBackend) Detach(context.Context, guuid.UUID) *status.Status {
	return b.st
}

func TestNodeUnstageIPAclVol(t *testing.T) {
	testCases := []struct {
		name        string
		detach      *status.Status
		entryIsDir  bool
		wantCode    codes.Code
		wantTracked bool
	}{
		{
			name:     "unstage removes the tracked volume and its saved entry",
			wantCode: codes.OK,
		},
		{
			name:        "failed detach keeps the volume tracked for the retry",
			detach:      status.New(codes.Internal, "detach failed"),
			wantCode:    codes.Internal,
			wantTracked: true,
		},
		{
			name:       "unstage fails while the saved entry can not be removed",
			entryIsDir: true,
			wantCode:   codes.Unknown,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Driver{
				log:     logrus.NewEntry(logrus.New()),
				be:      detachBackend{st: tc.detach},
				mounter: &mountutils.SafeFormatAndMount{Interface: mountutils.NewFakeMounter(nil)},
			}
			d.ipACLVols.dir = filepath.Join(t.TempDir(), "ipacl")
			vid := mkRecheckVid(t, "10.0.0.1:443")
			require.NoError(t, d.ipACLVols.track(vid, "jwt", []string{"10.0.0.9"}))
			entry := d.ipACLVols.statePath(vid.uuid)
			if tc.entryIsDir {
				require.NoError(t, os.Remove(entry))
				require.NoError(t, os.MkdirAll(filepath.Join(entry, "busy"), 0o700))
			}

			_, err := d.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
				VolumeId:          vid.String(),
				StagingTargetPath: t.TempDir(),
			})

			require.Equal(t, tc.wantCode, status.Code(err), "got: %v", err)
			if tc.wantTracked {
				require.Len(t, d.ipACLVols.list(), 1)
				require.FileExists(t, entry)
				return
			}
			require.Empty(t, d.ipACLVols.list())
			if !tc.entryIsDir {
				require.NoFileExists(t, entry)
			}
		})
	}
}
