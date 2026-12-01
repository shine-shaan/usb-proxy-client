//go:build darwin

package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const tunDev = "utun99"

type TunManager struct {
	mu          sync.Mutex
	binPath     string
	cmd         *exec.Cmd
	active      bool
	cleanedOnce bool
}

func newTunManager(tun2socksPath string) *TunManager {
	return &TunManager{binPath: tun2socksPath}
}

func hasDirectNetwork() bool {
	for _, family := range []string{"inet", "inet6"} {
		out, err := exec.Command("netstat", "-rn", "-f", family).Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			dest, flags, netif := fields[0], fields[2], fields[3]
			if dest != "default" || !strings.Contains(flags, "G") || isVirtualInterface(netif) {
				continue
			}
			return true
		}
	}
	return false
}

func isVirtualInterface(netif string) bool {
	lower := strings.ToLower(netif)
	prefixes := []string{
		"utun", "ppp", "ipsec", "tun", "tap",
		"tailscale", "wg", "zt", "feth",
		"lo", "awdl", "llw", "anpi",
		"ap", "gif", "stf", "bridge", "vmenet",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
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
		"--device", tunDev,
		"--proxy", "relay://"+proxyAddr,
		"--loglevel", "warn",
	)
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
	for i := 0; i < 30; i++ {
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
		return fmt.Errorf("tun2socks가 %s 인터페이스를 생성하지 못했습니다", tunDev)
	}

	_ = exec.Command("route", "-n", "delete", "default", "-interface", tunDev).Run()
	_ = exec.Command("route", "-n", "delete", "-net", "198.18.0.0/15", "-interface", tunDev).Run()

	setupCmds := [][]string{
		{"ifconfig", tunDev, "inet", "198.18.0.1", "198.18.0.2", "netmask", "255.254.0.0", "mtu", "1400", "up"},
		{"route", "-n", "add", "-net", "198.18.0.0/15", "-interface", tunDev},
		{"route", "-n", "add", "default", "-interface", tunDev},
	}
	for _, c := range setupCmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			_ = cmd.Process.Kill()
			return fmt.Errorf("라우팅 설정 실패 (%v): %v / %s", c, err, strings.TrimSpace(string(out)))
		}
	}

	if err := setMacDNS(); err != nil {
		_ = exec.Command("route", "-n", "delete", "default", "-interface", tunDev).Run()
		_ = cmd.Process.Kill()
		return fmt.Errorf("macOS DNS 설정 실패: %w", err)
	}

	t.cmd = cmd
	t.active = true
	t.cleanedOnce = false
	go func(c *exec.Cmd) {
		<-exitCh
		t.mu.Lock()
		if t.cmd == c {
			t.active = false
		}
		t.mu.Unlock()
	}(cmd)

	slog.Info("가상 랜카드 활성화 완료 (TCP/UDP/QUIC 전체 라우팅)", "component", "TUN", "dev", tunDev, "proxy", "relay://"+proxyAddr)
	return nil
}

func (t *TunManager) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.active && !tunExists() && t.cleanedOnce {
		return
	}

	wasActive := t.active || tunExists()

	_ = exec.Command("route", "-n", "delete", "default", "-interface", tunDev).Run()
	_ = exec.Command("route", "-n", "delete", "-net", "198.18.0.0/15", "-interface", tunDev).Run()

	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	clearMacDNS()

	t.cmd = nil
	t.active = false
	t.cleanedOnce = true

	if wasActive {
		slog.Info("가상 랜카드 비활성화 완료 (직접 네트워크 복귀 또는 USB 대기)", "component", "TUN", "dev", tunDev)
	}
}

func tunExists() bool {
	return exec.Command("ifconfig", tunDev).Run() == nil
}

func runScutil(script string) (string, error) {
	cmd := exec.Command("/usr/sbin/scutil")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func setMacDNS() error {
	// PrimaryRank Default를 사용해 Tailscale MagicDNS(*.ts.net) 등 분할 DNS VPN과 공존
	serviceScript := strings.Join([]string{
		"open",
		"d.init",
		"d.add PrimaryRank Default",
		"set State:/Network/Service/usb-proxy",
		"d.init",
		"d.add InterfaceName " + tunDev,
		"d.add Addresses * 198.18.0.1",
		"d.add DestAddresses * 198.18.0.2",
		"d.add Router 198.18.0.2",
		"set State:/Network/Service/usb-proxy/IPv4",
		"d.init",
		"d.add ServerAddresses * 1.1.1.1 8.8.8.8",
		"set State:/Network/Service/usb-proxy/DNS",
		"quit",
		"",
	}, "\n")

	if out, err := runScutil(serviceScript); err != nil {
		return fmt.Errorf("%v (%s)", err, strings.TrimSpace(out))
	}

	time.Sleep(250 * time.Millisecond)
	globalOut, _ := runScutil("open\nshow State:/Network/Global/DNS\nquit\n")
	if !strings.Contains(globalOut, "1.1.1.1") {
		globalScript := strings.Join([]string{
			"open",
			"d.init",
			"d.add ServerAddresses * 1.1.1.1 8.8.8.8",
			"d.add USBProxyMarker 1",
			"set State:/Network/Global/DNS",
			"d.init",
			"d.add PrimaryInterface " + tunDev,
			"d.add PrimaryService usb-proxy",
			"d.add Router 198.18.0.2",
			"d.add USBProxyMarker 1",
			"set State:/Network/Global/IPv4",
			"quit",
			"",
		}, "\n")
		_, _ = runScutil(globalScript)
	}

	flushMacDNSCache()
	return nil
}

func clearMacDNS() {
	cmds := []string{
		"open",
		"remove State:/Network/Service/usb-proxy/DNS",
		"remove State:/Network/Service/usb-proxy/IPv4",
		"remove State:/Network/Service/usb-proxy",
	}

	if out, err := runScutil("open\nshow State:/Network/Global/DNS\nquit\n"); err == nil && strings.Contains(out, "USBProxyMarker") {
		cmds = append(cmds, "remove State:/Network/Global/DNS")
	}
	if out, err := runScutil("open\nshow State:/Network/Global/IPv4\nquit\n"); err == nil && strings.Contains(out, "USBProxyMarker") {
		cmds = append(cmds, "remove State:/Network/Global/IPv4")
	}

	cmds = append(cmds, "quit", "")
	_, _ = runScutil(strings.Join(cmds, "\n"))
	flushMacDNSCache()
}

func flushMacDNSCache() {
	_ = exec.Command("/usr/bin/dscacheutil", "-flushcache").Run()
	_ = exec.Command("/usr/bin/killall", "-HUP", "mDNSResponder").Run()
}
