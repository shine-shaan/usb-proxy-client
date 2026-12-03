package main

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-gost/relay"
	"github.com/shine-shaan/usb-proxy-client/config"
)

const udpIdleTimeout = 60 * time.Second

func init() {
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 3 * time.Second}
			return d.DialContext(ctx, "udp", "1.1.1.1:53")
		},
	}
}

func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func main() {
	usbProxyConfig := config.Get()
	
	addr := flag.String("l", "127.0.0.1:"+usbProxyConfig.LocalPort, "listen address")
	levelStr := flag.String("level", "info", "log level (debug, info, warn, error)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: parseLogLevel(*levelStr),
	}))
	slog.SetDefault(logger)

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		slog.Error("listen 실패", "addr", *addr, "err", err)
		os.Exit(1)
	}
	slog.Info("relay-server 실행 중", "addr", *addr, "level", *levelStr)

	for {
		conn, err := ln.Accept()
		if err != nil {
			slog.Warn("accept 오류", "err", err)
			continue
		}
		go handleConn(conn)
	}
}

func handleConn(conn net.Conn) {
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var req relay.Request
	if _, err := req.ReadFrom(conn); err != nil {
		slog.Debug("요청 헤더 읽기 실패", "remote", conn.RemoteAddr(), "err", err)
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	if req.Version != relay.Version1 {
		slog.Warn("지원하지 않는 프로토콜 버전", "version", req.Version)
		_ = writeResp(conn, relay.StatusBadRequest)
		return
	}

	isUDP := (req.Cmd&relay.FUDP) == relay.FUDP || (req.Cmd&0x0f) == relay.CmdAssociate
	var targetAddr string

	for _, f := range req.Features {
		switch v := f.(type) {
		case *relay.AddrFeature:
			if v.Port != 0 && v.Host != "" && v.Host != "0.0.0.0" && v.Host != "::" {
				targetAddr = net.JoinHostPort(v.Host, strconv.Itoa(int(v.Port)))
			}
		case *relay.NetworkFeature:
			if v.Network == relay.NetworkUDP {
				isUDP = true
			}
		}
	}

	if !isUDP && req.Cmd == 0x01 && targetAddr == "" {
		isUDP = true
	}

	if isUDP {
		handleUDP(conn, targetAddr)
		return
	}

	if targetAddr == "" {
		_ = writeResp(conn, relay.StatusBadRequest)
		return
	}

	handleTCP(conn, targetAddr)
}

func writeResp(w io.Writer, status uint8) error {
	resp := relay.Response{
		Version: relay.Version1,
		Status:  status,
	}
	_, err := resp.WriteTo(w)
	return err
}

func handleTCP(client net.Conn, targetAddr string) {
	remote, err := net.DialTimeout("tcp", targetAddr, 10*time.Second)
	if err != nil {
		slog.Debug("TCP 목적지 연결 실패", "target", targetAddr, "err", err)
		_ = writeResp(client, relay.StatusServiceUnavailable)
		return
	}
	defer remote.Close()

	if err := writeResp(client, relay.StatusOK); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, _ = io.Copy(remote, client)
		if tc, ok := remote.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, remote)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	wg.Wait()
}

func handleUDP(conn net.Conn, targetAddr string) {
	if targetAddr != "" {
		handleConnectedUDP(conn, targetAddr)
		return
	}
	handleFramedUDP(conn)
}

// tun2socks 표준 UDP 터널: 핸드셰이크 AddrFeature로 목적지가 고정되며 스트림은 [2바이트 길이][UDP 페이로드]만 전송
func handleConnectedUDP(conn net.Conn, targetAddr string) {
	udpAddr, err := net.ResolveUDPAddr("udp", targetAddr)
	if err != nil {
		slog.Debug("UDP 목적지 해석 실패", "target", targetAddr, "err", err)
		_ = writeResp(conn, relay.StatusServiceUnavailable)
		return
	}

	udpConn, err := net.DialUDP("udp", nil, udpAddr)
	if err != nil {
		slog.Error("UDP 소켓 연결 실패", "target", targetAddr, "err", err)
		_ = writeResp(conn, relay.StatusServiceUnavailable)
		return
	}
	defer udpConn.Close()

	if err := writeResp(conn, relay.StatusOK); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)

	// TCP 터널 -> 외부 UDP 소켓
	go func() {
		defer wg.Done()
		defer udpConn.Close()

		var lenBuf [2]byte
		payload := make([]byte, 65535)
		for {
			if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
				if err != io.EOF {
					slog.Debug("UDP 길이 헤더 읽기 종료", "target", targetAddr, "err", err)
				}
				return
			}
			dlen := int(binary.BigEndian.Uint16(lenBuf[:]))
			if dlen == 0 {
				continue
			}
			if _, err := io.ReadFull(conn, payload[:dlen]); err != nil {
				slog.Warn("UDP 페이로드 읽기 오류", "target", targetAddr, "err", err)
				return
			}
			if _, err := udpConn.Write(payload[:dlen]); err != nil {
				slog.Warn("UDP 외부 전송 오류", "target", targetAddr, "err", err)
				return
			}
		}
	}()

	// 외부 UDP 소켓 -> TCP 터널
	go func() {
		defer wg.Done()
		defer conn.Close()

		outBuf := make([]byte, 65535+2)
		for {
			_ = udpConn.SetReadDeadline(time.Now().Add(udpIdleTimeout))
			n, err := udpConn.Read(outBuf[2:])
			if err != nil {
				return
			}
			binary.BigEndian.PutUint16(outBuf[:2], uint16(n))
			if _, err := conn.Write(outBuf[:2+n]); err != nil {
				slog.Debug("UDP 응답 반환 종료", "target", targetAddr, "err", err)
				return
			}
		}
	}()

	wg.Wait()
}

