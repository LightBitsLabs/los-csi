// Copyright (C) 2016--2020 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"testing"
	"time"

	guuid "github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/lightbitslabs/los-csi/pkg/lb"
	"github.com/lightbitslabs/los-csi/pkg/util/endpoint"
	"github.com/lightbitslabs/los-csi/pkg/util/strlist"
)

// the route lookup toward a loopback target always picks this source.
const loopbackAddr = "127.0.0.1"

func mkRecheckVid(t *testing.T, mgmtEP string) lbResourceID {
	eps, err := endpoint.ParseCSV(mgmtEP)
	require.NoError(t, err)
	return lbResourceID{mgmtEPs: eps, uuid: guuid.New(), projName: "proj", scheme: "grpcs", ipACL: true}
}

func mkRecheckDriver(clnt *ClientMock) *Driver {
	d := &Driver{log: logrus.NewEntry(logrus.New())}
	d.lbclients = lb.NewClientPoolWithOptions(
		func(context.Context, endpoint.Slice, string) (lb.Client, error) { return clnt, nil },
		poolOpts,
	)
	return d
}

func mkRecheckClient(ep string) *ClientMock {
	clnt := &ClientMock{}
	clnt.On("ID").Return("recheck").Maybe()
	clnt.On("Targets").Return(ep).Maybe()
	clnt.On("Close").Return().Maybe()
	clnt.On("RemoteOk", mock.Anything).Return(nil).Maybe()
	clnt.On("GetClusterInfo", mock.Anything, "").
		Return(&lb.ClusterInfo{NvmeEndpoints: []string{loopbackAddr + ":4420"}}, nil).Once()
	return clnt
}

// onUpdateVolume runs the update hook against a volume with IP-ACL `cur`,
// and stores the update it asks for in `got`.
func onUpdateVolume(clnt *ClientMock, vid lbResourceID, cur []string, err error, got **lb.VolumeUpdate) {
	clnt.On("UpdateVolume", mock.Anything, vid.uuid, vid.projName, mock.Anything).
		Run(func(args mock.Arguments) {
			if err != nil {
				return
			}
			upd, herr := args.Get(3).(lb.VolumeUpdateHook)(&lb.Volume{IPAcl: cur})
			if herr == nil {
				*got = upd
			}
		}).
		Return(&lb.Volume{}, err).Once()
}

func TestIPAclVolListTrack(t *testing.T) {
	var l ipACLVolList
	vid := mkRecheckVid(t, "10.0.0.1:443")

	require.NoError(t, l.track(vid, "jwt1", []string{"10.0.0.5"}))
	require.NoError(t, l.track(vid, "jwt2", nil))
	vols := l.list()
	require.Len(t, vols, 1)
	require.Equal(t, "jwt2", vols[0].jwt)
	require.Equal(t, []string{"10.0.0.5"}, vols[0].addrs, "a retry must keep the enrolled addresses")

	stale := vols[0]
	require.NoError(t, l.track(vid, "jwt3", []string{"10.0.0.6"}))
	l.setAddrs(stale, []string{"10.0.0.7"})
	require.NoError(t, l.drop(stale))
	vols = l.list()
	require.Len(t, vols, 1, "a stale re-check result must not drop a newer entry")
	require.Equal(t, []string{"10.0.0.6"}, vols[0].addrs)

	require.NoError(t, l.untrack(vid.uuid))
	require.Empty(t, l.list())
}

