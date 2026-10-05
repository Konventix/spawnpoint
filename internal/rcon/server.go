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
	"crypto/subtle"
	"errors"
	"net"
	"sync"
)

// sourceMaxBody is where Source splits long responses into several packets.
const sourceMaxBody = 4096

// Server is a minimal RCON server that behaves like a Source dedicated server: it answers auth
// with an empty response value followed by the auth response, splits long responses into packets
// of MaxBody bytes and mirrors empty response values. It exists for tests and for the fake game
// server on kind, not for production use.
type Server struct {
	// Password is the RCON password clients must send.
	Password string
	// Handler returns the output of a command.
	Handler func(command string) string
	// MaxBody is the body size at which responses are split. Zero means 4096.
	MaxBody int
	// NoMirror disables mirroring of empty response values, like servers that ignore them.
	NoMirror bool

	mu       sync.Mutex
	listener net.Listener
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
}

// Serve accepts connections on l until Close is called. It always returns a non-nil error;
// after Close that is net.ErrClosed.
func (s *Server) Serve(l net.Listener) error {
	s.mu.Lock()
	s.listener = l
	if s.conns == nil {
		s.conns = map[net.Conn]struct{}{}
	}
	s.mu.Unlock()
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		s.wg.Go(func() {
			defer func() {
				s.mu.Lock()
				delete(s.conns, conn)
				s.mu.Unlock()
				_ = conn.Close()
			}()
			s.serveConn(conn)
		})
	}
}

// Close stops the listener and closes all open connections.
func (s *Server) Close() error {
	s.mu.Lock()
	var err error
	if s.listener != nil {
		err = s.listener.Close()
	}
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (s *Server) serveConn(conn net.Conn) {
	authed := false
	for {
		p, err := ReadPacket(conn)
		if err != nil {
			return
		}
		switch {
		case p.Type == TypeAuth:
			ok := subtle.ConstantTimeCompare([]byte(p.Body), []byte(s.Password)) == 1 && s.Password != ""
			id := p.ID
			if !ok {
				id = authFailedID
			}
			if WritePacket(conn, Packet{ID: p.ID, Type: TypeResponseValue}) != nil ||
				WritePacket(conn, Packet{ID: id, Type: TypeAuthResponse}) != nil {
				return
			}
			authed = ok
		case !authed:
			// Source drops unauthenticated connections that send commands.
			return
		case p.Type == TypeExecCommand:
			out := ""
			if s.Handler != nil {
				out = s.Handler(p.Body)
			}
			if s.writeResponse(conn, p.ID, out) != nil {
				return
			}
		case p.Type == TypeResponseValue && !s.NoMirror:
			// Mirror, then the trailing packet Source sends after it.
			if WritePacket(conn, Packet{ID: p.ID, Type: TypeResponseValue}) != nil ||
				WritePacket(conn, Packet{ID: p.ID, Type: TypeResponseValue, Body: "\x01"}) != nil {
				return
			}
		}
	}
}

func (s *Server) writeResponse(conn net.Conn, id int32, out string) error {
	maxBody := s.MaxBody
	if maxBody <= 0 {
		maxBody = sourceMaxBody
	}
	for {
		chunk := out
		if len(chunk) > maxBody {
			chunk = chunk[:maxBody]
		}
		if err := WritePacket(conn, Packet{ID: id, Type: TypeResponseValue, Body: chunk}); err != nil {
			return err
		}
		out = out[len(chunk):]
		if out == "" {
			return nil
		}
	}
}
