//go:build darwin

package main

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
)

//go:embed assets/darwin/libimobiledevice/*
var darwinIproxyFS embed.FS

//go:embed assets/usb-relay.apk
var relayPayload []byte

//go:embed assets/darwin/adb
var adbBin []byte

//go:embed assets/darwin/tun2socks
var tun2socksBin []byte

type EmbeddedBins struct {
	ADB         string
	RelayServer string
	Tun2Socks   string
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

	baseFiles := map[string][]byte{
		bins.ADB:         adbBin,
		bins.Tun2Socks:   tun2socksBin,
		bins.RelayServer: relayPayload,
	}

	for path, data := range baseFiles {
		isMachO := path != bins.RelayServer
		if err := writeDarwinAsset(path, data, isMachO); err != nil {
			return nil, fmt.Errorf("%s 추출 실패: %w", filepath.Base(path), err)
		}
	}

	entries, err := fs.ReadDir(darwinIproxyFS, "assets/darwin/libimobiledevice")
	if err != nil {
		return nil, fmt.Errorf("darwin libimobiledevice 폴더 읽기 실패: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		data, err := darwinIproxyFS.ReadFile("assets/darwin/libimobiledevice/" + name)
		if err != nil {
			return nil, fmt.Errorf("darwin iproxy 파일 읽기 실패 (%s): %w", name, err)
		}
		if err := writeDarwinAsset(filepath.Join(dir, name), data, true); err != nil {
			return nil, fmt.Errorf("darwin iproxy 파일 추출 실패 (%s): %w", name, err)
		}
	}

	return bins, nil
}

func writeDarwinAsset(path string, data []byte, isMachO bool) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		if isMachO {
			ensureDarwinSignature(path)
		}
		return nil
	}

	_ = os.Remove(path)
	if err := os.WriteFile(path, data, 0755); err != nil {
		return err
	}

	if isMachO {
		ensureDarwinSignature(path)
	}
	return nil
}

// ensureDarwinSignature는 추출된 Mach-O 파일의 격리 속성(com.apple.quarantine)을 제거하고
// Apple Silicon(arm64)에서 서명이 누락·손상된 경우에만 ad-hoc 서명을 보정합니다.
func ensureDarwinSignature(path string) {
	_ = exec.Command("/usr/bin/xattr", "-c", path).Run()
	if err := exec.Command("/usr/bin/codesign", "-v", path).Run(); err != nil {
		_ = exec.Command("/usr/bin/codesign", "--force", "--sign", "-", path).Run()
	}
}
