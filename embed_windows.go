//go:build windows

package main

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed assets/iproxy-win64/*
var winIproxyFS embed.FS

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

func resolveIproxyBinary(defaultPath string) (string, error) {
	bins, err := extractBinaries()
	if err != nil {
		return defaultPath, err
	}
	return filepath.Join(filepath.Dir(bins.ADB), "iproxy.exe"), nil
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
		bins.ADB:                               adbBin,
		filepath.Join(dir, "AdbWinApi.dll"):    adbWinApiDLL,
		filepath.Join(dir, "AdbWinUsbApi.dll"): adbWinUsbApiDLL,
		bins.Tun2Socks:                         tun2socksBin,
		filepath.Join(dir, "wintun.dll"):       wintunDLL,
		bins.RelayServer:                       relayPayload,
	}

	for path, data := range files {
		if err := writeIfChanged(path, data); err != nil {
			return nil, fmt.Errorf("%s 추출 실패: %w", filepath.Base(path), err)
		}
	}

	entries, err := fs.ReadDir(winIproxyFS, "assets/iproxy-win64")
	if err != nil {
		return nil, fmt.Errorf("iproxy-win64 폴더 읽기 실패: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		data, err := winIproxyFS.ReadFile("assets/iproxy-win64/" + name)
		if err != nil {
			return nil, fmt.Errorf("iproxy 파일 읽기 실패 (%s): %w", name, err)
		}
		if err := writeIfChanged(filepath.Join(dir, name), data); err != nil {
			return nil, fmt.Errorf("iproxy 파일 추출 실패 (%s): %w", name, err)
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
