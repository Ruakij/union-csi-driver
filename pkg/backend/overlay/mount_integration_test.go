//go:build linux && mounttest

// Real overlayfs mounts against real directories. Needs a Linux kernel and
// CAP_SYS_ADMIN, so it is behind the mounttest build tag: see "make test-mount".
package overlay

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Ruakij/union-csi-driver/pkg/backend"
)

// newWorkspace returns a directory backed by its own tmpfs. A container's own
// root is usually overlayfs, which the kernel refuses as an overlay upperdir.
func newWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := unix.Mount("tmpfs", dir, "tmpfs", 0, ""); err != nil {
		t.Fatalf("mount tmpfs on %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) })
	return dir
}

func makeSource(t *testing.T, root, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for file, content := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func makeTarget(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "target")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unmountUnion(dir) })
	return dir
}

func wantContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != want {
		t.Errorf("%s = %q, want %q", path, got, want)
	}
}

func newBackend(t *testing.T) backend.Backend {
	t.Helper()
	return New()
}

// The kernel accepts every value the schema offers.
func TestMountAcceptsEveryOptionValue(t *testing.T) {
	be := newBackend(t)
	for name, spec := range be.Schema() {
		values := spec.Enum
		defaults := be.DefaultOptions()
		if name == "metacopy" || name == "verity" {
			// The kernel turns redirect_dir on for these and refuses any other setting.
			delete(defaults, "redirect_dir")
			delete(defaults, "metacopy")
		}
		if spec.Kind == backend.ValueFlag {
			values = []string{"true"}
		}
		for _, value := range values {
			t.Run(name+"="+value, func(t *testing.T) {
				pod := map[string]string{name: value}
				policy := backend.NewPolicy(be.Schema(), backend.PolicyConfig{Defaults: defaults})
				options, err := policy.Resolve(pod)
				if err != nil {
					t.Fatal(err)
				}
				ws := newWorkspace(t)
				rw := makeSource(t, ws, "rw", nil)
				ro := makeSource(t, ws, "ro", nil)
				spec := backend.MountSpec{
					VolumeID: "vol-option",
					Target:   makeTarget(t, ws),
					Sources:  []backend.Source{{Path: rw, Mode: "RW"}, {Path: ro, Mode: "RO"}},
					Options:  options,
				}
				if err := be.Mount(context.Background(), spec); err != nil {
					t.Errorf("Mount: %v", err)
				}
			})
		}
	}
}

