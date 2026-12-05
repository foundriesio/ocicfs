// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package mount

import (
	"fmt"
	"log/slog"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/foundriesio/ocicfs/internal/selinux"
)

// mountSyscall and containerLabel are unix.Mount and
// selinux.ContainerLabel; tests replace them.
var (
	mountSyscall   = unix.Mount
	containerLabel = selinux.ContainerLabel
)

var noLabelWarning sync.Once

// mountErofs mounts the EROFS image on dev read-only at target with the
// given mount data, labeled with the entry of lxc_contexts of the
// configured SELinux policy: selinux.ROFile or selinux.File.
//
// ocicfs keeps no security.selinux attribute in the EROFS metadata, so on an
// SELinux host every inode of the tree, and of an overlay stacked on it,
// would get the policy's default file label, unlabeled_t, which confined
// container engines and containers are not allowed to use. The metadata is
// therefore mounted with context= set to a container content label of the
// configured policy. Without such a label, as with a policy that has no
// container types, the metadata is mounted unlabeled, as it is without
// SELinux.
//
// The kernel refuses a labeled mount when the loaded policy lacks the type
// or the mounting process may not relabel. mountErofs then fails: a confined
// engine or container could not use the files unlabeled either.
func mountErofs(dev, target, data, entry string) error {
	label := erofsLabel(entry)
	if label == "" {
		return mountSyscall(dev, target, "erofs", unix.MS_RDONLY, data)
	}
	if err := mountSyscall(dev, target, "erofs", unix.MS_RDONLY, withContext(data, label)); err != nil {
		return fmt.Errorf("SELinux label %s: %w", label, err)
	}
	return nil
}

// withContext appends a context= option for label to the mount data. The
// value is quoted, so a label may carry an MCS category list.
func withContext(data, label string) string {
	opt := `context="` + label + `"`
	if data == "" {
		return opt
	}
	return data + "," + opt
}

// erofsLabel returns the label for entry, or "" when SELinux is disabled or
// the configured policy provides no usable label.
func erofsLabel(entry string) string {
	label, err := containerLabel(entry)
	if err != nil {
		noLabelWarning.Do(func() {
			slog.Warn("mount: no SELinux label for EROFS metadata, mounting it unlabeled", "err", err)
		})
		return ""
	}
	return label
}
