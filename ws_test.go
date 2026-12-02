package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWSClientRoundTripAndPing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			done <- err
			return
		}
		if req.Header.Get("Authorization") != "Bearer test-tok" {
			done <- io.ErrUnexpectedEOF
			return
		}
		sum := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + wsGUID))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		_, _ = io.WriteString(conn,
			"HTTP/1.1 101 Switching Protocols\r\n"+
				"Upgrade: websocket\r\n"+
				"Connection: Upgrade\r\n"+
				"Sec-WebSocket-Accept: "+accept+"\r\n\r\n")

		_, _ = conn.Write([]byte{0x89, 0x04, 'p', 'i', 'n', 'g'})
		var pongHdr [2]byte
		if _, err := io.ReadFull(br, pongHdr[:]); err != nil {
			done <- err
			return
		}
		var mask [4]byte
		_, _ = io.ReadFull(br, mask[:])
		pongBody := make([]byte, pongHdr[1]&0x7f)
		_, _ = io.ReadFull(br, pongBody)
		for i := range pongBody {
			pongBody[i] ^= mask[i%4]
		}
		if pongHdr[0]&0x0f != 0x0a || string(pongBody) != "ping" {
			done <- io.ErrShortWrite
			return
		}

		_, _ = conn.Write([]byte{0x01, 0x05, 'h', 'e', 'l', 'l', 'o'})
		_, _ = conn.Write([]byte{0x80, 0x06, ' ', 'w', 'o', 'r', 'l', 'd'})

		var textHdr [2]byte
		if _, err := io.ReadFull(br, textHdr[:]); err != nil {
			done <- err
			return
		}
		_, _ = io.ReadFull(br, mask[:])
		got := make([]byte, textHdr[1]&0x7f)
		_, _ = io.ReadFull(br, got)
		for i := range got {
			got[i] ^= mask[i%4]
		}
		if string(got) != "ack" {
			done <- io.ErrUnexpectedEOF
			return
		}
		done <- nil
	}()

	ws, err := dialWS("ws://"+ln.Addr().String()+"/api/ws", http.Header{"Authorization": []string{"Bearer test-tok"}}, 2*time.Second)
	if err != nil {
		t.Fatalf("dialWS: %v", err)
	}
	defer ws.Close()

	msg, err := ws.ReadText()
	if err != nil {
		t.Fatalf("ReadText: %v", err)
	}
	if string(msg) != "hello world" {
		t.Fatalf("ReadText: got %q, want %q", string(msg), "hello world")
	}
	if err := ws.WriteText([]byte("ack")); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("server check: %v", err)
	}
}

func TestConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.json"
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir+"/state")
	t.Setenv("XDG_RUNTIME_DIR", dir+"/run")
	t.Setenv("INTERN_IRVC_URL", "http://env.local:8080/")
	t.Setenv("INTERN_IRVC_TOKEN", "irvc_secret")

	cfg, err := loadConfig(cfgPath, Config{IrvcURL: "http://flag.local:9090/"})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.IrvcURL != "http://flag.local:9090" {
		t.Fatalf("flag should win over env, got %q", cfg.IrvcURL)
	}
	if cfg.Token != "irvc_secret" {
		t.Fatalf("token missing")
	}
	if !strings.HasSuffix(cfg.SocketPath, "/intern.sock") {
		t.Fatalf("unexpected socket path: %q", cfg.SocketPath)
	}
}
