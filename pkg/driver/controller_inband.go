// Copyright (C) 2016--2026 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	storagelisters "k8s.io/client-go/listers/storage/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"github.com/lightbitslabs/los-csi/pkg/lb"
)

// external-attacher records the CSI node ID on a VolumeAttachment before it
// calls ControllerPublishVolume, and keeps it after the Node object is gone.
const vaNodeIDAnnotation = "csi.alpha.kubernetes.io/node-id"

// nodeAttachment is an attachment of a volume to a node through this driver.
type nodeAttachment struct {
	name     string // VolumeAttachment name.
	volumeID string // CSI volume ID.
}

// nodeAttachments lists the attachments the CO still holds to a node through
// this driver, excluding attachments already being detached: the CO marks one
// for deletion only once the node stopped using the volume, or once it gave
// up on the node.
type nodeAttachments interface {
	// HasSynced reports whether lists that are not fresh come from a cache.
	HasSynced() bool
	// Attachments lists the attachments of `nodeID`. unless `fresh` is set,
	// the list may lag the API server.
	Attachments(ctx context.Context, nodeID string, fresh bool) ([]nodeAttachment, error)
	// StillAttached reports whether the API server still holds `att`, with
	// the same volume.
	StillAttached(ctx context.Context, att nodeAttachment) (bool, error)
}

// k8sNodeAttachments serves cached lists from informers once they synced,
// and fresh lists, and cached ones before the sync, from the API server.
type k8sNodeAttachments struct {
	cs     kubernetes.Interface
	vas    storagelisters.VolumeAttachmentLister
	live   vaResolver
	cached vaResolver
	synced []cache.InformerSynced
}

func newK8sNodeAttachments() (nodeAttachments, error) {
	kcfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(kcfg)
	if err != nil {
		return nil, err
	}
	// the informers run for the life of the process.
	return startK8sNodeAttachments(cs, make(chan struct{}))
}

func startK8sNodeAttachments(
	cs kubernetes.Interface, stop <-chan struct{},
) (*k8sNodeAttachments, error) {
	f := informers.NewSharedInformerFactory(cs, 0)
	vas := f.Storage().V1().VolumeAttachments()
	pvs := f.Core().V1().PersistentVolumes()
	csiNodes := f.Storage().V1().CSINodes()
	if err := vas.Informer().SetTransform(stripManagedFields); err != nil {
		return nil, err
	}
	if err := pvs.Informer().SetTransform(trimPV); err != nil {
		return nil, err
	}
	a := &k8sNodeAttachments{
		cs:   cs,
		vas:  vas.Lister(),
		live: liveVAResolver(cs),
		cached: vaResolver{
			pv: func(_ context.Context, name string) (*corev1.PersistentVolume, error) {
				return pvs.Lister().Get(name)
			},
			csiNode: func(_ context.Context, name string) (*storagev1.CSINode, error) {
				return csiNodes.Lister().Get(name)
			},
		},
		synced: []cache.InformerSynced{
			vas.Informer().HasSynced, pvs.Informer().HasSynced, csiNodes.Informer().HasSynced,
		},
	}
	f.Start(stop)
	return a, nil
}

func (a *k8sNodeAttachments) Attachments(
	ctx context.Context, nodeID string, fresh bool,
) ([]nodeAttachment, error) {
	if !fresh && a.HasSynced() {
		vas, err := a.vas.List(labels.Everything())
		if err != nil {
			return nil, fmt.Errorf("failed to list cached VolumeAttachments: %w", err)
		}
		return a.cached.attachments(ctx, vas, nodeID)
	}
	// an unset ResourceVersion makes this a consistent read:
	// https://kubernetes.io/docs/reference/using-api/api-concepts/#semantics-for-get-and-list
	list, err := a.cs.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list VolumeAttachments: %w", err)
	}
	vas := make([]*storagev1.VolumeAttachment, len(list.Items))
	for i := range list.Items {
		vas[i] = &list.Items[i]
	}
	return a.live.attachments(ctx, vas, nodeID)
}

// StillAttached needs no node check: K8s derives a VolumeAttachment name from
// its volume, attacher and node. it reads the PV live too, as the PV cache
// may still map a reused PV name to its old volume.
func (a *k8sNodeAttachments) StillAttached(ctx context.Context, att nodeAttachment) (bool, error) {
	va, err := a.cs.StorageV1().VolumeAttachments().Get(ctx, att.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get VolumeAttachment %s: %w", att.name, err)
	}
	if va.DeletionTimestamp != nil {
		return false, nil
	}
	id, err := a.live.volumeID(ctx, va)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return id == att.volumeID, nil
}

func (a *k8sNodeAttachments) HasSynced() bool {
	for _, synced := range a.synced {
		if !synced() {
			return false
		}
	}
	return true
}

// vaResolver places VolumeAttachments on nodes and volumes, reading PVs and
// CSINodes from either the API server or the informer cache.
type vaResolver struct {
	pv      func(ctx context.Context, name string) (*corev1.PersistentVolume, error)
	csiNode func(ctx context.Context, name string) (*storagev1.CSINode, error)
}

