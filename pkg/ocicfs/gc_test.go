// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package ocicfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"

	"github.com/foundriesio/ocicfs/internal/devtest"
	"github.com/foundriesio/ocicfs/internal/imagestore"
	"github.com/foundriesio/ocicfs/internal/octest"
	"github.com/foundriesio/ocicfs/internal/verity"
)

const gcSharedBody = "shared payload stored once in the CAS, larger than the inline threshold\n"

// gcEngine opens an engine on a verity-capable root and pulls one image
// holding a shared file and one unique file, skipping outside the privileged
// dev container.
func gcEngine(t *testing.T, unique string) (Engine, string, octest.Layout) {
	t.Helper()
	storeRoot, cleanup, err := devtest.VerityRoot()
	if errors.Is(err, devtest.ErrNoVerity) {
		t.Skipf("verity-capable store root unavailable: %v", err)
	}
	if err != nil {
		t.Fatalf("VerityRoot: %v", err)
	}
	t.Cleanup(cleanup)
	if _, err := exec.LookPath("mkcomposefs"); err != nil {
		t.Skip("mkcomposefs not found in PATH")
	}

	eng, err := New(registryConfig(storeRoot))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lay := gcPull(t, eng, unique)
	return eng, storeRoot, lay
}

func gcPull(t *testing.T, eng Engine, unique string) octest.Layout {
	t.Helper()
	lay, err := octest.BuildSingleLayerGzip(t.TempDir(), hostPlatform(),
		octest.File{Name: "etc/shared.txt", Mode: 0o644, Body: gcSharedBody},
		octest.File{Name: "etc/" + unique + ".txt", Mode: 0o644, Body: "unique payload for " + unique + ", padded far beyond the sixty-four byte inline threshold\n"},
	)
	if err != nil {
		t.Fatalf("build layout: %v", err)
	}
	if _, err := eng.Pull(context.Background(), lay.Ref, WithFromDir(lay.Dir)); devtest.IsVerityUnsupported(err) {
		t.Skipf("fs-verity unsupported on the test filesystem: %v", err)
	} else if err != nil {
		t.Fatalf("Pull %s: %v", lay.Ref, err)
	}
	return lay
}

func gcUniqueDigest(unique string) digest.Digest {
	return digest.SHA256.FromString("unique payload for " + unique + ", padded far beyond the sixty-four byte inline threshold\n")
}

func assertObjectAbsent(t *testing.T, root string, d digest.Digest) {
	t.Helper()
	if _, err := os.Stat(octest.ObjectPath(root, d)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("object %s still present: %v", d, err)
	}
}

