package volsource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/mount-utils"
)

const (
	testNamespace   = "default"
	testPod         = "app"
	testUID         = "pod-uid-1"
	testKubeletRoot = "/var/lib/kubelet"
	testHostRoot    = "/host"
	testDriverName  = "mergerfs.csi.ruekov.eu"
)

var testHostPaths = HostPaths{Root: testHostRoot, Allowed: []string{"/"}}

// mountAll gives the pod a container mounting every declared volume, which is
// what Resolve requires and what kubelet needs to set the volumes up.
func mountAll(pod *corev1.Pod) *corev1.Pod {
	c := corev1.Container{Name: "main"}
	for _, v := range pod.Spec.Volumes {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: v.Name, MountPath: filepath.Join("/mnt", v.Name)})
	}
	pod.Spec.Containers = []corev1.Container{c}
	return pod
}

func podVolumesRoot() string {
	return filepath.Join(testKubeletRoot, "pods", testUID, "volumes")
}

func TestResolvePVC(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "base-data", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "base"},
				}},
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "base", Namespace: testNamespace},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-base-xyz"},
	}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-base-xyz"},
		Spec:       corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "some.csi.driver"}}},
	}

	client := fake.NewSimpleClientset(mountAll(pod), pvc, pv)
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"base-data"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	want := filepath.Join(podVolumesRoot(), "kubernetes.io~csi", "pv-base-xyz", "mount")
	if len(got) != 1 || got[0].Path != want || !got[0].CSIBased {
		t.Fatalf("Resolve() = %+v, want path %q CSIBased=true", got, want)
	}
}

func TestResolveInlineCSI(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "scratch", VolumeSource: corev1.VolumeSource{
					CSI: &corev1.CSIVolumeSource{Driver: "other.csi.driver"},
				}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"scratch"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	// Inline CSI volumes are named by pod volume name, not PV name - the
	// asymmetry the plan calls out as the most likely bug in the project.
	want := filepath.Join(podVolumesRoot(), "kubernetes.io~csi", "scratch", "mount")
	if len(got) != 1 || got[0].Path != want || !got[0].CSIBased {
		t.Fatalf("Resolve() = %+v, want path %q CSIBased=true", got, want)
	}
}

func TestResolveEmptyDir(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"cache"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	want := filepath.Join(podVolumesRoot(), "kubernetes.io~empty-dir", "cache")
	if len(got) != 1 || got[0].Path != want || got[0].CSIBased {
		t.Fatalf("Resolve() = %+v, want path %q CSIBased=false", got, want)
	}
}

// Kubelet creates the directory of these volumes before it mounts the tmpfs or
// hugetlbfs on it, so the directory alone is not ready.
func TestTmpfsBackedVolumesAreNotReadyUntilMounted(t *testing.T) {
	for name, source := range map[string]corev1.VolumeSource{
		"secret":            {Secret: &corev1.SecretVolumeSource{}},
		"downwardAPI":       {DownwardAPI: &corev1.DownwardAPIVolumeSource{}},
		"projected":         {Projected: &corev1.ProjectedVolumeSource{}},
		"emptyDir Memory":   {EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
		"emptyDir HugePage": {EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumHugePages}},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "v", VolumeSource: source}}}}
			r := NewResolver(fake.NewClientset(), t.TempDir(), testHostPaths, testDriverName)
			got, err := r.resolveOne(context.Background(), pod, r.kubeletRoot, pod.Spec.Volumes[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(got.Path, 0o755); err != nil {
				t.Fatal(err)
			}
			pending, err := notReady(mount.NewFakeMounter(nil), []SourcePath{got})
			if err != nil || len(pending) != 1 {
				t.Errorf("notReady = %v, %v for an unmounted directory, want the volume pending", pending, err)
			}
		})
	}
}

func TestResolveConfigMap(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"cfg"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	want := filepath.Join(podVolumesRoot(), "kubernetes.io~configmap", "cfg")
	if len(got) != 1 || got[0].Path != want {
		t.Fatalf("Resolve() = %+v, want path %q", got, want)
	}
}