func TestRecheckIPAcl(t *testing.T) {
	testCases := []struct {
		name      string
		enrolled  []string
		cur       []string
		updateErr error
		wantACL   []string
		wantAddrs []string // nil: the volume is no longer tracked.
	}{
		{
			name:      "unchanged addresses need no update",
			enrolled:  []string{loopbackAddr},
			wantAddrs: []string{loopbackAddr},
		},
		{
			name:      "new address replaces the stale one",
			enrolled:  []string{"10.0.0.9"},
			cur:       []string{"10.0.0.9"},
			wantACL:   []string{loopbackAddr},
			wantAddrs: []string{loopbackAddr},
		},
		{
			name:      "addresses of other nodes stay",
			enrolled:  []string{"10.0.0.9"},
			cur:       []string{"10.0.0.8", "10.0.0.9"},
			wantACL:   []string{"10.0.0.8", loopbackAddr},
			wantAddrs: []string{loopbackAddr},
		},
		{
			name:     "ALLOW_NONE after the last detach stops the re-check",
			enrolled: []string{"10.0.0.9"},
			cur:      []string{lb.ACLAllowNone},
		},
		{
			name:      "update error keeps the entry for the next re-check",
			enrolled:  []string{"10.0.0.9"},
			updateErr: status.Error(codes.Unavailable, "down"),
			wantAddrs: []string{"10.0.0.9"},
		},
		{
			name:      "deleted volume stops the re-check",
			enrolled:  []string{"10.0.0.9"},
			updateErr: status.Error(codes.NotFound, "no such volume"),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			vid := mkRecheckVid(t, "127.0.0.1:443")
			clnt := mkRecheckClient("127.0.0.1:443")
			var got *lb.VolumeUpdate
			if !strlist.AreEqual(tc.enrolled, []string{loopbackAddr}) {
				onUpdateVolume(clnt, vid, tc.cur, tc.updateErr, &got)
			}
			d := mkRecheckDriver(clnt)
			require.NoError(t, d.ipACLVols.track(vid, "jwt", tc.enrolled))

			d.recheckIPAcl(context.Background())

			clnt.AssertExpectations(t)
			if tc.wantACL != nil {
				require.NotNil(t, got)
				require.Equal(t, tc.wantACL, got.IPAcl)
			} else {
				require.Nil(t, got, "no IP-ACL update expected")
			}
			vols := d.ipACLVols.list()
			if tc.wantAddrs == nil {
				require.Empty(t, vols)
				return
			}
			require.Len(t, vols, 1)
			require.Equal(t, tc.wantAddrs, vols[0].addrs)
		})
	}
}