// A non-root pod writes to the union what it could write to the RW volume.
func TestMountUnionRootTakesOwnerAndModeOfTheRWVolume(t *testing.T) {
	ws := newWorkspace(t)
	rw := makeSource(t, ws, "rw", nil)
	ro := makeSource(t, ws, "ro", nil)
	if err := os.Chown(rw, 1000, 2000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rw, 0o770|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	target := makeTarget(t, ws)

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-owner",
		Target:   target,
		Sources:  []backend.Source{{Path: rw, Mode: "RW"}, {Path: ro, Mode: "RO"}},
		Options:  be.DefaultOptions(),
	}
	if err := be.Mount(context.Background(), spec); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	var st unix.Stat_t
	if err := unix.Stat(target, &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid != 1000 || st.Gid != 2000 || st.Mode&0o7777 != 0o2770 {
		t.Errorf("union root is %d:%d %o, want 1000:2000 2770", st.Uid, st.Gid, st.Mode&0o7777)
	}
}

func TestWorkspaceUpperIsNeverLeftWithoutOwnerAndMode(t *testing.T) {
	ws := newWorkspace(t)
	rw := makeSource(t, ws, "rw", nil)
	if err := os.Chown(rw, 1000, 2000); err != nil {
		t.Fatal(err)
	}
	upper := filepath.Join(rw, workspaceDir, upperName)
	open := func() error {
		w, err := openWorkspace(rw)
		if err == nil {
			w.close()
		}
		return err
	}

	// Without CAP_CHOWN, on this thread, the owner cannot be set.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	if err := unix.Capget(&hdr, &caps[0]); err != nil {
		t.Fatal(err)
	}
	dropped := caps
	dropped[0].Effective &^= 1 << unix.CAP_CHOWN
	if err := unix.Capset(&hdr, &dropped[0]); err != nil {
		t.Fatal(err)
	}
	err := open()
	if capErr := unix.Capset(&hdr, &caps[0]); capErr != nil {
		t.Fatal(capErr)
	}
	if err == nil {
		t.Fatal("openWorkspace() succeeded without CAP_CHOWN")
	}

	// As a driver that stopped halfway would leave it.
	if err := os.MkdirAll(upper+".new", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := open(); err != nil {
		t.Fatalf("openWorkspace(): %v", err)
	}
	var st unix.Stat_t
	if err := unix.Stat(upper, &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid != 1000 || st.Gid != 2000 {
		t.Errorf("upper is owned by %d:%d, want 1000:2000", st.Uid, st.Gid)
	}
}

func TestMountReadOnlyMerge(t *testing.T) {
	ws := newWorkspace(t)
	a := makeSource(t, ws, "a", map[string]string{"a.txt": "from-a", "both.txt": "from-a"})
	b := makeSource(t, ws, "b", map[string]string{"b.txt": "from-b", "both.txt": "from-b"})
	target := makeTarget(t, ws)

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-ro",
		Target:   target,
		Sources:  []backend.Source{{Path: a, Mode: modeRO}, {Path: b, Mode: modeRO}},
		Options:  be.DefaultOptions(),
	}
	if err := be.Mount(context.Background(), spec); err != nil {
		t.Fatalf("Mount: %v", err)
	}

	wantContent(t, filepath.Join(target, "a.txt"), "from-a")
	wantContent(t, filepath.Join(target, "b.txt"), "from-b")
	// Leftmost source wins on lookup.
	wantContent(t, filepath.Join(target, "both.txt"), "from-a")

	// No upperdir means no writable layer, whatever the request said.
	if err := os.WriteFile(filepath.Join(target, "new.txt"), []byte("x"), 0o644); err == nil {
		t.Error("write to an all-RO merge succeeded, want a read-only filesystem")
	}
}

func TestMountWritableUpper(t *testing.T) {
	ws := newWorkspace(t)
	rw := makeSource(t, ws, "rw", nil)
	ro := makeSource(t, ws, "ro", map[string]string{"lower.txt": "from-lower"})
	target := makeTarget(t, ws)

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-rw",
		Target:   target,
		Sources:  []backend.Source{{Path: rw, Mode: modeRW}, {Path: ro, Mode: modeRO}},
		Options:  be.DefaultOptions(),
	}
	if err := be.Mount(context.Background(), spec); err != nil {
		t.Fatalf("Mount: %v", err)
	}

	wantContent(t, filepath.Join(target, "lower.txt"), "from-lower")
	if err := os.WriteFile(filepath.Join(target, "new.txt"), []byte("written"), 0o644); err != nil {
		t.Fatalf("write to the merge: %v", err)
	}

	// Writes land in the driver-created workspace, not at the volume root, and the
	// lower is untouched.
	wantContent(t, filepath.Join(rw, workspaceDir, upperName, "new.txt"), "written")
	if _, err := os.Stat(filepath.Join(ro, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("stat lower/new.txt = %v, want not-exist", err)
	}

	// Copy-up: editing a lower file writes a copy to the upper.
	if err := os.WriteFile(filepath.Join(target, "lower.txt"), []byte("edited"), 0o644); err != nil {
		t.Fatalf("edit a lower file: %v", err)
	}
	wantContent(t, filepath.Join(rw, workspaceDir, upperName, "lower.txt"), "edited")
	wantContent(t, filepath.Join(ro, "lower.txt"), "from-lower")
}

func TestMountReadOnlyRequestOverridesWritableSource(t *testing.T) {
	ws := newWorkspace(t)
	rw := makeSource(t, ws, "rw", nil)
	ro := makeSource(t, ws, "ro", map[string]string{"lower.txt": "from-lower"})
	target := makeTarget(t, ws)

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-forced-ro",
		Target:   target,
		Sources:  []backend.Source{{Path: rw, Mode: modeRW}, {Path: ro, Mode: modeRO}},
		Options:  be.DefaultOptions(),
		ReadOnly: true,
	}
	if err := be.Mount(context.Background(), spec); err != nil {
		t.Fatalf("Mount: %v", err)
	}

	wantContent(t, filepath.Join(target, "lower.txt"), "from-lower")
	if err := os.WriteFile(filepath.Join(target, "new.txt"), []byte("x"), 0o644); err == nil {
		t.Error("write to a readOnly merge succeeded, want a read-only filesystem")
	}
}