func TestResolveUnboundPVCIsRetryable(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "base-data", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "base"},
				}},
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "base", Namespace: testNamespace},
		// VolumeName intentionally empty: unbound.
	}
	client := fake.NewSimpleClientset(mountAll(pod), pvc)
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	_, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"base-data"})
	var notReady *NotReadyError
	if !errors.As(err, &notReady) {
		t.Fatalf("Resolve() error = %v, want *NotReadyError", err)
	}
}

func TestResolveInTreePV(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "base-data", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "base"},
				}},
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "base", Namespace: testNamespace},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-intree"},
	}

	for _, tc := range []struct {
		name     string
		source   corev1.PersistentVolumeSource
		wantPath string
		wantCSI  bool
	}{
		{"local", corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/mnt/disk"}},
			filepath.Join(podVolumesRoot(), "kubernetes.io~local-volume", "pv-intree"), true},
		{"nfs", corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "nfs.example.com", Path: "/export"}},
			filepath.Join(podVolumesRoot(), "kubernetes.io~nfs", "pv-intree"), true},
		{"iscsi", corev1.PersistentVolumeSource{ISCSI: &corev1.ISCSIPersistentVolumeSource{TargetPortal: "10.0.0.1:3260", IQN: "iqn.2001-04.com.example:storage", Lun: 0}},
			filepath.Join(podVolumesRoot(), "kubernetes.io~iscsi", "pv-intree"), true},
		{"fc", corev1.PersistentVolumeSource{FC: &corev1.FCVolumeSource{WWIDs: []string{"3600508b400105e210000900000490000"}}},
			filepath.Join(podVolumesRoot(), "kubernetes.io~fc", "pv-intree"), true},
		{"hostPath", corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/srv/data"}},
			filepath.Join(testHostRoot, "srv", "data"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-intree"},
				Spec:       corev1.PersistentVolumeSpec{PersistentVolumeSource: tc.source},
			}
			client := fake.NewSimpleClientset(mountAll(pod), pvc, pv)
			r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

			got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"base-data"})
			if err != nil {
				t.Fatalf("Resolve() unexpected error: %v", err)
			}
			if len(got) != 1 || got[0].Path != tc.wantPath || got[0].CSIBased != tc.wantCSI {
				t.Fatalf("Resolve() = %+v, want path %q CSIBased=%v", got, tc.wantPath, tc.wantCSI)
			}
		})
	}

	t.Run("unsupported", func(t *testing.T) {
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-intree"},
			//nolint:staticcheck // FlexVolume is deprecated, but clusters can still hold such PVs.
			Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
				FlexVolume: &corev1.FlexPersistentVolumeSource{Driver: "example/flex"},
			}},
		}
		client := fake.NewSimpleClientset(mountAll(pod), pvc, pv)
		r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

		_, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"base-data"})
		if err == nil {
			t.Fatal("Resolve() = nil, want error for an unsupported PV type")
		}
		var notReady *NotReadyError
		if errors.As(err, &notReady) {
			t.Fatal("Resolve() returned *NotReadyError, want a non-retryable error")
		}
	})
}

func TestResolveMissingVolumeName(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec:       corev1.PodSpec{Volumes: []corev1.Volume{}},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	_, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"missing"})
	if err == nil {
		t.Fatal("Resolve() = nil, want error for a name absent from pod.Spec.Volumes")
	}
}

func TestResolveUnmountedVolume(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
			Containers: []corev1.Container{{Name: "main"}},
		},
	}
	client := fake.NewSimpleClientset(pod)
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	_, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"cache"})
	if err == nil {
		t.Fatal("Resolve() = nil, want error for a source volume no container mounts")
	}
	var notReady *NotReadyError
	if errors.As(err, &notReady) {
		t.Fatal("Resolve() returned *NotReadyError for an unmounted source volume, want a non-retryable error")
	}
}

