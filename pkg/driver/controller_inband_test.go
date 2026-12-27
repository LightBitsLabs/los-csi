// Copyright (C) 2016--2026 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	guuid "github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	storagelisters "k8s.io/client-go/listers/storage/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/lightbitslabs/los-csi/pkg/lb"
	"github.com/lightbitslabs/los-csi/pkg/util/endpoint"
)

const reapNode = "worker-3.node"

// fakeAttachments serves `cached` and `fresh` lists. attachments in `gone`
// are no longer held by the API server.
type fakeAttachments struct {
	cached, fresh           []nodeAttachment
	cachedErr, freshErr     error
	unsynced                bool
	gone                    map[string]bool
	stillErr                error
	cachedLists, freshLists int
}

func (f *fakeAttachments) HasSynced() bool {
	return !f.unsynced
}

func (f *fakeAttachments) Attachments(_ context.Context, _ string, fresh bool) ([]nodeAttachment, error) {
	if fresh {
		f.freshLists++
		return f.fresh, f.freshErr
	}
	f.cachedLists++
	return f.cached, f.cachedErr
}

func (f *fakeAttachments) StillAttached(_ context.Context, att nodeAttachment) (bool, error) {
	return !f.gone[att.name], f.stillErr
}

// synced serves the same attachments from the cache and the API server.
func synced(atts ...nodeAttachment) *fakeAttachments {
	return &fakeAttachments{cached: atts, fresh: atts}
}

func failing(err error) *fakeAttachments {
	return &fakeAttachments{cachedErr: err, freshErr: err}
}

func reapVolID(eps, proj string) string {
	return fmt.Sprintf("mgmt:%s|nguid:%s|proj:%s|scheme:grpcs", eps, guuid.New(), proj)
}

func mkReapDriver(att nodeAttachments) *Driver {
	return &Driver{
		log:         logrus.NewEntry(logrus.New()),
		attachments: att,
	}
}

func mkReapVid(t *testing.T, eps, proj string) lbResourceID {
	vid, err := parseCSIResourceID(reapVolID(eps, proj))
	require.NoError(t, err)
	return vid
}

func atts(vids ...lbResourceID) []nodeAttachment {
	out := make([]nodeAttachment, len(vids))
	for i, vid := range vids {
		out[i] = nodeAttachment{name: fmt.Sprintf("va-%d", i), volumeID: vid.String()}
	}
	return out
}

