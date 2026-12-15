//go:build windows

package credential

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// entropy binds blobs to this application; it is not a secret.
var entropy = []byte("sbx-runner/credential/v1")

func blob(b []byte) windows.DataBlob {
	if len(b) == 0 {
		return windows.DataBlob{}
	}
	return windows.DataBlob{Size: uint32(len(b)), Data: &b[0]} //nolint:gosec // G115: secrets are a few hundred bytes
}

// take copies and frees a DPAPI output blob.
func take(out windows.DataBlob) []byte {
	if out.Data == nil {
		return nil
	}
	//nolint:gosec // G103: out.Data is a LocalAlloc'd buffer returned by DPAPI; it is freed here
	defer func() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) }()
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...) //nolint:gosec // G103: copies the DPAPI-owned buffer before it is freed
}

// protect encrypts plain with machine-scope DPAPI.
func protect(plain []byte) ([]byte, error) {
	in, ent := blob(plain), blob(entropy)
	var out windows.DataBlob
	flags := uint32(windows.CRYPTPROTECT_LOCAL_MACHINE | windows.CRYPTPROTECT_UI_FORBIDDEN)
	if err := windows.CryptProtectData(&in, nil, &ent, 0, nil, flags, &out); err != nil {
		return nil, err
	}
	return take(out), nil
}

// unprotect decrypts a blob made by protect.
func unprotect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("credential file is empty")
	}
	in, ent := blob(data), blob(entropy)
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, &ent, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	return take(out), nil
}