// assertNoEmptyDirs asserts gc pruned the empty shard directories deletion
// left behind across the store's fan-out trees.
func assertNoEmptyDirs(t *testing.T, storeRoot string) {
	t.Helper()
	for _, tree := range []string{
		filepath.Join(storeRoot, "objects", "sha256"),
		filepath.Join(storeRoot, "objects", "fsverity-sha256-12"),
		filepath.Join(storeRoot, "images", "sha256"),
		filepath.Join(storeRoot, "layers", "sha256"),
		filepath.Join(storeRoot, "refs", "sha256"),
		filepath.Join(storeRoot, "holds", "sha256"),
	} {
		err := filepath.WalkDir(tree, func(path string, de fs.DirEntry, walkErr error) error {
			if walkErr != nil || path == tree || !de.IsDir() {
				return walkErr
			}
			entries, err := os.ReadDir(path)
			if err != nil {
				return err
			}
			if len(entries) == 0 {
				t.Errorf("empty directory %s survived gc", path)
			}
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("walk %s: %v", tree, err)
		}
	}
}

// TestGCReclaimsUnwantedKeepsShared is the core sweep contract: after one of
// two overlapping images is removed, gc reclaims its unshared objects and
// keeps everything the surviving image still references, and a prior dry run
// reports the same counts while deleting nothing.
func TestGCReclaimsUnwantedKeepsShared(t *testing.T) {
	eng, storeRoot, layA := gcEngine(t, "keep")
	layB := gcPull(t, eng, "drop")
	ctx := context.Background()

	bBinding := readPullBinding(t, storeRoot, layB.Root, layB.Platform)
	bImage := bBinding.RootFS.Descriptor.Digest
	if err := eng.Remove(ctx, layB.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	dry, err := eng.GC(ctx, WithDryRun())
	if err != nil {
		t.Fatalf("GC dry run: %v", err)
	}
	if dry.ObjectsRemoved == 0 || dry.BytesFreed == 0 {
		t.Fatalf("dry run = %+v, want removals reported", dry)
	}
	assertObjectExists(t, storeRoot, layB.Manifest)
	assertObjectExists(t, storeRoot, gcUniqueDigest("drop"))

	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if report.ObjectsRemoved != dry.ObjectsRemoved || report.BytesFreed != dry.BytesFreed ||
		report.BindingsRemoved != dry.BindingsRemoved {
		t.Fatalf("GC = %+v, dry run promised %+v", report, dry)
	}
	if report.InUseSkipped != 0 {
		t.Fatalf("GC = %+v, want no in-use skips", report)
	}
	// The listing names every deleted store object; orphan view entries, the
	// only ObjectsRemoved contributors it omits, need external damage to
	// exist, so here the two agree exactly.
	if len(report.Removed) != report.ObjectsRemoved {
		t.Fatalf("GC listed %d removed digests, counted %d", len(report.Removed), report.ObjectsRemoved)
	}
	for _, d := range report.Removed {
		if digest.Digest(d).Validate() != nil {
			t.Fatalf("GC listed malformed digest %q", d)
		}
	}

	// The removed image's own chain and objects are gone...
	assertObjectAbsent(t, storeRoot, layB.Manifest)
	assertObjectAbsent(t, storeRoot, layB.Config)
	assertObjectAbsent(t, storeRoot, bImage)
	assertObjectAbsent(t, storeRoot, gcUniqueDigest("drop"))
	// ...while everything the survivor references stays, including the shared
	// file object.
	assertObjectExists(t, storeRoot, layA.Manifest)
	assertObjectExists(t, storeRoot, digest.SHA256.FromString(gcSharedBody))
	assertObjectExists(t, storeRoot, gcUniqueDigest("keep"))
	assertNoEmptyDirs(t, storeRoot)

	target := t.TempDir()
	if err := eng.Mount(ctx, layA.Ref, target); err != nil {
		t.Fatalf("Mount survivor: %v", err)
	}
	t.Cleanup(func() {
		if err := eng.Unmount(context.Background(), target); err != nil && !errors.Is(err, ErrNotMounted) {
			t.Errorf("Unmount: %v", err)
		}
	})
	data, err := os.ReadFile(filepath.Join(target, "etc", "shared.txt")) // #nosec G304 -- mount target under t-managed dir
	if err != nil || string(data) != gcSharedBody {
		t.Fatalf("read through survivor mount = %q, %v", data, err)
	}
}

// TestGCInUseTransitiveProtection pins the decision record's transitive rule:
// an in-use-but-unwanted image survives via its mount lock, and the data
// objects only it references survive via the redirect walk of that locked
// image — then fall together once unmounted.
func TestGCInUseTransitiveProtection(t *testing.T) {
	eng, storeRoot, lay := gcEngine(t, "inuse")
	ctx := context.Background()
	image := readPullBinding(t, storeRoot, lay.Root, lay.Platform).RootFS.Descriptor.Digest

	target := filepath.Join(t.TempDir(), "meta")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := eng.Mount(ctx, lay.Ref, target, WithMetadataOnly()); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	mounted := true
	t.Cleanup(func() {
		if !mounted {
			return
		}
		if err := eng.Unmount(context.Background(), target); err != nil {
			t.Errorf("Unmount: %v", err)
		}
	})
	if err := eng.Remove(ctx, lay.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC while mounted: %v", err)
	}
	if report.InUseSkipped == 0 {
		t.Fatalf("GC = %+v, want the mounted image skipped as in use", report)
	}
	assertObjectExists(t, storeRoot, image)
	assertObjectExists(t, storeRoot, digest.SHA256.FromString(gcSharedBody))
	assertObjectExists(t, storeRoot, gcUniqueDigest("inuse"))

	if err := eng.Unmount(ctx, target); err != nil {
		t.Fatalf("Unmount: %v", err)
	}
	mounted = false
	waitImageLockFree(t, storeRoot, image)

	report, err = eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC after unmount: %v", err)
	}
	if report.InUseSkipped != 0 || report.ObjectsRemoved == 0 {
		t.Fatalf("GC after unmount = %+v, want the image and its objects reclaimed", report)
	}
	assertObjectAbsent(t, storeRoot, image)
	assertObjectAbsent(t, storeRoot, digest.SHA256.FromString(gcSharedBody))
	assertObjectAbsent(t, storeRoot, gcUniqueDigest("inuse"))
	assertNoEmptyDirs(t, storeRoot)
}

// TestGCInUsePlainMountProtection covers the plain composefs mount with the
// same in-use contract as the metadata-only path: the mount's loop-held lock
// marks the image in use for exactly the mount's lifetime, so an unwanted
// mounted image and the objects it references survive a collection — and the
// live mount keeps serving their content — and everything falls on the first
// gc after unmount.
func TestGCInUsePlainMountProtection(t *testing.T) {
	eng, storeRoot, lay := gcEngine(t, "plaininuse")
	ctx := context.Background()
	image := readPullBinding(t, storeRoot, lay.Root, lay.Platform).RootFS.Descriptor.Digest

	target := filepath.Join(t.TempDir(), "mnt")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := eng.Mount(ctx, lay.Ref, target); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	mounted := true
	t.Cleanup(func() {
		if !mounted {
			return
		}
		if err := eng.Unmount(context.Background(), target); err != nil {
			t.Errorf("Unmount: %v", err)
		}
	})
	if err := eng.Remove(ctx, lay.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC while mounted: %v", err)
	}
	if report.InUseSkipped == 0 {
		t.Fatalf("GC = %+v, want the mounted image skipped as in use", report)
	}
	assertObjectExists(t, storeRoot, image)
	assertObjectExists(t, storeRoot, digest.SHA256.FromString(gcSharedBody))
	assertObjectExists(t, storeRoot, gcUniqueDigest("plaininuse"))
	data, err := os.ReadFile(filepath.Join(target, "etc", "shared.txt")) // #nosec G304 -- mount target under t-managed dir
	if err != nil || string(data) != gcSharedBody {
		t.Fatalf("read through the live mount after gc = %q, %v", data, err)
	}

	if err := eng.Unmount(ctx, target); err != nil {
		t.Fatalf("Unmount: %v", err)
	}
	mounted = false
	waitImageLockFree(t, storeRoot, image)

	report, err = eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC after unmount: %v", err)
	}
	if report.InUseSkipped != 0 || report.ObjectsRemoved == 0 {
		t.Fatalf("GC after unmount = %+v, want the image and its objects reclaimed", report)
	}
	assertObjectAbsent(t, storeRoot, image)
	assertObjectAbsent(t, storeRoot, digest.SHA256.FromString(gcSharedBody))
	assertObjectAbsent(t, storeRoot, gcUniqueDigest("plaininuse"))
	assertNoEmptyDirs(t, storeRoot)
}

