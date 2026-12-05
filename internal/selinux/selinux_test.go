// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package selinux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContainerLabel(t *testing.T) {
	const (
		file   = "system_u:object_r:container_file_t:s0"
		roFile = "system_u:object_r:container_ro_file_t:s0"
	)
	lxc := "process = \"system_u:system_r:container_t:s0\"\nfile = \"" + file + "\"\nro_file = \"" + roFile + "\"\n"
	tests := []struct {
		name    string
		entry   string
		config  string            // config file content; "" means no file
		files   map[string]string // further files, relative to the root
		want    string
		wantErr string // substring of the expected error; "" means success
	}{
		{
			name:   "targeted ro_file",
			entry:  ROFile,
			config: "SELINUX=enforcing\nSELINUXTYPE=targeted\n",
			files:  map[string]string{"targeted/contexts/lxc_contexts": lxc},
			want:   roFile,
		},
		{
			name:   "targeted file",
			entry:  File,
			config: "SELINUX=enforcing\nSELINUXTYPE=targeted\n",
			files:  map[string]string{"targeted/contexts/lxc_contexts": lxc},
			want:   file,
		},
		{
			name:  "stock config comments",
			entry: ROFile,
			config: "# SELINUXTYPE= can take one of these values:\n#     mls - Multi Level Security protection.\n" +
				"SELINUXTYPE=mls\n",
			files: map[string]string{"mls/contexts/lxc_contexts": lxc},
			want:  roFile,
		},
		{
			name:   "quoted type and unquoted value",
			entry:  ROFile,
			config: "SELINUXTYPE = \"mcs\"\n",
			files:  map[string]string{"mcs/contexts/lxc_contexts": "ro_file = " + roFile + "\n"},
			want:   roFile,
		},
		{
			name:   "MCS label",
			entry:  File,
			config: "SELINUXTYPE=targeted\n",
			files:  map[string]string{"targeted/contexts/lxc_contexts": "file = \"u:r:t:s0:c1,c2\"\n"},
			want:   "u:r:t:s0:c1,c2",
		},
		{
			name:  "no config selects targeted",
			entry: ROFile,
			files: map[string]string{"targeted/contexts/lxc_contexts": lxc},
			want:  roFile,
		},
		{
			name:   "no type selects targeted",
			entry:  ROFile,
			config: "SELINUX=enforcing\n",
			files:  map[string]string{"targeted/contexts/lxc_contexts": lxc},
			want:   roFile,
		},
		{name: "type escapes root", entry: ROFile, config: "SELINUXTYPE=../targeted\n", wantErr: "invalid policy name"},
		{name: "type is parent", entry: ROFile, config: "SELINUXTYPE=..\n", wantErr: "invalid policy name"},
		{name: "type is root", entry: ROFile, config: "SELINUXTYPE=.\n", wantErr: "invalid policy name"},
		{name: "no lxc_contexts", entry: ROFile, config: "SELINUXTYPE=targeted\n", wantErr: "no such file"},
		{
			name:    "no entry",
			entry:   File,
			config:  "SELINUXTYPE=targeted\n",
			files:   map[string]string{"targeted/contexts/lxc_contexts": "ro_file = \"u:r:t:s0\"\n"},
			wantErr: "defines no file label",
		},
		{
			name:    "quote inside value",
			entry:   ROFile,
			config:  "SELINUXTYPE=targeted\n",
			files:   map[string]string{"targeted/contexts/lxc_contexts": "ro_file = \"u:r:t:s0\",context=\"x:y:z:s0\"\n"},
			wantErr: "unusable ro_file label",
		},
		{
			name:    "control character inside value",
			entry:   ROFile,
			config:  "SELINUXTYPE=targeted\n",
			files:   map[string]string{"targeted/contexts/lxc_contexts": "ro_file = \"u:r:\tt:s0\"\n"},
			wantErr: "unusable ro_file label",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "selinux")
			// Decoys a policy name escaping the root would reach.
			decoy := "file = \"decoy:r:t:s0\"\nro_file = \"decoy:r:t:s0\"\n"
			writeFile(t, filepath.Join(root, "..", "targeted", "contexts", "lxc_contexts"), decoy)
			writeFile(t, filepath.Join(root, "..", "contexts", "lxc_contexts"), decoy)
			writeFile(t, filepath.Join(root, "contexts", "lxc_contexts"), decoy)
			if tt.config != "" {
				writeFile(t, filepath.Join(root, "config"), tt.config)
			}
			for name, data := range tt.files {
				writeFile(t, filepath.Join(root, name), data)
			}
			got, err := containerLabel(root, tt.entry)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("containerLabel(%q) = %q, %v; want error containing %q", tt.entry, got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("containerLabel(%q) = %q, %v; want %q", tt.entry, got, err, tt.want)
			}
		})
	}
}

// TestContainerLabelReportsReadErrors: a configuration that exists but
// cannot be read is an error, not a policy without a label.
func TestContainerLabelReportsReadErrors(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := containerLabel(root, ROFile); err == nil || !strings.Contains(err.Error(), "read") {
		t.Fatalf("containerLabel() error = %v, want a read error", err)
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