func TestReapTrustedHost(t *testing.T) {
	const thisCluster = "10.0.0.1:443,10.0.0.2:443"
	thNotFound := status.Error(codes.NotFound, "no such trusted host")
	volNotFound := status.Error(codes.NotFound, "no such volume")
	unavailable := status.Error(codes.Unavailable, "down")
	denied := status.Error(codes.PermissionDenied, "denied")

	self := mkReapVid(t, thisCluster, "proj")
	sameCluster := mkReapVid(t, "10.0.0.3:443", "proj")
	otherCluster := mkReapVid(t, thisCluster, "proj")
	otherProject := mkReapVid(t, thisCluster, "other")

	testCases := []struct {
		name      string
		att       nodeAttachments
		ci        *lb.ClusterInfo
		ciErr     error
		lookups   map[guuid.UUID]error
		deleteErr error
		expDelete bool
		expErr    bool
	}{{
		name:      "last volume of the cluster detached",
		att:       synced(),
		ci:        authCluster,
		expDelete: true,
	}, {
		name:      "trusted host already gone",
		att:       synced(),
		ci:        authCluster,
		deleteErr: thNotFound,
		expDelete: true,
	}, {
		name:      "delete fails transiently",
		att:       synced(),
		ci:        authCluster,
		deleteErr: unavailable,
		expDelete: true,
		expErr:    true,
	}, {
		name:      "delete fails for good",
		att:       synced(),
		ci:        authCluster,
		deleteErr: denied,
		expDelete: true,
	}, {
		name:    "same cluster and project still attached through other endpoints",
		att:     synced(atts(sameCluster)...),
		ci:      authCluster,
		lookups: map[guuid.UUID]error{sameCluster.uuid: nil},
	}, {
		name:      "same project only on another cluster",
		att:       synced(atts(otherCluster)...),
		ci:        authCluster,
		lookups:   map[guuid.UUID]error{otherCluster.uuid: volNotFound},
		expDelete: true,
	}, {
		name:      "only volumes of another project attached",
		att:       synced(atts(otherProject)...),
		ci:        authCluster,
		expDelete: true,
	}, {
		name:      "detaching volume listed itself",
		att:       synced(atts(self)...),
		ci:        authCluster,
		expDelete: true,
	}, {
		name:    "attached volume lookup fails transiently",
		att:     synced(atts(sameCluster)...),
		ci:      authCluster,
		lookups: map[guuid.UUID]error{sameCluster.uuid: unavailable},
		expErr:  true,
	}, {
		name:    "attached volume lookup fails for good",
		att:     synced(atts(sameCluster)...),
		ci:      authCluster,
		lookups: map[guuid.UUID]error{sameCluster.uuid: denied},
	}, {
		name: "unparsable attached volume handle",
		att:  synced(nodeAttachment{name: "va-0", volumeID: "garbage"}),
		ci:   authCluster,
	}, {
		name:   "attachments unknown for now",
		att:    failing(apierrors.NewServiceUnavailable("apiserver down")),
		ci:     authCluster,
		expErr: true,
	}, {
		name: "attachments unknown for good",
		att:  failing(errors.New("unresolvable attachment")),
		ci:   authCluster,
	}, {
		name:   "cluster info fails transiently",
		att:    synced(),
		ciErr:  unavailable,
		expErr: true,
	}, {
		name: "cluster without in-band auth",
		att:  synced(),
		ci:   &lb.ClusterInfo{UUID: guuid.New()},
	}, {
		name: "cached holder detached since",
		att: &fakeAttachments{
			cached: atts(sameCluster),
			gone:   map[string]bool{"va-0": true},
		},
		ci:        authCluster,
		lookups:   map[guuid.UUID]error{sameCluster.uuid: nil},
		expDelete: true,
	}, {
		name:    "attachment not in the cache yet",
		att:     &fakeAttachments{fresh: atts(sameCluster)},
		ci:      authCluster,
		lookups: map[guuid.UUID]error{sameCluster.uuid: nil},
	}, {
		name:      "cache unusable",
		att:       &fakeAttachments{cachedErr: errors.New("PV not cached")},
		ci:        authCluster,
		expDelete: true,
	}, {
		name: "cached holder confirmation fails transiently",
		att: &fakeAttachments{
			cached:   atts(sameCluster),
			stillErr: apierrors.NewServiceUnavailable("apiserver down"),
		},
		ci:      authCluster,
		lookups: map[guuid.UUID]error{sameCluster.uuid: nil},
		expErr:  true,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			d := mkReapDriver(tc.att)
			clnt := &ClientMock{}
			clnt.On("GetClusterInfo", mock.Anything, "").Return(tc.ci, tc.ciErr).Once()
			for uuid, err := range tc.lookups {
				vol := &lb.Volume{UUID: uuid}
				if err != nil {
					vol = nil
				}
				clnt.On("GetVolume", mock.Anything, uuid, "proj").Return(vol, err)
			}
			if tc.expDelete {
				clnt.On("DeleteTrustedHost", mock.Anything, reapNode, "proj").
					Return(tc.deleteErr).Once()
			}
			err := d.reapTrustedHost(context.Background(), clnt, d.log, self, reapNode)
			if tc.expErr {
				require.Error(t, err, "a transient failure must make the CO retry the detach")
			} else {
				require.NoError(t, err)
			}
			clnt.AssertExpectations(t)
		})
	}
}

func TestReapKeepsWithoutFreshList(t *testing.T) {
	const ep = "10.0.0.1:443"
	self, other := mkReapVid(t, ep, "proj"), mkReapVid(t, ep, "proj")
	att := synced(atts(other)...)
	d := mkReapDriver(att)
	clnt := &ClientMock{}
	clnt.On("GetClusterInfo", mock.Anything, "").Return(authCluster, nil)
	clnt.On("GetVolume", mock.Anything, other.uuid, "proj").Return(&lb.Volume{}, nil)
	require.NoError(t, d.reapTrustedHost(context.Background(), clnt, d.log, self, reapNode))
	require.Zero(t, att.freshLists, "a confirmed cached holder must spare the full list")
	clnt.AssertNotCalled(t, "DeleteTrustedHost", mock.Anything, mock.Anything, mock.Anything)
}

