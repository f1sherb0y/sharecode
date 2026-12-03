//go:build windows

// Command uiaccess-setup upgrades an installed Windows client executable under
// Program Files to uiAccess="true" using an ephemeral per-machine self-signed
// Code Signing certificate (the AutoHotkey UIA pattern):
//
//  1. Verifies the target executable is in a Windows-secure location
//     (%ProgramFiles% or %ProgramFiles(x86)%).
//  2. Copies the executable to a sibling staging file and rewrites its
//     embedded manifest from uiAccess="false" to uiAccess="true".
//  3. Generates a fresh ephemeral RSA-2048 keypair and self-signed X.509
//     certificate scoped strictly to Code Signing (EKU 1.3.6.1.5.5.7.3.3,
//     KeyUsage digitalSignature, BasicConstraints cA=false).
//  4. Signs the staging executable with SHA-256 Authenticode (mssign32.dll).
//  5. Installs ONLY the public certificate (no private key) into
//     LocalMachine\Root and LocalMachine\TrustedPublisher, removing any prior
//     certificate for the same AppId.
//  6. Permanently deletes the ephemeral private key container immediately.
//  7. Verifies trust with WinVerifyTrust; on any failure rolls back the
//     installed certificate and leaves the original uiAccess="false" binary
//     untouched.
//  8. Atomically swaps the verified staging binary into place.
//
// Usage:
//
//	uiaccess-setup enable -file "C:\Program Files\ShareCode Client\sharecode-client.exe" -id dev.sharecode.client
//	uiaccess-setup remove -id dev.sharecode.client
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	rtManifest      = 24
	manifestID      = 1
	asDataFile      = 0x2
	asImageResource = 0x20

	provRSAAES            = 24
	cryptNewKeyset        = 0x00000008
	cryptDeleteKeyset     = 0x00000010
	cryptMachineKeyset    = 0x00000020
	cryptSilent           = 0x00000040
	atSignature           = 2
	rsa2048KeyFlags       = 2048 << 16
	calgSHA256            = 0x0000800c
	x509ASNENCODING       = 0x00000001
	pkcs7ASNENCODING      = 0x00010000
	certX500NameStr       = 3
	certFriendlyNameProp  = 11
	certStoreProvSystemW  = 10
	certSystemStoreLM     = 0x00020000
	certStoreAddReplace   = 3
	certNameSimpleDisplay = 4

	signerSubjectFile = 1
	signerCertStore   = 2
	signerCertPolicy  = 0 // embed signing cert only (no chain store needed)
	signerNoAttr      = 0

	wtdUINone             = 2
	wtdRevokeNone         = 0
	wtdChoiceFile         = 1
	wtdStateActionVerify  = 1
	wtdStateActionClose   = 2
	wtdCacheOnlyRetrieval = 0x00001000
)

var (
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	advapi32 = windows.NewLazySystemDLL("advapi32.dll")
	crypt32  = windows.NewLazySystemDLL("crypt32.dll")
	mssign32 = windows.NewLazySystemDLL("mssign32.dll")
	wintrust = windows.NewLazySystemDLL("wintrust.dll")

	enumResourceLanguages       = kernel32.NewProc("EnumResourceLanguagesW")
	findResourceEx              = kernel32.NewProc("FindResourceExW")
	beginUpdateResource         = kernel32.NewProc("BeginUpdateResourceW")
	updateResource              = kernel32.NewProc("UpdateResourceW")
	endUpdateResource           = kernel32.NewProc("EndUpdateResourceW")
	rtlMoveMemory               = kernel32.NewProc("RtlMoveMemory")
	cryptAcquireContextW        = advapi32.NewProc("CryptAcquireContextW")
	cryptReleaseContext         = advapi32.NewProc("CryptReleaseContext")
	cryptGenKey                 = advapi32.NewProc("CryptGenKey")
	cryptDestroyKey             = advapi32.NewProc("CryptDestroyKey")
	certStrToNameW              = crypt32.NewProc("CertStrToNameW")
	certCreateSelfSignCert      = crypt32.NewProc("CertCreateSelfSignCertificate")
	certSetCertificateProp      = crypt32.NewProc("CertSetCertificateContextProperty")
	certOpenStore               = crypt32.NewProc("CertOpenStore")
	certCloseStore              = crypt32.NewProc("CertCloseStore")
	certAddEncodedCertToStore   = crypt32.NewProc("CertAddEncodedCertificateToStore")
	certEnumCertsInStore        = crypt32.NewProc("CertEnumCertificatesInStore")
	certGetNameStringW          = crypt32.NewProc("CertGetNameStringW")
	certDeleteCertFromStore     = crypt32.NewProc("CertDeleteCertificateFromStore")
	certDuplicateCertContext    = crypt32.NewProc("CertDuplicateCertificateContext")
	certFreeCertContext         = crypt32.NewProc("CertFreeCertificateContext")
	signerSignEx                = mssign32.NewProc("SignerSignEx")
	winVerifyTrust              = wintrust.NewProc("WinVerifyTrust")
	winTrustGenericVerifyV2GUID = windows.GUID{
		Data1: 0x00aac56b,
		Data2: 0xcd44,
		Data3: 0x11d0,
		Data4: [8]byte{0x8c, 0xc2, 0x00, 0xc0, 0x4f, 0xc2, 0x95, 0xee},
	}
)

