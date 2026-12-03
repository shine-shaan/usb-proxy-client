package main

import (
	"encoding/binary"
	"flag"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/go-gost/relay"
)

//go:embed usb-proxy-config.yml
var usbProxyConfigBytes []byte

type UsbProxyConfig struct {
	LocalPort string `yaml:"localPort"`
	RemotePort string `yaml:"remotePort"`
	RemotePath string `yaml:"remotePath"`
	RelayPkgName string `yaml:"relayPkgName"`
	RelaySvcName string `yaml:"relaySvcName"`
	UpstreamPort string `yaml:"upstreamPort"`
}

var getUsbProxyConfig = sync.OnceValue(func() UsbProxyConfig {
	var usbProxyConfig UsbProxyConfig
	if err := yaml.Unmarshal(usbProxyConfigBytes, &usbProxyConfig); err != nil {
		slog.Error("usb proxy config 파싱 실패")
		os.Exit(1)
	}
	return usbProxyConfig
})

// 아이폰 sing-box 프로필의 uuid("11111111-2222-3333-4444-555555555555")와 동일
var vlessUUID = [16]byte{
	0x11, 0x11, 0x11, 0x11, 0x22, 0x22, 0x33, 0x33,
	0x44, 0x44, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55,
}

func main() {
	usbProxyConfig := getUsbProxyConfig()
	
	listenAddr := flag.String("l", "127.0.0.1:"+usbProxyConfig.LocalPort, "local relay listen address")
	upstreamAddr := flag.String("u", "127.0.0.1:"+usbProxyConfig.UpstreamPort, "iproxy VLESS upstream address")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		slog.Error("listen 실패", "addr", *listenAddr, "err", err)
		os.Exit(1)
	}
	slog.Info("iOS Relay-to-VLESS 브릿지 실행 중", "listen", *listenAddr, "upstream", *upstreamAddr)

	for {
		conn, err := ln.Accept()
		if err != nil {
			slog.Warn("accept 오류", "err", err)
			continue
		}
		go handleConn(conn, *upstreamAddr)
	}
}

func handleConn(client net.Conn, upstreamAddr string) {
	defer client.Close()

	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	var req relay.Request
	if _, err := req.ReadFrom(client); err != nil {
		return
	}
	_ = client.SetReadDeadline(time.Time{})

	if req.Version != relay.Version1 {
		_ = writeResp(client, relay.StatusBadRequest)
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

	// usb-proxy 클라이언트의 생존 확인 프로브(0x01 0x00 0x00 0x00) 처리
	if targetHost == "" {
		if probe, err := net.DialTimeout("tcp", upstreamAddr, 500*time.Millisecond); err == nil {
			_ = probe.Close()
			_ = writeResp(client, relay.StatusBadRequest)
		}
		return
	}

	remote, err := net.DialTimeout("tcp", upstreamAddr, 5*time.Second)
	if err != nil {
		slog.Warn("iproxy 업스트림 연결 실패", "upstream", upstreamAddr, "err", err)
		_ = writeResp(client, relay.StatusServiceUnavailable)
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
			_ = writeResp(client, relay.StatusBadRequest)
			return
		}
		hdr = append(hdr, 0x02, byte(len(targetHost)))
		hdr = append(hdr, targetHost...)
	}

	if _, err := remote.Write(hdr); err != nil {
		_ = writeResp(client, relay.StatusServiceUnavailable)
		return
	}

	if err := writeResp(client, relay.StatusOK); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)

	// tun2socks -> iOS sing-box (TCP 스트림 및 [2B 길이][UDP 페이로드] 그대로 통과)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(remote, client)
		if tc, ok := remote.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	// iOS sing-box -> tun2socks (최초 VLESS 2바이트 응답 헤더 제거 후 그대로 통과)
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

func writeResp(w io.Writer, status uint8) error {
	resp := relay.Response{
		Version: relay.Version1,
		Status:  status,
	}
	_, err := resp.WriteTo(w)
	return err
}
