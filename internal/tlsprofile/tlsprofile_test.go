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

func TestOptionEmptyReturnsNil(t *testing.T) {
	opt, unsupported, err := Option("", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opt != nil {
		t.Fatal("expected a nil option when all inputs are empty")
	}
	if len(unsupported) != 0 {
		t.Errorf("expected no unsupported entries, got %v", unsupported)
	}
}

func TestOptionAppliesProfile(t *testing.T) {
	opt, _, err := Option(
		"VersionTLS12",
		"ECDHE-RSA-AES128-GCM-SHA256",
		"X25519MLKEM768,X25519,secp256r1",
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opt == nil {
		t.Fatal("expected a non-nil option")
	}

	cfg := &tls.Config{}
	opt(cfg)

	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = 0x%x, want 0x%x", cfg.MinVersion, tls.VersionTLS12)
	}

	if !slices.Contains(cfg.CurvePreferences, tls.X25519MLKEM768) {
		t.Errorf("expected X25519MLKEM768 in CurvePreferences, got %v", cfg.CurvePreferences)
	}
}

func TestOptionRejectsBadVersion(t *testing.T) {
	if _, _, err := Option("VersionTLS99", "", ""); err == nil {
		t.Fatal("expected an error for an invalid min TLS version, got nil")
	}
}