func TestResolveUnmountedVolumeInitContainer(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
			InitContainers: []corev1.Container{{
				Name:         "init",
				VolumeMounts: []corev1.VolumeMount{{Name: "cache", MountPath: "/cache"}},
			}},
			Containers: []corev1.Container{{Name: "main"}},
		},
	}
	client := fake.NewSimpleClientset(pod)
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	if _, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"cache"}); err != nil {
		t.Fatalf("Resolve() unexpected error for a volume mounted by an init container: %v", err)
	}
}

func TestResolveUnmountedHostPath(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "hp", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/srv/data"}}},
			},
			Containers: []corev1.Container{{Name: "main"}},
		},
	}
	client := fake.NewSimpleClientset(pod)
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	if _, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"hp"}); err == nil {
		t.Fatal("Resolve() = nil, want error for an unmounted hostPath")
	}
}

func TestResolveContainment(t *testing.T) {
	// A PV name containing path separators (however it got there) must not let
	// the resolved path escape the pod's volumes directory.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "base-data", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "base"},
				}},
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "base", Namespace: testNamespace},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "../../../etc"},
	}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "../../../etc"},
		Spec:       corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "some.csi.driver"}}},
	}
	client := fake.NewSimpleClientset(mountAll(pod), pvc, pv)
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	_, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"base-data"})
	if err == nil {
		t.Fatal("Resolve() = nil, want containment error for an escaping resolved path")
	}
}

func TestResolvePodUIDMismatch(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID("different-uid")},
		Spec:       corev1.PodSpec{Volumes: []corev1.Volume{}},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	_, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"x"})
	if err == nil {
		t.Fatal("Resolve() = nil, want error for pod UID mismatch (closes the name-reuse window)")
	}
}

func TestResolveCycleGuard(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "other-merge", VolumeSource: corev1.VolumeSource{
					CSI: &corev1.CSIVolumeSource{Driver: testDriverName},
				}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	_, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"other-merge"})
	if err == nil {
		t.Fatal("Resolve() = nil, want error referencing another of this driver's own volumes as a source")
	}
}

func TestResolveHostPath(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "data", VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{Path: "/opt/data"},
				}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"data"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	wantPath := filepath.Join(testHostRoot, "opt", "data")
	if len(got) != 1 || got[0].Path != wantPath || got[0].CSIBased || got[0].Root != testHostRoot {
		t.Fatalf("Resolve() = %+v, want path=%s CSIBased=false Root=%s", got, wantPath, testHostRoot)
	}
}

func TestResolveHostPathRelative(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "data", VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{Path: "opt/data"},
				}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"data"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	wantPath := filepath.Join(testHostRoot, "opt", "data")
	if len(got) != 1 || got[0].Path != wantPath || got[0].Root != testHostRoot {
		t.Fatalf("Resolve() = %+v, want path=%s Root=%s", got, wantPath, testHostRoot)
	}
}

func TestResolveEphemeral(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "scratch", VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{}},
				}},
			},
		},
	}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-scratch-xyz"},
		Spec:       corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "some.csi.driver"}}},
	}
	claim := func(owner metav1.Object) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:            testPod + "-scratch",
				Namespace:       testNamespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, corev1.SchemeGroupVersion.WithKind("Pod"))},
			},
			Spec: corev1.PersistentVolumeClaimSpec{VolumeName: pv.Name},
		}
	}

	t.Run("owned by the pod", func(t *testing.T) {
		client := fake.NewSimpleClientset(mountAll(pod), claim(pod), pv)
		r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

		got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"scratch"})
		if err != nil {
			t.Fatalf("Resolve() unexpected error: %v", err)
		}
		want := filepath.Join(podVolumesRoot(), "kubernetes.io~csi", pv.Name, "mount")
		if len(got) != 1 || got[0].Path != want || !got[0].CSIBased {
			t.Fatalf("Resolve() = %+v, want path %q CSIBased=true", got, want)
		}
	})

	t.Run("owned by another pod", func(t *testing.T) {
		other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid"}}
		client := fake.NewSimpleClientset(mountAll(pod), claim(other), pv)
		r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

		if _, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"scratch"}); err == nil {
			t.Fatal("Resolve() accepted a claim owned by another pod")
		}
	})

	t.Run("claim not created yet", func(t *testing.T) {
		client := fake.NewSimpleClientset(mountAll(pod), pv)
		r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

		_, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"scratch"})
		var notReady *NotReadyError
		if !errors.As(err, &notReady) {
			t.Fatalf("Resolve() error = %v, want NotReadyError", err)
		}
	})
}

