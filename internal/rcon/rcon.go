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

// Package rcon implements the Source RCON protocol over TCP, as spoken by CS2 on its game port
// (with -usercon): a small client for running commands and a minimal server for tests and the
// fake game server used on kind.
//
// Wire format (little endian): int32 size, int32 id, int32 type, body, two NUL bytes. size counts
// everything after itself, so an empty body gives size 10.
package rcon

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// Packet types. SERVERDATA_EXECCOMMAND and SERVERDATA_AUTH_RESPONSE share the value 2; which one
// is meant follows from the direction.
const (
	TypeResponseValue int32 = 0
	TypeExecCommand   int32 = 2
	TypeAuthResponse  int32 = 2
	TypeAuth          int32 = 3
)

const (
	// headerSize is id + type + the two terminating NUL bytes.
	headerSize = 10
	// MaxPacketSize bounds the size field of incoming packets. Source servers split responses at
	// 4096 body bytes; the limit is generous so a server that does not split still fits.
	MaxPacketSize = 64 << 10
	// MaxResponseSize bounds the joined output of one Exec. A server that sends more is cut off:
	// Exec fails with ErrResponseTooLarge and the client is closed.
	MaxResponseSize = 1 << 20
	// authFailedID is the id of an auth response that rejects the password.
	authFailedID int32 = -1
)

var (
	// ErrAuthFailed means the server rejected the RCON password.
	ErrAuthFailed = errors.New("rcon: authentication failed")
	// ErrResponseTooLarge means the output of a command exceeded MaxResponseSize.
	ErrResponseTooLarge = fmt.Errorf("rcon: response exceeds %d bytes", MaxResponseSize)
	// ErrBroken means an earlier Exec failed mid-stream; the connection is closed, because
	// the position in the packet stream is unknown. Dial again.
	ErrBroken = errors.New("rcon: connection broken by an earlier error, dial again")
)

// Packet is one RCON packet.
type Packet struct {
	ID   int32
	Type int32
	Body string
}

// WritePacket encodes p onto w.
func WritePacket(w io.Writer, p Packet) error {
	if strings.IndexByte(p.Body, 0) >= 0 {
		return errors.New("rcon: body contains a NUL byte")
	}
	size := headerSize + len(p.Body)
	if size > MaxPacketSize {
		return fmt.Errorf("rcon: packet of %d bytes exceeds %d", size, MaxPacketSize)
	}
	buf := make([]byte, 4+size)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(size))    //nolint:gosec // bounded by MaxPacketSize
	binary.LittleEndian.PutUint32(buf[4:8], uint32(p.ID))    //nolint:gosec // two's complement on the wire
	binary.LittleEndian.PutUint32(buf[8:12], uint32(p.Type)) //nolint:gosec // two's complement on the wire
	copy(buf[12:], p.Body)
	_, err := w.Write(buf)
	return err
}

