# ADR 0003: Image writer

## Status

Accepted.

## Context

Every image ocicfs stores or seals is a composefs image in format version 1,
and its fs-verity digest is what a publisher seals and a device enforces. The
two sides agree only if they write the same bytes for the same tree, so the
bytes are a contract: those `mkcomposefs --min-version=1 --max-version=1` of
composefs 1.0.8 writes.

ocicfs used to meet that contract by running `mkcomposefs`. That made the C
tools a runtime requirement of `pull`, `seal` and `fsck --fix` on every device
and build host, put a second binary on the trust path, and cost a process and
a dump file for every image.

## Decision

**ocicfs writes the image itself, with `pkg/gocomposefs`, and the contract
stays the bytes of mkcomposefs 1.0.8.** The package uses only the standard
library and no other package of this module.

The tests hold the contract three ways:

- recorded sha256 digests of the images mkcomposefs 1.0.8 writes for a set of
  trees, checked on every run, with no tool installed;
- a byte comparison with the installed `mkcomposefs` for the same trees, and
  with the Rust `mkcomposefs` (`cfsctl`) where it reads the dump;
- the seal cross-check of the end-to-end suite, on real images.

**Input the two reference tools are known not to write alike, and that no
real image needs, is refused** with an error, instead of following one of
them. A rule may refuse more than the exact input on which they differ, to
stay simple:

- a whiteout that carries an overlay whiteout xattr, whose directory carries
  an overlay `whiteouts` or `opaque` xattr, that has a hard link, or that is
  in the root under one of the names `00` to `ff`;
- an empty file with a digest;
- a device, fifo or socket of 4 GiB or more;
- a device number over 12 bits of major or 20 of minor;
- a link count that is not the number of the file's names, and a hard link
  to a hard link;
- an owner id, a time or a device number that does not fit its field, which
  `mkcomposefs` stored truncated.

What `mkcomposefs` refuses stays refused: more than 32,767 bytes of xattrs on
an inode, and more than 65,535 bytes of xattr text in a dump line.

**One difference between the tools is kept, because real images have it.** A
file with hard links in several directories is stored at the name that sorts
first, as `mkcomposefs` does; the Rust `mkcomposefs` stores it at the name its
directory walk reaches first, and its image differs when those are two names.
ocicfs has always written the first form, and stores and sealed digests
depend on it.

`Engine.PreflightTools` stays and returns nil.

## Consequences

- `pull`, `seal` and `fsck --fix` need no external tool. The Debian package
  still recommends `composefs`, for hosts where a program built with an
  older ocicfs runs `mkcomposefs`.
- Stores need no migration: an image written by either writer is the same
  file, and a store moves between an older and a newer ocicfs in both
  directions.
- A layer with input from the list above now fails the pull. With
  `mkcomposefs` a device number or an owner id out of range was stored as a
  different one.
- The tree of the image is held in the ocicfs process while it is written,
  about 0.5 KiB a file, where it was held by the `mkcomposefs` process.
- A change to the image format is a change to this package and its recorded
  digests, reviewed here, not a new version of a tool on the host.
- `pkg/gocomposefs` is provisional: it is meant to move to a module of its
  own, and it is outside the compatibility surface until then.
- A cancelled build stops at the next 256 KiB buffer of the image. Preparing
  the tree before the first buffer is not interrupted.

## Rejected alternatives

- **Keep running `mkcomposefs`.** Keeps the runtime requirement and the
  second binary on the trust path.
- **Write the image with a general EROFS writer.** The image is identical
  only if every layout choice matches, and a general writer makes those
  choices for its own users; an upgrade of it could change the bytes of a
  still valid image.
- **Follow `mkcomposefs` where the two tools differ.** A sealed digest would
  then depend on which implementation a publisher or a verifier used.