func liveVAResolver(cs kubernetes.Interface) vaResolver {
	return vaResolver{
		pv: func(ctx context.Context, name string) (*corev1.PersistentVolume, error) {
			return cs.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
		},
		csiNode: func(ctx context.Context, name string) (*storagev1.CSINode, error) {
			return cs.StorageV1().CSINodes().Get(ctx, name, metav1.GetOptions{})
		},
	}
}

func (r vaResolver) attachments(
	ctx context.Context, vas []*storagev1.VolumeAttachment, nodeID string,
) ([]nodeAttachment, error) {
	var atts []nodeAttachment
	for _, va := range vas {
		if va.Spec.Attacher != driverName || va.DeletionTimestamp != nil {
			continue
		}
		vaNodeID, err := r.vaNodeID(ctx, va.Name, va.Annotations, va.Spec.NodeName)
		if err != nil {
			return nil, err
		}
		if vaNodeID != nodeID {
			continue
		}
		id, err := r.volumeID(ctx, va)
		if err != nil {
			return nil, err
		}
		atts = append(atts, nodeAttachment{name: va.Name, volumeID: id})
	}
	return atts, nil
}

func (r vaResolver) volumeID(ctx context.Context, va *storagev1.VolumeAttachment) (string, error) {
	src := va.Spec.Source
	if src.InlineVolumeSpec != nil && src.InlineVolumeSpec.CSI != nil {
		return src.InlineVolumeSpec.CSI.VolumeHandle, nil
	}
	if src.PersistentVolumeName == nil {
		return "", fmt.Errorf("VolumeAttachment %s has no volume source", va.Name)
	}
	pv, err := r.pv(ctx, *src.PersistentVolumeName)
	if err != nil {
		return "", fmt.Errorf("failed to get PV %s: %w", *src.PersistentVolumeName, err)
	}
	if pv.Spec.CSI == nil {
		return "", fmt.Errorf("PV %s is not a CSI volume", pv.Name)
	}
	return pv.Spec.CSI.VolumeHandle, nil
}

// vaNodeID resolves the CSI node ID of an attachment the way external-attacher
// does: its annotation, else the node's CSINode. an attachment it cannot place
// is an error, so the caller keeps the trusted host instead of taking the
// node for idle.
func (r vaResolver) vaNodeID(
	ctx context.Context, vaName string, annotations map[string]string, nodeName string,
) (string, error) {
	if id, ok := annotations[vaNodeIDAnnotation]; ok {
		return id, nil
	}
	csiNode, err := r.csiNode(ctx, nodeName)
	if err != nil {
		return "", fmt.Errorf("failed to resolve node of VolumeAttachment %s: %w", vaName, err)
	}
	for _, drv := range csiNode.Spec.Drivers {
		if drv.Name == driverName {
			return drv.NodeID, nil
		}
	}
	return "", fmt.Errorf("failed to resolve node of VolumeAttachment %s: "+
		"CSINode %s has no %s entry", vaName, nodeName, driverName)
}

func stripManagedFields(obj interface{}) (interface{}, error) {
	if m, ok := obj.(metav1.Object); ok {
		m.SetManagedFields(nil)
	}
	return obj, nil
}

// trimPV keeps only the fields vaResolver reads, as the cache holds every PV
// of the K8s cluster.
func trimPV(obj interface{}) (interface{}, error) {
	pv, ok := obj.(*corev1.PersistentVolume)
	if !ok {
		return obj, nil
	}
	out := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pv.Name, ResourceVersion: pv.ResourceVersion},
	}
	if csi := pv.Spec.CSI; csi != nil {
		out.Spec.CSI = &corev1.CSIPersistentVolumeSource{
			Driver: csi.Driver, VolumeHandle: csi.VolumeHandle,
		}
	}
	return out, nil
}

// nodeLocks hands out one lock per node ID. entries are never freed: there
// is one per node that ever had a volume published to it.
type nodeLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.RWMutex
}

func (l *nodeLocks) get(nodeID string) *sync.RWMutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks == nil {
		l.locks = make(map[string]*sync.RWMutex)
	}
	lock, ok := l.locks[nodeID]
	if !ok {
		lock = &sync.RWMutex{}
		l.locks[nodeID] = lock
	}
	return lock
}

// nodeAttachments returns nil unless in-band auth is enabled and the plugin
// runs in a K8s cluster. it is built on first use, so only the plugin
// instance that serves ControllerUnpublishVolume builds it.
func (d *Driver) nodeAttachments() nodeAttachments {
	d.attachmentsOnce.Do(func() {
		if !d.inBandAuth {
			return
		}
		att, err := newK8sNodeAttachments()
		if err != nil {
			d.log.WithError(err).Warn("trusted host cleanup on detach disabled")
			return
		}
		d.attachments = att
	})
	return d.attachments
}