// ReadPacket decodes one packet from r.
func ReadPacket(r io.Reader) (Packet, error) {
	var sizeBuf [4]byte
	if _, err := io.ReadFull(r, sizeBuf[:]); err != nil {
		return Packet{}, err
	}
	size := int32(binary.LittleEndian.Uint32(sizeBuf[:])) //nolint:gosec // two's complement on the wire
	if size < headerSize || size > MaxPacketSize {
		return Packet{}, fmt.Errorf("rcon: invalid packet size %d", size)
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(r, buf); err != nil {
		return Packet{}, fmt.Errorf("rcon: short packet: %w", err)
	}
	body := buf[8 : size-2]
	// Be lenient about the terminators, but never return anything after the first NUL.
	if i := bytes.IndexByte(body, 0); i >= 0 {
		body = body[:i]
	}
	return Packet{
		ID:   int32(binary.LittleEndian.Uint32(buf[0:4])), //nolint:gosec // two's complement on the wire
		Type: int32(binary.LittleEndian.Uint32(buf[4:8])), //nolint:gosec // two's complement on the wire
		Body: string(body),
	}, nil
}

// Options tune the client. Zero values pick the defaults.
type Options struct {
	// IOTimeout bounds every single read or write, in addition to the context deadline. Default 10s.
	IOTimeout time.Duration
	// IdleTimeout ends a response once no further packet arrived for this long after the first
	// one. Source splits long responses over several packets without marking the last one.
	// Default 300ms. Ignored with UseMarker.
	IdleTimeout time.Duration
	// UseMarker sends an empty SERVERDATA_RESPONSE_VALUE after each command. Source servers mirror
	// it after the full response, which marks the end of a multi-packet response exactly. Not
	// every server mirrors it, so it is off by default.
	UseMarker bool
}

func (o Options) ioTimeout() time.Duration {
	if o.IOTimeout > 0 {
		return o.IOTimeout
	}
	return 10 * time.Second
}

func (o Options) idleTimeout() time.Duration {
	if o.IdleTimeout > 0 {
		return o.IdleTimeout
	}
	return 300 * time.Millisecond
}

// Client is an authenticated RCON connection. It is not safe for concurrent use. After an Exec
// fails the client is broken (closed); every further Exec returns ErrBroken.
type Client struct {
	conn   net.Conn
	opts   Options
	nextID int32
	broken bool
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// Dial connects to addr and authenticates with password. It returns ErrAuthFailed if the server
// rejects the password.
func Dial(ctx context.Context, addr, password string, opts Options) (*Client, error) {
	d := net.Dialer{Timeout: opts.ioTimeout()}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn, opts: opts}
	if err := c.auth(ctx, password); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

// Close closes the connection.
func (c *Client) Close() error {
	return c.conn.Close()
}

func (c *Client) id() int32 {
	c.nextID++
	if c.nextID <= 0 { // never hand out -1, the "auth failed" id
		c.nextID = 1
	}
	return c.nextID
}

// setDeadline sets the connection deadline to the earlier of now+d and the context deadline.
func (c *Client) setDeadline(ctx context.Context, d time.Duration) error {
	deadline := time.Now().Add(d)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	return c.conn.SetDeadline(deadline)
}

func (c *Client) auth(ctx context.Context, password string) error {
	id := c.id()
	if err := c.setDeadline(ctx, c.opts.ioTimeout()); err != nil {
		return err
	}
	if err := WritePacket(c.conn, Packet{ID: id, Type: TypeAuth, Body: password}); err != nil {
		return err
	}
	for {
		if err := c.setDeadline(ctx, c.opts.ioTimeout()); err != nil {
			return err
		}
		p, err := ReadPacket(c.conn)
		if err != nil {
			return err
		}
		// Source sends an empty SERVERDATA_RESPONSE_VALUE before the auth response; skip it.
		if p.Type != TypeAuthResponse {
			continue
		}
		switch p.ID {
		case id:
			return nil
		case authFailedID:
			return ErrAuthFailed
		default:
			return fmt.Errorf("rcon: auth response with unexpected id %d", p.ID)
		}
	}
}

// Exec runs command and returns its output, joined from all response packets (at most
// MaxResponseSize bytes). Any error leaves the client broken: it closes the connection, since a
// half-read packet or unread rest of a response would be parsed as the next command's output.
func (c *Client) Exec(ctx context.Context, command string) (string, error) {
	if c.broken {
		return "", ErrBroken
	}
	out, err := c.exec(ctx, command)
	if err != nil {
		c.broken = true
		_ = c.conn.Close()
		return "", err
	}
	return out, nil
}

func (c *Client) exec(ctx context.Context, command string) (string, error) {
	id := c.id()
	marker := c.id()
	if err := c.setDeadline(ctx, c.opts.ioTimeout()); err != nil {
		return "", err
	}
	if err := WritePacket(c.conn, Packet{ID: id, Type: TypeExecCommand, Body: command}); err != nil {
		return "", err
	}
	if c.opts.UseMarker {
		if err := WritePacket(c.conn, Packet{ID: marker, Type: TypeResponseValue}); err != nil {
			return "", err
		}
	}

	var out strings.Builder
	got := false
	for {
		wait := c.opts.ioTimeout()
		if got && !c.opts.UseMarker {
			wait = c.opts.idleTimeout()
		}
		if err := c.setDeadline(ctx, wait); err != nil {
			return "", err
		}
		cr := &countingReader{r: c.conn}
		p, err := ReadPacket(cr)
		if err != nil {
			var ne net.Error
			if got && !c.opts.UseMarker && cr.n == 0 && errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil {
				// No more packets: the response is complete. Only if not a single byte of a
				// next packet arrived; a timeout within a packet is an error.
				return out.String(), nil
			}
			return "", err
		}
		switch {
		case p.ID == marker:
			return out.String(), nil
		case p.ID == id && p.Type == TypeResponseValue:
			if out.Len()+len(p.Body) > MaxResponseSize {
				return "", ErrResponseTooLarge
			}
			out.WriteString(p.Body)
			got = true
		default:
			// Leftovers of an earlier command, e.g. the extra packet Source sends after a mirror.
		}
	}
}
