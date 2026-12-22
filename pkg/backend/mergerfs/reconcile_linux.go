//go:build linux

package mergerfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/fusemount"
	"k8s.io/klog/v2"
)

// ids returns the volumes with a state file. Shared views come last, so they bind
// to unions this pass has just remounted.
func (b *mergerfsBackend) ids() ([]string, error) {
	states, errs := b.states.LoadAll()
	sort.SliceStable(states, func(i, j int) bool { return states[i].SharedFrom == "" && states[j].SharedFrom != "" })
	ids := make([]string, len(states))
	for i, st := range states {
		ids[i] = st.VolumeID
	}
	// Called at the start of each pass, so the counters of volumes that are gone
	// do not pile up.
	b.stale.retain(ids)
	b.backoff.retain(ids)
	return ids, errors.Join(errs...)
}

// reconcile checks one volume. logLive reports the live mounts, which on startup
// are the ones an earlier driver left running.
func (b *mergerfsBackend) reconcile(ctx context.Context, id string, logLive bool) {
	st, err := b.states.Load(id)
	if err != nil {
		// Unmounted while this pass was waiting for the lock.
		if !errors.Is(err, fs.ErrNotExist) {
			klog.Errorf("mergerfs: reconcile: %v", err)
		}
		return
	}

	// A daemon that is alive but stuck never answers, which a plain statfs would
	// carry into this pass for good, holding the lock of the volume.
	state, err := b.probe.Probe(st.Target)
	if errors.Is(err, fusemount.ErrHung) {
		// Its daemon, if it has one, is alive and may recover, and a remount would cut
		// off its consumers for good. A branch that does not answer the daemon can be
		// what it is stuck on, and cloning that again is safe.
		klog.Warningf("mergerfs: %s does not answer, leaving it alone", st.Target)
		b.repairBranches(st)
		return
	}

	switch state {
	case fusemount.Live:
		if logLive {
			klog.Infof("mergerfs: found live mount %s", st.Target)
		}
		// A serving daemon is never stopped or replaced, whatever else is wrong: its
		// consumers hold copies of its mount that a new daemon would leave dead.
		// A driver that died between mounting and sealing left the control file
		// writable. Views carry the seal of their source.
		if sealControl && st.SharedFrom == "" && !sealed(st.Target) {
			if err := sealControlFile(st.Target); err != nil {
				klog.Errorf("mergerfs: reconcile: %v", err)
			}
		}
		b.backoff.reset(id)
		b.setRepairBoot(st, "")
		b.repairBranches(st)
	case fusemount.Gone:
		// Kubelet removed the target: the volume is gone, and so is the reason to
		// keep its state.
		if err := b.removeState(id); err != nil {
			klog.Errorf("mergerfs: reconcile: %v", err)
		}
	case fusemount.Dead:
		b.repair(ctx, st)
	default:
		if err == nil && st.RepairBoot != "" && st.RepairBoot == bootID() {
			b.repair(ctx, st)
			return
		}
		// Otherwise a plain directory is either a mount still being set up, or a node that
		// rebooted, where kubelet republishes. Anything else says nothing about the
		// daemon, and a remount would not help.
		if err != nil {
			klog.Warningf("mergerfs: %s: %v, leaving it alone", st.Target, err)
		}
	}
}

// repair replaces the dead or missing mount at the target of st.
func (b *mergerfsBackend) repair(ctx context.Context, st volumeState) {
	if st.SharedFrom != "" {
		b.rebindShared(st)
		return
	}
	if !b.backoff.ready(st.VolumeID, time.Now()) {
		klog.V(4).Infof("mergerfs: %s failed to remount, waiting before the next attempt", st.Target)
		return
	}
	klog.Warningf("mergerfs: %s is not a live mount, remounting", st.Target)
	if err := b.remountUnion(ctx, st); err != nil {
		klog.Errorf("mergerfs: reconcile: %v", err)
		b.backoff.failed(st.VolumeID, time.Now())
		return
	}
	b.backoff.reset(st.VolumeID)
}

// bootID is empty if the kernel does not tell, and then no failed repair is retried.
var bootID = sync.OnceValue(func() string {
	id, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		klog.Warningf("mergerfs: %v", err)
	}
	return strings.TrimSpace(string(id))
})

// setRepairBoot saves boot in the state of a volume. A failure, such as on a full
// disk, must not stop a repair: it only loses the retry of one that fails.
func (b *mergerfsBackend) setRepairBoot(st volumeState, boot string) {
	if st.RepairBoot == boot {
		return
	}
	st.RepairBoot = boot
	if err := b.states.Save(st.VolumeID, st); err != nil {
		klog.Errorf("mergerfs: reconcile: %v", err)
	}
}

func (b *mergerfsBackend) remountUnion(ctx context.Context, st volumeState) error {
	// Saved before the unmount: a failure or a shutdown from here on leaves a plain
	// directory, which takes writes onto the node disk until it is repaired.
	b.setRepairBoot(st, bootID())
	if err := fusemount.Unmount(st.Target); err != nil {
		return err
	}
	b.probe.Forget(st.Target)
	if err := b.scopes.Stop(ctx, st.VolumeID); err != nil {
		return err
	}
	if err := b.startDaemon(ctx, st); err != nil {
		return fmt.Errorf("remount %s: %w", st.Target, err)
	}
	return nil
}

func (b *mergerfsBackend) rebindShared(st volumeState) {
	if !b.serving(st.SharedFrom) {
		klog.V(4).Infof("mergerfs: %s is shared from %s, which is not live yet", st.Target, st.SharedFrom)
		return
	}
	b.setRepairBoot(st, bootID())
	klog.Warningf("mergerfs: %s is not a live mount, binding %s to it again", st.Target, st.SharedFrom)
	if err := fusemount.Unmount(st.Target); err != nil {
		klog.Errorf("mergerfs: reconcile: %v", err)
		return
	}
	b.probe.Forget(st.Target)
	if err := fusemount.Bind(st.SharedFrom, st.Target, st.ReadOnly); err != nil {
		klog.Errorf("mergerfs: reconcile: rebind %s: %v", st.Target, err)
	}
}
