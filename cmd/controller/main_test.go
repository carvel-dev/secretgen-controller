// Copyright 2024 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"io"
	"testing"
	"time"
)

func Test_normalizeNamespace(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"secretgen-controller", "secretgen-controller", false},
		{"SecretGen-Ctrl", "", true},
		{"  My-Ns \n", "", true},
		{"  valid-namespace  ", "valid-namespace", false},
	}

	for _, tt := range tests {
		got, err := normalizeNamespace(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("normalizeNamespace(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("normalizeNamespace(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func Test_bindFlags_secretTemplateSyncPeriod(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		want         time.Duration
		wantParseErr bool
		wantInvalid  bool
	}{
		{name: "default keeps the previous hardcoded 30s", want: 30 * time.Second},
		{name: "single dash", args: []string{"-secret-template-sync-period=5m"}, want: 5 * time.Minute},
		{name: "double dash, separate value", args: []string{"--secret-template-sync-period", "90s"}, want: 90 * time.Second},
		{name: "zero is rejected", args: []string{"-secret-template-sync-period=0s"}, wantInvalid: true},
		{name: "negative is rejected", args: []string{"-secret-template-sync-period=-1m"}, wantInvalid: true},
		{name: "not a duration", args: []string{"-secret-template-sync-period=soon"}, wantParseErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("secretgen-controller", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			bindFlags(fs)

			err := fs.Parse(tt.args)
			if tt.wantParseErr {
				if err == nil {
					t.Fatalf("Parse(%q) succeeded, want error", tt.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) error = %v", tt.args, err)
			}

			err = validateSyncPeriod(secretTemplateSyncPeriod)
			if tt.wantInvalid {
				if err == nil {
					t.Fatalf("validateSyncPeriod(%s) = nil, want error", secretTemplateSyncPeriod)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateSyncPeriod(%s) error = %v", secretTemplateSyncPeriod, err)
			}
			if secretTemplateSyncPeriod != tt.want {
				t.Errorf("secretTemplateSyncPeriod = %s, want %s", secretTemplateSyncPeriod, tt.want)
			}
		})
	}
}
