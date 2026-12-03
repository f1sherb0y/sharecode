package main

import (
	"bytes"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"testing"
)

func TestSetUIAccess(t *testing.T) {
	src := []byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3">
    <security>
      <requestedPrivileges>
        <requestedExecutionLevel level="requireAdministrator" uiAccess="false"/>
      </requestedPrivileges>
    </security>
  </trustInfo>
</assembly>`)
	out, err := setUIAccess(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte(`level="requireAdministrator" uiAccess="true"`)) {
		t.Fatalf("unexpected manifest:\n%s", out)
	}
	// Idempotent if already enabled.
	out2, err := setUIAccess(out)
	if err != nil || !bytes.Equal(out2, out) {
		t.Fatalf("idempotency failed: err=%v", err)
	}
	if _, err := setUIAccess([]byte(`<assembly></assembly>`)); err == nil {
		t.Fatal("expected error when requestedExecutionLevel is missing")
	}
}

func TestIsSecureInstallPath(t *testing.T) {
	pf := `C:\Program Files`
	pf86 := `C:\Program Files (x86)`
	for _, ok := range []string{
		`C:\Program Files\ShareCode Client\sharecode-client.exe`,
		`c:\program files\sharecode client\sharecode-client.exe`,
		`C:/Program Files (x86)/ShareCode Client/sharecode-client.exe`,
		`\\?\C:\Program Files\ShareCode Client\sharecode-client.exe`,
	} {
		if !isSecureInstallPath(ok, pf, pf86) {
			t.Fatalf("expected secure path: %q", ok)
		}
	}
	for _, bad := range []string{
		`C:\Users\dev\AppData\Local\Temp\sharecode-client.exe`,
		`C:\Program Files`,
		`C:\Program FilesEvil\sharecode-client.exe`,
		`D:\ShareCode\sharecode-client.exe`,
		``,
	} {
		if isSecureInstallPath(bad, pf, pf86) {
			t.Fatalf("expected insecure path to be rejected: %q", bad)
		}
	}
}

func TestDEREncodedExtensions(t *testing.T) {
	eku, ku, bc, err := derEncodedExtensions()
	if err != nil {
		t.Fatal(err)
	}
	var oids []asn1.ObjectIdentifier
	if _, err := asn1.Unmarshal(eku, &oids); err != nil {
		t.Fatal(err)
	}
	if len(oids) != 1 || !oids[0].Equal(asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 3}) {
		t.Fatalf("unexpected EKU OIDs: %v", oids)
	}
	var bits asn1.BitString
	if _, err := asn1.Unmarshal(ku, &bits); err != nil {
		t.Fatal(err)
	}
	if bits.At(0) != 1 || bits.BitLength != 1 {
		t.Fatalf("unexpected KeyUsage bitstring: %+v", bits)
	}
	var rawBasic struct {
		IsCA bool `asn1:"optional"`
	}
	if _, err := asn1.Unmarshal(bc, &rawBasic); err != nil {
		t.Fatal(err)
	}
	if rawBasic.IsCA {
		t.Fatal("BasicConstraints must not mark CA=true")
	}
	// Verify standard pkix.Extension shape compatibility.
	_ = pkix.Extension{Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Value: eku}
	_ = x509.ExtKeyUsageCodeSigning
}
