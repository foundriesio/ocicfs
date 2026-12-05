// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package mount

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	selinuxfsDir = "/sys/fs/selinux"
	selinuxDir   = "/etc/selinux"
	// defaultSELinuxType is the policy used when the configuration names
	// none, as the SELinux userspace does.
	defaultSELinuxType = "targeted"
)

// mountSyscall is unix.Mount; tests replace it to exercise the fallback.
var mountSyscall = unix.Mount

var (
	noLabelWarning  sync.Once
	rejectedWarning sync.Once
)

// mountErofs mounts the EROFS image on dev read-only at target with the
// given mount data.
//
// ocicfs keeps no security.selinux attribute in the EROFS metadata, so on an
// SELinux host every inode of the tree, and of an overlay stacked on it,
// would get the policy's default file label, unlabeled_t, which confined
// container engines and containers are not allowed to use. The metadata is
// therefore mounted with context= set to the read-only container content
// label of the configured policy. Without such a label, or when the kernel
// refuses it, the metadata is mounted unlabeled, as it is without SELinux.
func mountErofs(dev, target, data string) error {
	label := erofsLabel()
	if label == "" {
		return mountSyscall(dev, target, "erofs", unix.MS_RDONLY, data)
	}
	return mountErofsLabeled(dev, target, data, label)
}

// mountErofsLabeled mounts with context=label and retries without it when
// the kernel refuses the labeled mount: a policy that does not define the
// label, no policy loaded yet, or a mounter not allowed to relabel. A
// failure of the unlabeled retry is returned, as it would have been before
// any label was tried.
func mountErofsLabeled(dev, target, data, label string) error {
	labeledErr := mountSyscall(dev, target, "erofs", unix.MS_RDONLY, withContext(data, label))
	if labeledErr == nil {
		return nil
	}
	if err := mountSyscall(dev, target, "erofs", unix.MS_RDONLY, data); err != nil {
		return err
	}
	rejectedWarning.Do(func() {
		slog.Warn("mount: SELinux label refused, EROFS metadata mounted unlabeled",
			"label", label, "err", labeledErr)
	})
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

// erofsLabel returns the label for EROFS metadata mounts, or "" when SELinux
// is disabled or the configured policy provides no usable label.
func erofsLabel() string {
	if !selinuxEnabled() {
		return ""
	}
	label, err := roFileLabel(selinuxDir)
	if err != nil {
		noLabelWarning.Do(func() {
			slog.Warn("mount: no SELinux label for EROFS metadata, mounting it unlabeled", "err", err)
		})
		return ""
	}
	return label
}

// selinuxEnabled reports whether selinuxfs is mounted. statfs on the mount
// point needs no access to the files inside it.
func selinuxEnabled() bool {
	var st unix.Statfs_t
	return unix.Statfs(selinuxfsDir, &st) == nil && uint32(st.Type) == unix.SELINUX_MAGIC // #nosec G115 -- filesystem magic numbers are 32-bit
}

// roFileLabel returns the read-only container content label, the "ro_file"
// entry of lxc_contexts, of the policy that root/config selects.
func roFileLabel(root string) (string, error) {
	policy, err := configValue(filepath.Join(root, "config"), "SELINUXTYPE")
	if errors.Is(err, os.ErrNotExist) {
		policy, err = "", nil
	}
	if err != nil {
		return "", err
	}
	if policy == "" {
		policy = defaultSELinuxType
	}
	if policy == "." || policy == ".." || strings.ContainsRune(policy, '/') {
		return "", fmt.Errorf("mount: invalid SELinux policy name %q", policy)
	}
	path := filepath.Join(root, policy, "contexts", "lxc_contexts")
	label, err := configValue(path, "ro_file")
	if err != nil {
		return "", err
	}
	if label == "" {
		return "", fmt.Errorf("mount: %s defines no ro_file label", path)
	}
	if !validLabel(label) {
		return "", fmt.Errorf("mount: %s: unusable ro_file label %q", path, label)
	}
	return label, nil
}

// configValue returns the value of key in a file of "key = value" lines,
// with surrounding quotes removed, or "" when the key is absent.
func configValue(path, key string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- SELinux config under a fixed root, policy name validated
	if err != nil {
		return "", fmt.Errorf("mount: open %s: %w", path, err)
	}
	defer warnClose("mount: failed to close SELinux config", f)
	s := bufio.NewScanner(f)
	for s.Scan() {
		k, v, ok := strings.Cut(s.Text(), "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.Trim(strings.TrimSpace(v), `"`), nil
		}
	}
	if err := s.Err(); err != nil {
		return "", fmt.Errorf("mount: read %s: %w", path, err)
	}
	return "", nil
}

// validLabel reports whether label can be embedded in a quoted mount option:
// a quote or control character could end the value early or inject another
// option.
func validLabel(label string) bool {
	for _, r := range label {
		if r == '"' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