// waitImageLockFree polls the image object's flock until an exclusive
// non-blocking probe succeeds: the unmount's loop teardown is deferred kernel
// work, so the in-use lock can read busy for a moment after Unmount returns.
func waitImageLockFree(t *testing.T, storeRoot string, image digest.Digest) {
	t.Helper()
	f, err := os.Open(octest.ObjectPath(storeRoot, image)) // #nosec G304 -- store object path under the test root
	if err != nil {
		t.Fatalf("open image object: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close image object: %v", err)
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil { // #nosec G115 -- a file descriptor always fits in int
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the image lock to release after unmount")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil { // #nosec G115 -- a file descriptor always fits in int
		t.Fatalf("unlock image object: %v", err)
	}
}

// TestGCHoldProtectsWithoutRef pins hold as a first-class wanted root: an
// image whose only anchor is a hold survives in full, and falls once
// released.
func TestGCHoldProtectsWithoutRef(t *testing.T) {
	eng, storeRoot, lay := gcEngine(t, "held")
	ctx := context.Background()
	image := readPullBinding(t, storeRoot, lay.Root, lay.Platform).RootFS.Descriptor.Digest

	if err := eng.Hold(ctx, lay.Root.String(), "keeper"); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	// Drop the ref record only, leaving the binding: the hold alone wants the
	// image now.
	if err := os.Remove(octest.RefPath(storeRoot, mustNormalizeRef(t, lay.Ref))); err != nil {
		t.Fatalf("remove ref record: %v", err)
	}

	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC while held: %v", err)
	}
	if report.BindingsRemoved != 0 {
		t.Fatalf("GC = %+v, want the held image's binding kept", report)
	}
	assertObjectExists(t, storeRoot, image)
	assertObjectExists(t, storeRoot, lay.Manifest)
	assertObjectExists(t, storeRoot, gcUniqueDigest("held"))

	if err := eng.Release(ctx, lay.Root.String(), "keeper"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	report, err = eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC after release: %v", err)
	}
	if report.BindingsRemoved != 1 || report.ObjectsRemoved == 0 {
		t.Fatalf("GC after release = %+v, want the binding and objects reclaimed", report)
	}
	assertObjectAbsent(t, storeRoot, image)
	assertObjectAbsent(t, storeRoot, gcUniqueDigest("held"))
}

// TestGCHeldLooseObjects pins the held-root classifier: a held loose object —
// including one that happens to be JSON — is protected by its digest alone
// and must neither abort the collection nor be routed into chain resolution.
func TestGCHeldLooseObjects(t *testing.T) {
	eng, storeRoot, _ := gcEngine(t, "anchor")
	e := eng.(*engine)
	ctx := context.Background()

	loose, _, err := e.obj.WriteObject(ctx, strings.NewReader("held loose bytes, not an image"))
	if err != nil {
		t.Fatalf("WriteObject: %v", err)
	}
	looseJSON, _, err := e.obj.WriteObject(ctx, strings.NewReader(`{"some":"json","that":"is not OCI metadata"}`))
	if err != nil {
		t.Fatalf("WriteObject: %v", err)
	}
	for _, d := range []digest.Digest{loose, looseJSON} {
		unlock, err := e.holds.Lock(d)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		err = e.holds.Hold(d, "keeper")
		unlock()
		if err != nil {
			t.Fatalf("Hold: %v", err)
		}
	}

	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC with held loose objects: %v", err)
	}
	assertObjectExists(t, storeRoot, loose)
	assertObjectExists(t, storeRoot, looseJSON)

	for _, d := range []digest.Digest{loose, looseJSON} {
		if err := eng.Release(ctx, d.String(), "keeper"); err != nil {
			t.Fatalf("Release: %v", err)
		}
	}
	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC after release: %v", err)
	}
	assertObjectAbsent(t, storeRoot, loose)
	assertObjectAbsent(t, storeRoot, looseJSON)
}