func TestRecheckIPAclUnstageWaitsForUpdate(t *testing.T) {
	vid := mkRecheckVid(t, "127.0.0.1:443")
	clnt := mkRecheckClient("127.0.0.1:443")
	inUpdate, release := make(chan struct{}), make(chan struct{})
	clnt.On("UpdateVolume", mock.Anything, vid.uuid, vid.projName, mock.Anything).
		Run(func(mock.Arguments) {
			close(inUpdate)
			<-release
		}).
		Return(&lb.Volume{}, nil).Once()
	d := mkRecheckDriver(clnt)
	require.NoError(t, d.ipACLVols.track(vid, "jwt", []string{"10.0.0.9"}))

	rechecked := make(chan struct{})
	go func() {
		d.recheckIPAcl(context.Background())
		close(rechecked)
	}()
	<-inUpdate
	untracked := make(chan error)
	go func() { untracked <- d.ipACLVols.untrack(vid.uuid) }()
	select {
	case <-untracked:
		t.Fatal("untrack must wait for the update in progress")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-rechecked
	require.NoError(t, <-untracked)
	require.Empty(t, d.ipACLVols.list(), "the update must not track the volume again")

	stale := &ipACLVol{vid: vid, jwt: "jwt", addrs: []string{"10.0.0.9"}}
	d.recheckVolIPAcl(context.Background(), d.log, clnt, stale, []string{loopbackAddr})
	clnt.AssertExpectations(t)
}

func TestRecheckIPAclGlobalJWTFallback(t *testing.T) {
	for _, global := range []string{"global", ""} {
		t.Run("global JWT "+map[bool]string{true: "set", false: "not set"}[global != ""], func(t *testing.T) {
			vid := mkRecheckVid(t, "127.0.0.1:443")
			clnt := mkRecheckClient("127.0.0.1:443")
			clnt.On("UpdateVolume", ctxHasJWT("stage"), vid.uuid, vid.projName, mock.Anything).
				Return((*lb.Volume)(nil), status.Error(codes.PermissionDenied, "token revoked")).Once()
			var got *lb.VolumeUpdate
			if global != "" {
				clnt.On("UpdateVolume", ctxHasJWT(global), vid.uuid, vid.projName, mock.Anything).
					Run(func(args mock.Arguments) {
						got, _ = args.Get(3).(lb.VolumeUpdateHook)(&lb.Volume{IPAcl: []string{"10.0.0.9"}})
					}).
					Return(&lb.Volume{}, nil).Once()
			}
			d := mkRecheckDriver(clnt)
			d.jwt.Store(global)
			require.NoError(t, d.ipACLVols.track(vid, "stage", []string{"10.0.0.9"}))

			d.recheckIPAcl(context.Background())

			clnt.AssertExpectations(t)
			vols := d.ipACLVols.list()
			require.Len(t, vols, 1, "a rejected JWT must not stop the re-check")
			if global == "" {
				require.Nil(t, got)
				require.Equal(t, []string{"10.0.0.9"}, vols[0].addrs)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, []string{loopbackAddr}, vols[0].addrs)
			require.Equal(t, "stage", vols[0].jwt, "the saved JWT stays for the next stage to replace")
		})
	}
}

func TestRecheckIPAclAfterRestartRemovesStaleAddress(t *testing.T) {
	vid := mkRecheckVid(t, "127.0.0.1:443")
	l := mkStoredVolList(t)
	require.NoError(t, l.track(vid, "jwt", []string{"10.0.0.9"}))

	clnt := mkRecheckClient("127.0.0.1:443")
	var got *lb.VolumeUpdate
	onUpdateVolume(clnt, vid, []string{"10.0.0.8", "10.0.0.9"}, nil, &got)
	d := mkRecheckDriver(clnt)
	d.ipACLVols.dir = l.dir
	n, err := d.ipACLVols.load()
	require.NoError(t, err)
	require.Equal(t, 1, n)

	d.recheckIPAcl(context.Background())

	clnt.AssertExpectations(t)
	require.NotNil(t, got)
	require.Equal(t, []string{"10.0.0.8", loopbackAddr}, got.IPAcl)

	restarted := &ipACLVolList{dir: l.dir}
	_, err = restarted.load()
	require.NoError(t, err)
	require.Equal(t, []string{loopbackAddr}, restarted.list()[0].prev, "the new addresses must be saved")
}

func TestRecheckIPAclLoopStartsAtOnce(t *testing.T) {
	vid := mkRecheckVid(t, "127.0.0.1:443")
	clnt := mkRecheckClient("127.0.0.1:443")
	var got *lb.VolumeUpdate
	onUpdateVolume(clnt, vid, []string{"10.0.0.9"}, nil, &got)
	d := mkRecheckDriver(clnt)
	require.NoError(t, d.ipACLVols.track(vid, "jwt", []string{"10.0.0.9"}))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		d.recheckIPAclLoop(ctx)
		close(done)
	}()
	require.Eventually(t, func() bool {
		vols := d.ipACLVols.list()
		return len(vols) == 1 && strlist.AreEqual(vols[0].addrs, []string{loopbackAddr})
	}, ipACLRecheckPeriod/3, 10*time.Millisecond, "the first re-check must not wait for the period")
	cancel()
	<-done
	clnt.AssertExpectations(t)
}

func TestRecheckIPAclOneClusterInfoPerCluster(t *testing.T) {
	clnt := mkRecheckClient("127.0.0.1:443")
	d := mkRecheckDriver(clnt)
	var got1, got2 *lb.VolumeUpdate
	vid1 := mkRecheckVid(t, "127.0.0.1:443")
	vid2 := mkRecheckVid(t, "127.0.0.1:443")
	onUpdateVolume(clnt, vid1, []string{"10.0.0.9"}, nil, &got1)
	onUpdateVolume(clnt, vid2, []string{"10.0.0.8"}, nil, &got2)
	require.NoError(t, d.ipACLVols.track(vid1, "jwt", []string{"10.0.0.9"}))
	require.NoError(t, d.ipACLVols.track(vid2, "jwt", []string{"10.0.0.8"}))

	d.recheckIPAcl(context.Background())

	clnt.AssertExpectations(t)
	require.Equal(t, []string{loopbackAddr}, got1.IPAcl)
	require.Equal(t, []string{loopbackAddr}, got2.IPAcl)
}

func ctxHasJWT(jwt string) interface{} {
	return mock.MatchedBy(func(ctx context.Context) bool {
		md, _ := metadata.FromOutgoingContext(ctx)
		return strlist.Contains(md.Get("authorization"), "Bearer "+jwt)
	})
}

