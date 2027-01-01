package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/update"
)

// switchFixture selects an executable that replaces this gateway through apply.
func switchFixture(t *testing.T, apply func(string) error) *Gateway {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the next gateway")
	}
	data := []byte(`#!/bin/sh
sum=$( (sha256sum "$0" || shasum -a 256 "$0") 2>/dev/null | cut -d' ' -f1)
echo "{\"version\":\"v2\",\"os\":\"` + runtime.GOOS + `\",\"arch\":\"` + runtime.GOARCH + `\",\"sha256\":\"$sum\"}"
`)
	sum := sha256.Sum256(data)
	asset := update.Asset{OS: runtime.GOOS, Arch: runtime.GOARCH, File: update.AssetName(runtime.GOOS, runtime.GOARCH), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	g, err := New(t.TempDir(), commonKey, Options{SuperuserKey: superKey, Software: buildinfo.Info{Version: "v1", OS: asset.OS, Arch: asset.Arch, SHA256: strings.Repeat("a", 64)}, Apply: apply})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	if err = g.updates.Upload(bytes.NewReader(data), asset); err != nil {
		t.Fatal(err)
	}
	if _, err = g.updates.Publish(update.Manifest{Version: "v2", Assets: []update.Asset{asset}}, "development"); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGatewayDoesNotRepeatAFailedSwitchAtOnce(t *testing.T) {
	var switches atomic.Int32
	first := make(chan struct{})
	g := switchFixture(t, func(string) error {
		if switches.Add(1) == 1 {
			close(first)
		}
		return errors.New("fixture failure")
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); g.rolloutLoop(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-first:
	case <-time.After(20 * time.Second):
		t.Fatalf("the gateway did not try to switch: %+v", g.updates.Current())
	}
	time.Sleep(3 * time.Second)
	if n := switches.Load(); n != 1 {
		t.Fatalf("the failed switch was repeated %d times in three seconds", n-1)
	}
	if d := g.updates.Current(); !strings.Contains(d.Error, "fixture failure") {
		t.Fatalf("the failure is not visible: %+v", d)
	}
}
