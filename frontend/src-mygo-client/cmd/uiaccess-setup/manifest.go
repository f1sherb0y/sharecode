package main

import (
	"bytes"
	"encoding/asn1"
	"errors"
	"fmt"
	"strings"
)

const certCommonNamePrefix = "ShareCode Local UIAccess ("

func certCommonName(appID string) string {
	id := strings.TrimSpace(appID)
	if id == "" {
		id = "dev.sharecode.client"
	}
	return certCommonNamePrefix + id + ")"
}

// setUIAccess rewrites uiAccess="false" to uiAccess="true" inside the
// manifest's requestedExecutionLevel element, preserving the requested level
// (requireAdministrator). Returns an error if the manifest has no execution
// level or is already malformed.
func setUIAccess(manifest []byte) ([]byte, error) {
	if !bytes.Contains(manifest, []byte("requestedExecutionLevel")) {
		return nil, errors.New("manifest has no requestedExecutionLevel")
	}
	if bytes.Contains(manifest, []byte(`uiAccess="true"`)) {
		return append([]byte{}, manifest...), nil
	}
	oldAttr := []byte(`uiAccess="false"`)
	newAttr := []byte(`uiAccess="true"`)
	if !bytes.Contains(manifest, oldAttr) {
		return nil, errors.New(`manifest has no uiAccess="false" attribute`)
	}
	out := bytes.Replace(manifest, oldAttr, newAttr, 1)
	if !bytes.Contains(out, newAttr) {
		return nil, errors.New("failed to enable uiAccess in manifest")
	}
	return out, nil
}

// isSecureInstallPath reports whether exePath is located inside one of Windows'
// protected Program Files directories (required by UAC for uiAccess="true").
func isSecureInstallPath(exePath string, secureRoots ...string) bool {
	norm := normalizeWinPath(exePath)
	if norm == "" {
		return false
	}
	for _, root := range secureRoots {
		r := normalizeWinPath(root)
		if r == "" {
			continue
		}
		if !strings.HasSuffix(r, `\`) {
			r += `\`
		}
		if strings.HasPrefix(norm, r) && len(norm) > len(r) {
			return true
		}
	}
	return false
}

func normalizeWinPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, "/", `\`)
	// Strip \\?\ extended-length prefix if present.
	p = strings.TrimPrefix(p, `\\?\`)
	for strings.Contains(p, `\\`) && !strings.HasPrefix(p, `\\`) {
		p = strings.ReplaceAll(p, `\\`, `\`)
	}
	return strings.ToLower(p)
}

// derEncodedExtensions builds the ASN.1 DER values for a strictly scoped
// Code Signing certificate:
//   - Enhanced Key Usage (2.5.29.37): id-kp-codeSigning ONLY (no TLS/serverAuth)
//   - Key Usage (2.5.29.15): digitalSignature only
//   - Basic Constraints (2.5.29.19): cA=FALSE (end-entity, cannot issue certs)
func derEncodedExtensions() (ekuDER, keyUsageDER, basicConstraintsDER []byte, err error) {
	// SEQUENCE OF OBJECT IDENTIFIER { 1.3.6.1.5.5.7.3.3 }
	ekuDER, err = asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 3}})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal EKU: %w", err)
	}
	// BIT STRING: bit 0 (digitalSignature) = 0x80, bitLength = 1
	keyUsageDER, err = asn1.Marshal(asn1.BitString{Bytes: []byte{0x80}, BitLength: 1})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal KeyUsage: %w", err)
	}
	// BasicConstraints ::= SEQUENCE { cA BOOLEAN DEFAULT FALSE } -> empty SEQUENCE
	basicConstraintsDER, err = asn1.Marshal(struct{}{})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal BasicConstraints: %w", err)
	}
	return ekuDER, keyUsageDER, basicConstraintsDER, nil
}