func TestMountSingleSourceIsABind(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		// where the merged content is expected to live in the source volume
		contentDir string
	}{
		{name: "read-only source", mode: modeRO, contentDir: "."},
		{name: "writable source", mode: modeRW, contentDir: filepath.Join(workspaceDir, upperName)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := newWorkspace(t)
			src := makeSource(t, ws, "src", nil)
			target := makeTarget(t, ws)

			content := filepath.Join(src, tc.contentDir)
			if err := os.MkdirAll(content, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(content, "only.txt"), []byte("alone"), 0o644); err != nil {
				t.Fatal(err)
			}

			be := newBackend(t)
			spec := backend.MountSpec{
				VolumeID: "vol-single",
				Target:   target,
				Sources:  []backend.Source{{Path: src, Mode: tc.mode}},
				Options:  be.DefaultOptions(),
			}
			if err := be.Mount(context.Background(), spec); err != nil {
				t.Fatalf("Mount: %v", err)
			}
			wantContent(t, filepath.Join(target, "only.txt"), "alone")
		})
	}
}

// The classic mount API is the fallback on kernels without fsopen. CI kernels
// have fsopen, so mountUnion would never reach it: call it directly.
func TestMountClassicMatchesFsconfig(t *testing.T) {
	ws := newWorkspace(t)
	rw := makeSource(t, ws, "rw", nil)
	ro := makeSource(t, ws, "ro", map[string]string{"lower.txt": "from-lower"})
	target := makeTarget(t, ws)

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-classic",
		Target:   target,
		Sources:  []backend.Source{{Path: rw, Mode: modeRW}, {Path: ro, Mode: modeRO}},
		Options:  be.DefaultOptions(),
	}
	l, err := planLayout(spec)
	if err != nil {
		t.Fatalf("planLayout: %v", err)
	}
	if err := os.MkdirAll(l.work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(l.upper, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := mountClassic(l, target, be.Schema()); err != nil {
		t.Fatalf("mountClassic: %v", err)
	}

	wantContent(t, filepath.Join(target, "lower.txt"), "from-lower")
	if err := os.WriteFile(filepath.Join(target, "new.txt"), []byte("written"), 0o644); err != nil {
		t.Fatalf("write to the merge: %v", err)
	}
	wantContent(t, filepath.Join(rw, workspaceDir, upperName, "new.txt"), "written")
}

func TestUnmountIsIdempotent(t *testing.T) {
	ws := newWorkspace(t)
	src := makeSource(t, ws, "src", map[string]string{"f.txt": "x"})
	target := makeTarget(t, ws)

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-unmount",
		Target:   target,
		Sources:  []backend.Source{{Path: src, Mode: modeRO}},
		Options:  be.DefaultOptions(),
	}
	if err := be.Mount(context.Background(), spec); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := be.Unmount(context.Background(), spec.VolumeID, target); err != nil {
			t.Fatalf("Unmount %d: %v", i, err)
		}
	}
	// Unmounting a path that was never mounted is not an error either.
	if err := be.Unmount(context.Background(), "vol-never", filepath.Join(ws, "src")); err != nil {
		t.Fatalf("Unmount of an unmounted path: %v", err)
	}
}

// The RW volume is pod-writable, so a symlink planted in it must not redirect
// the writable layer outside the volume.
func TestMountRefusesSymlinkedWorkspace(t *testing.T) {
	for _, link := range []string{workspaceDir, filepath.Join(workspaceDir, upperName)} {
		t.Run(link, func(t *testing.T) {
			ws := newWorkspace(t)
			rw := makeSource(t, ws, "rw", nil)
			ro := makeSource(t, ws, "ro", map[string]string{"lower.txt": "from-lower"})
			elsewhere := makeSource(t, ws, "elsewhere", nil)
			target := makeTarget(t, ws)

			if err := os.MkdirAll(filepath.Join(rw, filepath.Dir(link)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, filepath.Join(rw, link)); err != nil {
				t.Fatal(err)
			}

			be := newBackend(t)
			spec := backend.MountSpec{
				VolumeID: "vol-symlink",
				Target:   target,
				Sources:  []backend.Source{{Path: rw, Mode: modeRW}, {Path: ro, Mode: modeRO}},
				Options:  be.DefaultOptions(),
			}
			if err := be.Mount(context.Background(), spec); err == nil {
				t.Fatal("Mount succeeded with a symlinked workspace, want an error")
			}
			if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
				t.Errorf("symlink target got %d entries, want none", len(entries))
			}
		})
	}
}