type cryptoapiBlob struct {
	cbData uint32
	_      uint32
	pbData *byte
}

type certExtension struct {
	pszObjId  *byte
	fCritical int32
	_         uint32
	value     cryptoapiBlob
}

type certExtensions struct {
	cExtension  uint32
	_           uint32
	rgExtension *certExtension
}

type cryptKeyProvInfo struct {
	pwszContainerName *uint16
	pwszProvName      *uint16
	dwProvType        uint32
	dwFlags           uint32
	cProvParam        uint32
	_                 uint32
	rgProvParam       uintptr
	dwKeySpec         uint32
	_                 uint32
}

type cryptAlgorithmIdentifier struct {
	pszObjId   *byte
	parameters cryptoapiBlob
}

type systemTime struct {
	Year, Month, DayOfWeek, Day, Hour, Minute, Second, Milliseconds uint16
}

type signerFileInfo struct {
	cbSize       uint32
	_            uint32
	pwszFileName *uint16
	hFile        uintptr
}

type signerSubjectInfo struct {
	cbSize          uint32
	_               uint32
	pdwIndex        *uint32
	dwSubjectChoice uint32
	_               uint32
	pSignerFileInfo *signerFileInfo
}

type signerCertStoreInfo struct {
	cbSize       uint32
	_            uint32
	pSigningCert uintptr
	dwCertPolicy uint32
	_            uint32
	hCertStore   uintptr
}

type rawCertContext struct {
	EncodingType uint32
	_            uint32
	EncodedCert  uintptr
	Length       uint32
	_            uint32
	CertInfo     uintptr
	Store        uintptr
}

type signerCert struct {
	cbSize         uint32
	dwCertChoice   uint32
	pCertStoreInfo *signerCertStoreInfo
	hwnd           uintptr
}

type signerSignatureInfo struct {
	cbSize            uint32
	algidHash         uint32
	dwAttrChoice      uint32
	_                 uint32
	pAttrAuthcode     uintptr
	psAuthenticated   uintptr
	psUnauthenticated uintptr
}

type winTrustFileInfo struct {
	cbStruct       uint32
	_              uint32
	pcwszFilePath  *uint16
	hFile          uintptr
	pgKnownSubject uintptr
}

type winTrustData struct {
	cbStruct            uint32
	_                   uint32
	pPolicyCallbackData uintptr
	pSIPClientData      uintptr
	dwUIChoice          uint32
	fdwRevocationChecks uint32
	dwUnionChoice       uint32
	_                   uint32
	pFile               *winTrustFileInfo
	dwStateAction       uint32
	_                   uint32
	hWVTStateData       uintptr
	pwszURLReference    *uint16
	dwProvFlags         uint32
	dwUIContext         uint32
	pSignatureSettings  uintptr
}

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		log.Fatal("usage: uiaccess-setup <enable|remove> [flags]")
	}
	sub := os.Args[1]
	fs := flag.NewFlagSet(sub, flag.ExitOnError)
	file := fs.String("file", "", "target executable path (under Program Files)")
	appID := fs.String("id", "dev.sharecode.client", "application identifier")
	_ = fs.Parse(os.Args[2:])

	switch sub {
	case "enable":
		if *file == "" {
			log.Fatal("-file is required")
		}
		if err := enableUIAccess(*file, *appID); err != nil {
			log.Fatalf("uiaccess-setup enable: %v", err)
		}
	case "remove":
		if err := removeCertificates(*appID); err != nil {
			log.Fatalf("uiaccess-setup remove: %v", err)
		}
	default:
		log.Fatalf("unknown subcommand %q (expected enable or remove)", sub)
	}
}

