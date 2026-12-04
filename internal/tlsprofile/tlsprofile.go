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

// Package tlsprofile builds a crypto/tls configuration from the TLS settings
// (minimum version, cipher suites, and groups) that the managing OADP operator
// derives from the cluster-wide TLSSecurityProfile and passes to this controller
// as command-line flags. Keeping the controller flag-driven avoids granting its
// ServiceAccount cluster-level read access to the APIServer config.
//
// The flag values are the OpenShift TLSSecurityProfile's own field values, so
// they can be reassembled into a configv1.TLSProfileSpec and handed to
// controller-runtime-common's NewTLSConfigFromProfile — reusing the platform's
// exact cipher/group mapping (including the post-quantum X25519MLKEM768 hybrid)
// instead of a bespoke one.
package tlsprofile

import (
	"crypto/tls"
	"fmt"
	"strings"

	configv1 "github.com/openshift/api/config/v1"
	crtls "github.com/openshift/controller-runtime-common/pkg/tls"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"
)

// Option returns a tls.Config mutator that enforces the given minimum TLS
// version, cipher suites, and groups. All inputs are optional; when all are empty
// it returns (nil, nil, nil) so the caller leaves controller-runtime defaults in
// place. The second return value lists any entries unsupported by the current Go
// version (which are ignored).
//
// It fails closed: if a minimum version is given that Go does not recognize, or if
// ciphers/groups are listed but none map to a Go suite/curve, it returns an error
// rather than letting Go silently fall back to its default suites or groups (which
// could negotiate settings the profile did not approve).
//
// Value formats are the OpenShift TLSSecurityProfile field values (what the OADP
// operator emits verbatim):
//   - minVersion:  one of VersionTLS10..VersionTLS13
//   - cipherSuites: comma-separated OpenSSL names
//     (e.g. ECDHE-RSA-AES128-GCM-SHA256)
//   - groups:       comma-separated TLS group names
//     (e.g. X25519MLKEM768,X25519,secp256r1)
func Option(minVersion, cipherSuites, groups string) (func(*tls.Config), []string, error) {
	minVersion = strings.TrimSpace(minVersion)
	ciphers := splitList(cipherSuites)
	groupList := splitList(groups)

	if minVersion == "" && len(ciphers) == 0 && len(groupList) == 0 {
		return nil, nil, nil
	}

	spec := configv1.TLSProfileSpec{
		Ciphers: ciphers,
	}
	if minVersion != "" {
		spec.MinTLSVersion = configv1.TLSProtocolVersion(minVersion)
	}
	if len(groupList) > 0 {
		spec.Groups = make([]configv1.TLSGroup, 0, len(groupList))
		for _, g := range groupList {
			spec.Groups = append(spec.Groups, configv1.TLSGroup(g))
		}
	}

	// Validate the minimum version string before building: NewTLSConfigFromProfile
	// parses it with TLSVersionOrDie, which panics on an unrecognized value.
	if minVersion != "" {
		if _, err := libgocrypto.TLSVersion(minVersion); err != nil {
			return nil, nil, fmt.Errorf("build TLS config from profile: %w", err)
		}
	}

	tlsOpt, unsupported := crtls.NewTLSConfigFromProfile(spec)

	// Fail closed: if ciphers/groups were configured but none map to something Go
	// supports, the built config leaves CipherSuites/CurvePreferences empty and Go
	// falls back to its defaults. Refuse rather than serve unapproved settings.
	probe := &tls.Config{}
	tlsOpt(probe)
	if probe.MinVersion < tls.VersionTLS13 && len(ciphers) > 0 && len(probe.CipherSuites) == 0 {
		return nil, unsupported, fmt.Errorf("TLS profile lists ciphers but none are supported by Go; refusing to fall back to default ciphers (unsupported: %v)", unsupported)
	}
	if len(groupList) > 0 && len(probe.CurvePreferences) == 0 {
		return nil, unsupported, fmt.Errorf("TLS profile lists groups but none are supported by Go; refusing to fall back to default groups (unsupported: %v)", unsupported)
	}

	return tlsOpt, unsupported, nil
}

// splitList splits a comma-separated flag value, trimming spaces and dropping
// empty entries.
func splitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