// 목적지 미지정(Associate) UDP 터널 폴백
func handleFramedUDP(conn net.Conn) {
	pc, err := net.ListenPacket("udp", "")
	if err != nil {
		slog.Error("UDP 소켓 생성 실패", "err", err)
		_ = writeResp(conn, relay.StatusServiceUnavailable)
		return
	}
	defer pc.Close()

	if err := writeResp(conn, relay.StatusOK); err != nil {
		return
	}

	var wg sync.WaitGroup
	var writeMu sync.Mutex
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer pc.Close()

		payload := make([]byte, 65535)
		for {
			dst, n, err := readUDPPacket(conn, payload)
			if err != nil {
				if err != io.EOF {
					slog.Warn("UDP 수신 프레임 오류", "err", err)
				}
				return
			}
			if _, err := pc.WriteTo(payload[:n], dst); err != nil {
				slog.Warn("UDP 외부 전송 오류", "dst", dst.String(), "err", err)
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		defer conn.Close()

		inBuf := make([]byte, 65535)
		outBuf := make([]byte, 65535+32)
		for {
			_ = pc.SetReadDeadline(time.Now().Add(udpIdleTimeout))
			n, src, err := pc.ReadFrom(inBuf)
			if err != nil {
				return
			}
			udpSrc, ok := src.(*net.UDPAddr)
			if !ok {
				continue
			}
			writeMu.Lock()
			err = writeUDPPacket(conn, udpSrc, inBuf[:n], outBuf)
			writeMu.Unlock()
			if err != nil {
				slog.Warn("UDP 반환 프레임 오류", "err", err)
				return
			}
		}
	}()

	wg.Wait()
}

func readUDPPacket(r io.Reader, payload []byte) (*net.UDPAddr, int, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, 0, err
	}
	atyp := hdr[3]

	var dst *net.UDPAddr
	switch atyp {
	case 0x01:
		var b [6]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return nil, 0, err
		}
		ip := make(net.IP, 4)
		copy(ip, b[0:4])
		dst = &net.UDPAddr{IP: ip, Port: int(binary.BigEndian.Uint16(b[4:6]))}

	case 0x04:
		var b [18]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return nil, 0, err
		}
		ip := make(net.IP, 16)
		copy(ip, b[0:16])
		dst = &net.UDPAddr{IP: ip, Port: int(binary.BigEndian.Uint16(b[16:18]))}

	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			return nil, 0, err
		}
		b := make([]byte, int(l[0])+2)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, 0, err
		}
		host := string(b[:l[0]])
		port := int(binary.BigEndian.Uint16(b[l[0]:]))
		resolved, err := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, 0, err
		}
		dst = resolved

	default:
		return nil, 0, fmt.Errorf("지원하지 않는 ATYP: 0x%02x (hdr=%x)", atyp, hdr)
	}

	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, 0, err
	}
	dlen := int(binary.BigEndian.Uint16(lenBuf[:]))

	if _, err := io.ReadFull(r, payload[:dlen]); err != nil {
		return nil, 0, err
	}
	return dst, dlen, nil
}

func writeUDPPacket(w io.Writer, src *net.UDPAddr, data, out []byte) error {
	if len(data) > 65535 {
		return fmt.Errorf("UDP 페이로드 크기 초과: %d", len(data))
	}
	out[0] = 0x00
	out[1] = 0x00
	out[2] = 0x00

	var offset int
	if ip4 := src.IP.To4(); ip4 != nil {
		out[3] = 0x01
		copy(out[4:8], ip4)
		binary.BigEndian.PutUint16(out[8:10], uint16(src.Port))
		binary.BigEndian.PutUint16(out[10:12], uint16(len(data)))
		offset = 12
	} else if ip16 := src.IP.To16(); ip16 != nil {
		out[3] = 0x04
		copy(out[4:20], ip16)
		binary.BigEndian.PutUint16(out[20:22], uint16(src.Port))
		binary.BigEndian.PutUint16(out[22:24], uint16(len(data)))
		offset = 24
	} else {
		return fmt.Errorf("유효하지 않은 IP 주소: %v", src.IP)
	}

	copy(out[offset:], data)
	_, err := w.Write(out[:offset+len(data)])
	return err
}
