//go:build windows

package main

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const tunDev = "usbproxy0"

type TunManager struct {
	mu      sync.Mutex
	binPath string
	cmd     *exec.Cmd
	active  bool
}

func newTunManager(tun2socksPath string) *TunManager {
	return &TunManager{binPath: tun2socksPath}
}

// 물리 이더넷·Wi-Fi의 기본 경로만 감지하고 Wintun·WireGuard·Tailscale·OpenVPN 등 VPN 경로는 제외
func hasDirectNetwork() bool {
	if checkWinDefaultRoute("ipv4", "0.0.0.0/0") {
		return true
	}
	if checkWinDefaultRoute("ipv6", "::/0") {
		return true
	}
	return false
}

func checkWinDefaultRoute(family, defaultPrefix string) bool {
	out, err := exec.Command("netsh", "interface", family, "show", "route").Output()
	if err != nil {
		return false
	}

	normalized := strings.ReplaceAll(string(out), "\r\n", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}

		// Windows 로케일(한국어/영어)과 무관하게 Prefix 토큰 위치 탐색
		prefixIdx := -1
		for i, f := range fields {
			if f == defaultPrefix {
				prefixIdx = i
				break
			}
		}
		if prefixIdx == -1 || prefixIdx+1 >= len(fields) {
			continue
		}

		ifIdx, err := strconv.Atoi(fields[prefixIdx+1])
		if err != nil || ifIdx <= 0 {
			continue
		}

		routeTarget := ""
		if prefixIdx+2 < len(fields) {
			routeTarget = strings.Join(fields[prefixIdx+2:], " ")
		}

		if isPhysicalWindowsInterface(ifIdx, routeTarget) {
			return true
		}
	}
	return false
}

func isPhysicalWindowsInterface(ifIdx int, extraName string) bool {
	iface, err := net.InterfaceByIndex(ifIdx)
	if err != nil {
		return false
	}

	// 비활성 어댑터, 루프백, P2P 터널 제외
	if iface.Flags&net.FlagUp == 0 {
		return false
	}
	if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagPointToPoint != 0 {
		return false
	}

	// Wintun, WireGuard, Tailscale 등 순수 L3 터널은 MAC 주소(HardwareAddr)가 비어 있음
	if len(iface.HardwareAddr) == 0 {
		return false
	}

	if isVirtualWindowsName(iface.Name) || isVirtualWindowsName(extraName) {
		return false
	}

	return true
}

func isVirtualWindowsName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}

	keywords := []string{
		"usbproxy", "wintun", "wireguard", "tailscale", "openvpn",
		"tap-windows", "tap-", "tun", "cisco", "anyconnect",
		"forti", "globalprotect", "pangp", "pulse", "juniper",
		"zerotier", "cloudflare", "warp", "nord", "expressvpn",
		"proton", "mullvad", "hyper-v", "vethernet", "vmware",
		"virtualbox", "loopback", "bluetooth", "km-test",
	}
	for _, kw := range keywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func (t *TunManager) Start(proxyAddr string) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.active && t.cmd != nil && t.cmd.ProcessState == nil {
		return nil
	}

	cmd := exec.Command(t.binPath,
		"--device", "tun://"+tunDev,
		"--proxy", "relay://"+proxyAddr,
		"--loglevel", "warn",
	)
	cmd.Dir = filepath.Dir(t.binPath) // 같은 디렉터리의 wintun.dll 로드 보장
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("tun2socks 실행 실패: %w", err)
	}

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	ready := false
	for i := 0; i < 40; i++ {
		select {
		case err := <-exitCh:
			return fmt.Errorf("tun2socks가 즉시 종료됨: %v", err)
		default:
		}
		if tunExists() {
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		_ = cmd.Process.Kill()
		return fmt.Errorf("tun2socks가 %s 가상 어댑터를 생성하지 못했습니다", tunDev)
	}

	// VPN 이중 캡슐화 여유 확보를 위한 MTU 1400 및 기본 경로(메트릭 50) 설정
	setupCmds := [][]string{
		{"netsh", "interface", "ipv4", "set", "subinterface", tunDev, "mtu=1400", "store=active"},
		{"netsh", "interface", "ipv4", "set", "address", "name=" + tunDev, "static", "198.18.0.1", "255.254.0.0", "198.18.0.2", "gwmetric=50"},
		{"netsh", "interface", "ipv4", "set", "dnsservers", "name=" + tunDev, "static", "1.1.1.1", "primary", "validate=no"},
		{"netsh", "interface", "ipv4", "add", "dnsservers", "name=" + tunDev, "8.8.8.8", "index=2", "validate=no"},
		{"ipconfig", "/flushdns"},
	}

	for _, c := range setupCmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			_ = cmd.Process.Kill()
			return fmt.Errorf("Windows 네트워크 설정 실패 (%v): %v / %s", c, err, strings.TrimSpace(string(out)))
		}
	}

	t.cmd = cmd
	t.active = true
	go func(c *exec.Cmd) {
		<-exitCh
		t.mu.Lock()
		if t.cmd == c {
			t.active = false
		}
		t.mu.Unlock()
	}(cmd)

	slog.Info("가상 어댑터 활성화 완료 (TCP/UDP/QUIC 전체 라우팅)", "component", "TUN", "dev", tunDev, "proxy", "relay://"+proxyAddr)
	return nil
}

func (t *TunManager) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.active && !tunExists() {
		return
	}

	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	_ = exec.Command("ipconfig", "/flushdns").Run()

	t.cmd = nil
	t.active = false
	slog.Info("가상 어댑터 비활성화 완료 (직접 네트워크 복귀 또는 USB 대기)", "component", "TUN", "dev", tunDev)
}

func tunExists() bool {
	iface, err := net.InterfaceByName(tunDev)
	return err == nil && iface != nil
}
