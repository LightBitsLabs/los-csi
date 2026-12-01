// Copyright (C) 2016--2020 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lightbitslabs/los-csi/pkg/util/wait"
)

const (
	// <sysfs>/block/<dev>/size counts 512-byte sectors, whatever the device's logical block size.
	sysfsSectorSize = 512

	devSizeWaitRetries = 30
	devSizeWaitDelay   = 100 * time.Millisecond
)

var nvmeCtrlNameRe = regexp.MustCompile(`^nvme[0-9]+$`)

func blockDevSize(sysRoot, devName string) (int64, error) {
	raw, err := os.ReadFile(filepath.Join(sysRoot, "block", devName, "size"))
	if err != nil {
		return 0, err
	}
	sectors, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, err
	}
	return sectors * sysfsSectorSize, nil
}

func (d *Driver) waitForDevSize(devPath string, minBytes int64) error {
	devName := filepath.Base(devPath)
	var size int64
	err := wait.WithRetries(devSizeWaitRetries, devSizeWaitDelay, func() (bool, error) {
		var err error
		size, err = blockDevSize(d.sysfsRoot, devName)
		return size >= minBytes, err
	})
	if status.Code(err) == codes.DeadlineExceeded {
		// the kernel re-reads the size only on a namespace change notice;
		// rescan in case that notice was lost, so that a retry sees it.
		if err := rescanNVMeControllers(d.sysfsRoot, devName); err != nil {
			d.log.WithError(err).WithField("device", devPath).Warn("NVMe controller rescan failed")
		}
		return mkEagain("device %s is %d bytes, smaller than the requested %d bytes",
			devPath, size, minBytes)
	}
	if err != nil {
		return mkEExec("failed to read size of device %s: %s", devPath, err)
	}
	return nil
}

// nvmeControllers returns the controllers that serve block device devName:
// all controllers of its subsystem for a multipath head, or its own
// controller otherwise.
func nvmeControllers(sysRoot, devName string) ([]string, error) {
	parent, err := os.Readlink(filepath.Join(sysRoot, "block", devName, "device"))
	if err != nil {
		return nil, err
	}
	parent = filepath.Base(parent)
	if !strings.HasPrefix(parent, "nvme-subsys") {
		return []string{parent}, nil
	}
	entries, err := os.ReadDir(filepath.Join(sysRoot, "class", "nvme-subsystem", parent))
	if err != nil {
		return nil, err
	}
	var ctrls []string
	for _, e := range entries {
		if nvmeCtrlNameRe.MatchString(e.Name()) {
			ctrls = append(ctrls, e.Name())
		}
	}
	return ctrls, nil
}

func rescanNVMeControllers(sysRoot, devName string) error {
	ctrls, err := nvmeControllers(sysRoot, devName)
	if err != nil {
		return err
	}
	var errs []error
	for _, ctrl := range ctrls {
		f, err := os.OpenFile(filepath.Join(sysRoot, "class", "nvme", ctrl, "rescan_controller"), os.O_WRONLY, 0)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		_, err = f.WriteString("1")
		errs = append(errs, err, f.Close())
	}
	return errors.Join(errs...)
}
