package driver

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/mount-utils"

	"github.com/Ruakij/union-csi-driver/pkg/backend"
	"github.com/Ruakij/union-csi-driver/pkg/volsource"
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

// blockingBackend holds every Mount until released.
type blockingBackend struct {
	backend.Backend
	mounting chan struct{}
	release  chan struct{}
}

func (b blockingBackend) Mount(context.Context, backend.MountSpec) error {
	b.mounting <- struct{}{}
	<-b.release
	return nil
}

// Both calls would find the target unmounted and stack a mount each.
func TestNodePublishVolumeRefusesAConcurrentCall(t *testing.T) {
	be := blockingBackend{Backend: overlayLikeBackend(), mounting: make(chan struct{}, 2), release: make(chan struct{})}
	root := t.TempDir()
	pod := sharePod([]corev1.Volume{
		{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	})
	if err := os.MkdirAll(filepath.Join(root, "pods", sharePodUID, "volumes", "kubernetes.io~empty-dir", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := newTestDriver(32, be)
	d.config.Policy = backend.NewPolicy(be.Schema(), backend.PolicyConfig{})
	d.resolver = volsource.NewResolver(fake.NewClientset(pod), root, volsource.HostPaths{}, shareDriver)
	d.mounter = mount.NewFakeMounter(nil)

	req := &csi.NodePublishVolumeRequest{
		VolumeId:         "vol",
		TargetPath:       filepath.Join(root, "target"),
		VolumeCapability: &csi.VolumeCapability{},
		VolumeContext: map[string]string{
			attrEphemeral: "true", attrPodNamespace: pod.Namespace, attrPodName: pod.Name, attrPodUID: sharePodUID,
			attrSourceVolumes: "data",
		},
	}
	first := make(chan error, 1)
	go func() {
		_, err := d.NodePublishVolume(context.Background(), req)
		first <- err
	}()
	<-be.mounting

	second := make(chan error, 1)
	go func() {
		_, err := d.NodePublishVolume(context.Background(), req)
		second <- err
	}()
	select {
	case err := <-second:
		if status.Code(err) != codes.Aborted {
			t.Errorf("concurrent call: %v, want Aborted", err)
		}
	case <-be.mounting:
		t.Error("concurrent call reached the backend as well")
	}
	close(be.release)
	if err := <-first; err != nil {
		t.Fatalf("first call: %v", err)
	}
}
