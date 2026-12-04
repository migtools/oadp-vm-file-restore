/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tlsprofile

import (
	"crypto/tls"
	"slices"
	"testing"
)

// TestOptionApplies verifies that Option builds a tls.Config mutator that honors
// the profile's minimum version, cipher suites, and groups (in order) — proving
// enforcement rather than relying on Go's defaults.
func TestOptionApplies(t *testing.T) {
	tests := []struct {
		name        string
		minVersion  string
		ciphers     string
		groups      string
		wantNilOpt  bool
		wantVersion uint16
		wantCurves  []tls.CurveID
		wantCiphers []uint16
	}{
		{
			name:       "all empty leaves controller-runtime defaults",
			wantNilOpt: true,
		},
		{
			name:        "ordered groups are honored exactly",
			minVersion:  "VersionTLS12",
			groups:      "X25519MLKEM768,X25519,secp256r1",
			wantVersion: tls.VersionTLS12,
			wantCurves:  []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256},
		},
		{
			name:        "groups without ML-KEM yield only P-256",
			minVersion:  "VersionTLS12",
			groups:      "secp256r1",
			wantVersion: tls.VersionTLS12,
			wantCurves:  []tls.CurveID{tls.CurveP256},
		},
		{
			name:        "ciphers map to Go suite IDs at a TLS 1.2 floor",
			minVersion:  "VersionTLS12",
			ciphers:     "ECDHE-RSA-AES128-GCM-SHA256,ECDHE-RSA-AES256-GCM-SHA384",
			wantVersion: tls.VersionTLS12,
			wantCiphers: []uint16{
				tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			},
		},
		{
			name:        "TLS 1.3 floor leaves cipher suites unset",
			minVersion:  "VersionTLS13",
			ciphers:     "ECDHE-RSA-AES128-GCM-SHA256",
			wantVersion: tls.VersionTLS13,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opt, _, err := Option(tt.minVersion, tt.ciphers, tt.groups)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantNilOpt {
				if opt != nil {
					t.Fatal("expected a nil option when all inputs are empty")
				}
				return
			}
			if opt == nil {
				t.Fatal("expected a non-nil option")
			}

			cfg := &tls.Config{}
			opt(cfg)

			if cfg.MinVersion != tt.wantVersion {
				t.Errorf("MinVersion = 0x%x, want 0x%x", cfg.MinVersion, tt.wantVersion)
			}
			if !slices.Equal(cfg.CurvePreferences, tt.wantCurves) {
				t.Errorf("CurvePreferences = %v, want %v", cfg.CurvePreferences, tt.wantCurves)
			}
			if !slices.Equal(cfg.CipherSuites, tt.wantCiphers) {
				t.Errorf("CipherSuites = %v, want %v", cfg.CipherSuites, tt.wantCiphers)
			}
		})
	}
}

// TestOptionFailsClosed verifies that Option returns an error (rather than letting
// Go silently fall back to its default suites/groups) when the profile is invalid
// or lists ciphers/groups that none of which Go supports.
func TestOptionFailsClosed(t *testing.T) {
	tests := []struct {
		name       string
		minVersion string
		ciphers    string
		groups     string
	}{
		{
			name:       "invalid minimum version",
			minVersion: "VersionTLS99",
		},
		{
			name:       "groups all unsupported by Go",
			minVersion: "VersionTLS12",
			groups:     "NOT-A-REAL-GROUP",
		},
		{
			name:       "ciphers all unsupported by Go below TLS 1.3",
			minVersion: "VersionTLS12",
			ciphers:    "NOT-A-REAL-CIPHER",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := Option(tt.minVersion, tt.ciphers, tt.groups); err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}
