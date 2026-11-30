# Reclaiming store space (`ocicfs gc`)

`ocicfs gc` deletes every store object that is neither **wanted** nor **in
use**, along with orphan image bindings, saved layers no wanted image lists,
orphan fs-verity view entries, staging leftovers under `tmp/`, and the empty
shard directories earlier deletions left behind across the store's fan-out
trees. It is the reclamation
half of the two-layer protection model:

- **Wanted** is intent: an image reachable from a reference record (`ocicfs
  pull` wrote one, `ocicfs remove` deletes it) or pinned by a hold (`ocicfs
  hold`). Wanted content survives reboots and unmounts and is never
  collected.
- **In use** is fact: a mounted image holds a kernel-accounted shared lock on
  its EROFS object, and gc probes it without blocking. An in-use image
  survives even when nothing wants it anymore, together with every object it
  references — the collection follows the mounted image's redirects — and
  falls on the first gc after its unmount.

gc deletes only what is neither. Everything it deletes is re-fetchable with
`ocicfs pull`; holds are never touched, nor are the reference records an
agent's pulls wrote. A runtime reference — one a pull under `WithHold`
recorded, naming the image for a holder — is dropped once that holder no
longer stands on the image, since the name lived on the hold's behalf.

Some garbage is expected immediately after a pull: the pull streams each
layer and materializes every file it carries, so a file a later layer
overwrites or deletes is unreferenced by the merged image from the start —
for Debian-based images the shadowed package-database generations alone can
add up to a few MiB. The first collection reclaims them. `ocicfs pull
--delta` knows every zstd:chunked layer's file table up front and skips
materializing shadowed files instead of leaving them to gc.