func TestResolveNFS(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "nfs", VolumeSource: corev1.VolumeSource{
					NFS: &corev1.NFSVolumeSource{Server: "nfs.example.com", Path: "/export"},
				}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"nfs"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	want := filepath.Join(podVolumesRoot(), "kubernetes.io~nfs", "nfs")
	if len(got) != 1 || got[0].Path != want || !got[0].CSIBased {
		t.Fatalf("Resolve() = %+v, want path %q CSIBased=true", got, want)
	}
}

func TestResolveISCSI(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "iscsi", VolumeSource: corev1.VolumeSource{
					ISCSI: &corev1.ISCSIVolumeSource{
						TargetPortal: "10.0.0.1:3260",
						IQN:          "iqn.2001-04.com.example",
						Lun:          0,
					},
				}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"iscsi"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	want := filepath.Join(podVolumesRoot(), "kubernetes.io~iscsi", "iscsi")
	if len(got) != 1 || got[0].Path != want || !got[0].CSIBased {
		t.Fatalf("Resolve() = %+v, want path %q CSIBased=true", got, want)
	}
}

func TestResolveFC(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "fc", VolumeSource: corev1.VolumeSource{
					FC: &corev1.FCVolumeSource{TargetWWNs: []string{"500a0982991b8dc5"}},
				}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	got, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"fc"})
	if err != nil {
		t.Fatalf("Resolve() unexpected error: %v", err)
	}
	want := filepath.Join(podVolumesRoot(), "kubernetes.io~fc", "fc")
	if len(got) != 1 || got[0].Path != want || !got[0].CSIBased {
		t.Fatalf("Resolve() = %+v, want path %q CSIBased=true", got, want)
	}
}

func TestResolveImageRejected(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPod, Namespace: testNamespace, UID: types.UID(testUID)},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{Name: "img", VolumeSource: corev1.VolumeSource{
					Image: &corev1.ImageVolumeSource{
						Reference: "nginx:latest",
					},
				}},
			},
		},
	}
	client := fake.NewSimpleClientset(mountAll(pod))
	r := NewResolver(client, testKubeletRoot, testHostPaths, testDriverName)

	if _, err := r.Resolve(context.Background(), testNamespace, testPod, testUID, []string{"img"}); err == nil {
		t.Fatal("Resolve() accepted an image volume")
	}
}

func TestRealPath(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"mnt/disk", "srv"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"data":     "/mnt/disk",
		"srv/rel":  "../mnt/disk",
		"escape":   "../../../../mnt/disk",
		"rootlink": "/",
		"loop":     "loop",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct{ path, want string }{
		{"mnt/disk", "mnt/disk"},
		{"data", "mnt/disk"},
		{"srv/rel", "mnt/disk"},
		{"escape", "mnt/disk"},
		{"rootlink/srv", "srv"},
	} {
		got, err := SourcePath{Path: filepath.Join(root, tc.path), Root: root}.RealPath()
		if err != nil {
			t.Fatalf("RealPath(%s): %v", tc.path, err)
		}
		if want := filepath.Join(root, tc.want); got != want {
			t.Errorf("RealPath(%s) = %s, want %s", tc.path, got, want)
		}
	}

	if _, err := (SourcePath{Path: filepath.Join(root, "missing"), Root: root}).RealPath(); !os.IsNotExist(err) {
		t.Errorf("RealPath(missing) error = %v, want not-exist", err)
	}
	if _, err := (SourcePath{Path: filepath.Join(root, "loop"), Root: root}).RealPath(); err == nil {
		t.Error("RealPath(loop) succeeded")
	}
}
