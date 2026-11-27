//go:build linux

package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const tunDev = "tun0"

type TunManager struct {
	mu      sync.Mutex
	binPath string
	cmd     *exec.Cmd
	active  bool
}

func newTunManager(tun2socksPath string) *TunManager {
	return &TunManager{binPath: tun2socksPath}
}

// 이더넷 또는 와이파이 기본 게이트웨이 존재 여부 확인
func hasDirectNetwork() bool {
	for _, args := range [][]string{
		{"-4", "route", "show", "default"},
		{"-6", "route", "show", "default"},
	} {
		out, err := exec.Command("ip", args...).Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line == "" {
				continue
			}
			if !strings.Contains(line, "dev "+tunDev) {
				return true
			}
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

	// 잔여 tun0 제거 (tun2socks가 직접 생성하도록 비워둠)
	_ = exec.Command("ip", "link", "del", tunDev).Run()

	// 1. tun2socks를 먼저 실행해 tun0 생성 및 연결 유지
	cmd := exec.Command(t.binPath, "--device", tunDev, "--proxy", "socks5://"+proxyAddr)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("tun2socks 실행 실패: %w", err)
	}

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	// tun2socks가 tun0 인터페이스를 생성할 때까지 최대 3초 대기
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

	// 2. tun0가 활성화된 상태에서 IP, 라우팅, DoT DNS 적용
	setupCmds := [][]string{
		{"ip", "addr", "add", "198.18.0.1/15", "dev", tunDev},
		{"ip", "link", "set", "dev", tunDev, "up"},
		{"ip", "route", "replace", "default", "dev", tunDev, "metric", "2000"},
		{"resolvectl", "dns", tunDev, "1.1.1.1#cloudflare-dns.com", "8.8.8.8#dns.google"},
		{"resolvectl", "domain", tunDev, "~."},
		{"resolvectl", "default-route", tunDev, "yes"},
		{"resolvectl", "dnsovertls", tunDev, "yes"},
		{"resolvectl", "flush-caches"},
	}
	for _, c := range setupCmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			_ = cmd.Process.Kill()
			_ = exec.Command("ip", "link", "del", tunDev).Run()
			return fmt.Errorf("명령 실패 (%v): %v / %s", c, err, strings.TrimSpace(string(out)))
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

	log.Printf("[TUN] %s 활성화 완료 -> socks5://%s (모든 TCP/DNS 트래픽 라우팅)\n", tunDev, proxyAddr)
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
	_ = exec.Command("ip", "link", "del", tunDev).Run()
	t.cmd = nil
	t.active = false
	log.Printf("[TUN] %s 비활성화 완료 (직접 네트워크 복귀 또는 USB 대기)\n", tunDev)
}

func tunExists() bool {
	return exec.Command("ip", "link", "show", tunDev).Run() == nil
}