func TestRecheckClusterInfoTriesEachJWT(t *testing.T) {
	rejected := status.Error(codes.Unauthenticated, "token expired")
	testCases := []struct {
		name      string
		firstErr  error
		secondErr error
		global    string
		wantFound bool
	}{
		{
			name:      "rejected JWT falls back to the next volume's JWT",
			firstErr:  rejected,
			wantFound: true,
		},
		{
			name:     "unreachable cluster is not retried with other JWTs",
			firstErr: status.Error(codes.Unavailable, "down"),
		},
		{
			name:      "rejected volume JWTs fall back to the global JWT",
			firstErr:  rejected,
			secondErr: rejected,
			global:    "global",
			wantFound: true,
		},
		{
			name:      "rejected volume JWTs and no global JWT",
			firstErr:  rejected,
			secondErr: rejected,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clnt := &ClientMock{}
			clnt.On("ID").Return("recheck").Maybe()
			clnt.On("Targets").Return("127.0.0.1:443").Maybe()
			clnt.On("Close").Return().Maybe()
			clnt.On("RemoteOk", mock.Anything).Return(nil).Maybe()
			found := &lb.ClusterInfo{NvmeEndpoints: []string{loopbackAddr + ":4420"}}
			clnt.On("GetClusterInfo", ctxHasJWT("first"), "").Return((*lb.ClusterInfo)(nil), tc.firstErr).Once()
			switch {
			case tc.secondErr != nil:
				clnt.On("GetClusterInfo", ctxHasJWT("second"), "").Return((*lb.ClusterInfo)(nil), tc.secondErr).Once()
			case tc.wantFound:
				clnt.On("GetClusterInfo", ctxHasJWT("second"), "").Return(found, nil).Once()
			}
			if tc.global != "" {
				clnt.On("GetClusterInfo", ctxHasJWT(tc.global), "").Return(found, nil).Once()
			}
			d := mkRecheckDriver(clnt)
			d.jwt.Store(tc.global)
			vols := []*ipACLVol{
				{vid: mkRecheckVid(t, "127.0.0.1:443"), jwt: "first"},
				{vid: mkRecheckVid(t, "127.0.0.1:443"), jwt: "first"},
				{vid: mkRecheckVid(t, "127.0.0.1:443"), jwt: "second"},
			}

			got, ci, err := d.recheckClusterInfo(context.Background(), vols)

			clnt.AssertExpectations(t)
			if !tc.wantFound {
				require.Error(t, err)
				require.Equal(t, status.Code(tc.firstErr) == codes.Unavailable, !jwtRejected(err))
				return
			}
			require.NoError(t, err)
			require.NotNil(t, ci)
			d.PutLBClient(got)
		})
	}
}

// mkICMRecheckClient mocks Lightbits ICM, which describes no cluster of its
// own: the plain GetClusterInfo() is refused.
func mkICMRecheckClient(ep string) *ClientMock {
	clnt := &ClientMock{}
	clnt.On("ID").Return("recheck").Maybe()
	clnt.On("Targets").Return(ep).Maybe()
	clnt.On("Close").Return().Maybe()
	clnt.On("RemoteOk", mock.Anything).Return(nil).Maybe()
	clnt.On("GetClusterInfo", mock.Anything, "").
		Return((*lb.ClusterInfo)(nil), errICMNoClusterID).Once()
	return clnt
}

// onHeldVol makes ICM report `vid` on a cluster of its own, reached through
// the loopback address.
func onHeldVol(clnt *ClientMock, ctx interface{}, vid lbResourceID) {
	clusterID := guuid.NewString()
	clnt.On("GetVolume", ctx, vid.uuid, vid.projName).
		Return(&lb.Volume{ClusterID: clusterID}, nil).Once()
	clnt.On("GetClusterInfo", ctx, clusterID).
		Return(&lb.ClusterInfo{NvmeEndpoints: []string{loopbackAddr + ":4420"}}, nil).Once()
}

