package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"strings"
	"syscall"
	"time"
)

const (
	localPort  = "1080"
	remotePort = "1080"
	remotePath = "/data/local/tmp/microsocks"
)

func main() {
	if os.Geteuid() != 0 {
		log.Fatal("가상 랜카드(tun0) 제어를 위해 root 권한(sudo)으로 실행해야 합니다.")
	}

	bins, err := extractBinaries()
	if err != nil {
		log.Fatalf("바이너리 준비 실패: %v", err)
	}

	tun := newTunManager(bins.Tun2Socks)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Println("종료 요청 감지: 가상 랜카드 정리 중...")
		tun.Stop()
		os.Exit(0)
	}()

	log.Printf("USB 프록시 클라이언트 시작 (포트: 127.0.0.1:%s)\n", localPort)

	for {
		// 1. 이더넷 또는 와이파이가 연결되어 있으면 즉시 tun0 차단
		if hasDirectNetwork() {
			tun.Stop()
			time.Sleep(2 * time.Second)
			continue
		}

		// 2. 실제 SOCKS5 핸드셰이크가 실패할 때만 ADB 재배포 및 포워딩 실행
		if !isSocks5Alive("127.0.0.1:" + localPort) {
			if isAndroidConnected(bins.ADB) {
				log.Println("[ADB] 기기 연결 감지: microsocks 배포 및 포트 포워딩 설정 중...")
				setupAndroidProxy(bins.ADB, bins.Microsocks)
			}
		}

		// 3. 실제 SOCKS5가 정상 응답할 때만 tun0 활성화
		if isSocks5Alive("127.0.0.1:" + localPort) {
			if err := tun.Start("127.0.0.1:" + localPort); err != nil {
				log.Printf("[TUN] 시작 오류: %v\n", err)
			}
		} else {
			tun.Stop()
		}

		time.Sleep(2 * time.Second)
	}
}

func adbCmd(adbPath string, args ...string) *exec.Cmd {
	cmd := exec.Command(adbPath, args...)
	if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" {
		if u, err := user.Lookup(sudoUser); err == nil {
			env := os.Environ()
			filtered := make([]string, 0, len(env)+1)
			for _, kv := range env {
				if !strings.HasPrefix(kv, "HOME=") {
					filtered = append(filtered, kv)
				}
			}
			filtered = append(filtered, "HOME="+u.HomeDir)
			cmd.Env = filtered
		}
	}
	return cmd
}

func isAndroidConnected(adb string) bool {
	out, err := adbCmd(adb, "devices").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n")[1:] {
		if strings.Contains(line, "\tdevice") {
			return true
		}
	}
	return false
}

func setupAndroidProxy(adb, localMicrosocks string) {
	if adbCmd(adb, "shell", fmt.Sprintf("[ -x %s ]", remotePath)).Run() != nil {
		if err := adbCmd(adb, "push", localMicrosocks, remotePath).Run(); err != nil {
			log.Printf("[ADB] microsocks 전송 실패: %v\n", err)
			return
		}
		_ = adbCmd(adb, "shell", "chmod", "+x", remotePath).Run()
	}

	// 1) 기존 프로세스만 정확히 종료 (-f 대신 -x 사용으로 셸 자폭 방지)
	_ = adbCmd(adb, "shell", "pkill", "-x", "microsocks").Run()

	// 2) 별도 세션으로 백그라운드 실행
	startCmd := fmt.Sprintf("setsid %s -i 127.0.0.1 -p %s </dev/null >/dev/null 2>&1 &", remotePath, remotePort)
	if err := adbCmd(adb, "shell", startCmd).Run(); err != nil {
		fallbackCmd := fmt.Sprintf("nohup %s -i 127.0.0.1 -p %s </dev/null >/dev/null 2>&1 &", remotePath, remotePort)
		_ = adbCmd(adb, "shell", fallbackCmd).Run()
	}

	// 3) 포트 포워딩 적용
	if err := adbCmd(adb, "forward", "tcp:"+localPort, "tcp:"+remotePort).Run(); err != nil {
		log.Printf("[ADB] forward 실패: %v\n", err)
		return
	}

	time.Sleep(300 * time.Millisecond)
	if isSocks5Alive("127.0.0.1:" + localPort) {
		log.Printf("[ADB] 프록시 터널 준비 완료 (127.0.0.1:%s)\n", localPort)
	} else {
		log.Println("[ADB] 경고: 포워딩은 열렸으나 microsocks SOCKS5 응답이 없습니다.")
	}
}

// 단순 포트 오픈이 아닌 실제 SOCKS5 핸드셰이크(0x05 0x01 0x00 -> 0x05 0x00)로 정상 동작 검증
func isSocks5Alive(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 800*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(800 * time.Millisecond))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return false
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return false
	}
	return resp[0] == 0x05 && resp[1] == 0x00
}
