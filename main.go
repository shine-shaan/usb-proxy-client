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
	"crypto/sha256"
	"encoding/hex"
)

const (
	localPort    = "1080"
	remotePort   = "1080"
	remotePath   = "/data/local/tmp/relay-server"
	relayPkgName = "com.example.usbrelay"
	relaySvcName = "com.example.usbrelay/.RelayService"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	if !isAdmin() {
		if runtime.GOOS == "windows" {
			slog.Error("가상 어댑터(Wintun) 제어를 위해 관리자 권한(관리자 권한으로 실행)이 필요합니다")
		} else {
			slog.Error("가상 랜카드 제어를 위해 root 권한(sudo)으로 실행해야 합니다")
		}
		os.Exit(1)
	}

	slog.Info("내장 바이너리 추출 중", "component", "INIT", "os", runtime.GOOS)
	bins, err := extractBinaries()
	if err != nil {
		slog.Error("내장 바이너리 추출 실패", "component", "INIT", "err", err)
		os.Exit(1)
	}

	slog.Info("ADB 데몬 초기화 중", "component", "INIT")
	ensureADBServer(bins.ADB)

	tun := newTunManager(bins.Tun2Socks)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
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
		// 1. 직접 네트워크 유무와 관계없이 USB 기기 상태 감시
		adbState := getAndroidState(bins.ADB)
		if adbState != lastADBState {
			switch adbState {
			case "none":
				slog.Warn("연결된 기기 없음 (USB 데이터 케이블 및 드라이버/접근 권한 확인)", "component", "ADB")
			case "unauthorized":
				slog.Warn("기기 감지됨(미인증): 스마트폰 화면에서 'USB 디버깅 허용'을 승인하세요", "component", "ADB")
			case "offline":
				slog.Warn("기기 오프라인 상태: USB 케이블을 다시 연결하세요", "component", "ADB")
			case "device":
				slog.Info("안드로이드 기기 정상 인식됨", "component", "ADB", "state", "device")
			}
			lastADBState = adbState
		}

		// 2. 실제 물리 네트워크(Wi-Fi/이더넷) 연결 시 가상 랜카드 비활성 대기 (VPN 경로는 제외)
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
				slog.Info("안드로이드 Relay 배포 및 포트 포워딩 설정 중", "component", "ADB")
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

func isAdmin() bool {
	if runtime.GOOS != "windows" {
		return os.Geteuid() == 0
	}
	if f, err := os.Open(`\\.\PHYSICALDRIVE0`); err == nil {
		_ = f.Close()
		return true
	}
	return exec.Command("fltmc").Run() == nil
}

func adbCmdContext(ctx context.Context, adbPath string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, adbPath, args...)
	cmd.Dir = filepath.Dir(adbPath) // Windows에서 AdbWinApi.dll 등 동반 DLL 탐색 보장
	cmd.Stdin = nil
	cmd.WaitDelay = 1 * time.Second

	if runtime.GOOS != "windows" {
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

	normalized := strings.ReplaceAll(string(out), "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) <= 1 {
		return "none"
	}

	state := "none"
	for _, line := range lines[1:] {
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

func setupAndroidRelay(adb, localPayload string) {
	_ = runADB(3*time.Second, adb, "shell", "pkill", "-x", "microsocks")

	if strings.HasSuffix(strings.ToLower(localPayload), ".apk") {
		setupAndroidAPK(adb, localPayload)
	} else {
		setupAndroidBinary(adb, localPayload)
	}

	if err := runADB(4*time.Second, adb, "forward", "tcp:"+localPort, "tcp:"+remotePort); err != nil {
		slog.Error("adb forward 실패", "component", "ADB", "err", err)
		return
	}

	time.Sleep(500 * time.Millisecond)
	if isRelayAlive("127.0.0.1:" + localPort) {
		slog.Info("Relay 터널 준비 완료", "component", "ADB", "addr", "127.0.0.1:"+localPort)
	} else {
		slog.Warn("포워딩은 열렸으나 relay-server 응답이 없습니다", "component", "ADB", "addr", "127.0.0.1:"+localPort)
	}
}

func setupAndroidAPK(adb, localAPK string) {
	_ = runADB(3*time.Second, adb, "shell", "pkill", "-x", "relay-server")

	apkBytes, err := os.ReadFile(localAPK)
	if err != nil {
		slog.Error("로컬 APK 읽기 실패", "component", "ADB", "err", err)
		return
	}
	sum := sha256.Sum256(apkBytes)
	wantHash := hex.EncodeToString(sum[:])

	installed := runADB(3*time.Second, adb, "shell", "pm", "path", relayPkgName) == nil
	needInstall := !installed

	if installed {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		out, err := adbCmdContext(ctx, adb, "shell", "cat", "/data/local/tmp/usb-relay.sha256").Output()
		cancel()
		if err != nil || strings.TrimSpace(string(out)) != wantHash {
			needInstall = true
		}
	}

	if needInstall {
		slog.Info("USB Relay APK 설치/업데이트 중", "component", "ADB", "pkg", relayPkgName)
		_ = runADB(3*time.Second, adb, "shell", "am", "force-stop", relayPkgName)
		if err := runADB(25*time.Second, adb, "install", "-r", "-g", localAPK); err != nil {
			slog.Error("APK 설치 실패", "component", "ADB", "err", err)
			return
		}
		_ = runADB(3*time.Second, adb, "shell", "sh", "-c", fmt.Sprintf("echo %s > /data/local/tmp/usb-relay.sha256", wantHash))
	}

	_ = runADB(3*time.Second, adb, "shell", "cmd", "deviceidle", "whitelist", "+"+relayPkgName)
	_ = runADB(3*time.Second, adb, "shell", "device_config", "put", "activity_manager", "max_phantom_processes", "2147483647")

	if err := runADB(5*time.Second, adb, "shell", "am", "start-foreground-service", "-n", relaySvcName); err != nil {
		_ = runADB(5*time.Second, adb, "shell", "am", "startservice", "-n", relaySvcName)
	}
}

func setupAndroidBinary(adb, localRelay string) {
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