A pull also saves each layer's file list, so a later pull naming the same
layer blob need not read it (see [pull.md](pull.md#layers-already-read)). gc
keeps a saved layer while the manifest of a wanted image lists its blob and
deletes the rest. A saved layer keeps no object alive: the shadowed files
above are reclaimed all the same, and a later image that shares the layer
and no longer shadows one of them has that layer read once more. Deleted
saved layers are not counted in the report.

A delta pull saves bytes only while the previous release's objects are
still in the store, and gc reclaims an image nothing wants, so the agent
holds release N−1 under a holder of its own — `delta-base`, say — before
pulling N with `--delta`, and releases it once N is activated. The release
alone reclaims nothing: N−1 stays wanted by its own reference until the
agent removes that too, and the next gc then reclaims what N−1 alone
referenced. ocicfs adds no keep-previous policy of its own. See
[pull.md](pull.md).

## Usage

```sh
ocicfs gc                 # collect, report what was removed
ocicfs gc --dry-run       # report what a collection would remove, removing nothing
ocicfs gc --human         # sizes as KiB/MiB/... instead of exact bytes
ocicfs gc --list-removed  # also list each removed object's digest
ocicfs gc --format json
```

Text output is one line:

```text
removed 12 objects (34567890 bytes) and 1 binding; 2 in use kept
```

With `--human` the size reads `33.0 MiB`; with `--list-removed` the removed
digests precede it, one per line.

JSON output carries the same counts (`objectsRemoved`, `bytesFreed`,
`bindingsRemoved`, `refsRemoved`, `inUseSkipped`, `dryRun`), always in exact
bytes, plus a `removedObjects` array under `--list-removed`. `refsRemoved`
counts runtime references dropped because their holder no longer stood; the
text form mentions them only when there were any. The listing names deleted
store objects; orphan fs-verity view entries (possible only after external
store damage) are counted but not listed.

## Fail-safe: a broken wanted root aborts the collection

A wanted image gc cannot fully enumerate — a reference record that does not
decode, a chain that does not resolve to the recorded identity, a missing
binding, an unreadable composefs image — aborts the whole collection with
nothing deleted, naming the root and the remedy: `ocicfs pull` to restore it,
or `ocicfs remove` to stop wanting a reference. A hold is released only by
the program that took it: `ocicfs release` drops a hold taken with `ocicfs
hold`; never release a hold another program owns. Keeping
garbage one cycle longer is always safe; deleting live data an offline device
cannot re-fetch is not. There is no partial sweep.

`ocicfs fsck --fix` can leave such roots: it removes the binding of every
image it marks `PULL AGAIN`, and gc refuses to run until each of those a
reference or hold still keeps is pulled again or no longer wanted (see
[fsck.md](fsck.md#repairing)).

Part of that enumeration is trusting the binding's selection of the composefs
image, and gc guards it the way a mount does: the image must measure to the
fs-verity digest the sealing annotation of the verified identity manifest
claims, or, unsealed, to the digest the binding itself records. For a sealed
image that anchor is independent of the binding, so a repointed binding aborts
the collection. Unsealed, the binding's own record is the only authority there
is — a coherent rewrite of the whole binding is indistinguishable from a
legitimate one, for gc exactly as for mount; sealing is what closes that gap.

## Concurrency

A collection runs in two phases under the store lock, and never blocks on
it. The first, the inventory, walks every object and measures its fs-verity
digest (a build running without fs-verity, whose objects may carry none, takes the
name of the view entry sharing the object's inode, reading no content,
and hashes only an object a crash left without a view entry); on a store
of tens of thousands of objects that is nearly all of
gc's run time, so it holds the lock shared, and pulls, holds, and mounts
proceed alongside it. The second takes the lock exclusive, lists the
reference records and holds afresh, decides what is unwanted, probes every
candidate for a mounter, and only then deletes. `pull`, `hold`, and `mount`
hold the lock shared for their duration, so no deletion interleaves with an
image being staged, a hold being recorded, or a mount being set up, and a
reference recorded while the inventory ran protects its objects before
anything is judged.

A collection fails fast with a "store busy" error, deleting nothing, when a
pull, hold, or mount is in progress as it starts, or when one that started
during the inventory is still running as the lock turns exclusive; the
caller retries. An object written during the inventory is not a
candidate this cycle: it is kept until the next collection, which sees it in
its own inventory. `remove` and `release` need no lock — racing them only
makes a collection keep too much for one cycle, or, when a `remove` lands
between gc's listing of the reference records and its walk of that image,
surfaces as a transient broken-root abort for the image just removed;
nothing is deleted either way, and a retry succeeds.

## In-use coverage

The in-use layer exists because wanted is intent, and intent can be stale
at the moment gc runs. The everyday case: an update agent pulls v2 of an
app, releases and removes v1, and runs gc — while the v1 container is
still draining requests, because stopping it timed out, or the agent
crashed between steps and a scheduled collection ran first, or the
container belongs to docker and its teardown is not the agent's to
sequence. Nothing wants v1 anymore, and a live mount does not hold its
data files open — the overlay reads store objects lazily, on first
access — so collecting them would hand the still-running container an
I/O error on the next file it touches. The shared lock turns that from a
sequencing obligation on every caller into a property of the store: gc
sees the v1 image locked, keeps it and everything it references, and
reclaims it all on the first collection after the unmount.

All ocicfs mounts are covered for their lifetime: on both mount paths the
locked file description is the one the loop device attaches, so the lock
lives exactly as long as the mount, surviving the mounting process. In-use
protection still ends at unmount — and at reboot, which ends every mount and
its lock. **Hold any image that must stay protected beyond that** — holds,
not the in-use probe, are the durable protection, and the lock is advisory
everywhere: it is accounting, not integrity (fs-verity is integrity).

`mount` deliberately does not take that hold itself. A hold is durable caller
intent and a mount is ephemeral kernel state, and pairing them leaks: holds
survive the reboot or crash that silently ends the mount, leaving gc
over-retaining and `remove` declining for a mount that no longer exists, with
no release path — `unmount` knows only a target path, not an image, and
concurrent mounts of one image would need reference counting on top.
Protection with exactly a mount's lifetime can only come from kernel-accounted
state that dies with it, which is what the flock is. A caller that wants an
image protected beyond that composes it explicitly — `hold` before mounting,
`release` after unmounting — and then owns the durable bookkeeping, the same
pairing the cfs-snapshotter drives off containerd's own snapshot records.
