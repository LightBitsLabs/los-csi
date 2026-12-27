// Copyright (C) 2016--2020 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"fmt"
	"sync"
	"time"

	guuid "github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lightbitslabs/los-csi/pkg/lb"
	"github.com/lightbitslabs/los-csi/pkg/util/strlist"
)

const (
	// ipACLRecheckPeriod must stay well below the time the discovery
	// client keeps reconnecting a lost NVMe/TCP controller.
	ipACLRecheckPeriod  = 30 * time.Second
	ipACLRecheckTimeout = 10 * time.Second

	jwtSecretKey = "jwt"
)

// ipACLVol is a staged volume whose IP-ACL the node keeps enrolled. entries
// are replaced, never modified, so a pointer identifies one tracking period.
type ipACLVol struct {
	vid   lbResourceID
	jwt   string   // empty: use the global JWT, like the stage does.
	addrs []string // enrolled last; nil until the first enrollment.
	// prev holds the addresses enrolled before a plugin restart, so the
	// first re-check can remove the stale ones. `addrs` stays nil, so that
	// re-check compares against the volume.
	prev []string
}

// enrolled returns the addresses this node enrolled last, if known.
func (v *ipACLVol) enrolled() []string {
	if v.addrs != nil {
		return v.addrs
	}
	return v.prev
}

// ipACLVolList holds the IP-ACL volumes staged on this node.
type ipACLVolList struct {
	mtx   sync.Mutex
	vols  map[guuid.UUID]*ipACLVol
	locks map[guuid.UUID]*sync.Mutex // see lockVol().
	dir   string                     // saves each volume here; empty: saves nothing.
}

// lockVol holds a volume during its re-check update or its untrack, so an
// update that started before an unstage can not enroll the node again after
// it. the update can take up to ipACLRecheckTimeout, so it does not hold
// the list.
func (l *ipACLVolList) lockVol(uuid guuid.UUID) (unlock func()) {
	l.mtx.Lock()
	if l.locks == nil {
		l.locks = map[guuid.UUID]*sync.Mutex{}
	}
	m, ok := l.locks[uuid]
	if !ok {
		m = &sync.Mutex{}
		l.locks[uuid] = m
	}
	l.mtx.Unlock()
	m.Lock()
	return m.Unlock
}

func (l *ipACLVolList) tracked(v *ipACLVol) bool {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	return l.vols[v.vid.uuid] == v
}

// track adds or refreshes a volume. nil `addrs` keeps the addresses already
// known, so a stage retry does not cause a needless IP-ACL update. a failed
// save still tracks the volume until the plugin restarts.
func (l *ipACLVolList) track(vid lbResourceID, jwt string, addrs []string) error {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	if l.vols == nil {
		l.vols = map[guuid.UUID]*ipACLVol{}
	}
	if cur, ok := l.vols[vid.uuid]; ok && addrs == nil {
		addrs = cur.addrs
	}
	l.vols[vid.uuid] = &ipACLVol{vid: vid, jwt: jwt, addrs: addrs}
	return l.save(vid, jwt, addrs)
}

func (l *ipACLVolList) untrack(uuid guuid.UUID) error {
	defer l.lockVol(uuid)()
	l.mtx.Lock()
	defer l.mtx.Unlock()
	delete(l.vols, uuid)
	delete(l.locks, uuid)
	return l.remove(uuid)
}

func (l *ipACLVolList) list() []*ipACLVol {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	res := make([]*ipACLVol, 0, len(l.vols))
	for _, v := range l.vols {
		res = append(res, v)
	}
	return res
}

// setAddrs and drop act only if `v` is still the tracked entry: a stage or
// unstage during a re-check wins over its result.
func (l *ipACLVolList) setAddrs(v *ipACLVol, addrs []string) error {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	if l.vols[v.vid.uuid] != v {
		return nil
	}
	l.vols[v.vid.uuid] = &ipACLVol{vid: v.vid, jwt: v.jwt, addrs: addrs}
	return l.save(v.vid, v.jwt, addrs)
}

