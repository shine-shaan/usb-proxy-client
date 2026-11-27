package main

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/go-gost/relay"
)

const udpIdleTimeout = 60 * time.Second

func init() {
	// 안드로이드(/etc/resolv.conf 없음) 환경에서 도메인 주소 요청 시 직접 해석하도록 보정
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 3 * time.Second}
			return d.DialContext(ctx, "udp", "1.1.1.1:53")
		},
	}
}

func main() {
	addr := flag.String("l", "127.0.0.1:1080", "listen address")
	flag.Parse()

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen 실패 (%s): %v", *addr, err)
	}
	log.Printf("relay-server 실행 중: %s", *addr)

	for {
		conn, err := ln.Accept()
		if err != nil {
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
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	if req.Version != relay.Version1 {
		_ = writeResp(conn, relay.StatusBadRequest)
		return
	}

	isUDP := (req.Cmd&relay.FUDP) == relay.FUDP || (req.Cmd&0x0f) == relay.CmdAssociate
	var targetAddr string

	for _, f := range req.Features {
		switch v := f.(type) {
		case *relay.AddrFeature:
			if v.Host != "" || v.Port != 0 {
				targetAddr = net.JoinHostPort(v.Host, strconv.Itoa(int(v.Port)))
			}
		case *relay.NetworkFeature:
			if v.Network == relay.NetworkUDP {
				isUDP = true
			}
		}
	}

	if isUDP {
		handleUDP(conn)
		return
	}

	if targetAddr == "" {
		// 클라이언트 생존 확인 프로브(4바이트 빈 요청)에 즉시 응답 반환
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

func handleUDP(conn net.Conn) {
	pc, err := net.ListenPacket("udp", "")
	if err != nil {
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

	// TCP 터널 -> 외부 UDP 소켓
	go func() {
		defer wg.Done()
		defer pc.Close()

		payload := make([]byte, 65535)
		for {
			dst, n, err := readUDPPacket(conn, payload)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo(payload[:n], dst)
		}
	}()

	// 외부 UDP 소켓 -> TCP 터널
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
				return
			}
		}
	}()

	wg.Wait()
}

// GOST UDP-over-TCP 프레임 읽기: | DLEN(2) | FRAG(1) | ATYP(1) | ADDR(var) | PORT(2) | DATA(DLEN) |
func readUDPPacket(r io.Reader, payload []byte) (*net.UDPAddr, int, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, 0, err
	}
	dlen := int(binary.BigEndian.Uint16(hdr[0:2]))
	atyp := hdr[3]

	var dst *net.UDPAddr
	switch atyp {
	case 0x01: // IPv4
		var b [6]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return nil, 0, err
		}
		ip := make(net.IP, 4)
		copy(ip, b[0:4])
		dst = &net.UDPAddr{IP: ip, Port: int(binary.BigEndian.Uint16(b[4:6]))}

	case 0x04: // IPv6
		var b [18]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return nil, 0, err
		}
		ip := make(net.IP, 16)
		copy(ip, b[0:16])
		dst = &net.UDPAddr{IP: ip, Port: int(binary.BigEndian.Uint16(b[16:18]))}

	case 0x03: // Domain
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
		return nil, 0, fmt.Errorf("지원하지 않는 ATYP: %d", atyp)
	}

	if _, err := io.ReadFull(r, payload[:dlen]); err != nil {
		return nil, 0, err
	}
	return dst, dlen, nil
}

// GOST UDP-over-TCP 프레임 쓰기
func writeUDPPacket(w io.Writer, src *net.UDPAddr, data, out []byte) error {
	if len(data) > 65535 {
		return fmt.Errorf("UDP 페이로드 크기 초과: %d", len(data))
	}
	binary.BigEndian.PutUint16(out[0:2], uint16(len(data)))
	out[2] = 0x00 // FRAG

	var offset int
	if ip4 := src.IP.To4(); ip4 != nil {
		out[3] = 0x01
		copy(out[4:8], ip4)
		binary.BigEndian.PutUint16(out[8:10], uint16(src.Port))
		offset = 10
	} else if ip16 := src.IP.To16(); ip16 != nil {
		out[3] = 0x04
		copy(out[4:20], ip16)
		binary.BigEndian.PutUint16(out[20:22], uint16(src.Port))
		offset = 22
	} else {
		return fmt.Errorf("유효하지 않은 IP 주소: %v", src.IP)
	}

	copy(out[offset:], data)
	_, err := w.Write(out[:offset+len(data)])
	return err
}