// TestGCAbortsOnBrokenRoots pins the fail-safe: any wanted root gc cannot
// fully enumerate aborts the whole collection with the remedy, deleting
// nothing.
func TestGCAbortsOnBrokenRoots(t *testing.T) {
	ctx := context.Background()

	t.Run("corrupt ref record", func(t *testing.T) {
		eng, storeRoot, _ := gcEngine(t, "corruptref")
		dir := filepath.Join(storeRoot, "refs", "sha256", "aa")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, strings.Repeat("b", 62)+".json"), []byte(`{"schema":"wrong"}`), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		_, err := eng.GC(ctx)
		if err == nil || !strings.Contains(err.Error(), "invalid ref record") {
			t.Fatalf("GC = %v, want the invalid-record abort", err)
		}
		assertObjectExists(t, storeRoot, gcUniqueDigest("corruptref"))
	})

	t.Run("wanted image missing its binding", func(t *testing.T) {
		eng, storeRoot, lay := gcEngine(t, "nobinding")
		if err := os.Remove(octest.BindingPath(storeRoot, lay.Root, lay.Platform)); err != nil {
			t.Fatalf("remove binding: %v", err)
		}
		_, err := eng.GC(ctx)
		if err == nil || !strings.Contains(err.Error(), "has no binding") ||
			!strings.Contains(err.Error(), "`ocicfs remove` the reference to stop wanting it") || strings.Contains(err.Error(), "ocicfs release") {
			t.Fatalf("GC = %v, want the missing-binding abort naming pull or remove", err)
		}
		assertObjectExists(t, storeRoot, gcUniqueDigest("nobinding"))
	})

	t.Run("referenced and held image missing its binding", func(t *testing.T) {
		eng, storeRoot, lay := gcEngine(t, "mixednobinding")
		if err := eng.Hold(ctx, lay.Ref, "keeper"); err != nil {
			t.Fatalf("Hold: %v", err)
		}
		if err := os.Remove(octest.BindingPath(storeRoot, lay.Root, lay.Platform)); err != nil {
			t.Fatalf("remove binding: %v", err)
		}
		_, err := eng.GC(ctx)
		if err == nil || !strings.Contains(err.Error(), "has no binding") ||
			!strings.Contains(err.Error(), "once no program holds the image") || strings.Contains(err.Error(), "--force") {
			t.Fatalf("GC = %v, want the missing-binding abort leaving remove until the hold is released", err)
		}
		// The remedy holds: remove refuses while the hold stands.
		if err := eng.Remove(ctx, lay.Ref); err == nil || !strings.Contains(err.Error(), "held by keeper") {
			t.Fatalf("Remove = %v, want the refusal naming the holder", err)
		}
		assertObjectExists(t, storeRoot, gcUniqueDigest("mixednobinding"))
	})

	t.Run("held image with no binding", func(t *testing.T) {
		eng, storeRoot, lay := gcEngine(t, "heldnobinding")
		if err := eng.Hold(ctx, lay.Root.String(), "keeper"); err != nil {
			t.Fatalf("Hold: %v", err)
		}
		if err := os.Remove(octest.RefPath(storeRoot, mustNormalizeRef(t, lay.Ref))); err != nil {
			t.Fatalf("remove ref record: %v", err)
		}
		if err := os.Remove(octest.BindingPath(storeRoot, lay.Root, lay.Platform)); err != nil {
			t.Fatalf("remove binding: %v", err)
		}
		_, err := eng.GC(ctx)
		if err == nil || !strings.Contains(err.Error(), "held image") || !strings.Contains(err.Error(), "no binding") ||
			!strings.Contains(err.Error(), "do not release a hold another program owns") || strings.Contains(err.Error(), "ocicfs release") {
			t.Fatalf("GC = %v, want the held-no-binding abort leaving the release to the hold's owner", err)
		}
		assertObjectExists(t, storeRoot, gcUniqueDigest("heldnobinding"))
	})

	t.Run("second alias with a broken resolved chain", func(t *testing.T) {
		eng, storeRoot, lay := gcEngine(t, "aliasbroken")
		// A second reference record to the same identity whose resolved root
		// names a blob the store does not hold: sharing an already-verified
		// identity must not exempt the alias's own chain from the fail-safe.
		data, err := os.ReadFile(octest.RefPath(storeRoot, mustNormalizeRef(t, lay.Ref))) // #nosec G304 -- test path derived from the ref it pulled
		if err != nil {
			t.Fatalf("read ref record: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("decode ref record: %v", err)
		}
		// The listing is sorted by ref string, so a "zzz" alias is verified
		// after the good record — the position the dedup would have skipped.
		const alias = "zzz-broken-alias"
		sum := sha256.Sum256([]byte(alias))
		doc["ref"] = alias
		doc["refKey"] = map[string]any{"algorithm": "sha256", "digest": "sha256:" + hex.EncodeToString(sum[:])}
		doc["resolved"] = map[string]any{"mediaType": "", "digest": digest.SHA256.FromString("absent resolved root").String(), "size": 1}
		mutated, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("encode alias record: %v", err)
		}
		aliasPath := octest.RefPath(storeRoot, alias)
		if err := os.MkdirAll(filepath.Dir(aliasPath), 0o755); err != nil {
			t.Fatalf("mkdir alias shard: %v", err)
		}
		if err := os.WriteFile(aliasPath, mutated, 0o644); err != nil {
			t.Fatalf("write alias record: %v", err)
		}
		_, err = eng.GC(ctx)
		if err == nil || !strings.Contains(err.Error(), "ref "+alias) {
			t.Fatalf("GC = %v, want the broken-alias abort naming ref %s", err, alias)
		}
		assertObjectExists(t, storeRoot, gcUniqueDigest("aliasbroken"))
	})

	t.Run("repointed binding", func(t *testing.T) {
		eng, storeRoot, layA := gcEngine(t, "repointkeep")
		layB := gcPull(t, eng, "repointother")
		// Repoint image A's binding at image B's composefs object without
		// updating the recorded fs-verity digest: the binding is deletion
		// authority for what gc preserves, so the mismatch must abort the
		// collection, not silently protect the wrong image.
		other := readPullBinding(t, storeRoot, layB.Root, layB.Platform).RootFS.Descriptor
		path := octest.BindingPath(storeRoot, layA.Root, layA.Platform)
		data, err := os.ReadFile(path) // #nosec G304 -- test path derived from the image it pulled
		if err != nil {
			t.Fatalf("read binding: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("decode binding: %v", err)
		}
		rootfs := doc["rootfs"].(map[string]any)
		desc := rootfs["descriptor"].(map[string]any)
		desc["digest"] = other.Digest.String()
		desc["size"] = other.Size
		mutated, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("encode binding: %v", err)
		}
		if err := os.WriteFile(path, mutated, 0o644); err != nil {
			t.Fatalf("write binding: %v", err)
		}
		_, err = eng.GC(ctx)
		if err == nil || !strings.Contains(err.Error(), "does not select this image's own composefs object") ||
			!strings.Contains(err.Error(), "a program that holds the image must release its hold first") {
			t.Fatalf("GC = %v, want the repointed-binding abort", err)
		}
		// The remedy holds: remove refuses while a hold stands.
		if err := eng.Hold(ctx, layA.Ref, "keeper"); err != nil {
			t.Fatalf("Hold: %v", err)
		}
		if err := eng.Remove(ctx, layA.Ref); err == nil || !strings.Contains(err.Error(), "held by keeper") {
			t.Fatalf("Remove = %v, want the refusal naming the holder", err)
		}
		assertObjectExists(t, storeRoot, gcUniqueDigest("repointkeep"))
		assertObjectExists(t, storeRoot, gcUniqueDigest("repointother"))
	})
}