// reapTrustedHost removes the in-band auth trusted host of `nodeID` from the
// LB cluster serving `vid` once no other volume of that cluster and project
// is attached to the node, revoking the node secret pair when the node stops
// using the cluster. a node's trusted host serves a single project, so
// volumes of other projects never hold it.
//
// it holds the node lock for writing from the attachment list to the delete.
// ControllerPublishVolume holds it for reading, and the attacher annotates
// its VolumeAttachment before it publishes, so a concurrent attach is either
// in the fresh list or finds the trusted host gone and NodeStageVolume
// re-creates it.
//
// a transient error is returned, so the CO retries the detach and with it the
// cleanup. any other failure keeps the trusted host and is only logged, so a
// detach never blocks on cleanup for good.
func (d *Driver) reapTrustedHost(
	ctx context.Context, clnt lb.Client, log *logrus.Entry, vid lbResourceID, nodeID string,
) error {
	att := d.nodeAttachments()
	if att == nil {
		return nil
	}
	log = log.WithField("trusted-host", nodeID)

	cictx, cancel := context.WithTimeout(ctx, 10*time.Second)
	ci, err := volClusterInfo(cictx, clnt, vid)
	cancel()
	if err != nil {
		return reapFailed(log, err, "failed to get cluster info")
	}
	if !ci.InBandAuthEnabled {
		return nil
	}

	lock := d.nodeLocks.get(nodeID)
	lock.Lock()
	defer lock.Unlock()

	held, err := trustedHostHeld(ctx, clnt, log, att, vid, nodeID)
	if err != nil {
		return reapFailed(log, err, "failed to find the volumes attached to the node")
	}
	if held {
		log.Debug("trusted host still in use")
		return nil
	}

	err = clnt.DeleteTrustedHost(ctx, nodeID, vid.projName)
	if err != nil && !isStatusNotFound(err) {
		return reapFailed(log, err, "failed to delete trusted host")
	}
	log.Info("trusted host removed: no volumes of this cluster and project left attached")
	return nil
}

// trustedHostHeld reports whether a volume other than `vid`, of the same LB
// cluster and project, is attached to `nodeID`. the node is taken for idle
// only on a fresh list, so an attachment the cache has not seen yet keeps the
// trusted host.
func trustedHostHeld(
	ctx context.Context, clnt lb.Client, log *logrus.Entry,
	att nodeAttachments, vid lbResourceID, nodeID string,
) (bool, error) {
	if att.HasSynced() {
		held, err := cachedTrustedHostHeld(ctx, clnt, log, att, vid, nodeID)
		if err != nil || held {
			return held, err
		}
	}
	atts, err := att.Attachments(ctx, nodeID, true)
	if err != nil {
		return false, err
	}
	holder, err := trustedHostHolder(ctx, clnt, vid, atts)
	return holder != nil, err
}

// cachedTrustedHostHeld finds a holder in the cache, which counts once the
// API server confirms it. an unusable cache reads as no holder.
func cachedTrustedHostHeld(
	ctx context.Context, clnt lb.Client, log *logrus.Entry,
	att nodeAttachments, vid lbResourceID, nodeID string,
) (bool, error) {
	var holder *nodeAttachment
	atts, err := att.Attachments(ctx, nodeID, false)
	if err == nil {
		holder, err = trustedHostHolder(ctx, clnt, vid, atts)
	}
	if err != nil {
		log.WithError(err).Debug("cached node attachments unusable")
		return false, nil
	}
	if holder == nil {
		return false, nil
	}
	return att.StillAttached(ctx, *holder)
}

// trustedHostHolder returns the attachment in `atts` of a volume other than
// `vid` on the same LB cluster and project, or nil if there is none. a node's
// trusted host serves a single project, so volumes of other projects never
// hold it.
func trustedHostHolder(
	ctx context.Context, clnt lb.Client, vid lbResourceID, atts []nodeAttachment,
) (*nodeAttachment, error) {
	for i := range atts {
		a := &atts[i]
		other, err := parseCSIResourceID(a.volumeID)
		if err != nil {
			return nil, fmt.Errorf("unparsable volume ID on VolumeAttachment %s: %w", a.name, err)
		}
		if other.projName != vid.projName || other.uuid == vid.uuid {
			continue
		}
		// volume UUIDs are unique, so finding the volume on this cluster is
		// what places it here, whatever mgmt endpoints its StorageClass lists.
		_, err = clnt.GetVolume(ctx, other.uuid, other.projName)
		if err == nil {
			return a, nil
		}
		if !isStatusNotFound(err) {
			return nil, err
		}
	}
	return nil, nil
}

func reapFailed(log *logrus.Entry, err error, what string) error {
	if isTransientK8sErr(err) {
		log.WithError(err).Warnf("trusted host cleanup deferred: %s", what)
		return mkEagain("temporarily trusted host cleanup: %s", what)
	}
	if shouldRetryOn(err) {
		return mungeLBErr(log, err, "trusted host cleanup: %s", what)
	}
	log.WithError(err).Warnf("trusted host cleanup skipped: %s", what)
	return nil
}

func isTransientK8sErr(err error) bool {
	return apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) ||
		apierrors.IsInternalError(err)
}
