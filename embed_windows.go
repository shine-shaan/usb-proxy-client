//go:build windows

package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed assets/usb-relay.apk
var relayPayload []byte

//go:embed assets/windows/adb.exe
var adbBin []byte

//go:embed assets/windows/AdbWinApi.dll
var adbWinApiDLL []byte

//go:embed assets/windows/AdbWinUsbApi.dll
var adbWinUsbApiDLL []byte

//go:embed assets/windows/tun2socks.exe
var tun2socksBin []byte

//go:embed assets/windows/wintun.dll
var wintunDLL []byte

type EmbeddedBins struct {
	ADB         string
	RelayServer string
	Tun2Socks   string
}

func extractBinaries() (*EmbeddedBins, error) {
	dir := filepath.Join(os.TempDir(), "usb-proxy-bins")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("임시 폴더 생성 실패: %w", err)
	}

	bins := &EmbeddedBins{
		ADB:         filepath.Join(dir, "adb.exe"),
		RelayServer: filepath.Join(dir, "usb-relay.apk"),
		Tun2Socks:   filepath.Join(dir, "tun2socks.exe"),
	}

	files := map[string][]byte{
		bins.ADB:                                 adbBin,
		filepath.Join(dir, "AdbWinApi.dll"):      adbWinApiDLL,
		filepath.Join(dir, "AdbWinUsbApi.dll"):   adbWinUsbApiDLL,
		bins.Tun2Socks:                           tun2socksBin,
		filepath.Join(dir, "wintun.dll"):         wintunDLL,
		bins.RelayServer:                         relayPayload,
	}

	for path, data := range files {
		if err := writeIfChanged(path, data); err != nil {
			return nil, fmt.Errorf("%s 추출 실패: %w", filepath.Base(path), err)
		}
	}

	return bins, nil
}

func writeIfChanged(path string, data []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	_ = os.Remove(path)
	return os.WriteFile(path, data, 0755)
}