// TestGCStoreBusy pins the fail-fast lock: gc never blocks behind a shared
// holder, it reports the busy store and the caller retries.
func TestGCStoreBusy(t *testing.T) {
	eng, err := New(Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e := eng.(*engine)
	unlock, err := e.lockStoreShared()
	if err != nil {
		t.Fatalf("lockStoreShared: %v", err)
	}
	if _, err := eng.GC(context.Background()); !errors.Is(err, ErrStoreBusy) {
		t.Fatalf("GC under a shared holder = %v, want ErrStoreBusy", err)
	}
	unlock()

	report, err := eng.GC(context.Background())
	if err != nil {
		t.Fatalf("GC on empty store: %v", err)
	}
	if report.ObjectsRemoved != 0 || report.BytesFreed != 0 || report.BindingsRemoved != 0 ||
		report.RefsRemoved != 0 || report.InUseSkipped != 0 || report.Candidates != 0 || len(report.Removed) != 0 {
		t.Fatalf("GC on empty store = %+v, want nothing removed", report)
	}
	if report.InventoryDuration < 0 || report.MarkSweepDuration < 0 {
		t.Fatalf("GC on empty store = %+v, want non-negative durations", report)
	}
}

// gcHook runs fn once, inside the next collection, after the inventory and
// before the store lock turns exclusive.
func gcHook(t *testing.T, fn func()) {
	t.Helper()
	gcBetweenPhases = func() {
		gcBetweenPhases = nil
		fn()
	}
	t.Cleanup(func() { gcBetweenPhases = nil })
}

// lockObjectShared takes the in-use lock a mounter would hold on object d,
// for the rest of the test.
func lockObjectShared(t *testing.T, storeRoot string, d digest.Digest) {
	t.Helper()
	f, err := os.Open(octest.ObjectPath(storeRoot, d)) // #nosec G304 -- store object path under the test root
	if err != nil {
		t.Fatalf("open object: %v", err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Errorf("close object: %v", err)
		}
	})
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH); err != nil { // #nosec G115 -- a file descriptor always fits in int
		t.Fatalf("Flock: %v", err)
	}
}

// TestGCPullDuringInventory pins fresh marking: an image whose objects the
// inventory saw unreferenced is pulled again while the inventory runs, and
// the collection neither fails nor removes it — the marks taken under the
// exclusive lock see the restored reference, not the stale listing.
func TestGCPullDuringInventory(t *testing.T) {
	eng, storeRoot, _ := gcEngine(t, "keep")
	ctx := context.Background()
	late := gcPull(t, eng, "late")
	if err := eng.Remove(ctx, late.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	gcHook(t, func() {
		if _, err := eng.Pull(ctx, late.Ref, WithFromDir(late.Dir)); err != nil {
			t.Fatalf("Pull %s: %v", late.Ref, err)
		}
	})
	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC with a pull during the inventory: %v", err)
	}
	if report.ObjectsRemoved != 0 || report.InUseSkipped != 0 {
		t.Fatalf("GC = %+v, want nothing removed", report)
	}
	assertObjectExists(t, storeRoot, late.Manifest)
	assertObjectExists(t, storeRoot, gcUniqueDigest("late"))
	assertObjectExists(t, storeRoot, gcUniqueDigest("keep"))
	if _, err := eng.Inspect(ctx, late.Ref); err != nil {
		t.Fatalf("Inspect after gc: %v", err)
	}
}

// TestGCMountDuringInventory pins the in-use probe under the exclusive lock:
// an orphan image mounted after the inventory judged nothing yet survives
// with the data objects it references, and a dry run reports none of them
// as removed either.
func TestGCMountDuringInventory(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []GCOption
	}{
		{name: "collect"},
		{name: "dry run", opts: []GCOption{WithDryRun()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, storeRoot, lay := gcEngine(t, "orphan")
			ctx := context.Background()
			image := readPullBinding(t, storeRoot, lay.Root, lay.Platform).RootFS.Descriptor.Digest
			if err := eng.Remove(ctx, lay.Ref); err != nil {
				t.Fatalf("Remove: %v", err)
			}

			gcHook(t, func() { lockObjectShared(t, storeRoot, image) })
			report, err := eng.GC(ctx, tc.opts...)
			if err != nil {
				t.Fatalf("GC: %v", err)
			}
			if report.InUseSkipped != 1 {
				t.Fatalf("GC = %+v, want exactly the mounted image skipped as in use", report)
			}
			if len(report.Removed) != report.ObjectsRemoved {
				t.Fatalf("GC listed %d removed digests, counted %d", len(report.Removed), report.ObjectsRemoved)
			}
			protected := []digest.Digest{image, digest.SHA256.FromString(gcSharedBody), gcUniqueDigest("orphan")}
			for _, d := range protected {
				if slices.Contains(report.Removed, d.String()) {
					t.Fatalf("GC = %+v, reports the protected object %s removed", report, d)
				}
				assertObjectExists(t, storeRoot, d)
			}
			// The orphan's metadata chain has no mounter and goes.
			if !slices.Contains(report.Removed, lay.Manifest.String()) {
				t.Fatalf("GC = %+v, want the orphan manifest %s removed", report, lay.Manifest)
			}
		})
	}
}

// TestGCBusyAfterInventory pins the second lock switch: a verb still holding
// the store lock shared when the inventory ends fails the collection with
// ErrStoreBusy and nothing deleted, and a retry once it is gone collects.
func TestGCBusyAfterInventory(t *testing.T) {
	eng, storeRoot, lay := gcEngine(t, "orphan")
	e := eng.(*engine)
	ctx := context.Background()
	if err := eng.Remove(ctx, lay.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	var unlock func()
	gcHook(t, func() {
		var err error
		if unlock, err = e.lockStoreShared(); err != nil {
			t.Fatalf("lockStoreShared: %v", err)
		}
	})
	if _, err := eng.GC(ctx); !errors.Is(err, ErrStoreBusy) {
		t.Fatalf("GC against a verb started during the inventory = %v, want ErrStoreBusy", err)
	}
	assertObjectExists(t, storeRoot, lay.Manifest)
	assertObjectExists(t, storeRoot, gcUniqueDigest("orphan"))

	unlock()
	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC retry: %v", err)
	}
	if report.ObjectsRemoved == 0 {
		t.Fatalf("GC retry = %+v, want the orphan reclaimed", report)
	}
	assertObjectAbsent(t, storeRoot, lay.Manifest)
	assertObjectAbsent(t, storeRoot, gcUniqueDigest("orphan"))
}