func TestReapListsOnceBeforeSync(t *testing.T) {
	const ep = "10.0.0.1:443"
	self := mkReapVid(t, ep, "proj")
	att := &fakeAttachments{unsynced: true}
	d := mkReapDriver(att)
	clnt := &ClientMock{}
	clnt.On("GetClusterInfo", mock.Anything, "").Return(authCluster, nil)
	clnt.On("DeleteTrustedHost", mock.Anything, reapNode, "proj").Return(nil)
	require.NoError(t, d.reapTrustedHost(context.Background(), clnt, d.log, self, reapNode))
	require.Zero(t, att.cachedLists, "an unsynced cache must not be read")
	require.Equal(t, 1, att.freshLists)
	clnt.AssertExpectations(t)
}

// a pod with two volumes: the trusted host must stay while either volume is
// attached, and must go once both detach, also when they detach together.
func TestReapPodWithTwoVolumes(t *testing.T) {
	const ep = "10.0.0.1:443"
	v1, v2 := mkReapVid(t, ep, "proj"), mkReapVid(t, ep, "proj")

	reap := func(t *testing.T, detaching lbResourceID, vas ...*storagev1.VolumeAttachment) *ClientMock {
		objs := []runtime.Object{mkPV("pv-1", v1.String()), mkPV("pv-2", v2.String())}
		for _, va := range vas {
			objs = append(objs, va)
		}
		d := mkReapDriver(startSyncedAttachments(t, objs...))
		clnt := &ClientMock{}
		clnt.On("GetClusterInfo", mock.Anything, "").Return(authCluster, nil)
		clnt.On("GetVolume", mock.Anything, mock.Anything, "proj").Return(&lb.Volume{}, nil)
		clnt.On("DeleteTrustedHost", mock.Anything, reapNode, "proj").Return(nil)
		require.NoError(t, d.reapTrustedHost(context.Background(), clnt, d.log, detaching, reapNode))
		return clnt
	}

	t.Run("first volume detaches", func(t *testing.T) {
		clnt := reap(t, v1,
			mkVA("va-1", driverName, reapNode, "pv-1", true),
			mkVA("va-2", driverName, reapNode, "pv-2", false))
		clnt.AssertCalled(t, "GetVolume", mock.Anything, v2.uuid, "proj")
		clnt.AssertNotCalled(t, "DeleteTrustedHost", mock.Anything, mock.Anything, mock.Anything)
	})
	t.Run("second volume detaches", func(t *testing.T) {
		clnt := reap(t, v2, mkVA("va-2", driverName, reapNode, "pv-2", true))
		clnt.AssertCalled(t, "DeleteTrustedHost", mock.Anything, reapNode, "proj")
	})
	t.Run("both volumes detach together", func(t *testing.T) {
		for _, vid := range []lbResourceID{v1, v2} {
			clnt := reap(t, vid,
				mkVA("va-1", driverName, reapNode, "pv-1", true),
				mkVA("va-2", driverName, reapNode, "pv-2", true))
			clnt.AssertCalled(t, "DeleteTrustedHost", mock.Anything, reapNode, "proj")
		}
	})
}

func TestReapTrustedHostDisabled(t *testing.T) {
	d := mkReapDriver(nil)
	clnt := &ClientMock{}
	err := d.reapTrustedHost(context.Background(), clnt, d.log, mkReapVid(t, "10.0.0.1:443", "proj"), reapNode)
	require.NoError(t, err)
	clnt.AssertExpectations(t)
}

func TestNodeAttachmentsOutsideCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	d := &Driver{log: logrus.NewEntry(logrus.New()), inBandAuth: true}
	require.Nil(t, d.nodeAttachments(), "cleanup must stay off without a K8s API to read")
}

func TestNodeLocks(t *testing.T) {
	var l nodeLocks
	require.Same(t, l.get("a"), l.get("a"))
	require.NotSame(t, l.get("a"), l.get("b"))
}

