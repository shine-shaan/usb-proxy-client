package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/go-gost/relay"
	"github.com/shine-shaan/usb-proxy-client/config"
)

// 아이폰 sing-box MT 프로필의 uuid("11111111-2222-3333-4444-555555555555")와 동일
var vlessUUID = [16]byte{
	0x11, 0x11, 0x11, 0x11, 0x22, 0x22, 0x33, 0x33,
	0x44, 0x44, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55,
}

type IOSManager struct {
	mu            sync.Mutex
	iproxyPath    string
	ideviceIDPath string
	listenAddr    string
	upstreamAddr  string
	upstreamPort  string 
	remotePort    string
	iproxyCmd     *exec.Cmd
	ln            net.Listener
	running       bool
}

func newIOSManager(listenAddr, embedDir string) *IOSManager {
	cfg := config.Get()
	iproxyPath := findSystemBinary("iproxy", embedDir)
	ideviceIDPath := findSystemBinary("idevice_id", embedDir)

	if iproxyPath != "" {
		slog.Info("iOS 연동 도구 확인됨", "component", "IOS", "iproxy", iproxyPath, "idevice_id", ideviceIDPath)
	} else {
		slog.Warn("iproxy 미설치: iOS 자동 감지를 사용하려면 libimobiledevice(iproxy)를 설치하세요", "component", "IOS")
	}

	return &IOSManager{
		iproxyPath:    iproxyPath,
		ideviceIDPath: ideviceIDPath,
		listenAddr:    listenAddr,
		upstreamAddr:  "127.0.0.1:" + cfg.UpstreamPort,
		upstreamPort:  cfg.UpstreamPort,
		remotePort:    cfg.RemotePort,
	}
}

func findSystemBinary(name, embedDir string) string {
	candidates := []string{name}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		candidates = []string{name + ".exe", name}
	}

	var searchDirs []string
	if embedDir != "" {
		searchDirs = append(searchDirs, embedDir)
	}
	if exe, err := os.Executable(); err == nil {
		searchDirs = append(searchDirs, filepath.Dir(exe))
	}
	switch runtime.GOOS {
	case "darwin":
		searchDirs = append(searchDirs, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin")
	case "linux":
		searchDirs = append(searchDirs, "/usr/local/bin", "/usr/bin", "/bin")
	case "windows":
		searchDirs = append(searchDirs, filepath.Join(os.TempDir(), "usb-proxy-bins"))
	}

	for _, dir := range searchDirs {
		for _, c := range candidates {
			full := filepath.Join(dir, c)
			if info, err := os.Stat(full); err == nil && !info.IsDir() {
				return full
			}
		}
	}

	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// DetectState는 iOS USB 기기 연결 상태를 반환합니다 ("no-iproxy", "none", "device").
func (m *IOSManager) DetectState() string {
	if m.iproxyPath == "" {
		return "no-iproxy"
	}

	if m.ideviceIDPath != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, m.ideviceIDPath, "-l").Output()
		if err != nil && len(out) == 0 {
			return "none"
		}
		normalized := strings.ReplaceAll(string(out), "\r\n", "\n")
		for _, line := range strings.Split(normalized, "\n") {
			if strings.TrimSpace(line) != "" {
				return "device"
			}
		}
		return "none"
	}

	// idevice_id가 없는 환경(예: Windows 단독 iproxy.exe)은 업스트림 포트 프로브로 감지
	m.mu.Lock()
	_, _ = m.ensureIProxyLocked()
	m.mu.Unlock()

	if probeIOSUpstream(m.upstreamAddr) {
		return "device"
	}
	return "none"
}

func (m *IOSManager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.iproxyPath == "" {
		return fmt.Errorf("iproxy 실행 파일을 찾을 수 없습니다")
	}

	startedIProxy, err := m.ensureIProxyLocked()
	if err != nil {
		return err
	}
	if startedIProxy {
		time.Sleep(250 * time.Millisecond)
	}

	if m.ln == nil {
		ln, err := net.Listen("tcp", m.listenAddr)
		if err != nil {
			return fmt.Errorf("iOS VLESS 브릿지 리스닝 실패 (%s): %w", m.listenAddr, err)
		}
		m.ln = ln
		go m.serve(ln)
	}

	if !m.running {
		m.running = true
		slog.Info("iOS Relay-to-VLESS 브릿지 및 iproxy 시작 완료",
			"component", "IOS",
			"listen", m.listenAddr,
			"upstream", m.upstreamAddr,
		)
	}
	return nil
}

func (m *IOSManager) ensureIProxyLocked() (bool, error) {
	if m.iproxyCmd != nil && m.iproxyCmd.ProcessState == nil {
		return false, nil
	}

	iproxyPath, err := resolveIproxyBinary(m.iproxyPath)
	if err != nil {
		return false, fmt.Errorf("iproxy 임베딩 실행 실패: %w", err)
	}
	m.iproxyPath = iproxyPath

	cmd := exec.Command(m.iproxyPath, m.upstreamPort, m.remotePort)
	if runtime.GOOS == "windows" {
		cmd.Dir = filepath.Dir(m.iproxyPath)
	}
	cmd.Stdout = nil
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("iproxy 실행 실패: %w", err)
	}

	m.iproxyCmd = cmd
	go func(c *exec.Cmd) {
		_ = c.Wait()
		m.mu.Lock()
		if m.iproxyCmd == c {
			m.iproxyCmd = nil
		}
		m.mu.Unlock()
	}(cmd)

	return true, nil
}