func enableUIAccess(exePath, appID string) error {
	absPath, err := filepath.Abs(exePath)
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}
	pf := os.Getenv("ProgramFiles")
	pf86 := os.Getenv("ProgramFiles(x86)")
	pfW6432 := os.Getenv("ProgramW6432")
	if !isSecureInstallPath(absPath, pf, pf86, pfW6432) {
		return fmt.Errorf("%q is not inside a protected Program Files directory", absPath)
	}

	// Work on a staging copy beside the target executable so any failure leaves
	// the original working uiAccess="false" executable completely untouched.
	staging := absPath + ".uiaccess.tmp"
	_ = os.Remove(staging)
	if err := copyFile(absPath, staging); err != nil {
		return fmt.Errorf("stage copy: %w", err)
	}
	defer os.Remove(staging)

	if err := patchManifestUIAccess(staging); err != nil {
		return fmt.Errorf("patch manifest: %w", err)
	}

	cn := certCommonName(appID)
	pubDER, err := signWithEphemeralKey(staging, cn)
	if err != nil {
		return fmt.Errorf("ephemeral sign: %w", err)
	}

	// Remove previous certificates for this AppId before installing the new
	// public-only certificate.
	_ = removeCertificatesByCN(cn)

	if err := installPublicCertificate(pubDER, cn); err != nil {
		_ = removeCertificatesByCN(cn)
		return fmt.Errorf("install public cert: %w", err)
	}

	if err := verifyAuthenticode(staging); err != nil {
		_ = removeCertificatesByCN(cn)
		return fmt.Errorf("verify signature: %w", err)
	}

	// Atomic swap into place.
	backup := absPath + ".uiaccess.bak"
	_ = os.Remove(backup)
	if err := os.Rename(absPath, backup); err != nil {
		_ = removeCertificatesByCN(cn)
		return fmt.Errorf("backup original: %w", err)
	}
	if err := os.Rename(staging, absPath); err != nil {
		_ = os.Rename(backup, absPath)
		_ = removeCertificatesByCN(cn)
		return fmt.Errorf("replace executable: %w", err)
	}
	_ = os.Remove(backup)
	return nil
}

func removeCertificates(appID string) error {
	return removeCertificatesByCN(certCommonName(appID))
}