// behind Lightbits ICM two volumes of one management endpoint can live on
// two LB clusters: each is re-checked against its own cluster. the route
// lookup gives every loopback target the same source address, so the two
// clusters can't yield different addresses here: what tells them apart is
// that each one is asked about, once, by its ID.
func TestRecheckIPAclPerVolumeCluster(t *testing.T) {
	const ep = "10.0.0.1:443"
	clnt := mkICMRecheckClient(ep)
	d := mkRecheckDriver(clnt)

	var got [2]*lb.VolumeUpdate
	for i := range got {
		vid := mkRecheckVid(t, ep)
		require.NoError(t, d.ipACLVols.track(vid, "jwt", []string{"10.0.0.9"}))
		onHeldVol(clnt, mock.Anything, vid)
		onUpdateVolume(clnt, vid, []string{"10.0.0.9"}, nil, &got[i])
	}

	d.recheckIPAcl(context.Background())

	clnt.AssertExpectations(t)
	for i := range got {
		require.Equal(t, []string{loopbackAddr}, got[i].IPAcl)
	}
	for _, v := range d.ipACLVols.list() {
		require.Equal(t, []string{loopbackAddr}, v.addrs)
	}
}

// behind Lightbits ICM a volume that was deleted is no longer tracked, and
// the other volumes of the endpoint are still re-checked, whichever of them
// comes first. a cluster ICM no longer knows keeps its volume tracked.
func TestRecheckIPAclPerVolumeFailure(t *testing.T) {
	const ep = "10.0.0.1:443"
	clnt := mkICMRecheckClient(ep)
	d := mkRecheckDriver(clnt)

	deleted := mkRecheckVid(t, ep)
	require.NoError(t, d.ipACLVols.track(deleted, "jwt", []string{"10.0.0.9"}))
	clnt.On("GetVolume", mock.Anything, deleted.uuid, deleted.projName).
		Return((*lb.Volume)(nil), status.Error(codes.NotFound, "no such volume")).Once()

	detached := mkRecheckVid(t, ep)
	detachedCluster := guuid.NewString()
	require.NoError(t, d.ipACLVols.track(detached, "jwt", []string{"10.0.0.9"}))
	clnt.On("GetVolume", mock.Anything, detached.uuid, detached.projName).
		Return(&lb.Volume{ClusterID: detachedCluster}, nil).Once()
	clnt.On("GetClusterInfo", mock.Anything, detachedCluster).
		Return((*lb.ClusterInfo)(nil), status.Error(codes.NotFound, "not attached")).Once()

	healthy := mkRecheckVid(t, ep)
	var got *lb.VolumeUpdate
	require.NoError(t, d.ipACLVols.track(healthy, "jwt", []string{"10.0.0.9"}))
	onHeldVol(clnt, mock.Anything, healthy)
	onUpdateVolume(clnt, healthy, []string{"10.0.0.9"}, nil, &got)

	d.recheckIPAcl(context.Background())

	clnt.AssertExpectations(t)
	require.Equal(t, []string{loopbackAddr}, got.IPAcl)
	addrs := map[guuid.UUID][]string{}
	for _, v := range d.ipACLVols.list() {
		addrs[v.vid.uuid] = v.addrs
	}
	require.Equal(t, map[guuid.UUID][]string{
		detached.uuid: {"10.0.0.9"},
		healthy.uuid:  {loopbackAddr},
	}, addrs)
}

// behind Lightbits ICM a volume whose node-stage JWT is rejected is looked
// up again with the global JWT, wherever it is in the list.
func TestRecheckIPAclPerVolumeGlobalJWT(t *testing.T) {
	const ep = "10.0.0.1:443"
	rejected := status.Error(codes.Unauthenticated, "token expired")
	clnt := mkICMRecheckClient(ep)
	d := mkRecheckDriver(clnt)
	d.jwt.Store("global")

	var got [2]*lb.VolumeUpdate
	for i := range got {
		vid := mkRecheckVid(t, ep)
		require.NoError(t, d.ipACLVols.track(vid, "expired", []string{"10.0.0.9"}))
		clnt.On("GetVolume", ctxHasJWT("expired"), vid.uuid, vid.projName).
			Return((*lb.Volume)(nil), rejected).Once()
		onHeldVol(clnt, ctxHasJWT("global"), vid)
		clnt.On("UpdateVolume", ctxHasJWT("expired"), vid.uuid, vid.projName, mock.Anything).
			Return((*lb.Volume)(nil), rejected).Once()
		onUpdateVolume(clnt, vid, []string{"10.0.0.9"}, nil, &got[i])
	}

	d.recheckIPAcl(context.Background())

	clnt.AssertExpectations(t)
	for i := range got {
		require.Equal(t, []string{loopbackAddr}, got[i].IPAcl)
	}
}