func (l *ipACLVolList) drop(v *ipACLVol) error {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	if l.vols[v.vid.uuid] != v {
		return nil
	}
	delete(l.vols, v.vid.uuid)
	delete(l.locks, v.vid.uuid)
	return l.remove(v.vid.uuid)
}

func jwtCreds(jwt string) map[string]string {
	if jwt == "" {
		return nil
	}
	return map[string]string{jwtSecretKey: jwt}
}

// recheckIPAclLoop re-checks at once and then every period: the addresses
// can change while the plugin is down.
func (d *Driver) recheckIPAclLoop(ctx context.Context) {
	ticker := time.NewTicker(ipACLRecheckPeriod)
	defer ticker.Stop()
	for {
		d.recheckIPAcl(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// recheckIPAcl enrolls the node's current data-path source addresses in the
// IP-ACL of every staged IP-ACL volume. the addresses can change after the
// stage: the node's data IP changes, or a target added later is reached
// through another interface.
func (d *Driver) recheckIPAcl(ctx context.Context) {
	byCluster := map[string][]*ipACLVol{}
	for _, v := range d.ipACLVols.list() {
		key := fmt.Sprintf("%s|%s", v.vid.scheme, v.vid.mgmtEPs)
		byCluster[key] = append(byCluster[key], v)
	}
	for _, vols := range byCluster {
		d.recheckClusterIPAcl(ctx, vols)
	}
}

func (d *Driver) recheckClusterIPAcl(ctx context.Context, vols []*ipACLVol) {
	vid := vols[0].vid
	log := d.log.WithFields(logrus.Fields{
		"op":      "IPAclRecheck",
		"mgmt-ep": vid.mgmtEPs,
	})

	clnt, ci, shared, err := d.recheckClusterInfo(ctx, vols)
	if err != nil {
		log.WithError(err).Warn("failed to get LB cluster info")
		return
	}
	defer d.PutLBClient(clnt)

	addrs, err := nodeDataPathAddrs(ci, vid)
	if err != nil {
		log.WithError(err).Warn("failed to derive node data-path addresses")
		return
	}

	for i, v := range vols {
		vaddrs := addrs
		// behind Lightbits ICM the volumes of one management endpoint can
		// live on different LB clusters, each reached from its own node
		// addresses: `ci` only describes the cluster of the first volume.
		if !shared && i > 0 {
			vaddrs, err = d.recheckVolAddrs(ctx, clnt, v)
			if err != nil {
				log.WithError(err).WithField("vol-uuid", v.vid.uuid).
					Warn("failed to derive node data-path addresses")
				continue
			}
		}
		if !strlist.AreEqual(v.addrs, vaddrs) {
			d.recheckVolIPAcl(ctx, log, clnt, v, vaddrs)
		}
	}
}

// recheckVolAddrs derives the node's data-path addresses towards the LB
// cluster that holds `v`.
func (d *Driver) recheckVolAddrs(ctx context.Context, clnt lb.Client, v *ipACLVol) ([]string, error) {
	cctx, cancel := context.WithTimeout(d.cloneCtxWithCreds(ctx, jwtCreds(v.jwt)), ipACLRecheckTimeout)
	defer cancel()
	ci, err := volClusterInfo(cctx, clnt, v.vid)
	if err != nil {
		return nil, err
	}
	return nodeDataPathAddrs(ci, v.vid)
}

func jwtRejected(err error) bool {
	c := status.Code(err)
	return c == codes.Unauthenticated || c == codes.PermissionDenied
}

// recheckClusterInfo gets the cluster info with the JWT of each volume in
// turn, and then with the global JWT, until one is accepted: the volumes of
// one cluster can belong to different projects, and one JWT can expire
// before the others.
func (d *Driver) recheckClusterInfo(
	ctx context.Context, vols []*ipACLVol,
) (lb.Client, *lb.ClusterInfo, bool, error) {
	jwts := make([]string, 0, len(vols)+1)
	for _, v := range vols {
		jwts = append(jwts, v.jwt)
	}
	if d.globalJWT() != "" {
		jwts = append(jwts, "")
	}
	tried := map[string]bool{}
	var err error
	for _, jwt := range jwts {
		if tried[jwt] {
			continue
		}
		tried[jwt] = true
		var clnt lb.Client
		var ci *lb.ClusterInfo
		var shared bool
		clnt, ci, shared, err = d.getClusterInfo(ctx, vols[0].vid, jwt)
		if err == nil {
			return clnt, ci, shared, nil
		}
		if !jwtRejected(err) {
			return nil, nil, false, err
		}
	}
	return nil, nil, false, err
}

func (d *Driver) getClusterInfo(
	ctx context.Context, vid lbResourceID, jwt string,
) (lb.Client, *lb.ClusterInfo, bool, error) {
	cctx, cancel := context.WithTimeout(d.cloneCtxWithCreds(ctx, jwtCreds(jwt)), ipACLRecheckTimeout)
	defer cancel()
	clnt, err := d.GetLBClient(cctx, vid.mgmtEPs, vid.scheme)
	if err != nil {
		return nil, nil, false, err
	}
	ci, shared, err := volClusterInfoShared(cctx, clnt, vid)
	if err != nil {
		d.PutLBClient(clnt)
		return nil, nil, false, err
	}
	return clnt, ci, shared, nil
}

func (d *Driver) recheckVolIPAcl(
	ctx context.Context, log *logrus.Entry, clnt lb.Client, v *ipACLVol, addrs []string,
) {
	log = log.WithFields(logrus.Fields{"vol-uuid": v.vid.uuid, "project": v.vid.projName})
	defer d.ipACLVols.lockVol(v.vid.uuid)()
	if !d.ipACLVols.tracked(v) {
		return
	}
	var stale []string
	for _, a := range v.enrolled() {
		if !strlist.Contains(addrs, a) {
			stale = append(stale, a)
		}
	}
	reset, err := d.recheckUpdate(ctx, log, clnt, v.vid, v.jwt, addrs, stale)
	if v.jwt != "" && jwtRejected(err) {
		if d.globalJWT() == "" {
			log.WithError(err).Error("node-stage JWT rejected and no global JWT set, " +
				"volume IP-ACL not updated")
			return
		}
		log.WithError(err).Error("node-stage JWT rejected, retrying with the global JWT")
		reset, err = d.recheckUpdate(ctx, log, clnt, v.vid, "", addrs, stale)
	}
	switch {
	case status.Code(err) == codes.NotFound:
		d.dropIPAclVol(log, v)
		log.Info("volume gone, IP-ACL re-check stopped")
	case err != nil:
		log.WithError(err).Warn("failed to update volume IP-ACL")
	case reset:
		d.dropIPAclVol(log, v)
		log.Info("volume IP-ACL reset, IP-ACL re-check stopped")
	default:
		if err := d.ipACLVols.setAddrs(v, addrs); err != nil {
			log.WithError(err).Warn("failed to save IP-ACL re-check entry, " +
				"a plugin restart keeps the stale addresses in the volume IP-ACL")
		}
		log.WithFields(logrus.Fields{
			"ip-acl-addrs":   fmt.Sprintf("%#q", addrs),
			"ip-acl-removed": fmt.Sprintf("%#q", stale),
		}).Info("node data-path addresses enrolled in volume IP-ACL")
	}
}

// recheckUpdate updates the volume IP-ACL with `jwt`, or with the global JWT
// if it is empty.
func (d *Driver) recheckUpdate(
	ctx context.Context, log *logrus.Entry, clnt lb.Client, vid lbResourceID, jwt string,
	addrs, stale []string,
) (reset bool, err error) {
	vctx, cancel := context.WithTimeout(d.cloneCtxWithCreds(ctx, jwtCreds(jwt)), ipACLRecheckTimeout)
	defer cancel()
	return updateNodeIPAcl(vctx, log, clnt, vid, addrs, stale, true)
}

func (d *Driver) dropIPAclVol(log *logrus.Entry, v *ipACLVol) {
	if err := d.ipACLVols.drop(v); err != nil {
		log.WithError(err).Warn("failed to remove saved IP-ACL re-check entry")
	}
}