// TestGCKeepsObjectWrittenDuringInventory pins the one-cycle grace: an
// object the inventory never saw is not a candidate, whatever wants it, and
// the next collection reclaims it.
func TestGCKeepsObjectWrittenDuringInventory(t *testing.T) {
	eng, storeRoot, _ := gcEngine(t, "keep")
	e := eng.(*engine)
	ctx := context.Background()

	var stray digest.Digest
	gcHook(t, func() {
		var err error
		if stray, _, err = e.obj.WriteObject(ctx, strings.NewReader("written during the inventory, wanted by nothing")); err != nil {
			t.Fatalf("WriteObject: %v", err)
		}
	})
	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC: %v", err)
	}
	assertObjectExists(t, storeRoot, stray)

	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("second GC: %v", err)
	}
	assertObjectAbsent(t, storeRoot, stray)
	assertObjectExists(t, storeRoot, gcUniqueDigest("keep"))
}

// TestGCNewMountProtectsInventoriedObject pins the probe of objects written
// during the inventory: an image pulled then, mounted, and unreferenced
// again is no candidate itself, and its redirect walk still protects the
// inventoried data object it shares with an image already judged unwanted.
func TestGCNewMountProtectsInventoriedObject(t *testing.T) {
	eng, storeRoot, _ := gcEngine(t, "keep")
	ctx := context.Background()
	dropped := gcPull(t, eng, "drop")
	if err := eng.Remove(ctx, dropped.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	reused := gcUniqueDigest("drop")

	var image digest.Digest
	gcHook(t, func() {
		lay, err := octest.BuildSingleLayerGzip(t.TempDir(), hostPlatform(),
			octest.File{Name: "etc/shared.txt", Mode: 0o644, Body: gcSharedBody},
			octest.File{Name: "etc/drop.txt", Mode: 0o644, Body: "unique payload for drop, padded far beyond the sixty-four byte inline threshold\n"},
			octest.File{Name: "etc/late.txt", Mode: 0o644, Body: "a file that makes this a new image, padded past the sixty-four byte inline threshold\n"},
		)
		if err != nil {
			t.Fatalf("build layout: %v", err)
		}
		if _, err := eng.Pull(ctx, lay.Ref, WithFromDir(lay.Dir)); err != nil {
			t.Fatalf("Pull %s: %v", lay.Ref, err)
		}
		image = readPullBinding(t, storeRoot, lay.Root, lay.Platform).RootFS.Descriptor.Digest
		lockObjectShared(t, storeRoot, image)
		if err := eng.Remove(ctx, lay.Ref); err != nil {
			t.Fatalf("Remove: %v", err)
		}
	})
	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	assertObjectExists(t, storeRoot, image)
	assertObjectExists(t, storeRoot, reused)
	assertObjectExists(t, storeRoot, gcUniqueDigest("keep"))
	// The dropped image's own chain, which nothing mounted, goes.
	if !slices.Contains(report.Removed, dropped.Manifest.String()) {
		t.Fatalf("GC = %+v, want the dropped manifest %s removed", report, dropped.Manifest)
	}
	assertObjectAbsent(t, storeRoot, dropped.Manifest)
}

// TestGCSkipsUnmeasurableObject pins the inventory's conservative branch: an
// object without a measurable fs-verity digest cannot be proven unwanted —
// wanted per-file objects are marked only by fs-verity name — so gc must
// skip it with a warning, never delete it, and still complete.
func TestGCSkipsUnmeasurableObject(t *testing.T) {
	if verity.Mode == verity.ModeOff {
		t.Skip("a build made in off mode gives the store no fs-verity, so no object is unmeasurable")
	}
	eng, storeRoot, _ := gcEngine(t, "measure")
	raw := digest.SHA256.FromString("unmeasurable bytes")
	path := octest.ObjectPath(storeRoot, raw)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// Written directly, without the store's fs-verity seal: measuring it fails.
	if err := os.WriteFile(path, []byte("unmeasurable bytes"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if _, err := eng.GC(context.Background()); err != nil {
		t.Fatalf("GC: %v", err)
	}
	assertObjectExists(t, storeRoot, raw)
}

// TestGCAbortsOnHeldIndex pins the held-index abort and its remedy: bindings
// are keyed by the platform-manifest identity, never by an index, so a hold
// stranded on an index digest can only be released — the error must say so
// and must not send the operator on a futile pull.
func TestGCAbortsOnHeldIndex(t *testing.T) {
	eng, storeRoot, _ := gcEngine(t, "heldindex")
	e := eng.(*engine)
	ctx := context.Background()

	index, _, err := e.obj.WriteObject(ctx, strings.NewReader(
		`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`))
	if err != nil {
		t.Fatalf("WriteObject: %v", err)
	}
	unlock, err := e.holds.Lock(index)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	err = e.holds.Hold(index, "keeper")
	unlock()
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}

	_, err = eng.GC(ctx)
	if err == nil || !strings.Contains(err.Error(), "image index") || !strings.Contains(err.Error(), "release") ||
		strings.Contains(err.Error(), "ocicfs pull") {
		t.Fatalf("GC = %v, want the held-index abort naming release only", err)
	}
	assertObjectExists(t, storeRoot, gcUniqueDigest("heldindex"))
	assertObjectExists(t, storeRoot, index)
	if err := eng.Release(ctx, index.String(), "keeper"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC after release: %v", err)
	}
	assertObjectExists(t, storeRoot, gcUniqueDigest("heldindex"))
	assertObjectAbsent(t, storeRoot, index)
}

// Payloads for the shadowed-content fixtures, each past the inline threshold
// so every one becomes its own object rather than riding inside the image.
const (
	gcWhitedOutBody = "payload whited out by the upper layer, padded past the sixty-four byte inline threshold\n"
	gcOldBody       = "first version of an edited file, padded past the sixty-four byte inline threshold\n"
	gcNewBody       = "second version of an edited file, padded past the sixty-four byte inline threshold\n"
)

// gcPullShadowed pulls a two-layer image whose upper layer whites out one file
// of the lower layer and overwrites another, so the store ends up holding two
// objects the merged image does not reference. removed names the payload the
// whiteout hides, letting a caller point it at content another image wants.
func gcPullShadowed(t *testing.T, eng Engine, removed string) octest.Layout {
	t.Helper()
	lay, err := octest.BuildImage(t.TempDir(), octest.ImageSpec{
		Platform: hostPlatform(),
		Layers: []octest.LayerSpec{
			{Files: []octest.File{
				{Name: "etc", Mode: 0o755, Dir: true},
				{Name: "etc/gone.txt", Mode: 0o644, Body: removed},
				{Name: "etc/edited.txt", Mode: 0o644, Body: gcOldBody},
			}},
			{Files: []octest.File{
				{Name: "etc/.wh.gone.txt", Mode: 0o000},
				{Name: "etc/edited.txt", Mode: 0o644, Body: gcNewBody},
			}},
		},
	})
	if err != nil {
		t.Fatalf("build shadowed layout: %v", err)
	}
	if _, err := eng.Pull(context.Background(), lay.Ref, WithFromDir(lay.Dir)); devtest.IsVerityUnsupported(err) {
		t.Skipf("fs-verity unsupported on the test filesystem: %v", err)
	} else if err != nil {
		t.Fatalf("Pull %s: %v", lay.Ref, err)
	}
	return lay
}

// TestGCReclaimsShadowedObjects asserts that content a later layer whites out
// or overwrites is stored during the pull — a scan cannot know what the layers
// above it do — and is then reclaimed by gc even though the image that stored
// it is still referenced. The surviving version and the image itself stay.
func TestGCReclaimsShadowedObjects(t *testing.T) {
	eng, storeRoot, _ := gcEngine(t, "keep")
	ctx := context.Background()
	lay := gcPullShadowed(t, eng, gcWhitedOutBody)

	whitedOut := digest.SHA256.FromString(gcWhitedOutBody)
	old := digest.SHA256.FromString(gcOldBody)
	current := digest.SHA256.FromString(gcNewBody)

	// The pull stores the shadowed payloads: the merge drops them from the
	// tree, not from the store.
	assertObjectExists(t, storeRoot, whitedOut)
	assertObjectExists(t, storeRoot, old)
	assertObjectExists(t, storeRoot, current)

	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if report.ObjectsRemoved == 0 {
		t.Fatalf("GC = %+v, want the shadowed objects reclaimed", report)
	}
	assertObjectAbsent(t, storeRoot, whitedOut)
	assertObjectAbsent(t, storeRoot, old)
	assertObjectExists(t, storeRoot, current)
	assertObjectExists(t, storeRoot, gcUniqueDigest("keep"))
	if _, err := eng.Inspect(ctx, lay.Ref); err != nil {
		t.Fatalf("Inspect after gc: %v", err)
	}
}

// TestGCKeepsShadowedObjectAnotherImageWants asserts the sweep is decided by
// what every image references, not by what the image being pulled shadows: a
// payload an upper layer whites out survives when an image pulled earlier
// still names it. The store is content-addressed, so both images share the one
// object.
func TestGCKeepsShadowedObjectAnotherImageWants(t *testing.T) {
	eng, storeRoot, _ := gcEngine(t, "keep")
	ctx := context.Background()

	// An earlier image whose only unique payload is the one the next image
	// will white out.
	wanted, err := octest.BuildSingleLayerGzip(t.TempDir(), hostPlatform(),
		octest.File{Name: "etc/wanted.txt", Mode: 0o644, Body: gcWhitedOutBody},
	)
	if err != nil {
		t.Fatalf("build wanted layout: %v", err)
	}
	if _, err := eng.Pull(ctx, wanted.Ref, WithFromDir(wanted.Dir)); devtest.IsVerityUnsupported(err) {
		t.Skipf("fs-verity unsupported on the test filesystem: %v", err)
	} else if err != nil {
		t.Fatalf("Pull %s: %v", wanted.Ref, err)
	}

	shadowed := gcPullShadowed(t, eng, gcWhitedOutBody)
	shared := digest.SHA256.FromString(gcWhitedOutBody)

	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC: %v", err)
	}
	// The second image whited this payload out; the first still wants it.
	assertObjectExists(t, storeRoot, shared)
	assertObjectAbsent(t, storeRoot, digest.SHA256.FromString(gcOldBody))
	for _, ref := range []string{wanted.Ref, shadowed.Ref} {
		if _, err := eng.Inspect(ctx, ref); err != nil {
			t.Fatalf("Inspect %s after gc: %v", ref, err)
		}
	}

	// Removing the image that wants it lets the same object go.
	if err := eng.Remove(ctx, wanted.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC after remove: %v", err)
	}
	assertObjectAbsent(t, storeRoot, shared)
}

// TestGCSweepsSavedLayers asserts gc deletes the saved layer of a layer blob
// no wanted image's manifest lists and keeps one a wanted image lists,
// whether a reference or a hold alone wants that image; a dry run deletes
// neither. A saved layer keeps no object alive: the files only the removed
// image referenced are reclaimed.
func TestGCSweepsSavedLayers(t *testing.T) {
	eng, storeRoot, referenced := gcEngine(t, "referenced")
	held := gcPull(t, eng, "held")
	dropped := gcPull(t, eng, "dropped")
	ctx := context.Background()

	img, err := imagestore.New(storeRoot)
	if err != nil {
		t.Fatalf("imagestore.New: %v", err)
	}
	stray := digest.SHA256.FromString("a layer blob no image lists")
	for _, blob := range []digest.Digest{referenced.Layers[0], held.Layers[0], dropped.Layers[0], stray} {
		if err := img.PutLayer(blob, []byte("saved layer")); err != nil {
			t.Fatalf("PutLayer: %v", err)
		}
	}
	saved := func(blob digest.Digest) bool {
		t.Helper()
		_, err := img.GetLayer(blob)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("GetLayer: %v", err)
		}
		return err == nil
	}

	if err := eng.Hold(ctx, held.Root.String(), "keeper"); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	// Drop the ref record only, leaving the binding: the hold alone wants the
	// image now.
	if err := os.Remove(octest.RefPath(storeRoot, mustNormalizeRef(t, held.Ref))); err != nil {
		t.Fatalf("remove ref record: %v", err)
	}
	if err := eng.Remove(ctx, dropped.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if _, err := eng.GC(ctx, WithDryRun()); err != nil {
		t.Fatalf("GC dry run: %v", err)
	}
	for _, blob := range []digest.Digest{referenced.Layers[0], held.Layers[0], dropped.Layers[0], stray} {
		if !saved(blob) {
			t.Fatalf("dry run deleted the saved layer %s", blob)
		}
	}

	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if !saved(referenced.Layers[0]) {
		t.Fatal("gc deleted the saved layer of an image a reference wants")
	}
	if !saved(held.Layers[0]) {
		t.Fatal("gc deleted the saved layer of an image a hold wants")
	}
	if saved(dropped.Layers[0]) {
		t.Fatal("gc kept the saved layer of a removed image")
	}
	if saved(stray) {
		t.Fatal("gc kept a saved layer no image lists")
	}
	assertObjectAbsent(t, storeRoot, gcUniqueDigest("dropped"))
	assertNoEmptyDirs(t, storeRoot)
}

// TestGCOffStoreReadsNoObjectContent runs a collection in a store without
// fs-verity. Its objects carry no fs-verity measurement, so the inventory names
// them by their view entries: the survivor's object is corrupted in place
// first, and a collection that hashed it would name it wrongly and delete it
// as unwanted.
func TestGCOffStoreReadsNoObjectContent(t *testing.T) {
	if verity.Mode == verity.ModeRequired {
		t.Skip("a build made in required mode creates no store without fs-verity")
	}
	if _, err := exec.LookPath("mkcomposefs"); err != nil {
		t.Skip("mkcomposefs not found in PATH")
	}
	storeRoot := plainStoreRoot(t)
	eng, err := New(registryConfig(storeRoot))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gcPull(t, eng, "keep")
	layB := gcPull(t, eng, "drop")
	if required, err := eng.VerityRequired(); err != nil || required {
		t.Fatalf("VerityRequired = %v, %v; want an off store", required, err)
	}
	ctx := context.Background()

	keep := octest.ObjectPath(storeRoot, gcUniqueDigest("keep"))
	data, err := os.ReadFile(keep) // #nosec G304 -- test store path
	if err != nil {
		t.Fatal(err)
	}
	data[0] ^= 0xff
	if err := os.WriteFile(keep, data, 0o600); err != nil { // #nosec G703 -- test store path
		t.Fatal(err)
	}
	if err := eng.Remove(ctx, layB.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	report, err := eng.GC(ctx)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if report.ObjectsRemoved == 0 {
		t.Fatalf("GC = %+v, want removals", report)
	}
	assertObjectAbsent(t, storeRoot, gcUniqueDigest("drop"))
	assertObjectAbsent(t, storeRoot, layB.Manifest)
	assertObjectExists(t, storeRoot, gcUniqueDigest("keep"))
	assertObjectExists(t, storeRoot, digest.SHA256.FromString(gcSharedBody))
	// Every view entry left still has its CAS partner.
	err = filepath.WalkDir(filepath.Join(storeRoot, "objects", "fsverity-sha256-12"), func(path string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		if st.Nlink != 2 {
			t.Errorf("view entry %s has %d names, want 2", path, st.Nlink)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestGCOffStoreReclaimsObjectWithoutViewName asserts gc in an off store
// reclaims an unwanted object whose view entry a crash left missing, by
// computing its fs-verity name from its content.
func TestGCOffStoreReclaimsObjectWithoutViewName(t *testing.T) {
	if verity.Mode == verity.ModeRequired {
		t.Skip("a build made in required mode creates no store without fs-verity")
	}
	if _, err := exec.LookPath("mkcomposefs"); err != nil {
		t.Skip("mkcomposefs not found in PATH")
	}
	storeRoot := plainStoreRoot(t)
	eng, err := New(registryConfig(storeRoot))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gcPull(t, eng, "keep")
	layB := gcPull(t, eng, "drop")
	ctx := context.Background()

	drop := gcUniqueDigest("drop")
	data, err := os.ReadFile(octest.ObjectPath(storeRoot, drop)) // #nosec G304 -- test store path
	if err != nil {
		t.Fatal(err)
	}
	fsv, err := verity.Digest(ctx, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	hex := strings.TrimPrefix(fsv, "sha256:")
	if err := os.Remove(filepath.Join(storeRoot, "objects", "fsverity-sha256-12", hex[:2], hex[2:])); err != nil { // #nosec G703 -- test store path
		t.Fatalf("remove the view entry: %v", err)
	}
	if err := eng.Remove(ctx, layB.Ref); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC: %v", err)
	}
	assertObjectAbsent(t, storeRoot, drop)
	assertObjectExists(t, storeRoot, gcUniqueDigest("keep"))
}
