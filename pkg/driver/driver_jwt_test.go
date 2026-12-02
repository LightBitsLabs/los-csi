// Copyright (C) 2016--2020 Lightbits Labs Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestGlobalJWTReloadWhileInUse(t *testing.T) {
	d := &Driver{log: logrus.NewEntry(logrus.New())}
	path := filepath.Join(t.TempDir(), "jwt")
	require.NoError(t, os.WriteFile(path, []byte("first\n"), 0o600))
	d.setJWT(path)
	require.Equal(t, "first", d.globalJWT())

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			d.setJWT(path)
		}
	}()
	for i := 0; i < 100; i++ {
		md, _ := metadata.FromOutgoingContext(d.cloneCtxWithCreds(context.Background(), nil))
		require.Equal(t, []string{"Bearer first"}, md.Get("authorization"))
	}
	wg.Wait()

	require.NoError(t, os.Remove(path))
	d.setJWT(path)
	require.Empty(t, d.globalJWT())
}