func TestControllerUnpublishVolumeReapsTrustedHost(t *testing.T) {
	const ep = "10.0.0.1:443"
	vid := mkReapVid(t, ep, "proj")

	for _, tc := range []struct {
		name      string
		deleteErr error
		expErr    bool
	}{
		{name: "trusted host removed"},
		{name: "removal retried", deleteErr: status.Error(codes.Unavailable, "down"), expErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clnt := basicClientMock(ep)
			vol := basicVolume("v1", vid.uuid, []string{lb.ACLAllowNone})
			vol.ProjectName = vid.projName
			clnt.On("UpdateVolume", mock.Anything, vid.uuid, vid.projName,
				mock.AnythingOfType("lb.VolumeUpdateHook")).Return(vol, nil).Once()
			clnt.On("GetClusterInfo", mock.Anything, "").Return(authCluster, nil).Once()
			clnt.On("DeleteTrustedHost", mock.Anything, reapNode, vid.projName).Return(tc.deleteErr).Once()

			d := mkReapDriver(synced())
			d.lbclients = lb.NewClientPoolWithOptions(
				func(context.Context, endpoint.Slice, string) (lb.Client, error) {
					return clnt, nil
				},
				poolOpts,
			)
			_, err := d.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
				VolumeId: vid.String(),
				NodeId:   reapNode,
			})
			if tc.expErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			clnt.AssertCalled(t, "DeleteTrustedHost", mock.Anything, reapNode, vid.projName)
		})
	}
}

func mkVA(name, attacher, nodeID, pv string, deleting bool) *storagev1.VolumeAttachment {
	va := &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{vaNodeIDAnnotation: nodeID},
		},
		Spec: storagev1.VolumeAttachmentSpec{
			Attacher: attacher,
			NodeName: "worker-3",
			Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: &pv},
		},
	}
	if deleting {
		now := metav1.Now()
		va.DeletionTimestamp = &now
		va.Finalizers = []string{"external-attacher/" + attacher}
	}
	return va
}

func mkUnannotatedVA(name, nodeName, pv string) *storagev1.VolumeAttachment {
	va := mkVA(name, driverName, "", pv, false)
	va.Annotations = nil
	va.Spec.NodeName = nodeName
	return va
}

func mkCSINode(nodeName, nodeID string) *storagev1.CSINode {
	return &storagev1.CSINode{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		Spec: storagev1.CSINodeSpec{
			Drivers: []storagev1.CSINodeDriver{{Name: driverName, NodeID: nodeID}},
		},
	}
}

func mkPV(name, handle string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: driverName, VolumeHandle: handle},
			},
		},
	}
}

func startSyncedAttachments(t *testing.T, objs ...runtime.Object) *k8sNodeAttachments {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	a, err := startK8sNodeAttachments(fake.NewSimpleClientset(objs...), stop)
	require.NoError(t, err)
	require.True(t, cache.WaitForCacheSync(stop, a.synced...))
	return a
}

func attIDs(t *testing.T, a nodeAttachments, fresh bool) []string {
	got, err := a.Attachments(context.Background(), reapNode, fresh)
	require.NoError(t, err)
	ids := make([]string, len(got))
	for i, att := range got {
		ids[i] = att.volumeID
	}
	return ids
}

func TestK8sNodeAttachments(t *testing.T) {
	inline := mkVA("va-inline", driverName, reapNode, "", false)
	inline.Spec.Source = storagev1.VolumeAttachmentSource{
		InlineVolumeSpec: &corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: driverName, VolumeHandle: "h-inline"},
			},
		},
	}
	a := startSyncedAttachments(t,
		mkVA("va-live", driverName, reapNode, "pv-live", false),
		mkVA("va-detaching", driverName, reapNode, "pv-detaching", true),
		mkVA("va-other-node", driverName, "worker-4.node", "pv-other-node", false),
		mkVA("va-other-driver", "other.csi.example.com", reapNode, "pv-other-driver", false),
		mkUnannotatedVA("va-no-annotation", "worker-3", "pv-no-annotation"),
		mkUnannotatedVA("va-no-annotation-other", "worker-4", "pv-no-annotation-other"),
		inline,
		mkCSINode("worker-3", reapNode),
		mkCSINode("worker-4", "worker-4.node"),
		mkPV("pv-live", "h-live"),
		mkPV("pv-detaching", "h-detaching"),
		mkPV("pv-other-node", "h-other-node"),
		mkPV("pv-other-driver", "h-other-driver"),
		mkPV("pv-no-annotation", "h-no-annotation"),
		mkPV("pv-no-annotation-other", "h-no-annotation-other"),
	)
	for _, fresh := range []bool{false, true} {
		require.ElementsMatch(t, []string{"h-live", "h-inline", "h-no-annotation"}, attIDs(t, a, fresh),
			"fresh=%v", fresh)
	}
}