func signWithEphemeralKey(filePath, commonName string) ([]byte, error) {
	var randBytes [16]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		return nil, err
	}
	containerName := "ShareCode-UIA-Ephemeral-" + hex.EncodeToString(randBytes[:])
	providerName := "Microsoft Enhanced RSA and AES Cryptographic Provider"

	containerPtr, err := windows.UTF16PtrFromString(containerName)
	if err != nil {
		return nil, err
	}
	providerPtr, err := windows.UTF16PtrFromString(providerName)
	if err != nil {
		return nil, err
	}

	var hProv uintptr
	r, _, e := cryptAcquireContextW.Call(
		uintptr(unsafe.Pointer(&hProv)),
		uintptr(unsafe.Pointer(containerPtr)),
		uintptr(unsafe.Pointer(providerPtr)),
		provRSAAES,
		cryptNewKeyset|cryptMachineKeyset|cryptSilent,
	)
	if r == 0 {
		return nil, fmt.Errorf("CryptAcquireContextW(NEWKEYSET): %w", e)
	}
	// Guarantee permanent destruction of the ephemeral private key container
	// before returning, whether signing succeeds or fails.
	defer func() {
		if hProv != 0 {
			cryptReleaseContext.Call(hProv, 0)
			hProv = 0
		}
		var dummy uintptr
		cryptAcquireContextW.Call(
			uintptr(unsafe.Pointer(&dummy)),
			uintptr(unsafe.Pointer(containerPtr)),
			uintptr(unsafe.Pointer(providerPtr)),
			provRSAAES,
			cryptDeleteKeyset|cryptMachineKeyset|cryptSilent,
		)
	}()

	var hKey uintptr
	r, _, e = cryptGenKey.Call(hProv, atSignature, rsa2048KeyFlags, uintptr(unsafe.Pointer(&hKey)))
	if r == 0 {
		return nil, fmt.Errorf("CryptGenKey(RSA-2048): %w", e)
	}
	cryptDestroyKey.Call(hKey)

	// Encode X.500 subject name "CN=<commonName>".
	x500Str, err := windows.UTF16PtrFromString(`CN="` + strings.ReplaceAll(commonName, `"`, "") + `"`)
	if err != nil {
		return nil, err
	}
	var subjectLen uint32
	r, _, e = certStrToNameW.Call(x509ASNENCODING, uintptr(unsafe.Pointer(x500Str)), certX500NameStr, 0, 0, uintptr(unsafe.Pointer(&subjectLen)), 0)
	if r == 0 || subjectLen == 0 {
		return nil, fmt.Errorf("CertStrToNameW size: %w", e)
	}
	subjectBuf := make([]byte, subjectLen)
	r, _, e = certStrToNameW.Call(x509ASNENCODING, uintptr(unsafe.Pointer(x500Str)), certX500NameStr, 0, uintptr(unsafe.Pointer(&subjectBuf[0])), uintptr(unsafe.Pointer(&subjectLen)), 0)
	if r == 0 {
		return nil, fmt.Errorf("CertStrToNameW encode: %w", e)
	}
	subjectBlob := cryptoapiBlob{cbData: subjectLen, pbData: &subjectBuf[0]}

	ekuDER, kuDER, bcDER, err := derEncodedExtensions()
	if err != nil {
		return nil, err
	}
	oidEKU := append([]byte("2.5.29.37"), 0)
	oidKU := append([]byte("2.5.29.15"), 0)
	oidBC := append([]byte("2.5.29.19"), 0)
	oidSHA256RSA := append([]byte("1.2.840.113549.1.1.11"), 0)

	exts := []certExtension{
		{pszObjId: &oidEKU[0], fCritical: 0, value: cryptoapiBlob{cbData: uint32(len(ekuDER)), pbData: &ekuDER[0]}},
		{pszObjId: &oidKU[0], fCritical: 1, value: cryptoapiBlob{cbData: uint32(len(kuDER)), pbData: &kuDER[0]}},
		{pszObjId: &oidBC[0], fCritical: 1, value: cryptoapiBlob{cbData: uint32(len(bcDER)), pbData: &bcDER[0]}},
	}
	extList := certExtensions{cExtension: uint32(len(exts)), rgExtension: &exts[0]}

	kpi := cryptKeyProvInfo{
		pwszContainerName: containerPtr,
		pwszProvName:      providerPtr,
		dwProvType:        provRSAAES,
		dwFlags:           cryptMachineKeyset,
		dwKeySpec:         atSignature,
	}
	sigAlg := cryptAlgorithmIdentifier{pszObjId: &oidSHA256RSA[0]}
	now := time.Now().UTC()
	startTime := toSystemTime(now.Add(-24 * time.Hour))
	endTime := toSystemTime(now.AddDate(20, 0, 0))

	certPtr, _, e := certCreateSelfSignCert.Call(
		hProv,
		uintptr(unsafe.Pointer(&subjectBlob)),
		0,
		uintptr(unsafe.Pointer(&kpi)),
		uintptr(unsafe.Pointer(&sigAlg)),
		uintptr(unsafe.Pointer(&startTime)),
		uintptr(unsafe.Pointer(&endTime)),
		uintptr(unsafe.Pointer(&extList)),
	)
	if certPtr == 0 {
		return nil, fmt.Errorf("CertCreateSelfSignCertificate: %w", e)
	}
	defer certFreeCertContext.Call(certPtr)

	// Sign the staging PE file using SHA-256 Authenticode.
	filePtr, err := windows.UTF16PtrFromString(filePath)
	if err != nil {
		return nil, err
	}
	var index uint32
	fileInfo := signerFileInfo{
		cbSize:       uint32(unsafe.Sizeof(signerFileInfo{})),
		pwszFileName: filePtr,
	}
	subjectInfo := signerSubjectInfo{
		cbSize:          uint32(unsafe.Sizeof(signerSubjectInfo{})),
		pdwIndex:        &index,
		dwSubjectChoice: signerSubjectFile,
		pSignerFileInfo: &fileInfo,
	}
	storeInfo := signerCertStoreInfo{
		cbSize:       uint32(unsafe.Sizeof(signerCertStoreInfo{})),
		pSigningCert: certPtr,
		dwCertPolicy: signerCertPolicy,
	}
	sCert := signerCert{
		cbSize:         uint32(unsafe.Sizeof(signerCert{})),
		dwCertChoice:   signerCertStore,
		pCertStoreInfo: &storeInfo,
	}
	sigInfo := signerSignatureInfo{
		cbSize:       uint32(unsafe.Sizeof(signerSignatureInfo{})),
		algidHash:    calgSHA256,
		dwAttrChoice: signerNoAttr,
	}

	hr, _, _ := signerSignEx.Call(
		0,
		uintptr(unsafe.Pointer(&subjectInfo)),
		uintptr(unsafe.Pointer(&sCert)),
		uintptr(unsafe.Pointer(&sigInfo)),
		0, 0, 0, 0, 0,
	)
	if int32(hr) < 0 {
		return nil, fmt.Errorf("SignerSignEx failed: HRESULT=0x%08x", uint32(hr))
	}

	// Copy ONLY the public DER-encoded X.509 certificate bytes (no private key).
	var ctx rawCertContext
	rtlMoveMemory.Call(uintptr(unsafe.Pointer(&ctx)), certPtr, unsafe.Sizeof(ctx))
	if ctx.EncodedCert == 0 || ctx.Length == 0 {
		return nil, errors.New("empty encoded certificate")
	}
	pubDER := make([]byte, ctx.Length)
	rtlMoveMemory.Call(uintptr(unsafe.Pointer(&pubDER[0])), ctx.EncodedCert, uintptr(ctx.Length))
	return pubDER, nil
}

