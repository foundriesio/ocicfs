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

func TestROFileLabel(t *testing.T) {
	const roFile = "system_u:object_r:container_ro_file_t:s0"
	lxc := "process = \"system_u:system_r:container_t:s0\"\nro_file = \"" + roFile + "\"\n"
	tests := []struct {
		name    string
		config  string            // config file content; "" means no file
		files   map[string]string // further files, relative to the root
		want    string
		wantErr string // substring of the expected error; "" means success
	}{
		{
			name:   "targeted",
			config: "SELINUX=enforcing\nSELINUXTYPE=targeted\n",
			files:  map[string]string{"targeted/contexts/lxc_contexts": lxc},
			want:   roFile,
		},
		{
			name: "stock config comments",
			config: "# SELINUXTYPE= can take one of these values:\n#     mls - Multi Level Security protection.\n" +
				"SELINUXTYPE=mls\n",
			files: map[string]string{"mls/contexts/lxc_contexts": lxc},
			want:  roFile,
		},
		{
			name:   "quoted type and unquoted value",
			config: "SELINUXTYPE = \"mcs\"\n",
			files:  map[string]string{"mcs/contexts/lxc_contexts": "ro_file = " + roFile + "\n"},
			want:   roFile,
		},
		{
			name:   "MCS label",
			config: "SELINUXTYPE=targeted\n",
			files:  map[string]string{"targeted/contexts/lxc_contexts": "ro_file = \"u:r:t:s0:c1,c2\"\n"},
			want:   "u:r:t:s0:c1,c2",
		},
		{
			name:  "no config selects targeted",
			files: map[string]string{"targeted/contexts/lxc_contexts": lxc},
			want:  roFile,
		},
		{
			name:   "no type selects targeted",
			config: "SELINUX=enforcing\n",
			files:  map[string]string{"targeted/contexts/lxc_contexts": lxc},
			want:   roFile,
		},
		{name: "type escapes root", config: "SELINUXTYPE=../targeted\n", wantErr: "invalid SELinux policy name"},
		{name: "type is parent", config: "SELINUXTYPE=..\n", wantErr: "invalid SELinux policy name"},
		{name: "type is root", config: "SELINUXTYPE=.\n", wantErr: "invalid SELinux policy name"},
		{name: "no lxc_contexts", config: "SELINUXTYPE=targeted\n", wantErr: "no such file"},
		{
			name:    "no ro_file entry",
			config:  "SELINUXTYPE=targeted\n",
			files:   map[string]string{"targeted/contexts/lxc_contexts": "file = \"u:r:t:s0\"\n"},
			wantErr: "defines no ro_file label",
		},
		{
			name:    "quote inside value",
			config:  "SELINUXTYPE=targeted\n",
			files:   map[string]string{"targeted/contexts/lxc_contexts": "ro_file = \"u:r:t:s0\",context=\"x:y:z:s0\"\n"},
			wantErr: "unusable ro_file label",
		},
		{
			name:    "control character inside value",
			config:  "SELINUXTYPE=targeted\n",
			files:   map[string]string{"targeted/contexts/lxc_contexts": "ro_file = \"u:r:\tt:s0\"\n"},
			wantErr: "unusable ro_file label",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "selinux")
			// Decoys a policy name escaping the root would reach.
			writeFile(t, filepath.Join(root, "..", "targeted", "contexts", "lxc_contexts"), "ro_file = \"decoy:r:t:s0\"\n")
			writeFile(t, filepath.Join(root, "..", "contexts", "lxc_contexts"), "ro_file = \"decoy:r:t:s0\"\n")
			writeFile(t, filepath.Join(root, "contexts", "lxc_contexts"), "ro_file = \"decoy:r:t:s0\"\n")
			if tt.config != "" {
				writeFile(t, filepath.Join(root, "config"), tt.config)
			}
			for name, data := range tt.files {
				writeFile(t, filepath.Join(root, name), data)
			}
			got, err := roFileLabel(root)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("roFileLabel() = %q, %v; want error containing %q", got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("roFileLabel() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// TestROFileLabelReportsReadErrors: a configuration that exists but cannot
// be read is an error, not a policy without a label.
func TestROFileLabelReportsReadErrors(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := roFileLabel(root); err == nil || !strings.Contains(err.Error(), "read") {
		t.Fatalf("roFileLabel() error = %v, want a read error", err)
	}
}

func TestMountErofsLabeledFallback(t *testing.T) {
	const label = "u:r:t:s0"
	tests := []struct {
		name     string
		results  []error  // per mount call
		wantData []string // mount data per call
		wantErr  error
		wantWarn bool
	}{
		{
			name:     "label accepted",
			results:  []error{nil},
			wantData: []string{`noacl,context="u:r:t:s0"`},
		},
		{
			name:     "label refused, unlabeled mount",
			results:  []error{unix.EINVAL, nil},
			wantData: []string{`noacl,context="u:r:t:s0"`, "noacl"},
			wantWarn: true,
		},
		{
			name:     "unlabeled retry fails too",
			results:  []error{unix.EINVAL, unix.ENODEV},
			wantData: []string{`noacl,context="u:r:t:s0"`, "noacl"},
			wantErr:  unix.ENODEV,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			previous := mountSyscall
			mountSyscall = func(source, target, fstype string, flags uintptr, data string) error {
				if source != "/dev/loop9" || target != "/mnt" || fstype != "erofs" || flags != unix.MS_RDONLY {
					t.Errorf("mount(%q, %q, %q, %#x)", source, target, fstype, flags)
				}
				calls = append(calls, data)
				return tt.results[len(calls)-1]
			}
			t.Cleanup(func() { mountSyscall = previous })

			var logged bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(previousLogger) })
			rejectedWarning = sync.Once{}

			err := mountErofsLabeled("/dev/loop9", "/mnt", "noacl", label)
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Fatalf("mountErofsLabeled() = %v, want %v", err, tt.wantErr)
			}
			if strings.Join(calls, "|") != strings.Join(tt.wantData, "|") {
				t.Fatalf("mount data = %q, want %q", calls, tt.wantData)
			}
			warned := strings.Contains(logged.String(), "label refused") && strings.Contains(logged.String(), label)
			if warned != tt.wantWarn {
				t.Fatalf("warning logged = %v, want %v; log: %s", warned, tt.wantWarn, logged.String())
			}
		})
	}
}

// TestMountsLabelEROFSMetadata pins that both mount paths label the EROFS
// metadata on an SELinux host whose policy provides a label.
func TestMountsLabelEROFSMetadata(t *testing.T) {
	if !selinuxEnabled() {
		t.Skip("SELinux is not enabled")
	}
	label, err := roFileLabel(selinuxDir)
	if err != nil {
		t.Skipf("policy provides no label: %v", err)
	}
	tests := []struct {
		name  string
		mount func(Spec) error
	}{
		{"read-only", func(s Spec) error { return ReadOnly(context.Background(), s) }},
		{"metadata-only", func(s Spec) error { return MetadataOnly(context.Background(), s) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}
