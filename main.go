package main

import (
	_ "embed"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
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

	"github.com/shine-shaan/usb-proxy-client/config"
)

var Version="dev"
var Contributor="shine-shaan"
var Builder="shine-shaan"
var BuildDate=""
var Description="usb proxy client for using labtop with mobile network"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	var showVersion bool
	var showContributor bool
	var showBuilder bool
	var showHelp bool
	flag.BoolVar(&showVersion, "version", false, "버전 출력")
	flag.BoolVar(&showVersion, "V", false, "버전 출력")
	flag.BoolVar(&showVersion, "v", false, "버전 출력")
	flag.BoolVar(&showContributor, "contributor", false, "기여자 출력")
	flag.BoolVar(&showBuilder, "builder", false, "바이너리 빌더 출력")
	flag.BoolVar(&showHelp, "h", false, "도움말 출력")
	flag.BoolVar(&showHelp, "H", false, "도움말 출력")
	flag.BoolVar(&showHelp, "help", false, "도움말 출력")
	flag.Parse()

	if showVersion {
		fmt.Println(Version)
		os.Exit(0)
	}

	if showContributor {
		fmt.Println(Contributor)
		os.Exit(0)
	}

	if showBuilder {
		fmt.Printf("build by : %s\nbuild at : %s\n", Builder, BuildDate)
		os.Exit(0)
	}

	if showHelp {
		fmt.Println(Description)
		fmt.Println(Version)
		fmt.Println(Contributor)
		fmt.Printf("build by : %s\nbuild at : %s\n", Builder, BuildDate)
		os.Exit(0)
	}

	usbProxyConfig := config.Get()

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
	iosMgr := newIOSManager("127.0.0.1:" + usbProxyConfig.LocalPort, filepath.Dir(bins.ADB))

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		slog.Info("종료 요청 감지: 가상 랜카드 및 USB 터널 정리 중", "signal", sig.String())
		tun.Stop()
		iosMgr.Stop()
		_ = runADB(2*time.Second, bins.ADB, "forward", "--remove", "tcp:"+ usbProxyConfig.LocalPort)
		os.Exit(0)
	}()

	slog.Info("USB Relay 통합 클라이언트 감시 시작 (Android + iOS 자동 감지)",
		"component", "INIT",
		"addr", "127.0.0.1:"+usbProxyConfig.LocalPort,
	)

	lastADBState := ""
	lastIOSState := ""
	lastNetState := ""
	activeMode := "" // "", "android", "ios"
	iosWarnedNotReady := false

	for {
		// 1. Android 및 iOS 기기 연결 상태 감시
		adbState := getAndroidState(bins.ADB)
		if adbState != lastADBState {
			switch adbState {
			case "unauthorized":
				slog.Warn("안드로이드 기기 감지됨(미인증): 화면에서 'USB 디버깅 허용'을 승인하세요", "component", "ADB")
			case "offline":
				slog.Warn("안드로이드 기기 오프라인: USB 케이블을 다시 연결하세요", "component", "ADB")
			case "device":
				slog.Info("안드로이드 기기 정상 인식됨", "component", "ADB", "state", "device")
			case "none":
				if lastADBState != "" {
					slog.Info("안드로이드 기기 연결 해제됨", "component", "ADB")
				}
			}
			lastADBState = adbState
		}

		iosState := iosMgr.DetectState()
		if iosState != lastIOSState {
			switch iosState {
			case "device":
				slog.Info("아이폰 기기 정상 인식됨", "component", "IOS", "state", "device")
			case "none":
				if lastIOSState == "device" {
					slog.Info("아이폰 기기 연결 해제됨", "component", "IOS")
				}
			}
			lastIOSState = iosState
		}

		// 2. 직접 네트워크(Wi-Fi/이더넷) 연결 시 가상 랜카드 및 터널 대기 모드 전환
		if hasDirectNetwork() {
			if lastNetState != "direct" {
				slog.Info("직접 네트워크(Wi-Fi/이더넷) 감지됨 -> USB 프록시 대기 모드", "component", "NET")
				lastNetState = "direct"
			}
			tun.Stop()
			if activeMode == "ios" {
				iosMgr.Stop()
				activeMode = ""
			} else if activeMode == "android" {
				_ = runADB(2*time.Second, bins.ADB, "forward", "--remove", "tcp:"+usbProxyConfig.LocalPort)
				activeMode = ""
			}
			iosWarnedNotReady = false
			time.Sleep(2 * time.Second)
			continue
		}

		if lastNetState != "offline" {
			slog.Info("직접 네트워크 없음(오프라인) -> USB 프록시 활성 모드", "component", "NET")
			lastNetState = "offline"
		}

		// 3. 현재 활성 기기가 분리되었는지 점검
		if activeMode == "android" && adbState != "device" {
			slog.Info("활성 안드로이드 연결 종료 -> 터널 정리", "component", "ADB")
			tun.Stop()
			_ = runADB(2*time.Second, bins.ADB, "forward", "--remove", "tcp:"+usbProxyConfig.LocalPort)
			activeMode = ""
		}
		if activeMode == "ios" && iosState != "device" {
			slog.Info("활성 아이폰 연결 종료 -> 터널 정리", "component", "IOS")
			tun.Stop()
			iosMgr.Stop()
			activeMode = ""
			iosWarnedNotReady = false
		}

		// 4. 연결된 기기에 따라 활성 모드 자동 선택 (포트 충돌 방지를 위해 반대쪽 정리)
		if activeMode == "" {
			if adbState == "device" {
				iosMgr.Stop()
				activeMode = "android"
				slog.Info("USB 프록시 모드 선택됨", "component", "INIT", "mode", "android")
			} else if iosState == "device" {
				_ = runADB(2*time.Second, bins.ADB, "forward", "--remove", "tcp:"+usbProxyConfig.LocalPort)
				activeMode = "ios"
				iosWarnedNotReady = false
				slog.Info("USB 프록시 모드 선택됨", "component", "INIT", "mode", "ios")
			}
		}

		// 5. 선택된 모드에 맞는 USB 터널 준비
		switch activeMode {
		case "android":
			if !isRelayAlive("127.0.0.1:" + usbProxyConfig.LocalPort) {
				slog.Info("안드로이드 Relay 배포 및 포트 포워딩 설정 중", "component", "ADB")
				setupAndroidRelay(bins.ADB, bins.RelayServer)
			}
		case "ios":
			if err := iosMgr.Start(); err != nil {
				slog.Error("iOS 브릿지 시작 오류", "component", "IOS", "err", err)
			}
		}

		// 6. 로컬 Relay 포트 응답 확인 후 가상 랜카드 활성화
		if activeMode != "" && isRelayAlive("127.0.0.1:"+usbProxyConfig.LocalPort) {
			iosWarnedNotReady = false
			if err := tun.Start("127.0.0.1:" + usbProxyConfig.LocalPort); err != nil {
				slog.Error("가상 랜카드 시작 오류", "component", "TUN", "err", err)
			}
		} else {
			tun.Stop()
			if activeMode == "ios" && !iosWarnedNotReady {
				slog.Warn("아이폰은 연결되었으나 sing-box MT(VLESS) 응답이 없습니다 (앱 연결 및 Always On 확인)", "component", "IOS", "VLESS port",usbProxyConfig.RemotePort)
				iosWarnedNotReady = true
			}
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
	cmd.Dir = filepath.Dir(adbPath)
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
	usbProxyConfig := config.Get()
	_ = runADB(3*time.Second, adb, "shell", "pkill", "-x", "microsocks")

	if strings.HasSuffix(strings.ToLower(localPayload), ".apk") {
		setupAndroidAPK(adb, localPayload, usbProxyConfig.RemotePort, usbProxyConfig.RelayPkgName, usbProxyConfig.RelaySvcName)
	} else {
		setupAndroidBinary(adb, localPayload, usbProxyConfig.RemotePort, usbProxyConfig.RemotePath)
	}

	if err := runADB(4*time.Second, adb, "forward", "tcp:"+ usbProxyConfig.LocalPort, "tcp:"+ usbProxyConfig.RemotePort); err != nil {
		slog.Error("adb forward 실패", "component", "ADB", "err", err)
		return
	}

	time.Sleep(500 * time.Millisecond)
	if isRelayAlive("127.0.0.1:" + usbProxyConfig.LocalPort) {
		slog.Info("Relay 터널 준비 완료", "component", "ADB", "addr", "127.0.0.1:"+ usbProxyConfig.LocalPort)
	} else {
		slog.Warn("포워딩은 열렸으나 relay-server 응답이 없습니다", "component", "ADB", "addr", "127.0.0.1:"+ usbProxyConfig.LocalPort)
	}
}

func setupAndroidAPK(adb, localAPK string, remotePort string, relayPkgName string, relaySvcName string) {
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

		_ = runADB(3*time.Second, adb, "shell", "settings", "put", "global", "verifier_verify_adb_installs", "0")
		_ = runADB(3*time.Second, adb, "shell", "settings", "put", "secure", "upload_apk_enable", "0")
		
		if err := runADB(25*time.Second, adb, "install", "-r", "-g", localAPK); err != nil {
			slog.Error("APK 설치 실패", "component", "ADB", "err", err)
			return
		}

		_ = runADB(3*time.Second, adb, "shell", "settings", "put", "global", "verifier_verify_adb_installs", "1")
		
		_ = runADB(3*time.Second, adb, "shell", "sh", "-c", fmt.Sprintf("echo %s > /data/local/tmp/usb-relay.sha256", wantHash))
	}

	_ = runADB(3*time.Second, adb, "shell", "cmd", "deviceidle", "whitelist", "+"+relayPkgName)
	_ = runADB(3*time.Second, adb, "shell", "device_config", "put", "activity_manager", "max_phantom_processes", "2147483647")

	if err := runADB(5*time.Second, adb, "shell", "am", "start-foreground-service", "-n", relaySvcName, "--es", "port", remotePort); err != nil {
		_ = runADB(5*time.Second, adb, "shell", "am", "startservice", "-n", relaySvcName, "--es", "port", remotePort)
	}
}

func setupAndroidBinary(adb, localRelay string, remotePort string, remotePath string) {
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

	// iOS 브릿지의 업스트림 프로브(최대 700ms)까지 고려해 1.5초 여유 지정
	_ = conn.SetDeadline(time.Now().Add(1500 * time.Millisecond))
	if _, err := conn.Write([]byte{0x01, 0x00, 0x00, 0x00}); err != nil {
		return false
	}
	resp := make([]byte, 4)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return false
	}
	return resp[0] == 0x01
}
