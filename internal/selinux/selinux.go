// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Package selinux reads the container content labels of the configured
// SELinux policy.
package selinux

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Entries of lxc_contexts that name container content labels.
const (
	// File is the entry of the label for writable container content.
	File = "file"
	// ROFile is the entry of the label for read-only container content.
	ROFile = "ro_file"
)

const (
	selinuxfsDir = "/sys/fs/selinux"
	configDir    = "/etc/selinux"
	// defaultType is the policy used when the configuration names none, as
	// the SELinux userspace does.
	defaultType = "targeted"
)

// Enabled reports whether selinuxfs is mounted. statfs on the mount point
// needs no access to the files inside it.
func Enabled() bool {
	var st unix.Statfs_t
	return unix.Statfs(selinuxfsDir, &st) == nil && uint32(st.Type) == unix.SELINUX_MAGIC // #nosec G115 -- filesystem magic numbers are 32-bit
}

// ContainerLabel returns the label that the lxc_contexts file of the
// configured policy defines for entry, File or ROFile, or "" when SELinux
// is disabled. The label contains no quote or control character, so it
// can be embedded in a quoted mount option.
func ContainerLabel(entry string) (string, error) {
	if !Enabled() {
		return "", nil
	}
	return containerLabel(configDir, entry)
}

// containerLabel returns the label for entry in lxc_contexts of the policy
// that root/config selects.
func containerLabel(root, entry string) (string, error) {
	policy, err := configValue(filepath.Join(root, "config"), "SELINUXTYPE")
	if errors.Is(err, os.ErrNotExist) {
		policy, err = "", nil
	}
	if err != nil {
		return "", err
	}
	if policy == "" {
		policy = defaultType
	}
	if policy == "." || policy == ".." || strings.ContainsRune(policy, '/') {
		return "", fmt.Errorf("selinux: invalid policy name %q", policy)
	}
	path := filepath.Join(root, policy, "contexts", "lxc_contexts")
	label, err := configValue(path, entry)
	if err != nil {
		return "", err
	}
	if label == "" {
		return "", fmt.Errorf("selinux: %s defines no %s label", path, entry)
	}
	if !validLabel(label) {
		return "", fmt.Errorf("selinux: %s: unusable %s label %q", path, entry, label)
	}
	return label, nil
}

// configValue returns the value of key in a file of "key = value" lines,
// with surrounding quotes removed, or "" when the key is absent.
func configValue(path, key string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- SELinux config under a fixed root, policy name validated
	if err != nil {
		return "", fmt.Errorf("selinux: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only: a close error loses nothing
	s := bufio.NewScanner(f)
	for s.Scan() {
		k, v, ok := strings.Cut(s.Text(), "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.Trim(strings.TrimSpace(v), `"`), nil
		}
	}
	if err := s.Err(); err != nil {
		return "", fmt.Errorf("selinux: %w", err)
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