func (m *IOSManager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()

	wasRunning := m.running || m.ln != nil || m.iproxyCmd != nil

	if m.ln != nil {
		_ = m.ln.Close()
		m.ln = nil
	}
	if m.iproxyCmd != nil && m.iproxyCmd.Process != nil {
		_ = m.iproxyCmd.Process.Kill()
		m.iproxyCmd = nil
	}
	m.running = false

	if wasRunning {
		slog.Info("iOS 브릿지 및 iproxy 정리 완료", "component", "IOS")
	}
}

func (m *IOSManager) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Warn("iOS 브릿지 accept 오류", "component", "IOS", "err", err)
			continue
		}
		go handleIOSBridgeConn(conn, m.upstreamAddr)
	}
}

func handleIOSBridgeConn(client net.Conn, upstreamAddr string) {
	defer client.Close()

	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	var req relay.Request
	if _, err := req.ReadFrom(client); err != nil {
		return
	}
	_ = client.SetReadDeadline(time.Time{})

	if req.Version != relay.Version1 {
		_ = writeRelayResp(client, relay.StatusBadRequest)
		return
	}

	isUDP := (req.Cmd&relay.FUDP) == relay.FUDP || (req.Cmd&0x0f) == relay.CmdAssociate
	var targetHost string
	var targetPort uint16

	for _, f := range req.Features {
		switch v := f.(type) {
		case *relay.AddrFeature:
			if v.Port != 0 && v.Host != "" && v.Host != "0.0.0.0" && v.Host != "::" {
				targetHost = v.Host
				targetPort = v.Port
			}
		case *relay.NetworkFeature:
			if v.Network == relay.NetworkUDP {
				isUDP = true
			}
		}
	}

	// main.go의 isRelayAlive() 프로브(0x01 0x00 0x00 0x00) 처리
	if targetHost == "" {
		if probeIOSUpstream(upstreamAddr) {
			_ = writeRelayResp(client, relay.StatusBadRequest)
		}
		return
	}

	remote, err := net.DialTimeout("tcp", upstreamAddr, 5*time.Second)
	if err != nil {
		slog.Debug("iproxy 업스트림 연결 실패", "component", "IOS", "upstream", upstreamAddr, "err", err)
		_ = writeRelayResp(client, relay.StatusServiceUnavailable)
		return
	}
	defer remote.Close()

	// VLESS 요청 헤더 조립: [Ver(1)=0x00][UUID(16)][AddonsLen(1)=0x00][Cmd(1)][Port(2)][ATYP(1)][Addr]
	hdr := make([]byte, 0, 64)
	hdr = append(hdr, 0x00)
	hdr = append(hdr, vlessUUID[:]...)
	hdr = append(hdr, 0x00)
	if isUDP {
		hdr = append(hdr, 0x02) // VLESS UDP
	} else {
		hdr = append(hdr, 0x01) // VLESS TCP
	}
	hdr = binary.BigEndian.AppendUint16(hdr, targetPort)

	if ip := net.ParseIP(targetHost); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			hdr = append(hdr, 0x01)
			hdr = append(hdr, ip4...)
		} else {
			hdr = append(hdr, 0x03)
			hdr = append(hdr, ip.To16()...)
		}
	} else {
		if len(targetHost) > 255 {
			_ = writeRelayResp(client, relay.StatusBadRequest)
			return
		}
		hdr = append(hdr, 0x02, byte(len(targetHost)))
		hdr = append(hdr, targetHost...)
	}

	if _, err := remote.Write(hdr); err != nil {
		_ = writeRelayResp(client, relay.StatusServiceUnavailable)
		return
	}

	if err := writeRelayResp(client, relay.StatusOK); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)

	// tun2socks -> iOS sing-box (TCP 및 [2B 길이][UDP 데이터] 무변환 통과)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(remote, client)
		if tc, ok := remote.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	// iOS sing-box -> tun2socks (최초 VLESS 2B 응답 헤더 제거 후 통과)
	go func() {
		defer wg.Done()
		var respHdr [2]byte
		if _, err := io.ReadFull(remote, respHdr[:]); err != nil {
			return
		}
		if respHdr[1] > 0 {
			if _, err := io.CopyN(io.Discard, remote, int64(respHdr[1])); err != nil {
				return
			}
		}
		_, _ = io.Copy(client, remote)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	wg.Wait()
}

func writeRelayResp(w io.Writer, status uint8) error {
	resp := relay.Response{
		Version: relay.Version1,
		Status:  status,
	}
	_, err := resp.WriteTo(w)
	return err
}

// probeIOSUpstream은 iproxy 너머 아이폰 sing-box(VLESS)가 실제로 열려 있는지 확인합니다.
func probeIOSUpstream(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()

	// iproxy는 iOS 포트 연결 실패 시 즉시 EOF/RST로 닫고,
	// sing-box VLESS가 정상 대기 중이면 클라이언트 헤더를 기다려 읽기 타임아웃이 발생함.
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var buf [1]byte
	_, err = conn.Read(buf[:])
	if err == nil {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
