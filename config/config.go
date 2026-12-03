package config

import (
	_ "embed"
	"log/slog"
	"os"
	"sync"

	"go.yaml.in/yaml/v4"
)

//go:embed usb-proxy-config.yml
var usbProxyConfigBytes []byte

type UsbProxyConfig struct {
	LocalPort    string `yaml:"localPort"`
	RemotePort   string `yaml:"remotePort"`
	RemotePath   string `yaml:"remotePath"`
	RelayPkgName string `yaml:"relayPkgName"`
	RelaySvcName string `yaml:"relaySvcName"`
	UpstreamPort string `yaml:"upstreamPort"`
}

// Get은 외부 패키지에서 설정값 복사본을 안전하게 조회하도록 제공합니다.
var Get = sync.OnceValue(func() UsbProxyConfig {
	var cfg UsbProxyConfig
	if err := yaml.Unmarshal(usbProxyConfigBytes, &cfg); err != nil {
		slog.Error("usb proxy config 파싱 실패", "err", err)
		os.Exit(1)
	}
	return cfg
})
