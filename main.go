package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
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
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	if os.Geteuid() != 0 {
		slog.Error("가상 랜카드 제어를 위해 root 권한(sudo)으로 실행해야 합니다")
		os.Exit(1)
	}

	slog.Info("내장 바이너리 추출 중", "component", "INIT")
	bins, err := extractBinaries()
	if err != nil {
		slog.Error("내장 바이너리 추출 실패", "component", "INIT", "err", err)
		os.Exit(1)
	}

	slog.Info("ADB 데몬 초기화 중", "component", "INIT")
	ensureADBServer(bins.ADB)

	tun := newTunManager(bins.Tun2Socks)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		slog.Info("종료 요청 감지: 가상 랜카드 및 라우팅 정리 중", "signal", sig.String())
		tun.Stop()
		os.Exit(0)
	}()

	slog.Info("USB Relay 클라이언트 감시 시작", "component", "INIT", "addr", "127.0.0.1:"+localPort)

	lastADBState := ""
	lastNetState := ""

	for {
		// 1. Wi-Fi 연결 여부와 무관하게 USB 기기 상태를 먼저 점검 및 로그 출력
		adbState := getAndroidState(bins.ADB)
		if adbState != lastADBState {
			switch adbState {
			case "none":
				slog.Warn("연결된 기기 없음 (USB 데이터 케이블 및 Mac '액세서리 연결 허용' 확인)", "component", "ADB")
			case "unauthorized":
				slog.Warn("기기 감지됨(미인증): 스마트폰 화면에서 'USB 디버깅 허용'을 승인하세요", "component", "ADB")
			case "offline":
				slog.Warn("기기 오프라인 상태: USB 케이블을 다시 연결하세요", "component", "ADB")
			case "device":
				slog.Info("안드로이드 기기 정상 인식됨", "component", "ADB", "state", "device")
			}
			lastADBState = adbState
		}

		// 2. 직접 네트워크(이더넷·Wi-Fi) 연결 시 가상 랜카드 비활성 대기
		if hasDirectNetwork() {
			if lastNetState != "direct" {
				slog.Info("직접 네트워크(Wi-Fi/이더넷) 감지됨 -> USB 프록시 대기 모드", "component", "NET")
				lastNetState = "direct"
			}
			tun.Stop()
			time.Sleep(2 * time.Second)
			continue
		}

		if lastNetState != "offline" {
			slog.Info("직접 네트워크 없음(오프라인) -> USB 프록시 활성 모드", "component", "NET")
			lastNetState = "offline"
		}

		// 3. 오프라인 상태에서 Relay 터널 배포 및 복구
		if !isRelayAlive("127.0.0.1:" + localPort) {
			if adbState == "device" {
				slog.Info("relay-server 배포 및 포트 포워딩 설정 중", "component", "ADB")
				setupAndroidRelay(bins.ADB, bins.RelayServer)
			}
		}

		// 4. Relay 응답 확인 후 가상 랜카드 활성화
		if isRelayAlive("127.0.0.1:" + localPort) {
			if err := tun.Start("127.0.0.1:" + localPort); err != nil {
				slog.Error("가상 랜카드 시작 오류", "component", "TUN", "err", err)
			}
		} else {
			tun.Stop()
		}

		time.Sleep(2 * time.Second)
	}
}

func adbCmdContext(ctx context.Context, adbPath string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, adbPath, args...)
	cmd.Stdin = nil
	cmd.WaitDelay = 1 * time.Second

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

func runADB(timeout time.Duration, adbPath string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return adbCmdContext(ctx, adbPath, args...).Run()
}

func ensureADBServer(adb string) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := adbCmdContext(ctx, adb, "start-server")
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		slog.Warn("adb start-server 경고", "component", "ADB", "err", err)
	}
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

func getAndroidState(adb string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	out, err := adbCmdContext(ctx, adb, "devices").Output()
	if err != nil && len(out) == 0 {
		return "none"
	}

	state := "none"
	for _, line := range strings.Split(string(out), "\n")[1:] {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "*") {
			continue
		}
		if strings.Contains(line, "\tdevice") {
			return "device"
		}
		if strings.Contains(line, "\tunauthorized") {
			state = "unauthorized"
		} else if strings.Contains(line, "\toffline") && state == "none" {
			state = "offline"
		}
	}
	return state
}

func setupAndroidRelay(adb, localRelay string) {
	_ = runADB(3*time.Second, adb, "shell", "pkill", "-x", "microsocks")
	_ = runADB(3*time.Second, adb, "shell", "pkill", "-x", "relay-server")

	if err := runADB(15*time.Second, adb, "push", localRelay, remotePath); err != nil {
		slog.Error("relay-server 전송 실패", "component", "ADB", "err", err)
		return
	}
	_ = runADB(3*time.Second, adb, "shell", "chmod", "+x", remotePath)

	startCmd := fmt.Sprintf("setsid %s -l 127.0.0.1:%s </dev/null >/data/local/tmp/relay-server.log 2>&1 &", remotePath, remotePort)
	if err := runADB(4*time.Second, adb, "shell", startCmd); err != nil {
		fallbackCmd := fmt.Sprintf("nohup %s -l 127.0.0.1:%s </dev/null >/data/local/tmp/relay-server.log 2>&1 &", remotePath, remotePort)
		_ = runADB(4*time.Second, adb, "shell", fallbackCmd)
	}

	if err := runADB(4*time.Second, adb, "forward", "tcp:"+localPort, "tcp:"+remotePort); err != nil {
		slog.Error("adb forward 실패", "component", "ADB", "err", err)
		return
	}

	time.Sleep(300 * time.Millisecond)
	if isRelayAlive("127.0.0.1:" + localPort) {
		slog.Info("Relay 터널 준비 완료", "component", "ADB", "addr", "127.0.0.1:"+localPort)
	} else {
		slog.Warn("포워딩은 열렸으나 relay-server 응답이 없습니다", "component", "ADB", "addr", "127.0.0.1:"+localPort)
	}
}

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
