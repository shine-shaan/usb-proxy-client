//go:build linux

package main

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed assets/linux/libimobiledevice/*
var linuxIproxyFS embed.FS

//go:embed assets/usb-relay.apk
var relayPayload []byte

//go:embed assets/linux/adb
var adbBin []byte

//go:embed assets/linux/tun2socks
var tun2socksBin []byte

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
		ADB:         filepath.Join(dir, "adb"),
		RelayServer: filepath.Join(dir, "usb-relay.apk"),
		Tun2Socks:   filepath.Join(dir, "tun2socks"),
	}

	files := map[string][]byte{
		bins.ADB:         adbBin,
		bins.Tun2Socks:   tun2socksBin,
		bins.RelayServer: relayPayload,
	}

	for path, data := range files {
		if err := writeIfChanged(path, data); err != nil {
			return nil, fmt.Errorf("%s 추출 실패: %w", filepath.Base(path), err)
		}
	}

	entries, err := fs.ReadDir(linuxIproxyFS, "assets/linux/libimobiledevice")
	if err != nil {
		return nil, fmt.Errorf("linux libimobiledevice 폴더 읽기 실패: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		data, err := linuxIproxyFS.ReadFile("assets/linux/libimobiledevice/" + name)
		if err != nil {
			return nil, fmt.Errorf("linux iproxy 파일 읽기 실패 (%s): %w", name, err)
		}
		if err := writeIfChanged(filepath.Join(dir, name), data); err != nil {
			return nil, fmt.Errorf("linux iproxy 파일 추출 실패 (%s): %w", name, err)
		}
	}

	return bins, nil
}

func resolveIproxyBinary(defaultPath string) (string, error) {
	if defaultPath != "" {
		if info, err := os.Stat(defaultPath); err == nil && !info.IsDir() {
			return defaultPath, nil
		}
	}
	bins, err := extractBinaries()
	if err != nil {
		return defaultPath, err
	}
	return filepath.Join(filepath.Dir(bins.ADB), "iproxy"), nil
}

func writeIfChanged(path string, data []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	_ = os.Remove(path)
	return os.WriteFile(path, data, 0755)
}
