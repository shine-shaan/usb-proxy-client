//go:build darwin

package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func resolveIproxyBinary(defaultPath string) (string, error) {
	return defaultPath, nil
}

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
		bins.RelayServer: relayPayload,
		bins.Tun2Socks:   tun2socksBin,
	}

	for path, data := range files {
		if err := writeIfChanged(path, data); err != nil {
			return nil, fmt.Errorf("%s 추출 실패: %w", filepath.Base(path), err)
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
		_ = exec.Command("/usr/bin/xattr", "-c", path).Run()
		return os.Chmod(path, 0755)
	}
	_ = os.Remove(path)
	if err := os.WriteFile(path, data, 0755); err != nil {
		return err
	}
	_ = exec.Command("/usr/bin/xattr", "-c", path).Run()
	return nil
}