func TestK8sNodeAttachmentsCacheUse(t *testing.T) {
	cs := fake.NewSimpleClientset(
		mkVA("va-live", driverName, reapNode, "pv-live", false), mkPV("pv-live", "h-live"))
	empty := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	isSynced := false
	a := &k8sNodeAttachments{
		cs:     cs,
		vas:    storagelisters.NewVolumeAttachmentLister(empty),
		live:   liveVAResolver(cs),
		cached: liveVAResolver(cs),
		synced: []cache.InformerSynced{func() bool { return isSynced }},
	}
	require.Equal(t, []string{"h-live"}, attIDs(t, a, false), "an unsynced cache must not be read")
	isSynced = true
	require.Empty(t, attIDs(t, a, false))
	require.Equal(t, []string{"h-live"}, attIDs(t, a, true), "a fresh list must bypass the cache")
}

func TestK8sNodeAttachmentsStillAttached(t *testing.T) {
	cs := fake.NewSimpleClientset(
		mkVA("va-live", driverName, reapNode, "pv", false),
		mkVA("va-detaching", driverName, reapNode, "pv", true),
		mkVA("va-no-pv", driverName, reapNode, "pv-gone", false),
		mkPV("pv", "h-new"),
	)
	a := &k8sNodeAttachments{cs: cs, live: liveVAResolver(cs)}
	for _, tc := range []struct {
		name string
		att  nodeAttachment
		exp  bool
	}{
		{name: "attached", att: nodeAttachment{name: "va-live", volumeID: "h-new"}, exp: true},
		{name: "PV name reused for another volume", att: nodeAttachment{name: "va-live", volumeID: "h-old"}},
		{name: "detaching", att: nodeAttachment{name: "va-detaching", volumeID: "h-new"}},
		{name: "gone", att: nodeAttachment{name: "va-gone", volumeID: "h-new"}},
		{name: "PV gone", att: nodeAttachment{name: "va-no-pv", volumeID: "h-new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := a.StillAttached(context.Background(), tc.att)
			require.NoError(t, err)
			require.Equal(t, tc.exp, got)
		})
	}
}

func TestTrimPV(t *testing.T) {
	pv := mkPV("pv-1", "h-1")
	pv.Spec.CSI.VolumeAttributes = map[string]string{"k": "v"}
	pv.Spec.Capacity = corev1.ResourceList{}
	pv.Annotations = map[string]string{"k": "v"}
	got, err := trimPV(pv)
	require.NoError(t, err)
	require.Equal(t, &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-1"},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: driverName, VolumeHandle: "h-1"},
			},
		},
	}, got)
}

func TestK8sNodeAttachmentsUnresolvable(t *testing.T) {
	for _, tc := range []struct {
		name string
		objs []runtime.Object
	}{{
		name: "missing PV",
		objs: []runtime.Object{mkVA("va-live", driverName, reapNode, "pv-gone", false)},
	}, {
		name: "no annotation and no CSINode",
		objs: []runtime.Object{mkUnannotatedVA("va-x", "worker-9", "pv-x"), mkPV("pv-x", "h-x")},
	}, {
		name: "no annotation and no driver on the CSINode",
		objs: []runtime.Object{
			mkUnannotatedVA("va-x", "worker-9", "pv-x"), mkPV("pv-x", "h-x"),
			&storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: "worker-9"}},
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			a := startSyncedAttachments(t, tc.objs...)
			for _, fresh := range []bool{false, true} {
				_, err := a.Attachments(context.Background(), reapNode, fresh)
				require.Error(t, err, "an unresolvable attachment must not read as detached, fresh=%v", fresh)
			}
		})
	}
}
