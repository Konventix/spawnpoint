/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package rcon

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func startServer(t *testing.T, s *Server) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close() })
	return l.Addr().String()
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestPacketRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := Packet{ID: -1, Type: TypeAuthResponse, Body: "hello"}
	if err := WritePacket(&buf, in); err != nil {
		t.Fatal(err)
	}
	// size field: id + type + body + 2 NUL
	if got := buf.Bytes()[0]; got != byte(10+len("hello")) {
		t.Fatalf("size byte = %d", got)
	}
	out, err := ReadPacket(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Fatalf("got %+v, want %+v", out, in)
	}
}

func TestReadPacketRejectsBadSize(t *testing.T) {
	for _, size := range []uint32{0, 9, MaxPacketSize + 1, 0xffffffff} {
		b := []byte{byte(size), byte(size >> 8), byte(size >> 16), byte(size >> 24)}
		if _, err := ReadPacket(bytes.NewReader(b)); err == nil {
			t.Errorf("size %d accepted", size)
		}
	}
}

func TestWritePacketRejectsNUL(t *testing.T) {
	if err := WritePacket(&bytes.Buffer{}, Packet{Body: "a\x00b"}); err == nil {
		t.Fatal("NUL in body accepted")
	}
}

func TestAuthAndExec(t *testing.T) {
	addr := startServer(t, &Server{Password: "s3cret", Handler: func(cmd string) string {
		return "you said " + cmd
	}})
	ctx := testContext(t)
	c, err := Dial(ctx, addr, "s3cret", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	for _, cmd := range []string{"version", "status"} {
		out, err := c.Exec(ctx, cmd)
		if err != nil {
			t.Fatal(err)
		}
		if out != "you said "+cmd {
			t.Fatalf("Exec(%q) = %q", cmd, out)
		}
	}
}

func TestAuthFailed(t *testing.T) {
	addr := startServer(t, &Server{Password: "s3cret"})
	_, err := Dial(testContext(t), addr, "wrong", Options{})
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("err = %v, want ErrAuthFailed", err)
	}
}

func TestMultiPacketResponse(t *testing.T) {
	long := strings.Repeat("0123456789", 1000) // 10000 bytes, three packets of at most 4096
	for _, tc := range []struct {
		name     string
		noMirror bool
		opts     Options
	}{
		{name: "idle timeout", opts: Options{}},
		{name: "marker", opts: Options{UseMarker: true}},
		{name: "idle timeout without mirror", noMirror: true, opts: Options{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := startServer(t, &Server{Password: "pw", NoMirror: tc.noMirror, Handler: func(string) string { return long }})
			ctx := testContext(t)
			c, err := Dial(ctx, addr, "pw", tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			for range 2 { // the second run must not see leftovers of the first
				out, err := c.Exec(ctx, "cvarlist")
				if err != nil {
					t.Fatal(err)
				}
				if out != long {
					t.Fatalf("got %d bytes, want %d", len(out), len(long))
				}
			}
		})
	}
}

func TestDialRefused(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	if _, err := Dial(testContext(t), addr, "pw", Options{IOTimeout: time.Second}); err == nil {
		t.Fatal("dial to a closed port succeeded")
	}
}

func TestExecHonoursContext(t *testing.T) {
	// A server that authenticates but never answers commands.
	block := make(chan struct{})
	addr := startServer(t, &Server{Password: "pw", Handler: func(string) string { <-block; return "" }})
	// Registered after startServer, so it runs before the server's Close waits for the handler.
	t.Cleanup(func() { close(block) })
	c, err := Dial(testContext(t), addr, "pw", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Exec(ctx, "version"); err == nil {
		t.Fatal("Exec returned without a response")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Exec took %s despite the context deadline", d)
	}
}