func installPublicCertificate(pubDER []byte, friendlyName string) error {
	for _, storeName := range []string{"Root", "TrustedPublisher"} {
		if err := addPublicCertToStore(storeName, pubDER, friendlyName); err != nil {
			return fmt.Errorf("store %s: %w", storeName, err)
		}
	}
	return nil
}

func addPublicCertToStore(storeName string, pubDER []byte, friendlyName string) error {
	namePtr, err := windows.UTF16PtrFromString(storeName)
	if err != nil {
		return err
	}
	store, _, e := certOpenStore.Call(certStoreProvSystemW, 0, 0, certSystemStoreLM, uintptr(unsafe.Pointer(namePtr)))
	if store == 0 {
		return fmt.Errorf("CertOpenStore(%s): %w", storeName, e)
	}
	defer certCloseStore.Call(store, 0)

	var addedCtx uintptr
	r, _, e := certAddEncodedCertToStore.Call(
		store,
		x509ASNENCODING|pkcs7ASNENCODING,
		uintptr(unsafe.Pointer(&pubDER[0])),
		uintptr(len(pubDER)),
		certStoreAddReplace,
		uintptr(unsafe.Pointer(&addedCtx)),
	)
	if r == 0 {
		return fmt.Errorf("CertAddEncodedCertificateToStore: %w", e)
	}
	if addedCtx != 0 {
		defer certFreeCertContext.Call(addedCtx)
		if fnUTF16, err := windows.UTF16FromString(friendlyName); err == nil && len(fnUTF16) > 0 {
			blob := cryptoapiBlob{
				cbData: uint32(len(fnUTF16) * 2),
				pbData: (*byte)(unsafe.Pointer(&fnUTF16[0])),
			}
			certSetCertificateProp.Call(addedCtx, certFriendlyNameProp, 0, uintptr(unsafe.Pointer(&blob)))
		}
	}
	return nil
}