// Sources are resolved and checked before the mount, so a symlink found in their
// path at mount time was swapped in since.
func TestMountRefusesSymlinkedSource(t *testing.T) {
	for _, mode := range []string{modeRW, modeRO} {
		t.Run(mode, func(t *testing.T) {
			ws := newWorkspace(t)
			ro := makeSource(t, ws, "ro", map[string]string{"lower.txt": "from-lower"})
			makeSource(t, ws, "elsewhere", map[string]string{"secret.txt": "secret"})
			if err := os.Symlink(filepath.Join(ws, "elsewhere"), filepath.Join(ws, "link")); err != nil {
				t.Fatal(err)
			}
			target := makeTarget(t, ws)

			be := newBackend(t)
			spec := backend.MountSpec{
				VolumeID: "vol-swapped",
				Target:   target,
				Sources:  []backend.Source{{Path: filepath.Join(ws, "link"), Mode: mode}, {Path: ro, Mode: modeRO}},
				Options:  be.DefaultOptions(),
			}
			if err := be.Mount(context.Background(), spec); err == nil {
				t.Fatal("Mount succeeded with a symlinked source, want an error")
			}
		})
	}
}

func TestMountRefusesUnsupportedUpperFS(t *testing.T) {
	root := t.TempDir()
	var st unix.Statfs_t
	if err := unix.Statfs(root, &st); err != nil {
		t.Fatal(err)
	}
	if st.Type != unix.OVERLAYFS_SUPER_MAGIC {
		t.Skipf("%s is not on overlayfs", root)
	}
	rw := makeSource(t, root, "rw", nil)
	ro := makeSource(t, newWorkspace(t), "ro", map[string]string{"lower.txt": "from-lower"})
	target := makeTarget(t, newWorkspace(t))

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-upperfs",
		Target:   target,
		Sources:  []backend.Source{{Path: rw, Mode: modeRW}, {Path: ro, Mode: modeRO}},
		Options:  be.DefaultOptions(),
	}
	err := be.Mount(context.Background(), spec)
	if err == nil || !strings.Contains(err.Error(), "is on overlay") {
		t.Fatalf("Mount error = %v, want one naming the upper filesystem", err)
	}
	if _, err := os.Stat(filepath.Join(rw, workspaceDir)); !os.IsNotExist(err) {
		t.Errorf("workspace was created on the refused filesystem: %v", err)
	}
}

// A shared view is the same overlay: writes through either land in the one upper,
// and it outlives the mount it was bound from.
func TestShareIsTheSameOverlay(t *testing.T) {
	ws := newWorkspace(t)
	rw := makeSource(t, ws, "rw", nil)
	ro := makeSource(t, ws, "ro", map[string]string{"lower.txt": "from-lower"})
	target := makeTarget(t, ws)
	view := filepath.Join(ws, "view")
	if err := os.MkdirAll(view, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unmountUnion(view) })

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-share",
		Target:   target,
		Sources:  []backend.Source{{Path: rw, Mode: modeRW}, {Path: ro, Mode: modeRO}},
		Options:  be.DefaultOptions(),
	}
	if err := be.Mount(context.Background(), spec); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	if err := be.Share(context.Background(), "vol-share-2", target, view, false); err != nil {
		t.Fatalf("Share: %v", err)
	}

	wantContent(t, filepath.Join(view, "lower.txt"), "from-lower")
	if err := os.WriteFile(filepath.Join(view, "new.txt"), []byte("via-view"), 0o644); err != nil {
		t.Fatalf("write through the view: %v", err)
	}
	wantContent(t, filepath.Join(target, "new.txt"), "via-view")
	wantContent(t, filepath.Join(rw, workspaceDir, upperName, "new.txt"), "via-view")

	if err := be.Unmount(context.Background(), "vol-share", target); err != nil {
		t.Fatalf("Unmount: %v", err)
	}
	wantContent(t, filepath.Join(view, "new.txt"), "via-view")
}

func TestShareReadOnly(t *testing.T) {
	ws := newWorkspace(t)
	rw := makeSource(t, ws, "rw", nil)
	target := makeTarget(t, ws)
	view := filepath.Join(ws, "view")
	if err := os.MkdirAll(view, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unmountUnion(view) })

	be := newBackend(t)
	spec := backend.MountSpec{
		VolumeID: "vol-share-ro",
		Target:   target,
		Sources:  []backend.Source{{Path: rw, Mode: modeRW}, {Path: makeSource(t, ws, "ro", nil), Mode: modeRO}},
		Options:  be.DefaultOptions(),
		ReadOnly: true,
	}
	if err := be.Mount(context.Background(), spec); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	if err := be.Share(context.Background(), "vol-share-ro-2", target, view, true); err != nil {
		t.Fatalf("Share: %v", err)
	}
	if err := os.WriteFile(filepath.Join(view, "x"), []byte("x"), 0o644); err == nil {
		t.Error("write through a read-only view succeeded")
	}
}
