//go:build darwin

package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed assets/relay-server
var relayServerBin []byte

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
		RelayServer: filepath.Join(dir, "relay-server"),
		Tun2Socks:   filepath.Join(dir, "tun2socks"),
	}

	files := map[string][]byte{
		bins.ADB:         adbBin,
		bins.RelayServer: relayServerBin,
		bins.Tun2Socks:   tun2socksBin,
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
		return os.Chmod(path, 0755)
	}
	_ = os.Remove(path)
	return os.WriteFile(path, data, 0755)
}