func removeCertificatesByCN(targetCN string) error {
	var firstErr error
	for _, storeName := range []string{"Root", "TrustedPublisher"} {
		if err := removeFromStoreByCN(storeName, targetCN); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func removeFromStoreByCN(storeName, targetCN string) error {
	namePtr, err := windows.UTF16PtrFromString(storeName)
	if err != nil {
		return err
	}
	store, _, e := certOpenStore.Call(certStoreProvSystemW, 0, 0, certSystemStoreLM, uintptr(unsafe.Pointer(namePtr)))
	if store == 0 {
		return fmt.Errorf("CertOpenStore(%s): %w", storeName, e)
	}
	defer certCloseStore.Call(store, 0)

	var toDelete []uintptr
	var prev uintptr
	for {
		cur, _, _ := certEnumCertsInStore.Call(store, prev)
		if cur == 0 {
			break
		}
		prev = cur
		if certSimpleName(cur) == targetCN {
			dup, _, _ := certDuplicateCertContext.Call(cur)
			if dup != 0 {
				toDelete = append(toDelete, dup)
			}
		}
	}
	for _, ctx := range toDelete {
		// CertDeleteCertificateFromStore frees ctx whether it succeeds or fails.
		certDeleteCertFromStore.Call(ctx)
	}
	return nil
}

func certSimpleName(certCtx uintptr) string {
	var buf [256]uint16
	n, _, _ := certGetNameStringW.Call(certCtx, certNameSimpleDisplay, 0, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n <= 1 {
		return ""
	}
	return windows.UTF16ToString(buf[:n-1])
}

func verifyAuthenticode(filePath string) error {
	pathPtr, err := windows.UTF16PtrFromString(filePath)
	if err != nil {
		return err
	}
	fi := winTrustFileInfo{
		cbStruct:      uint32(unsafe.Sizeof(winTrustFileInfo{})),
		pcwszFilePath: pathPtr,
	}
	td := winTrustData{
		cbStruct:            uint32(unsafe.Sizeof(winTrustData{})),
		dwUIChoice:          wtdUINone,
		fdwRevocationChecks: wtdRevokeNone,
		dwUnionChoice:       wtdChoiceFile,
		pFile:               &fi,
		dwStateAction:       wtdStateActionVerify,
		dwProvFlags:         wtdCacheOnlyRetrieval,
	}
	status, _, _ := winVerifyTrust.Call(0, uintptr(unsafe.Pointer(&winTrustGenericVerifyV2GUID)), uintptr(unsafe.Pointer(&td)))
	td.dwStateAction = wtdStateActionClose
	winVerifyTrust.Call(0, uintptr(unsafe.Pointer(&winTrustGenericVerifyV2GUID)), uintptr(unsafe.Pointer(&td)))
	if status != 0 {
		return fmt.Errorf("WinVerifyTrust failed: 0x%08x", uint32(status))
	}
	return nil
}

func toSystemTime(t time.Time) systemTime {
	t = t.UTC()
	return systemTime{
		Year:      uint16(t.Year()),
		Month:     uint16(t.Month()),
		DayOfWeek: uint16(t.Weekday()),
		Day:       uint16(t.Day()),
		Hour:      uint16(t.Hour()),
		Minute:    uint16(t.Minute()),
		Second:    uint16(t.Second()),
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func patchManifestUIAccess(path string) error {
	language, manifest, err := readManifest(path)
	if err != nil {
		return err
	}
	updated, err := setUIAccess(manifest)
	if err != nil {
		return err
	}
	if err := writeManifest(path, language, updated); err != nil {
		return err
	}
	_, written, err := readManifest(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(written, updated) {
		return errors.New("manifest readback differs from written manifest")
	}
	return nil
}

func readManifest(path string) (language uint16, manifest []byte, err error) {
	module, err := windows.LoadLibraryEx(path, 0, asDataFile|asImageResource)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", path, err)
	}
	defer windows.FreeLibrary(module)
	var languages []uint16
	callback := windows.NewCallback(func(_, _, _ uintptr, lang uint16, _ uintptr) uintptr {
		languages = append(languages, lang)
		return 1
	})
	enumResourceLanguages.Call(uintptr(module), rtManifest, manifestID, callback, 0)
	if len(languages) != 1 {
		return 0, nil, fmt.Errorf("%s: %d application manifests, expected one", path, len(languages))
	}
	language = languages[0]
	info, _, e := findResourceEx.Call(uintptr(module), rtManifest, manifestID, uintptr(language))
	if info == 0 {
		return 0, nil, fmt.Errorf("FindResourceEx: %w", e)
	}
	manifest, err = windows.LoadResourceData(module, windows.Handle(info))
	if err != nil {
		return 0, nil, err
	}
	return language, append([]byte{}, manifest...), nil
}

func writeManifest(path string, language uint16, manifest []byte) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	update, _, e := beginUpdateResource.Call(uintptr(unsafe.Pointer(name)), 0)
	if update == 0 {
		return fmt.Errorf("BeginUpdateResource: %w", e)
	}
	ok, _, e := updateResource.Call(update, rtManifest, manifestID, uintptr(language), uintptr(unsafe.Pointer(&manifest[0])), uintptr(len(manifest)))
	if ok == 0 {
		endUpdateResource.Call(update, 1)
		return fmt.Errorf("UpdateResource: %w", e)
	}
	if ok, _, e = endUpdateResource.Call(update, 0); ok == 0 {
		return fmt.Errorf("EndUpdateResource: %w", e)
	}
	return nil
}
