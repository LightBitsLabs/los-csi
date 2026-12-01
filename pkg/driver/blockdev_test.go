// Copyright (C) 2016--2020 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const gib = int64(1) << 30

func writeFakeDevSize(sysRoot, devName string, bytes int64) error {
	devDir := filepath.Join(sysRoot, "block", devName)
	if err := os.MkdirAll(devDir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(devDir, "size.tmp")
	sectors := strconv.FormatInt(bytes/sysfsSectorSize, 10) + "\n"
	if err := os.WriteFile(tmp, []byte(sectors), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(devDir, "size"))
}

func setFakeDevSize(t *testing.T, sysRoot, devName string, bytes int64) {
	t.Helper()
	require.NoError(t, writeFakeDevSize(sysRoot, devName, bytes))
}

func TestBlockDevSize(t *testing.T) {
	sysRoot := t.TempDir()
	setFakeDevSize(t, sysRoot, "nvme0n9", 2*gib)
	size, err := blockDevSize(sysRoot, "nvme0n9")
	require.NoError(t, err)
	require.Equal(t, 2*gib, size)
}

func TestWaitForDevSize(t *testing.T) {
	testCases := []struct {
		name     string
		size     int64
		minBytes int64
	}{
		{name: "already grown", size: 3 * gib, minBytes: 3 * gib},
		{name: "larger than requested", size: 4 * gib, minBytes: 3 * gib},
		{name: "no requested size", size: 2 * gib, minBytes: 0},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sysRoot := t.TempDir()
			setFakeDevSize(t, sysRoot, "nvme0n9", tc.size)
			d := &Driver{sysfsRoot: sysRoot}
			require.NoError(t, d.waitForDevSize("/dev/nvme0n9", tc.minBytes))
		})
	}
}

func TestWaitForDevSizeGrowsLater(t *testing.T) {
	sysRoot := t.TempDir()
	setFakeDevSize(t, sysRoot, "nvme0n9", 2*gib)
	d := &Driver{sysfsRoot: sysRoot}

	grown := make(chan error, 1)
	go func() {
		time.Sleep(3 * devSizeWaitDelay)
		grown <- writeFakeDevSize(sysRoot, "nvme0n9", 3*gib)
	}()
	require.NoError(t, d.waitForDevSize("/dev/nvme0n9", 3*gib))
	require.NoError(t, <-grown)
}

// mkFakeNVMeTopology links block device devName to parent, which is either a
// controller or a subsystem serving ctrls, and gives each controller a
// rescan_controller file.
func mkFakeNVMeTopology(t *testing.T, sysRoot, devName, parent string, ctrls []string) {
	t.Helper()
	devDir := filepath.Join(sysRoot, "block", devName)
	require.NoError(t, os.MkdirAll(devDir, 0o755))
	require.NoError(t, os.Symlink(filepath.Join("..", "..", parent), filepath.Join(devDir, "device")))
	for _, ctrl := range ctrls {
		ctrlDir := filepath.Join(sysRoot, "class", "nvme", ctrl)
		require.NoError(t, os.MkdirAll(ctrlDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(ctrlDir, "rescan_controller"), nil, 0o600))
		if parent != ctrl {
			require.NoError(t, os.MkdirAll(filepath.Join(sysRoot, "class", "nvme-subsystem", parent, ctrl), 0o755))
		}
	}
}

func requireRescanned(t *testing.T, sysRoot string, ctrls []string) {
	t.Helper()
	for _, ctrl := range ctrls {
		raw, err := os.ReadFile(filepath.Join(sysRoot, "class", "nvme", ctrl, "rescan_controller"))
		require.NoError(t, err)
		require.Equal(t, "1", string(raw), ctrl)
	}
}

func TestNVMeControllers(t *testing.T) {
	t.Run("multipath head", func(t *testing.T) {
		sysRoot := t.TempDir()
		mkFakeNVMeTopology(t, sysRoot, "nvme12n202", "nvme-subsys12", []string{"nvme12", "nvme13", "nvme14"})
		subsysDir := filepath.Join(sysRoot, "class", "nvme-subsystem", "nvme-subsys12")
		require.NoError(t, os.MkdirAll(filepath.Join(subsysDir, "nvme12n202"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(subsysDir, "nvme12c12n202"), 0o755))
		ctrls, err := nvmeControllers(sysRoot, "nvme12n202")
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"nvme12", "nvme13", "nvme14"}, ctrls)
	})
	t.Run("single path", func(t *testing.T) {
		sysRoot := t.TempDir()
		mkFakeNVMeTopology(t, sysRoot, "nvme0n1", "nvme0", []string{"nvme0"})
		ctrls, err := nvmeControllers(sysRoot, "nvme0n1")
		require.NoError(t, err)
		require.Equal(t, []string{"nvme0"}, ctrls)
	})
}

func TestRescanNVMeControllers(t *testing.T) {
	sysRoot := t.TempDir()
	ctrls := []string{"nvme12", "nvme13"}
	mkFakeNVMeTopology(t, sysRoot, "nvme12n202", "nvme-subsys12", ctrls)
	require.NoError(t, rescanNVMeControllers(sysRoot, "nvme12n202"))
	requireRescanned(t, sysRoot, ctrls)
}

func TestRescanNVMeControllersNoDevice(t *testing.T) {
	require.Error(t, rescanNVMeControllers(t.TempDir(), "nvme12n202"))
}

func TestWaitForDevSizeTimeout(t *testing.T) {
	sysRoot := t.TempDir()
	ctrls := []string{"nvme12", "nvme13", "nvme14"}
	mkFakeNVMeTopology(t, sysRoot, "nvme12n202", "nvme-subsys12", ctrls)
	setFakeDevSize(t, sysRoot, "nvme12n202", 2*gib)
	d := &Driver{log: logrus.NewEntry(logrus.New()), sysfsRoot: sysRoot}
	err := d.waitForDevSize("/dev/nvme12n202", 3*gib)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.ErrorContains(t, err, "smaller than the requested")
	requireRescanned(t, sysRoot, ctrls)
}

func TestWaitForDevSizeMissingDevice(t *testing.T) {
	d := &Driver{sysfsRoot: t.TempDir()}
	err := d.waitForDevSize("/dev/nvme0n9", 3*gib)
	require.Equal(t, codes.Unknown, status.Code(err))
	require.ErrorContains(t, err, "failed to read size")
}
