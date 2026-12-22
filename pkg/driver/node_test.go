package driver

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/mount-utils"
)

// stuckMounter stands for a FUSE daemon that is alive but stuck, so that looking
// at its mount never returns.
type stuckMounter struct {
	mount.Interface
	release chan struct{}
}

func (m stuckMounter) IsMountPoint(string) (bool, error) {
	<-m.release
	return true, nil
}

func TestNodeUnpublishVolumeWithAStuckMount(t *testing.T) {
	d := newTestDriver(32, overlayLikeBackend())
	m := stuckMounter{release: make(chan struct{})}
	defer close(m.release)
	d.mounter = m

	done := make(chan error, 1)
	go func() {
		_, err := d.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId:   "vol",
			TargetPath: filepath.Join(t.TempDir(), "mount"),
		})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("NodeUnpublishVolume: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("NodeUnpublishVolume waits for the stuck mount")
	}
}
