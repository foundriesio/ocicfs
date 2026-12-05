// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package mount

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/foundriesio/ocicfs/internal/selinux"
)

func TestWithContext(t *testing.T) {
	tests := []struct {
		name, data, label, want string
	}{
		{"label only", "", "u:r:t:s0", `context="u:r:t:s0"`},
		{"label after data", "noacl", "u:r:t:s0", `noacl,context="u:r:t:s0"`},
		{"MCS categories stay quoted", "", "u:r:t:s0:c1,c2", `context="u:r:t:s0:c1,c2"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := withContext(tt.data, tt.label); got != tt.want {
				t.Errorf("withContext(%q, %q) = %q, want %q", tt.data, tt.label, got, tt.want)
			}
		})
	}
}

// TestMountErofs pins the mount data for each outcome of the label lookup,
// and that a refused labeled mount fails, naming the label, after a single
// mount attempt.
func TestMountErofs(t *testing.T) {
	const label = "u:r:t:s0"
	tests := []struct {
		name     string
		entry    string
		label    string
		lookup   error // returned by the label lookup
		result   error // returned by the mount
		wantData string
		wantErr  error
		wantWarn bool
	}{
		{name: "SELinux disabled", entry: selinux.ROFile, wantData: "noacl"},
		{name: "read-only label", entry: selinux.ROFile, label: label, wantData: `noacl,context="u:r:t:s0"`},
		{name: "writable label", entry: selinux.File, label: label, wantData: `noacl,context="u:r:t:s0"`},
		{name: "no label configured", entry: selinux.File, lookup: errors.New("no file label"), wantData: "noacl", wantWarn: true},
		{name: "label refused", entry: selinux.File, label: label, result: unix.EACCES, wantData: `noacl,context="u:r:t:s0"`, wantErr: unix.EACCES},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			previousLabel := containerLabel
			containerLabel = func(entry string) (string, error) {
				if entry != tt.entry {
					t.Errorf("label lookup for %q, want %q", entry, tt.entry)
				}
				return tt.label, tt.lookup
			}
			t.Cleanup(func() { containerLabel = previousLabel })

			var calls []string
			previousMount := mountSyscall
			mountSyscall = func(source, target, fstype string, flags uintptr, data string) error {
				if source != "/dev/loop9" || target != "/mnt" || fstype != "erofs" || flags != unix.MS_RDONLY {
					t.Errorf("mount(%q, %q, %q, %#x)", source, target, fstype, flags)
				}
				calls = append(calls, data)
				return tt.result
			}
			t.Cleanup(func() { mountSyscall = previousMount })

			var logged bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(previousLogger) })
			noLabelWarning = sync.Once{}

			err := mountErofs("/dev/loop9", "/mnt", "noacl", tt.entry)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("mountErofs() = %v, want %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), tt.label) {
				t.Errorf("error %q does not name the label %q", err, tt.label)
			}
			if len(calls) != 1 || calls[0] != tt.wantData {
				t.Fatalf("mount data = %q, want one mount with %q", calls, tt.wantData)
			}
			if warned := strings.Contains(logged.String(), "no SELinux label"); warned != tt.wantWarn {
				t.Errorf("warning logged = %v, want %v; log: %s", warned, tt.wantWarn, logged.String())
			}
		})
	}
}

// TestMountsLabelEROFSMetadata pins that, on an SELinux host whose policy
// provides the labels, a read-only mount labels the EROFS metadata as
// read-only container content and a metadata-only mount as writable
// container content.
func TestMountsLabelEROFSMetadata(t *testing.T) {
	if !selinux.Enabled() {
		t.Skip("SELinux is not enabled")
	}
	tests := []struct {
		name  string
		entry string
		mount func(Spec) error
	}{
		{"read-only", selinux.ROFile, func(s Spec) error { return ReadOnly(context.Background(), s) }},
		{"metadata-only", selinux.File, func(s Spec) error { return MetadataOnly(context.Background(), s) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			label, err := selinux.ContainerLabel(tt.entry)
			if err != nil {
				t.Skipf("policy provides no %s label: %v", tt.entry, err)
			}
			storeRoot, obj, image := buildMountFixture(t)
			imagePath, err := obj.ObjectPath(image.Descriptor.Digest)
			if err != nil {
				t.Fatalf("ObjectPath: %v", err)
			}
			target := filepath.Join(storeRoot, "mnt")
			if err := os.Mkdir(target, 0o755); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			err = tt.mount(Spec{
				ImagePath:      imagePath,
				Basedir:        obj.ViewDir(),
				Target:         target,
				FsverityDigest: image.FsverityDigest,
			})
			if skipMountEnvironment(err) {
				t.Skipf("composefs mount environment unavailable: %v", err)
			}
			if err != nil {
				t.Fatalf("mount: %v", err)
			}
			t.Cleanup(func() {
				if err := Unmount(target); err != nil {
					t.Errorf("cleanup unmount: %v", err)
				}
			})

			buf := make([]byte, 256)
			n, err := unix.Getxattr(filepath.Join(target, "hello.txt"), "security.selinux", buf)
			if err != nil {
				t.Fatalf("Getxattr: %v", err)
			}
			if got := strings.TrimRight(string(buf[:n]), "\x00"); got != label {
				t.Fatalf("label = %q, want %q", got, label)
			}
		})
	}
}
