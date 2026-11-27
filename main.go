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
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const (
	localPort  = "1080"
	remotePort = "1080"
	remotePath = "/data/local/tmp/relay-server"
)

func main() {
	if os.Geteuid() != 0 {
		log.Fatal("가상 랜카드 제어를 위해 root 권한(sudo)으로 실행해야 합니다.")
	}

	bins, err := extractBinaries()
	if err != nil {
		log.Fatalf("내장 바이너리 추출 실패: %v", err)
	}

	tun := newTunManager(bins.Tun2Socks)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Println("종료 요청 감지: 가상 랜카드 및 라우팅 정리 중...")
		tun.Stop()
		os.Exit(0)
	}()

	log.Printf("USB Relay 클라이언트 시작 (포트: 127.0.0.1:%s)\n", localPort)

	for {
		// 1. 이더넷 또는 와이파이가 연결되어 있으면 즉시 가상 랜카드 비활성화
		if hasDirectNetwork() {
			tun.Stop()
			time.Sleep(2 * time.Second)
			continue
		}

		// 2. 직접 네트워크가 없을 때 Relay 응답이 안 오면 ADB 배포 및 포워딩 복구
		if !isRelayAlive("127.0.0.1:" + localPort) {
			if isAndroidConnected(bins.ADB) {
				log.Println("[ADB] 기기 연결 감지: relay-server 배포 및 포트 포워딩 설정 중...")
				setupAndroidRelay(bins.ADB, bins.RelayServer)
			}
		}

		// 3. Relay 서버가 정상 응답할 때만 가상 랜카드 활성화
		if isRelayAlive("127.0.0.1:" + localPort) {
			if err := tun.Start("127.0.0.1:" + localPort); err != nil {
				log.Printf("[TUN] 시작 오류: %v\n", err)
			}
		} else {
			tun.Stop()
		}

		time.Sleep(2 * time.Second)
	}
}

// sudo 실행 시에도 일반 사용자 계정의 ~/.android/adbkey 인증 키를 그대로 사용하도록 보정
func adbCmd(adbPath string, args ...string) *exec.Cmd {
	cmd := exec.Command(adbPath, args...)
	if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" {
		homeDir := resolveUserHome(sudoUser)
		env := os.Environ()
		filtered := make([]string, 0, len(env)+1)
		for _, kv := range env {
			if !strings.HasPrefix(kv, "HOME=") {
				filtered = append(filtered, kv)
			}
		}
		filtered = append(filtered, "HOME="+homeDir)
		cmd.Env = filtered
	}
	return cmd
}

func resolveUserHome(username string) string {
	if u, err := user.Lookup(username); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join("/Users", username)
	}
	return filepath.Join("/home", username)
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

func setupAndroidRelay(adb, localRelay string) {
	_ = adbCmd(adb, "shell", "pkill", "-x", "microsocks").Run()
	_ = adbCmd(adb, "shell", "pkill", "-x", "relay-server").Run()

	if err := adbCmd(adb, "push", localRelay, remotePath).Run(); err != nil {
		log.Printf("[ADB] relay-server 전송 실패: %v\n", err)
		return
	}
	_ = adbCmd(adb, "shell", "chmod", "+x", remotePath).Run()

	startCmd := fmt.Sprintf("setsid %s -l 127.0.0.1:%s </dev/null >/dev/null 2>&1 &", remotePath, remotePort)
	if err := adbCmd(adb, "shell", startCmd).Run(); err != nil {
		fallbackCmd := fmt.Sprintf("nohup %s -l 127.0.0.1:%s </dev/null >/dev/null 2>&1 &", remotePath, remotePort)
		_ = adbCmd(adb, "shell", fallbackCmd).Run()
	}

	if err := adbCmd(adb, "forward", "tcp:"+localPort, "tcp:"+remotePort).Run(); err != nil {
		log.Printf("[ADB] forward 실패: %v\n", err)
		return
	}

	time.Sleep(300 * time.Millisecond)
	if isRelayAlive("127.0.0.1:" + localPort) {
		log.Printf("[ADB] Relay 터널 준비 완료 (127.0.0.1:%s)\n", localPort)
	} else {
		log.Println("[ADB] 경고: 포워딩은 열렸으나 relay-server 응답이 없습니다.")
	}
}

// Relay v1 4바이트 헤더 전송 후 버전 바이트(0x01) 응답 여부로 실제 프로세스 생존 검증
func isRelayAlive(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 800*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(800 * time.Millisecond))
	if _, err := conn.Write([]byte{0x01, 0x00, 0x00, 0x00}); err != nil {
		return false
	}
	resp := make([]byte, 4)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return false
	}
	return resp[0] == 0x01
}
